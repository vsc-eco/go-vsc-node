package tss

import (
	"context"
	"encoding/base64"
	"math/big"
	"strconv"

	tss_db "vsc-node/modules/db/vsc/tss"
	tss_helpers "vsc-node/modules/tss/helpers"
)

// OLD-EPOCH-SHARES-KEPT (NEW-TSS-6/7, master row 46c). A reshare keeps the same
// secret and writes this node's share of the new epoch beside the old one, and
// nothing ever erased the old one. So threshold+1 holders of ANY past committee
// of a live key, including operators who left the committee long ago, could
// still rebuild that key. Proactive resharing only protects against ex-members
// if they erase their old shares; tss-lib itself zeroes the old Xi in memory at
// the end of a reshare, but the copy in this keystore stayed.
//
// pruneOldEpochShares erases this node's shares of a live key for every epoch
// below floor = min(on-chain key epoch, newest accepted keygen/reshare epoch) - 1.
// It keeps two epochs on purpose:
//
//   - E (the newest accepted epoch) is what every new sign and reshare loads:
//     sign sessions load keyInfo.Epoch, reshare sessions load the newest
//     accepted commitment's epoch, both read from chain state.
//   - E-1 is what a session started just before E landed still loads, and it is
//     the recovery set if E's committee turns out unable to sign. E+1 can only
//     land if E's shares worked, so keeping the newest two never erases the last
//     working set (the M1.4 rule above the retired-key cleanup: never turn a
//     recoverable freeze into a permanent loss).
//
// It erases nothing for a key when anything is uncertain: a read error, no
// accepted commitment, an epoch of 0 or 1, or this node being a listed holder of
// E whose E share does not load (then E-1 may be this node's only usable share,
// and reportMissingShares tells the operator). It only touches this node's
// keystore: no party list, readiness, commitment or other consensus input reads
// these entries for any epoch below E-1.
//
// Erasure is zeroizeKeystoreEntry + Delete, the existing primitive (a logical
// overwrite on flatfs, see its HONEST LIMITATION). A node that is switched off
// keeps whatever it held; that is inherent to proactive secret sharing and is
// an operator instruction (wipe data/tss-keys on decommission), not code.

// pruneMaxEpochsPerRun bounds the work per key per rotation tick. The first run
// on an old key walks up from its watermark (0 when none) in steps of this size.
// 256 per key per run: a node's first run (mainnet 11-28: epoch ~2316, so up
// to ~2316 slots per key) is spread over about ten rotations instead of one
// disk burst; steady state is one slot per key per epoch.
const pruneMaxEpochsPerRun = 256

// The watermark: every epoch below it is erased for that key.
const pruneWatermarkType = "prunedbelow"

// pruneOldEpochShares runs on the rotation tick, in its own goroutine.
func (tssMgr *TssManager) pruneOldEpochShares(bh uint64) {
	defer func() {
		if r := recover(); r != nil {
			log.Error("panic recovered in pruneOldEpochShares", "panic", r)
		}
	}()
	if tssMgr.keyStore == nil || tssMgr.tssKeys == nil || tssMgr.tssCommitments == nil || tssMgr.electionDb == nil {
		return
	}
	election, err := tssMgr.electionDb.GetElectionByHeight(bh)
	if err != nil {
		return
	}
	keys, err := tssMgr.tssKeys.FindEpochKeys(election.Epoch + 1)
	if err != nil {
		return
	}
	for _, key := range keys {
		tssMgr.pruneKeyShares(key, bh)
	}
}

// pruneFloor returns the epoch below which key's shares may be erased, and
// whether erasing is safe at all. Pure apart from its reads, for the tests.
func (tssMgr *TssManager) pruneFloor(key tss_db.TssKey, bh uint64) (uint64, bool) {
	if key.Status != tss_db.TssKeyActive && key.Status != tss_db.TssKeyDeprecated {
		return 0, false
	}
	if key.PublicKey == "" {
		return 0, false // no way to tell this key's shares from another's
	}
	commitment, err := tssMgr.tssCommitments.GetCommitmentByHeight(key.Id, bh+1, "keygen", "reshare")
	if err != nil {
		return 0, false
	}
	e := commitment.Epoch
	if key.Epoch < e {
		e = key.Epoch
	}
	if e < 2 {
		return 0, false
	}
	// This node a listed holder of E whose E share does not load: keep all.
	if tssMgr.listedIn(commitment) {
		encKey, encErr := tssMgr.keystoreEncryptionKey()
		if encErr != nil {
			return 0, false
		}
		if _, err := keystoreGetDecrypted(context.Background(), tssMgr.keyStore, makeKey("key", key.Id, int(commitment.Epoch)), encKey); err != nil {
			return 0, false
		}
	}
	return e - 1, true
}

func (tssMgr *TssManager) listedIn(commitment tss_db.TssCommitment) bool {
	self := tssMgr.config.Get().HiveUsername
	commitElection := tssMgr.electionDb.GetElection(commitment.Epoch)
	if commitElection == nil {
		return true // unknown: treat as listed, so the load check runs
	}
	bits, err := base64.RawURLEncoding.DecodeString(commitment.Commitment)
	if err != nil {
		return true
	}
	bv := new(big.Int).SetBytes(bits)
	for idx, member := range commitElection.Members {
		if member.Account == self && bv.Bit(idx) == 1 {
			return true
		}
	}
	return false
}

func (tssMgr *TssManager) pruneKeyShares(key tss_db.TssKey, bh uint64) {
	floor, ok := tssMgr.pruneFloor(key, bh)
	if !ok {
		return
	}
	ctx := context.Background()
	wm := makeKey(pruneWatermarkType, key.Id)
	start := uint64(0)
	if raw, err := tssMgr.keyStore.Get(ctx, wm); err == nil {
		if v, perr := strconv.ParseUint(string(raw), 10, 64); perr == nil {
			start = v
		}
	}
	if start >= floor {
		return
	}
	end := floor
	if end-start > pruneMaxEpochsPerRun {
		end = start + pruneMaxEpochsPerRun
	}
	encKey, encErr := tssMgr.keystoreEncryptionKey()
	if encErr != nil {
		return
	}
	algo := tss_helpers.SigningAlgo(key.Algo)
	erased := 0
	for ep := start; ep < end; ep++ {
		k := makeKey("key", key.Id, int(ep))
		has, err := tssMgr.keyStore.Has(ctx, k)
		if err != nil {
			log.Error("old-epoch share check failed; will retry next rotation", "keyId", key.Id, "epoch", ep, "err", err)
			return
		}
		if !has {
			continue
		}
		// Erase only what is provably THIS key's share. makeKey joins the
		// encoded id and the epoch digits with no separator, so a slot can
		// alias another key's slot (KEYSTORE-SLOT-ALIAS-1: "X-mainv1" epoch
		// 10 == "X-mainv15" epoch 0 when len(id)%3 == 2). An entry that does
		// not decrypt, or holds a share of another public key, is left alone.
		raw, gerr := keystoreGetDecrypted(ctx, tssMgr.keyStore, k, encKey)
		if gerr != nil {
			continue
		}
		if pub, perr := sharePubHex(algo, raw); perr != nil || pub != key.PublicKey {
			if perr == nil {
				log.Error("keystore slot holds another key's share; left in place", "keyId", key.Id, "epoch", ep, "sharePub", pub)
			}
			continue
		}
		if err := zeroizeKeystoreEntry(ctx, tssMgr.keyStore, k); err != nil {
			log.Error("old-epoch share erase failed; will retry next rotation", "keyId", key.Id, "epoch", ep, "err", err)
			return
		}
		if err := tssMgr.keyStore.Delete(ctx, k); err != nil {
			log.Error("old-epoch share delete failed; will retry next rotation", "keyId", key.Id, "epoch", ep, "err", err)
			return
		}
		erased++
	}
	// The activating keygen's copy (TSS-KG-1) is that keygen epoch's share; it
	// is only read for the keygen epoch's slot, so it goes once that epoch is
	// below the floor.
	{
		if kgEpoch, found := tssMgr.keygenEpochOf(key); found && kgEpoch < floor {
			kk := keygenShareKey(key.PublicKey)
			if has, _ := tssMgr.keyStore.Has(ctx, kk); has {
				if err := zeroizeKeystoreEntry(ctx, tssMgr.keyStore, kk); err != nil {
					log.Error("keygen share copy erase failed; will retry next rotation", "keyId", key.Id, "err", err)
					return
				}
				if err := tssMgr.keyStore.Delete(ctx, kk); err != nil {
					log.Error("keygen share copy delete failed; will retry next rotation", "keyId", key.Id, "err", err)
					return
				}
				erased++
			}
		}
	}
	if err := tssMgr.keyStore.Put(ctx, wm, []byte(strconv.FormatUint(end, 10))); err != nil {
		log.Error("old-epoch share watermark write failed", "keyId", key.Id, "err", err)
		return
	}
	if erased > 0 {
		log.Info("erased old-epoch TSS shares of a live key (kept the newest two epochs)",
			"keyId", key.Id, "erasedBelowEpoch", end, "entries", erased)
	}
}

// keygenEpochOf is the epoch of the keygen commitment carrying key's own public
// key (the keygen that created it), as keyResharedSinceKeygen derives it.
func (tssMgr *TssManager) keygenEpochOf(key tss_db.TssKey) (uint64, bool) {
	keyId := key.Id
	keygens, err := tssMgr.tssCommitments.FindCommitmentsSimple(&keyId, []string{"keygen"}, nil, nil, nil, 0)
	if err != nil {
		return 0, false
	}
	found := false
	var ep uint64
	for _, c := range keygens {
		if c.PublicKey == nil || *c.PublicKey != key.PublicKey {
			continue
		}
		if !found || c.Epoch < ep {
			found, ep = true, c.Epoch
		}
	}
	return ep, found
}
