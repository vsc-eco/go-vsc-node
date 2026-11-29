package tss

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	// "github.com/btcsuite/btcd/btcec"

	"vsc-node/lib/utils"
	"vsc-node/modules/common/consensusversion"
	tss_db "vsc-node/modules/db/vsc/tss"
	tss_helpers "vsc-node/modules/tss/helpers"

	"github.com/bnb-chain/tss-lib/v3/common"
	keyGenSecp256k1 "github.com/bnb-chain/tss-lib/v3/ecdsa/keygen"
	reshareSecp256k1 "github.com/bnb-chain/tss-lib/v3/ecdsa/resharing"
	keySignSecp256k1 "github.com/bnb-chain/tss-lib/v3/ecdsa/signing"
	keyGenEddsa "github.com/bnb-chain/tss-lib/v3/eddsa/keygen"
	reshareEddsa "github.com/bnb-chain/tss-lib/v3/eddsa/resharing"
	keySignEddsa "github.com/bnb-chain/tss-lib/v3/eddsa/signing"
	btss "github.com/bnb-chain/tss-lib/v3/tss"
	"github.com/chebyrash/promise"
	"github.com/decred/dcrd/dcrec/edwards/v2"
	"github.com/eager7/dogd/btcec"
	"github.com/ipfs/go-datastore"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
)

type Participant struct {
	Account string
	PartyId *btss.PartyID
}

type SavedSecret struct {
	Data []byte
}

type Dispatcher interface {
	Start() error

	SessionId() string
	KeyId() string
	HandleP2P(msg []byte, from string, isBrcst bool, cmt string, fromCmt string)
	Done() *promise.Promise[DispatcherResult]

	// Cleanup releases resources when Start() fails before baseStart() runs.
	// Cancels msgCtx (so reshareMsgs/handleMsgs goroutines exit) and releases
	// startLock (so any HandleP2P callers blocked in startWait unblock).
	Cleanup()
}

// partyLister reports the accounts of a session's parties, for attributing a
// round message to the account that is actually in the session (B1, rpc.go
// senderAccount). The lists are set when the dispatcher is built, before it is
// registered in actionMap, and never reassigned, so the RPC goroutine may read them.
type partyLister interface {
	partyAccounts() []string
}

func (dispatcher *BaseDispatcher) partyAccounts() []string {
	out := make([]string, 0, len(dispatcher.participants))
	for _, p := range dispatcher.participants {
		out = append(out, p.Account)
	}
	return out
}

func (dispatcher *ReshareDispatcher) partyAccounts() []string {
	out := dispatcher.BaseDispatcher.partyAccounts()
	for _, p := range dispatcher.newParticipants {
		out = append(out, p.Account)
	}
	return out
}

type ReshareDispatcher struct {
	BaseDispatcher

	//Filled externally
	newParticipants    []Participant
	newEpoch           uint64
	prevCommitmentType string
	origOldSize        int // full old committee size before readiness filtering
	origNewSize        int // full new committee size before readiness filtering

	//Filled internally
	newParty btss.Party
	newPids  btss.SortedPartyIDs
	oldPids  btss.SortedPartyIDs // epoch-modified old party IDs (set during Start)
	result   *ReshareResult
}

// verifyResharedKey checks that the reshared public key matches the original.
// extractPub deserializes the stored key data and returns the original (X, Y).
func (dispatcher *ReshareDispatcher) verifyResharedKey(newX, newY *big.Int, algo string, extractPub func([]byte) (*big.Int, *big.Int, error)) error {
	// C-R5 (TSS-KG-1, 0.13.0): for a keygen-born epoch the reference is the
	// key's on-chain public key, not this node's slot. A node in a late
	// keygen's committee only holds that keygen's share in the slot; as a
	// new-only party of the first reshare (which loads no old share, so
	// loadKeyShare never repairs the slot) it refused the correctly reshared
	// key and kept no share while the reshare commitment names it.
	if dispatcher.keygenShareCheck && dispatcher.prevCommitmentType == "keygen" {
		if key, err := dispatcher.tssMgr.tssKeys.FindKey(dispatcher.keyId); err == nil && key.PublicKey != "" {
			got, perr := pointPubHex(dispatcher.algo, newX, newY)
			if perr == nil && got == key.PublicKey {
				return nil
			}
			log.Error("RESHARE KEY MISMATCH - public key is not the key's on-chain key, aborting reshare",
				"keyId", dispatcher.keyId, "sessionId", dispatcher.sessionId, "algo", algo,
				"keyPubKey", key.PublicKey, "newPubKey", got)
			return fmt.Errorf("reshare produced a public key other than key %s's on-chain key", dispatcher.keyId)
		}
	}
	encKey, err := dispatcher.tssMgr.keystoreEncryptionKey()
	if err != nil {
		return fmt.Errorf("keystore encryption key: %w", err)
	}
	origBlob, err := dispatcher.keystore.Get(context.Background(), makeKey("key", dispatcher.keyId, int(dispatcher.epoch)))
	if err != nil {
		return nil // no original key to compare against
	}
	origKeyData, err := decryptKeystoreBlob(encKey, origBlob)
	if err != nil {
		// Blob exists but cannot be decrypted: do NOT silently skip the
		// public-key-mismatch safety check — abort the reshare.
		return fmt.Errorf("decrypt original key %s: %w", dispatcher.keyId, err)
	}
	origX, origY, err := extractPub(origKeyData)
	if err != nil {
		return nil
	}
	if origX.Cmp(newX) != 0 || origY.Cmp(newY) != 0 {
		log.Error("RESHARE KEY MISMATCH - public key changed, aborting reshare",
			"keyId", dispatcher.keyId, "sessionId", dispatcher.sessionId,
			"algo", algo,
			"origX", fmt.Sprintf("%x", origX),
			"newX", fmt.Sprintf("%x", newX))
		return fmt.Errorf("reshare produced different public key for key %s", dispatcher.keyId)
	}
	return nil
}

func (dispatcher *ReshareDispatcher) Start() error {
	startTime := time.Now()
	log.Info("starting reshare", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "epoch", dispatcher.epoch, "newEpoch", dispatcher.newEpoch, "blockHeight", dispatcher.blockHeight)

	sortedPids, myParty, p2pCtx := dispatcher.baseInfo()

	userId := dispatcher.tssMgr.config.Get().HiveUsername

	// If previous key data came from a reshare, the save data contains epoch-modified
	// party IDs. We must recreate old party IDs with the same epoch modification so
	// tss-lib can match them against the save data.
	if dispatcher.prevCommitmentType == "reshare" {
		oldEpochIdx := dispatcher.epoch
		pIds := make([]*btss.PartyID, 0)
		for idx, p := range dispatcher.participants {
			i := big.NewInt(0)
			i = i.SetBytes([]byte(p.Account))
			if oldEpochIdx != 0 {
				i = i.Mul(i, big.NewInt(int64(oldEpochIdx+1)))
			}
			pi := btss.NewPartyID(p.Account, dispatcher.sessionId, i)
			dispatcher.participants[idx].PartyId = pi
			pIds = append(pIds, pi)
		}
		sortedPids = btss.SortPartyIDs(pIds)
		p2pCtx = btss.NewPeerContext(sortedPids)
		myParty = nil
		for _, p := range sortedPids {
			if p.Id == userId {
				myParty = p
				break
			}
		}
	}

	// Store epoch-modified old party IDs so reshareMsgs() and HandleP2P() can
	// use them without calling baseInfo() (which would overwrite epoch modifications).
	dispatcher.oldPids = sortedPids

	log.Verbose("reshare participant counts", "oldCount", len(sortedPids), "newCount", len(dispatcher.newParticipants), "sessionId", dispatcher.sessionId)

	epochIdx := dispatcher.newEpoch
	newPids := make([]*btss.PartyID, 0)
	for idx, p := range dispatcher.newParticipants {
		i := big.NewInt(0)
		i = i.SetBytes([]byte(p.Account))

		//modify the key value to trick tss-lib into thinking the ID is different
		if epochIdx != 0 {
			i = i.Mul(i, big.NewInt(int64(epochIdx+1)))
		}

		pi := btss.NewPartyID(p.Account, dispatcher.sessionId+"-new", i)
		dispatcher.newParticipants[idx].PartyId = pi

		newPids = append(newPids, pi)
	}

	var myNewParty *btss.PartyID
	dispatcher.newPids = btss.SortPartyIDs(newPids)
	for _, p := range dispatcher.newPids {
		if p.Id == userId {
			myNewParty = p
		}
	}

	// A node in neither committee has no party to run (both are created only for
	// a member below), so its session could only sit until ReshareTimeout and end
	// as an empty-culprit timeout, which no participant's result matches. That is
	// the routine case for a node that held back its readiness (TSS-BATCH-1) or is
	// blamed or banned, and as the rotate leader it would ask the committee to sign
	// that empty blame instead of the batch. Refuse to start, as keygen and
	// signing already do for a node outside their committee.
	if myParty == nil && myNewParty == nil {
		log.Verbose("node in neither reshare committee", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId)
		return fmt.Errorf("node not part of reshare committees")
	}

	newP2pCtx := btss.NewPeerContext(dispatcher.newPids)

	// Use the ORIGINAL (pre-readiness-filter) committee sizes for threshold.
	// tss-lib Lagrange interpolation requires the threshold matching the polynomial
	// degree from keygen/reshare. Using the filtered subset size produces wrong
	// coefficients and corrupts the key.
	threshold, _ := tss_helpers.GetThreshold(dispatcher.origOldSize)

	newThreshold, _ := tss_helpers.GetThreshold(dispatcher.origNewSize)
	// newThreshold++

	log.Verbose("reshare thresholds calculated", "oldRequired", threshold+1, "oldTotal", len(sortedPids), "oldThreshold", threshold, "newRequired", newThreshold+1, "newTotal", len(dispatcher.newPids), "newThreshold", newThreshold, "sessionId", dispatcher.sessionId)
	//epoch: 5 <-- actual data
	//epoch: 7 <-- likely empty

	// Only load old key data if this node is part of the old committee.
	// New-only participants don't have (or need) the previous epoch's key data.
	var err error
	var savedKeyData []byte
	if myParty != nil {
		savedKeyData, err = dispatcher.loadKeyShare(dispatcher.epoch, dispatcher.keygenShareCheck && dispatcher.prevCommitmentType == "keygen")
		log.Verbose("key retrieval result", "keyId", dispatcher.keyId, "epoch", dispatcher.epoch, "err", err, "dataLen", len(savedKeyData), "sessionId", dispatcher.sessionId)
		if err != nil {
			log.Error("failed to retrieve key data", "keyId", dispatcher.keyId, "epoch", dispatcher.epoch, "err", err, "sessionId", dispatcher.sessionId)
			return err
		}
	} else {
		log.Verbose("new-only participant, skipping key retrieval", "sessionId", dispatcher.sessionId, "userId", userId)
	}

	log.Verbose("party membership", "inOldParty", myParty != nil, "inNewParty", myNewParty != nil, "sessionId", dispatcher.sessionId)

	var partyInitWg sync.WaitGroup
	partyInitWg.Add(2)

	if dispatcher.algo == tss_helpers.SigningAlgoEcdsa {
		keydata := keyGenSecp256k1.LocalPartySaveData{}

		if myParty != nil {
			err = json.Unmarshal(savedKeyData, &keydata)
			if err != nil {
				log.Error("failed to unmarshal key data", "algo", "ECDSA", "sessionId", dispatcher.sessionId, "err", err)
				return err
			}
		}

		end := make(chan *keyGenSecp256k1.LocalPartySaveData)
		endOld := make(chan *keyGenSecp256k1.LocalPartySaveData)

		save := keyGenSecp256k1.NewLocalPartySaveData(len(dispatcher.newPids))

		// B1: pre-warm the NEW party's Paillier parameters.
		//
		// Unlike keygen, reshare had no pre-parameter pool read, so `save` went to
		// NewLocalParty zero-valued. tss-lib then falls through
		// resharing/round_2_new_step_1.go's else-branch and generates 1024-bit safe
		// primes SYNCHRONOUSLY, inside round 2, under the party mutex. Its budget
		// (SafePrimeGenTimeout, 5 min) can exceed the outer ReshareTimeout (2 min),
		// so for a new-only node the held mutex froze the idle timer into a hard
		// ceiling and the reshare wedged. Supplying validated pre-params makes
		// round 2 take the fast path instead (it uses them iff ValidateWithProof).
		//
		// ECDSA ONLY: the EdDSA save data has no LocalPreParams/Paillier fields and
		// its resharing round 2 never calls GeneratePreParams, so mirroring this
		// into the EdDSA branch below would be a no-op.
		//
		// Only a node joining the NEW committee needs them. The read is bounded
		// (VR2-18): an empty or failing pool must clean-fail and retry next
		// interval, never block while tssMgr.lock is held.
		//
		// Not below the 0.7.0 line (reshareTakesPooledPreParams): the 0.3.0 build
		// generates in round 2, and a mixed committee where only the 0.3.0 member
		// is slow leaves it as the one party everyone else waits on, so it is the
		// one blamed and banned. Below the line every node generates in round 2.
		if myNewParty != nil && dispatcher.tssMgr.reshareTakesPooledPreParams(dispatcher.blockHeight) {
			// Async, for the same 2x reason as the keygen path above.
			go dispatcher.tssMgr.GeneratePreParams()
			preParams, ppErr := dispatcher.tssMgr.awaitPreParams(dispatcher.msgCtx, dispatcher.sessionId)
			if ppErr != nil {
				// BEHAVIOUR CHANGE, stated plainly: before this, a reshare with a cold
				// pool fell through to tss-lib's OWN in-round generation, which carries
				// a 5-minute SafePrimeGenTimeout — slow, mutex-held, and the wedge this
				// fix exists to remove, but it had 5 minutes to succeed. Now a cold pool
				// clean-fails after PreParamsTimeout (1 minute by default, since no
				// network sets it) and retries a whole rotate interval later. That is
				// deliberate — a predictable retry beats a mutex-held wedge that usually
				// blew past ReshareTimeout anyway — but it NARROWS the cold-start margin
				// on the rotation-critical path, so PreParamsTimeout must be sized from a
				// real low-core benchmark before this is relied on in production.
				return ppErr
			}
			save.LocalPreParams = preParams
		}

		go dispatcher.reshareMsgs()

		// Wait for sync delay (reduced from 15s to configurable 5s)
		syncDelay := dispatcher.tssMgr.sconf.TssParams().ReshareSyncDelay
		log.Verbose("waiting before starting parties", "syncDelay", syncDelay, "sessionId", dispatcher.sessionId)

		// Check participant readiness before starting (strict: do not start with missing peers)
		ready := dispatcher.waitForParticipantReadiness(sortedPids, dispatcher.newPids, syncDelay)
		if !ready {
			// Cancel the context so the reshareMsgs goroutine (launched above) exits
			// its loop instead of blocking on p2pMsg forever.
			dispatcher.cancelMsgs()
			err := fmt.Errorf("insufficient participants ready for reshare (would block or panic)")
			log.Error("insufficient participants ready, skipping reshare", "sessionId", dispatcher.sessionId, "err", err)
			return err
		}

		go func() {
			var initOnce sync.Once
			defer func() {
				initOnce.Do(func() { partyInitWg.Done() })
				if r := recover(); r != nil {
					// The reachable panic in this path is BuildLocalSaveDataSubset
					// (keygen/save_data.go:92) when a party's PartyID.Key isn't
					// found in the loaded keydata.Ks — caused by epoch-modification
					// mismatch (prevCommitmentType disagreeing with how keydata was
					// produced) or an OLD-committee member who wasn't in the original
					// keygen. Subset-shrinking (e.g. excluding banned nodes) does NOT
					// trigger it; the library is designed for that case.
					log.Error("panic recovered in old party start", "algo", "ECDSA", "sessionId", dispatcher.sessionId, "panic", r)
					dispatcher.err = fmt.Errorf("panic in old party start: %v", r)
				}
			}()
			//Check if old party is not nil (ie node is part of old committee)
			if myParty != nil {
				log.Verbose("starting old party", "algo", "ECDSA", "sessionId", dispatcher.sessionId, "partyId", myParty.Id)
				params := btss.NewReSharingParameters(
					btss.S256(),
					p2pCtx,
					newP2pCtx,
					myParty,
					len(sortedPids),
					threshold,
					len(dispatcher.newPids),
					newThreshold,
				)
				applySessionNonce(params.Parameters, dispatcher.sessionId)

				dispatcher.party = reshareSecp256k1.NewLocalParty(params, keydata, dispatcher.p2pMsg, endOld)
				initOnce.Do(func() { partyInitWg.Done() })

				err := dispatcher.party.Start()

				if err != nil {
					log.Warn("old party start failed", "algo", "ECDSA", "sessionId", dispatcher.sessionId, "err", err)
					dispatcher.err = err
				} else {
					log.Verbose("old party started successfully", "algo", "ECDSA", "sessionId", dispatcher.sessionId)
				}
			} else {
				initOnce.Do(func() { partyInitWg.Done() })
			}
		}()
		go func() {
			var initOnce sync.Once
			defer func() {
				initOnce.Do(func() { partyInitWg.Done() })
				if r := recover(); r != nil {
					log.Error("panic recovered in new party start", "algo", "ECDSA", "sessionId", dispatcher.sessionId, "panic", r)
					dispatcher.err = fmt.Errorf("panic in new party start: %v", r)
				}
			}()
			//Check if new party is not nil (ie will be in new committee)
			if myNewParty != nil {
				log.Verbose("starting new party", "algo", "ECDSA", "sessionId", dispatcher.sessionId, "partyId", myNewParty.Id)
				newParams := btss.NewReSharingParameters(
					btss.S256(),
					p2pCtx,
					newP2pCtx,
					myNewParty,
					len(sortedPids),
					threshold,
					len(dispatcher.newPids),
					newThreshold,
				)
				applySessionNonce(newParams.Parameters, dispatcher.sessionId)

				dispatcher.newParty = reshareSecp256k1.NewLocalParty(newParams, save, dispatcher.p2pMsg, end)
				initOnce.Do(func() { partyInitWg.Done() })

				err := dispatcher.newParty.Start()

				if err != nil {
					log.Warn("new party start failed", "algo", "ECDSA", "sessionId", dispatcher.sessionId, "err", err)
					dispatcher.err = err
				} else {
					log.Verbose("new party started successfully", "algo", "ECDSA", "sessionId", dispatcher.sessionId)
				}
			} else {
				initOnce.Do(func() { partyInitWg.Done() })
			}
		}()
		go func() {
			select {
			case <-dispatcher.msgCtx.Done():
			case <-endOld:
			}
		}()
		go func() {
			// 18h: this goroutine reaches storeReshareResult -> setToCommitment,
			// and had no recover() while four of its siblings in this file do.
			// An unrecovered panic on a bare goroutine terminates the PROCESS,
			// so one bad read here killed a witness outright.
			defer func() {
				if r := recover(); r != nil {
					log.Error("panic recovered in reshare result handler", "algo", "ECDSA", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "panic", r)
					dispatcher.err = fmt.Errorf("panic in reshare result handler: %v", r)
					dispatcher.signalDone()
				}
			}()
			for {
				var reshareResult *keyGenSecp256k1.LocalPartySaveData
				select {
				case <-dispatcher.msgCtx.Done():
					return
				case reshareResult = <-end:
				}
				log.Verbose("reshare result received", "algo", "ECDSA", "sessionId", dispatcher.sessionId, "partyId", dispatcher.newParty.PartyID().Id, "hasPubKey", reshareResult.ECDSAPub != nil)

				if reshareResult.ECDSAPub != nil {
					// Safety check: verify reshared key matches original
					if err := dispatcher.verifyResharedKey(reshareResult.ECDSAPub.X(), reshareResult.ECDSAPub.Y(), "ECDSA", func(data []byte) (*big.Int, *big.Int, error) {
						var save keyGenSecp256k1.LocalPartySaveData
						if err := json.Unmarshal(data, &save); err != nil || save.ECDSAPub == nil {
							return nil, nil, fmt.Errorf("unmarshal failed or nil pub")
						}
						return save.ECDSAPub.X(), save.ECDSAPub.Y(), nil
					}); err != nil {
						dispatcher.err = err
						dispatcher.signalDone()
						return
					}

					duration := time.Since(startTime)
					log.Info("reshare completed successfully", "algo", "ECDSA", "sessionId", dispatcher.sessionId, "duration", duration, "keyId", dispatcher.keyId, "newEpoch", dispatcher.newEpoch)
					dispatcher.tssMgr.metrics.IncrementReshareSuccess()
					dispatcher.tssMgr.metrics.RecordReshareDuration(duration)

					keydata, _ := json.Marshal(reshareResult)

					dispatcher.storeReshareResult("ECDSA", keydata)
					return
				}
			}
		}()
	} else if dispatcher.algo == tss_helpers.SigningAlgoEddsa {
		log.Trace("starting reshare dispatcher", "algo", "EdDSA", "newParticipantCount", len(dispatcher.newParticipants), "newEpoch", dispatcher.newEpoch)

		keydata := keyGenEddsa.LocalPartySaveData{}

		if myParty != nil {
			err = json.Unmarshal(savedKeyData, &keydata)
			if err != nil {
				log.Error("failed to unmarshal key data", "algo", "EdDSA", "sessionId", dispatcher.sessionId, "err", err)
				return err
			}
		}

		end := make(chan *keyGenEddsa.LocalPartySaveData)
		endOld := make(chan *keyGenEddsa.LocalPartySaveData)

		save := keyGenEddsa.NewLocalPartySaveData(len(dispatcher.newPids))

		go dispatcher.reshareMsgs()

		// Wait for sync delay (reduced from 15s to configurable 5s)
		syncDelay := dispatcher.tssMgr.sconf.TssParams().ReshareSyncDelay
		log.Verbose("waiting before starting parties", "algo", "EdDSA", "syncDelay", syncDelay, "sessionId", dispatcher.sessionId)

		// Check participant readiness before starting (strict: do not start with missing peers)
		ready := dispatcher.waitForParticipantReadiness(sortedPids, dispatcher.newPids, syncDelay)
		if !ready {
			dispatcher.cancelMsgs()
			err := fmt.Errorf("insufficient participants ready for reshare (would block or panic)")
			log.Error("insufficient participants ready, skipping reshare", "algo", "EdDSA", "sessionId", dispatcher.sessionId, "err", err)
			return err
		}

		go func() {
			var initOnce sync.Once
			defer func() {
				initOnce.Do(func() { partyInitWg.Done() })
				if r := recover(); r != nil {
					log.Error("panic recovered in old party start", "algo", "EdDSA", "sessionId", dispatcher.sessionId, "panic", r)
					dispatcher.err = fmt.Errorf("panic in old party start: %v", r)
				}
			}()
			if myParty != nil {
				params := btss.NewReSharingParameters(btss.Edwards(), p2pCtx, newP2pCtx, myParty, len(sortedPids), threshold, len(dispatcher.newPids), newThreshold)
				// No-op for EdDSA resharing in tss-lib v3.0.0 (no SessionNonce support); see applySessionNonce.
				applySessionNonce(params.Parameters, dispatcher.sessionId)
				dispatcher.party = reshareEddsa.NewLocalParty(params, keydata, dispatcher.p2pMsg, endOld)
				initOnce.Do(func() { partyInitWg.Done() })

				log.Trace("old party created", "algo", "EdDSA", "sessionId", dispatcher.sessionId)

				err := dispatcher.party.Start()

				if err != nil {
					log.Warn("old party start failed", "algo", "EdDSA", "sessionId", dispatcher.sessionId, "err", err)
					dispatcher.err = err
				}
			} else {
				initOnce.Do(func() { partyInitWg.Done() })
			}
		}()

		go func() {
			var initOnce sync.Once
			defer func() {
				initOnce.Do(func() { partyInitWg.Done() })
				if r := recover(); r != nil {
					log.Error("panic recovered in new party start", "algo", "EdDSA", "sessionId", dispatcher.sessionId, "panic", r)
					dispatcher.err = fmt.Errorf("panic in new party start: %v", r)
				}
			}()
			if myNewParty != nil {
				newParams := btss.NewReSharingParameters(btss.Edwards(), p2pCtx, newP2pCtx, myNewParty, len(sortedPids), threshold, len(dispatcher.newPids), newThreshold)
				// No-op for EdDSA resharing in tss-lib v3.0.0 (no SessionNonce support); see applySessionNonce.
				applySessionNonce(newParams.Parameters, dispatcher.sessionId)

				dispatcher.newParty = reshareEddsa.NewLocalParty(newParams, save, dispatcher.p2pMsg, end)
				initOnce.Do(func() { partyInitWg.Done() })

				log.Trace("new party created", "algo", "EdDSA", "sessionId", dispatcher.sessionId)
				err := dispatcher.newParty.Start()

				if err != nil {
					log.Warn("new party start failed", "algo", "EdDSA", "sessionId", dispatcher.sessionId, "err", err)
					dispatcher.err = err
				}
			} else {
				partyInitWg.Done()
			}
		}()

		go func() {
			select {
			case <-dispatcher.msgCtx.Done():
			case <-endOld:
			}
		}()
		go func() {
			// 18h: see the ECDSA counterpart above -- same missing recover().
			defer func() {
				if r := recover(); r != nil {
					log.Error("panic recovered in reshare result handler", "algo", "EdDSA", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "panic", r)
					dispatcher.err = fmt.Errorf("panic in reshare result handler: %v", r)
					dispatcher.signalDone()
				}
			}()
			for {
				var reshareResult *keyGenEddsa.LocalPartySaveData
				select {
				case <-dispatcher.msgCtx.Done():
					return
				case reshareResult = <-end:
				}

				log.Verbose("reshare result received", "algo", "EdDSA", "sessionId", dispatcher.sessionId, "partyId", dispatcher.newParty.PartyID().Id)
				if reshareResult.EDDSAPub == nil {
					continue
				}

				// Safety check: verify reshared key matches original
				if err := dispatcher.verifyResharedKey(reshareResult.EDDSAPub.X(), reshareResult.EDDSAPub.Y(), "EdDSA", func(data []byte) (*big.Int, *big.Int, error) {
					var save keyGenEddsa.LocalPartySaveData
					if err := json.Unmarshal(data, &save); err != nil || save.EDDSAPub == nil {
						return nil, nil, fmt.Errorf("unmarshal failed or nil pub")
					}
					return save.EDDSAPub.X(), save.EDDSAPub.Y(), nil
				}); err != nil {
					dispatcher.err = err
					dispatcher.signalDone()
					return
				}

				duration := time.Since(startTime)
				log.Info("reshare completed successfully", "algo", "EdDSA", "sessionId", dispatcher.sessionId, "duration", duration, "keyId", dispatcher.keyId, "newEpoch", dispatcher.newEpoch)
				dispatcher.tssMgr.metrics.IncrementReshareSuccess()
				dispatcher.tssMgr.metrics.RecordReshareDuration(duration)

				keydata, _ := json.Marshal(reshareResult)

				dispatcher.storeReshareResult("EdDSA", keydata)
				return
			}
		}()
	}

	partyInitWg.Wait()
	dispatcher.baseStart()

	return nil
}

// storeReshareResult writes this node's share of the reshared key under the
// new epoch and records the session's success result.
func (dispatcher *ReshareDispatcher) storeReshareResult(algo string, keydata []byte) {
	k := makeKey("key", dispatcher.keyId, int(dispatcher.newEpoch))
	encKey, err := dispatcher.tssMgr.keystoreEncryptionKey()
	if err == nil {
		err = keystorePutEncrypted(context.Background(), dispatcher.keystore, k, keydata, encKey)
	}
	if err != nil {
		log.Error("reshared key share NOT saved, not reporting success", "algo", algo, "keyId", dispatcher.keyId, "err", err, "sessionId", dispatcher.sessionId)
		dispatcher.shareErr = fmt.Errorf("reshared key share not saved: %w", err)
		dispatcher.signalDone()
		return
	}

	// 18h: fail CLOSED, exactly like the keystore-write failure above. The share
	// is already persisted, but without a trustworthy election we cannot compute
	// a correct commitment, and publishing a wrong one is worse than publishing
	// none -- the session is retried, whereas a bad commitment is vouched for.
	commitment, err := dispatcher.tssMgr.setToCommitment(dispatcher.newParticipants, dispatcher.newEpoch)
	if err != nil {
		log.Error("reshare commitment NOT computed, not reporting success", "algo", algo, "keyId", dispatcher.keyId, "err", err, "sessionId", dispatcher.sessionId)
		dispatcher.shareErr = fmt.Errorf("reshare commitment not computed: %w", err)
		dispatcher.signalDone()
		return
	}

	dispatcher.result = &ReshareResult{
		Commitment:  commitment,
		KeyId:       dispatcher.keyId,
		SessionId:   dispatcher.sessionId,
		NewEpoch:    dispatcher.newEpoch,
		BlockHeight: dispatcher.blockHeight,
	}

	dispatcher.signalDone()
}

func (dispatcher *ReshareDispatcher) Done() *promise.Promise[DispatcherResult] {
	return promise.New(func(resolve func(DispatcherResult), reject func(error)) {
		<-dispatcher.done

		if dispatcher.shareErr != nil {
			log.Warn("reshare done: share not saved, not vouching for the session", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "err", dispatcher.shareErr)
			reject(dispatcher.shareErr)
			return
		}

		tssErr, culprits, errorText := dispatcher.snapshotTssError()
		accused := dispatcher.accusedAfterTimeout()

		log.Verbose("reshare done called", "sessionId", dispatcher.sessionId, "timeout", dispatcher.timeout, "hasTssErr", tssErr != nil, "culpritCount", len(culprits), "hasErr", dispatcher.err != nil, "hasResult", dispatcher.result != nil)

		// Success always wins. A late or malformed message can set tssErr
		// even though btss completed the protocol with enough valid messages
		// to reach round 5; in that case we have a usable result and the
		// errors are informational only.
		if dispatcher.result != nil {
			if tssErr != nil {
				log.Warn("reshare succeeded despite TSS errors", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "culprits", culprits, "errorText", errorText)
			}
			log.Info("reshare done: success", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "newEpoch", dispatcher.newEpoch)
			resolve(*dispatcher.result)
			return
		}

		// Prefer the btss error path over the timeout path when culprits are
		// available. A protocol error (e.g. SSID mismatch, share/decommit
		// failure) names a specific misbehaving party, whereas the timeout
		// path's WaitingFor() set is the set of parties that owed messages we
		// never received — typically the collateral victims of the protocol
		// error rather than its cause. Attributing to the latter trips
		// systemic-blame suppression and loses the real signal.
		if tssErr != nil && len(culprits) > 0 {
			if dispatcher.timeout {
				log.Warn("reshare TSS error (preferred over fired timeout)", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "culprits", culprits, "errorText", errorText)
			} else {
				log.Warn("reshare TSS error", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "culprits", culprits, "errorText", errorText)
			}
			dispatcher.tssMgr.metrics.IncrementReshareFailure()
			resolve(ErrorResult{
				tssMgr:      dispatcher.tssMgr,
				tssErr:      tssErr,
				Culprits:    culprits,
				ErrorText:   errorText,
				Accused:     accused,
				OldEpoch:    dispatcher.epoch,
				SessionId:   dispatcher.sessionId,
				KeyId:       dispatcher.keyId,
				BlockHeight: dispatcher.blockHeight,
				Epoch:       dispatcher.newEpoch,
			})
			return
		}

		if dispatcher.timeout {
			culprits := make(map[string]bool, 0)
			oldCulprits := make([]string, 0)
			newCulprits := make([]string, 0)

			// Build membership sets for old/new committees so we can
			// correctly label culprits. tss-lib's WaitingFor() returns
			// combined old+new party IDs regardless of which party you call it on.
			oldMemberSet := make(map[string]bool, len(dispatcher.participants))
			for _, p := range dispatcher.participants {
				oldMemberSet[p.Account] = true
			}
			newMemberSet := make(map[string]bool, len(dispatcher.newParticipants))
			for _, p := range dispatcher.newParticipants {
				newMemberSet[p.Account] = true
			}

			// Check connection status for each culprit to provide context
			culpritContext := make(map[string]string)

			// Only the new party's WaitingFor identifies root-cause culprits.
			// When round 1 stalls on a missing old-committee broadcast, the new
			// party still sits in round 1 and points at the silent old member.
			// The old party has advanced to round 2 and is waiting on every new
			// party's ACK — those new parties are themselves blocked in round 1
			// by the same root cause, so old.WaitingFor reports collateral
			// victims. Merging both inflated culprit counts past maxBlamed and
			// tripped systemic-blame suppression (tss.go:1552), so no blame
			// ever landed on Hive and the offender was never excluded.
			allWaiting := make(map[string]bool)
			if dispatcher.newParty != nil {
				for _, p := range dispatcher.newParty.WaitingFor() {
					allWaiting[p.Id] = true
				}
			}

			for id := range allWaiting {
				culprits[id] = true

				if oldMemberSet[id] {
					oldCulprits = append(oldCulprits, id)
				}
				if newMemberSet[id] {
					newCulprits = append(newCulprits, id)
				}

				// Check if culprit is connected
				witness, err := dispatcher.tssMgr.witnessDb.GetWitnessAtHeight(id, nil)
				if err == nil {
					peerId, err := peer.Decode(witness.PeerId)
					if err == nil {
						host := dispatcher.tssMgr.p2p.Host()
						connState := host.Network().Connectedness(peerId)
						if connState != network.Connected {
							culpritContext[id] = "not_connected"
						} else {
							culpritContext[id] = "connected_but_no_response"
						}
					}
				} else {
					culpritContext[id] = "witness_not_found"
				}
			}

			log.Warn("reshare session timeout", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "oldCulprits", oldCulprits, "newCulprits", newCulprits, "totalCulprits", len(culprits), "contexts", culpritContext)

			culpritsList := make([]string, 0)
			for c := range culprits {
				culpritsList = append(culpritsList, c)
			}

			// B3a: FAIL CLEANLY rather than naming names.
			//
			// WaitingFor() is pure local boolean state with no cryptographic content
			// whatsoever. It says "I have not received X's message yet", which is not
			// evidence that X withheld it: a slow link, a partition, or a node that is
			// itself blocked upstream all produce the identical set. Two honest nodes
			// therefore compute DIFFERENT culprit sets for the same session, so the
			// blame never converges — and one withholder can make every other node
			// name an innocent third party. Blame built on it can frame an honest
			// validator, and blame drives committee exclusion.
			//
			// The diagnostic above is kept in full, because locally it is genuinely
			// useful; what stops is publishing it as an accusation. Proper attribution
			// needs signed per-message receipts and a vote rule over them, which is a
			// protocol layer tss-lib's message model does not have and is its own
			// design track, not a patch.
			//
			// STILL OPEN, and deliberately not claimed as fixed (B3b): this removes the
			// only path feeding a blame score for this failure mode, so a repeat
			// griefer can wedge rotations at zero cost and never be excluded. The
			// honest-victim half is closed; the griefer half is not.
			if consensusversion.BlsWeightDedupActive(
				dispatcher.tssMgr.scheduler.TssMinimumConsensusVersion(dispatcher.blockHeight)) {
				if len(culpritsList) > 0 {
					log.Warn("reshare timeout blame withheld: WaitingFor cannot distinguish a withholder from a victim",
						"sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId,
						"wouldHaveBlamed", culpritsList)
				}
				culpritsList = culpritsList[:0]
			}
			resolve(TimeoutResult{
				tssMgr:   dispatcher.tssMgr,
				Culprits: culpritsList,

				SessionId:   dispatcher.sessionId,
				KeyId:       dispatcher.keyId,
				BlockHeight: dispatcher.blockHeight,
				Epoch:       dispatcher.newEpoch,
				Accused:     accused,
				OldEpoch:    dispatcher.epoch,
			})
			return
		}

		// tssErr was set but produced no culprits and no timeout fired —
		// degenerate btss error (e.g. malformed message from an unknown
		// sender). Emit a best-effort ErrorResult; Serialize will fall back
		// to tssErr.Culprits() which is also empty, yielding an empty blame
		// bitset. Safe but not useful.
		if tssErr != nil {
			log.Warn("reshare TSS error (no culprits, no timeout)", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "err", tssErr)
			dispatcher.tssMgr.metrics.IncrementReshareFailure()
			resolve(ErrorResult{
				tssMgr:      dispatcher.tssMgr,
				tssErr:      tssErr,
				ErrorText:   errorText,
				SessionId:   dispatcher.sessionId,
				KeyId:       dispatcher.keyId,
				BlockHeight: dispatcher.blockHeight,
				Epoch:       dispatcher.newEpoch,
				OldEpoch:    dispatcher.epoch, // POA-8 statements only; not serialized
			})
			return
		}

		if dispatcher.err != nil {
			log.Warn("reshare dispatcher error", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "err", dispatcher.err)
			dispatcher.tssMgr.metrics.IncrementReshareFailure()
			reject(dispatcher.err)
			return
		}
		// dispatcher.done was signalled with no result, no error, no timeout,
		// and no tssErr. This indicates a logic bug elsewhere — the previous
		// code would dereference a nil result here and panic.
		log.Error("reshare done: signalled with no result and no error", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId)
		reject(fmt.Errorf("reshare dispatcher signalled done with no result"))
	})
}

// accusedAfterTimeout is this node's accused set for a reshare that stalled
// (POA-8, 0.9.0): the parties its new party still waits on. Only after the
// timeout fired, when WaitingFor describes the stall; empty below 0.9.0 and on
// every other path. btss error culprits are left out on purpose (a bad old
// party 0 gets party 1 blamed by everyone, see accuse.go). Feeds the
// per-accused statements only, never the session's own blame commitment.
func (dispatcher *ReshareDispatcher) accusedAfterTimeout() []string {
	if !dispatcher.timeout || dispatcher.newParty == nil {
		return nil
	}
	waiting := make([]string, 0)
	for _, p := range dispatcher.newParty.WaitingFor() {
		waiting = append(waiting, p.Id)
	}
	return accusedIfActive(
		dispatcher.tssMgr.scheduler.TssMinimumConsensusVersion(dispatcher.blockHeight),
		dispatcher.tssMgr.config.Get().HiveUsername, waiting)
}

func (dispatcher *ReshareDispatcher) HandleP2P(input []byte, fromStr string, isBrcst bool, cmt string, fromCmt string) {
	dispatcher.startWait()

	// Don't spawn goroutines for a completed/timed-out session.
	select {
	case <-dispatcher.msgCtx.Done():
		return
	default:
	}

	// Use stored epoch-modified party IDs instead of baseInfo() which would
	// overwrite the epoch modifications set during Start().
	var from *btss.PartyID

	if fromCmt == "old" {
		for _, p := range dispatcher.oldPids {
			if p.Id == fromStr {
				from = p
				break
			}
		}
	} else if fromCmt == "new" {
		for _, p := range dispatcher.newPids {
			if p.Id == fromStr {
				from = p
				break
			}
		}
	}

	if from == nil {
		log.Trace("received message from unknown participant", "sessionId", dispatcher.sessionId, "from", fromStr, "fromCmt", fromCmt)
		return
	}

	log.Trace("received reshare message", "sessionId", dispatcher.sessionId, "from", fromStr, "isBroadcast", isBrcst, "cmt", cmt, "fromCmt", fromCmt, "msgLen", len(input))

	if cmt == "both" || cmt == "old" {
		if dispatcher.party != nil {
			dispatcher.processing.Add(1)
			go func() {
				defer dispatcher.processing.Add(-1)
				defer func() {
					if r := recover(); r != nil {
						// N-L4: a panic here is consensus-unsafe to turn
						// into a tssErr — see comment at the new-party
						// site below. Keep swallowing, but log with the
						// stack so the otherwise-silent CanProceed stall
						// is at least diagnosable.
						log.Error("panic recovered in old party UpdateFromBytes",
							"sessionId", dispatcher.sessionId, "from", fromStr,
							"panic", r, "stack", string(debug.Stack()))
					}
				}()
				ok, err := dispatcher.party.UpdateFromBytes(input, from, isBrcst)
				if err != nil {
					log.Trace("UpdateFromBytes failed (old party)", "sessionId", dispatcher.sessionId, "from", fromStr, "ok", ok, "err", err)
					dispatcher.recordTssError(err)
				} else {
					dispatcher.p2pMu.Lock()
					dispatcher.lastMsg = time.Now()
					dispatcher.p2pMu.Unlock()
					log.Trace("message processed successfully (old party)", "sessionId", dispatcher.sessionId, "from", fromStr)
				}
			}()
		}
	}
	if cmt == "both" || cmt == "new" {
		if dispatcher.newParty != nil {
			dispatcher.processing.Add(1)
			go func() {
				defer dispatcher.processing.Add(-1)
				defer func() {
					if r := recover(); r != nil {
						// N-L4: deliberately NOT routed to recordTssError.
						// recordTssError feeds tssErr -> Done() error
						// branch -> ErrorResult.Culprits -> setToCommitment
						// -> CID. A panic here happens on whichever node
						// received this particular (possibly malicious or
						// malformed) message and reached this btss state;
						// P2P delivery is non-deterministic, so other nodes
						// may not panic. One node taking the ErrorResult
						// path while the rest time out yields divergent
						// culprit sets -> divergent CIDs -> silent BLS
						// failure (the SSID-BLAME-FIX failure mode in
						// CLAUDE.md). Falling through to the shared 2-min
						// timeout path is the consensus-safe behaviour. A
						// real fix is a protocol-level deterministic blame,
						// out of scope for this hardening PR (tracked as a
						// follow-up). Log with stack so it is diagnosable.
						log.Error("panic recovered in new party UpdateFromBytes",
							"sessionId", dispatcher.sessionId, "from", fromStr,
							"panic", r, "stack", string(debug.Stack()))
					}
				}()
				ok, err := dispatcher.newParty.UpdateFromBytes(input, from, isBrcst)

				if err != nil {
					log.Trace("UpdateFromBytes failed (new party)", "sessionId", dispatcher.sessionId, "from", fromStr, "ok", ok, "err", err)
					dispatcher.recordTssError(err)
				} else {
					dispatcher.p2pMu.Lock()
					dispatcher.lastMsg = time.Now()
					dispatcher.p2pMu.Unlock()
					log.Trace("message processed successfully (new party)", "sessionId", dispatcher.sessionId, "from", fromStr)
				}
			}()
		}
	}
}

func (dispatcher *ReshareDispatcher) reshareMsgs() {
	go func() {
		for {
			var msg btss.Message
			select {
			case <-dispatcher.msgCtx.Done():
				return
			case msg = <-dispatcher.p2pMsg:
			}

			var commiteeType string
			if msg.IsToOldAndNewCommittees() {
				commiteeType = "both"
			} else if msg.IsToOldCommittee() {
				commiteeType = "old"
			} else if !msg.IsToOldCommittee() {
				commiteeType = "new"
			}

			var cmtFrom string
			for _, old := range dispatcher.oldPids {
				if slices.Compare(old.GetKey(), msg.GetFrom().GetKey()) == 0 {
					cmtFrom = "old"
					break
				}
			}

			for _, newP := range dispatcher.newPids {
				if slices.Compare(newP.GetKey(), msg.GetFrom().GetKey()) == 0 {
					cmtFrom = "new"
					break
				}
			}

			for _, to := range msg.GetTo() {
				bytes, _, err := msg.WireBytes()

				if err != nil {
					log.Warn("WireBytes failed", "sessionId", dispatcher.sessionId, "to", to.Id, "err", err)
					dispatcher.err = err
				}

				// Deliver self-messages locally — in reshare, old and new parties are
				// separate instances on the same node, so tss-lib's internal auto-apply
				// doesn't cross between them. Bypass P2P (which fails for self) and
				// call HandleP2P directly.
				if to.Id == dispatcher.tssMgr.config.Get().HiveUsername {
					go func(msgBytes []byte) {
						dispatcher.HandleP2P(msgBytes, to.Id, msg.IsBroadcast(), commiteeType, cmtFrom)
					}(bytes)
					continue
				}

				go func(targetId string, msgBytes []byte) {
					sendStart := time.Now()
					err = dispatcher.tssMgr.SendMsg(dispatcher.sessionId, Participant{
						Account: targetId,
					}, "", msgBytes, msg.IsBroadcast(), commiteeType, cmtFrom)
					sendDuration := time.Since(sendStart)
					if err != nil {
						log.Warn("SendMsg failed", "sessionId", dispatcher.sessionId, "to", targetId, "isBroadcast", msg.IsBroadcast(), "msgLen", len(msgBytes), "duration", sendDuration, "err", err)
					} else {
						log.Trace("SendMsg success", "sessionId", dispatcher.sessionId, "to", targetId, "isBroadcast", msg.IsBroadcast(), "msgLen", len(msgBytes), "duration", sendDuration)
					}
				}(to.Id, bytes)
			}
		}
	}()
}

// waitForParticipantReadiness checks if participants are connected before starting reshare
func (dispatcher *ReshareDispatcher) waitForParticipantReadiness(
	oldPids btss.SortedPartyIDs,
	newPids btss.SortedPartyIDs,
	maxWait time.Duration,
) bool {
	allParticipants := make(map[string]bool)
	for _, p := range oldPids {
		allParticipants[p.Id] = true
	}
	for _, p := range newPids {
		allParticipants[p.Id] = true
	}
	return waitForParticipantsReady(dispatcher.tssMgr, dispatcher.sessionId, allParticipants, maxWait)
}

// waitForParticipantsReady is the ABORT-GATE both key ceremonies share: it waits
// until at least threshold+1 of the participants are reachable, and reports
// failure if they never are.
//
// The important property is what it does NOT do. It never drops an unreachable
// participant from the ceremony, and it never recomputes the threshold from a
// filtered subset — reshare's own code warns that "using the filtered subset size
// produces wrong coefficients and corrupts the key". The threshold always comes
// from the FULL participant set, so unreachability can delay or abort a ceremony
// but never resize it.
//
// VR2-08: keygen had no readiness check at all, so a ceremony that could not
// possibly complete started anyway and burned its whole window before failing.
// Gating cannot lose a ceremony that would have succeeded — below threshold+1
// reachable it could not have — and turns a slow, opaque failure into an
// immediate, diagnosable one.
func waitForParticipantsReady(
	tssMgr *TssManager,
	sessionId string,
	allParticipants map[string]bool,
	maxWait time.Duration,
) bool {
	startTime := time.Now()
	checkInterval := 500 * time.Millisecond
	maxChecks := int(maxWait / checkInterval)

	connectedCount := 0
	totalCount := len(allParticipants)
	if totalCount == 0 {
		return false
	}

	log.Verbose("checking participant readiness", "sessionId", sessionId, "totalParticipants", totalCount)

	selfAccount := tssMgr.config.Get().HiveUsername

	for i := 0; i < maxChecks; i++ {
		connectedCount = 0
		for account := range allParticipants {
			// Self is always "connected" — no libp2p connection to ourselves
			if account == selfAccount {
				connectedCount++
				continue
			}

			witness, err := tssMgr.witnessDb.GetWitnessAtHeight(account, nil)
			if err != nil {
				continue
			}

			peerId, err := peer.Decode(witness.PeerId)
			if err != nil {
				continue
			}

			host := tssMgr.p2p.Host()
			connState := host.Network().Connectedness(peerId)
			if connState == network.Connected {
				connectedCount++
			}
		}

		readinessPercent := float64(connectedCount) / float64(totalCount) * 100.0
		log.Verbose("readiness check", "sessionId", sessionId, "connected", connectedCount, "total", totalCount, "readinessPercent", readinessPercent, "elapsed", time.Since(startTime))

		// Require at least threshold+1 participants to be connected
		threshold, _ := tss_helpers.GetThreshold(totalCount)
		minRequired := threshold + 1

		if connectedCount >= minRequired {
			log.Verbose("sufficient participants ready", "sessionId", sessionId, "connected", connectedCount, "required", minRequired)
			return true
		}

		time.Sleep(checkInterval)
	}

	log.Warn("readiness check timeout", "sessionId", sessionId, "connected", connectedCount, "total", totalCount, "elapsed", time.Since(startTime))
	return false
}

type SignDispatcher struct {
	BaseDispatcher

	msg []byte

	prevCommitmentType string
	origCommitteeSize  int // full committee size before readiness filtering

	result *KeySignResult
}

// leaderInParty reports whether `leader` (the slot's witness-leader account) is a
// participant of this sign session's party. NT-3 publishes a sign result from the
// leader when true, and from every completer when false (the leader holds no result
// for a key whose committee has churned out of the election). A false-positive here
// (returning true when the leader is NOT a party member) would strand such a sign,
// so it is unit-tested: TestSignDispatcherLeaderInParty.
func (dispatcher *SignDispatcher) leaderInParty(leader string) bool {
	for _, p := range dispatcher.participants {
		if p.Account == leader {
			return true
		}
	}
	return false
}

func (dispatcher *SignDispatcher) Start() error {

	sortedPids, myParty, p2pCtx := dispatcher.baseInfo()

	// If the save data was created by a reshare, the party IDs in the save data
	// have epoch-modified keys. We must recreate party IDs with the same epoch
	// modification so tss-lib can match them against the save data.
	if dispatcher.prevCommitmentType == "reshare" {
		userId := dispatcher.tssMgr.config.Get().HiveUsername
		epochIdx := dispatcher.epoch
		pIds := make([]*btss.PartyID, 0)
		for idx, p := range dispatcher.participants {
			i := big.NewInt(0)
			i = i.SetBytes([]byte(p.Account))
			if epochIdx != 0 {
				i = i.Mul(i, big.NewInt(int64(epochIdx+1)))
			}
			pi := btss.NewPartyID(p.Account, dispatcher.sessionId, i)
			dispatcher.participants[idx].PartyId = pi
			pIds = append(pIds, pi)
		}
		sortedPids = btss.SortPartyIDs(pIds)
		p2pCtx = btss.NewPeerContext(sortedPids)
		myParty = nil
		for _, p := range sortedPids {
			if p.Id == userId {
				myParty = p
				break
			}
		}
	}

	if myParty == nil {
		return fmt.Errorf("node not part of keygen committee")
	}

	log.Trace("sign dispatcher start", "algo", dispatcher.algo, "sessionId", dispatcher.sessionId)
	if dispatcher.algo == tss_helpers.SigningAlgoEcdsa {
		m, err := tss_helpers.MsgToHashInt(dispatcher.msg, tss_helpers.SigningAlgoEcdsa)

		if err != nil {
			log.Trace("sign msg hash error", "err", err)

			return err
		}
		keydata := keyGenSecp256k1.LocalPartySaveData{}
		rawKey, err := dispatcher.loadKeyShare(dispatcher.epoch, dispatcher.keygenShareCheck && dispatcher.prevCommitmentType == "keygen")

		if err != nil {
			log.Trace("sign key retrieval error", "err", err)

			return err
		}
		// H-14: a corrupt/garbage keydata unmarshal must NOT proceed into btss
		// signing — NewLocalParty with zero-value keydata feeds an invalid share
		// into the MPC (bad/failed signature, or a panic on a nil field). Surface
		// it like the EdDSA sign path below (~dispatcher.go:1110) instead of
		// silently signing with junk.
		if err := json.Unmarshal(rawKey, &keydata); err != nil {
			log.Trace("sign key unmarshal error", "err", err)
			return err
		}
		// Use original committee size for threshold — not the readiness-filtered subset.
		// The polynomial degree must match keygen/reshare or Lagrange interpolation is wrong.
		threshold, err := tss_helpers.GetThreshold(dispatcher.origCommitteeSize)

		if err != nil {
			// review2 HIGH #31: surface the error instead of `return nil`,
			// which claimed success and let the session hang silently.
			log.Trace("sign threshold error", "err", err)
			return err
		}

		params := btss.NewParameters(btss.S256(), p2pCtx, myParty, len(sortedPids), threshold)
		end := make(chan *common.SignatureData)

		dispatcher.party = keySignSecp256k1.NewLocalParty(m, params, keydata, dispatcher.p2pMsg, end)

		go dispatcher.handleMsgs()
		time.Sleep(dispatcher.tssMgr.sconf.TssParams().ReshareSyncDelay)
		go func() {
			log.Trace("starting sign party", "algo", "ECDSA", "sessionId", dispatcher.sessionId)
			err := dispatcher.party.Start()

			if err != nil {
				log.Warn("sign party start failed", "algo", "ECDSA", "sessionId", dispatcher.sessionId, "err", err)
				dispatcher.err = err
			}
		}()
		go func() {
			var sigResult *common.SignatureData
			select {
			case <-dispatcher.msgCtx.Done():
				return
			case sigResult = <-end:
			}

			log.Trace("sign result received", "algo", "ECDSA", "sessionId", dispatcher.sessionId)

			derSig := btcec.Signature{
				R: new(big.Int).SetBytes(sigResult.R),
				S: new(big.Int).SetBytes(sigResult.S),
			}

			dispatcher.result = &KeySignResult{
				Msg:       dispatcher.msg,
				Signature: derSig.Serialize(),
				KeyId:     dispatcher.keyId,
			}

			dispatcher.signalDone()
		}()

	} else if dispatcher.algo == tss_helpers.SigningAlgoEddsa {
		m, err := tss_helpers.MsgToHashInt(dispatcher.msg, tss_helpers.SigningAlgoEddsa)

		if err != nil {
			return err
		}
		keydata := keyGenEddsa.LocalPartySaveData{}

		rawKey, err := dispatcher.loadKeyShare(dispatcher.epoch, dispatcher.keygenShareCheck && dispatcher.prevCommitmentType == "keygen")

		if err != nil {
			return err
		}

		err = json.Unmarshal(rawKey, &keydata)

		if err != nil {
			return err
		}

		// Use original committee size for threshold — not the readiness-filtered subset.
		threshold, err := tss_helpers.GetThreshold(dispatcher.origCommitteeSize)

		if err != nil {
			// review2 HIGH #31: surface the error instead of `return nil`.
			return err
		}

		params := btss.NewParameters(btss.Edwards(), p2pCtx, myParty, len(sortedPids), threshold)
		end := make(chan *common.SignatureData)

		dispatcher.party = keySignEddsa.NewLocalParty(m, params, keydata, dispatcher.p2pMsg, end)

		go dispatcher.handleMsgs()
		time.Sleep(dispatcher.tssMgr.sconf.TssParams().ReshareSyncDelay)
		go func() {
			err := dispatcher.party.Start()

			if err != nil {
				log.Warn("sign party start failed", "algo", "EdDSA", "sessionId", dispatcher.sessionId, "err", err)
				dispatcher.err = err
			}
		}()
		go func() {
			var sigResult *common.SignatureData
			select {
			case <-dispatcher.msgCtx.Done():
				return
			case sigResult = <-end:
			}

			dispatcher.result = &KeySignResult{
				Msg:       dispatcher.msg,
				Signature: sigResult.Signature,
				KeyId:     dispatcher.keyId,
			}

			dispatcher.signalDone()
		}()
	}

	dispatcher.baseStart()
	return nil
}

func (dispatcher *SignDispatcher) Done() *promise.Promise[DispatcherResult] {
	return promise.New(func(resolve func(DispatcherResult), reject func(error)) {
		<-dispatcher.done

		tssErr, culprits, errorText := dispatcher.snapshotTssError()

		// Success always wins. See ReshareDispatcher.Done for rationale.
		if dispatcher.result != nil {
			if tssErr != nil {
				log.Warn("sign succeeded despite TSS errors", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "culprits", culprits, "errorText", errorText)
			}
			resolve(*dispatcher.result)
			return
		}

		// Prefer btss error path over timeout: protocol-level errors name
		// the actual misbehaving party, whereas timeout WaitingFor() captures
		// the collateral victims blocked waiting for rounds the offender
		// poisoned. See ReshareDispatcher.Done for full rationale.
		if tssErr != nil && len(culprits) > 0 {
			if dispatcher.timeout {
				log.Warn("sign TSS error (preferred over fired timeout)", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "culprits", culprits, "errorText", errorText)
			} else {
				log.Warn("sign TSS error", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "culprits", culprits, "errorText", errorText)
			}
			resolve(ErrorResult{
				tssMgr:      dispatcher.tssMgr,
				tssErr:      tssErr,
				Culprits:    culprits,
				ErrorText:   errorText,
				SessionId:   dispatcher.sessionId,
				KeyId:       dispatcher.keyId,
				BlockHeight: dispatcher.blockHeight,
				Epoch:       dispatcher.epoch,
			})
			return
		}

		if dispatcher.timeout {
			culprits := make([]string, 0)
			for _, p := range dispatcher.party.WaitingFor() {
				culprits = append(culprits, p.Id)
			}
			resolve(TimeoutResult{
				tssMgr: dispatcher.tssMgr,

				Culprits:    culprits,
				SessionId:   dispatcher.sessionId,
				KeyId:       dispatcher.keyId,
				BlockHeight: dispatcher.blockHeight,
				Epoch:       dispatcher.epoch,
			})
			return
		}

		// Degenerate: tssErr set but produced no culprits and no timeout.
		// Emit an empty-bitset ErrorResult as a safety default.
		if tssErr != nil {
			log.Warn("sign TSS error (no culprits, no timeout)", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "err", tssErr)
			resolve(ErrorResult{
				tssMgr:      dispatcher.tssMgr,
				tssErr:      tssErr,
				ErrorText:   errorText,
				SessionId:   dispatcher.sessionId,
				KeyId:       dispatcher.keyId,
				BlockHeight: dispatcher.blockHeight,
				Epoch:       dispatcher.epoch,
			})
			return
		}

		if dispatcher.err != nil {
			reject(dispatcher.err)
			return
		}

		// Same defensive bail as ReshareDispatcher.Done — done was signalled
		// with no result and no error.
		log.Error("sign done: signalled with no result and no error", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId)
		reject(fmt.Errorf("sign dispatcher signalled done with no result"))
	})
}

type BaseDispatcher struct {
	tssMgr *TssManager

	participants []Participant

	p2pMsg chan btss.Message

	sessionId string

	party btss.Party
	// newParty btss.Party

	keyId  string
	err    error
	tssErr *btss.Error
	// tssErrors maps each blamed culprit to the set of error causes
	// (err.Cause().Error()) attributed to them across the session. tssErr
	// itself is first-write-wins and only kept for fall-back logging; culprit
	// → cause attribution flows through this map so snapshotTssError() can
	// emit a deterministic, labeled ErrorText regardless of arrival order.
	// Keying on Cause() instead of Error() strips btss's victim PartyID
	// (which embeds the local party's sorted index) from the stored text.
	// Lazy-initialized; read/write under p2pMu.
	tssErrors map[string]map[string]bool
	// dropUnattributableCulprits (TSS-FRAME-1, 0.9.0): record an error whose
	// culprit is not the author of the bad data without that culprit. Set once
	// from the session height, so every node decides the same way.
	dropUnattributableCulprits bool
	// keygenShareCheck (TSS-KG-1, 0.13.0): a share born of the key's keygen
	// must be the key's on-chain public key's (loadKeyShare). Set once from the
	// session height, so every node decides the same way.
	keygenShareCheck bool
	timeout          bool
	p2pMu            sync.Mutex // protects tssErr, tssErrors, and lastMsg from concurrent HandleP2P goroutine writes
	// partyType string

	// shareErr is set when this node finished a keygen or reshare but could
	// not save its share. Done rejects on it before every other branch: a
	// share that is not on disk cannot sign later, so the node must not vouch
	// for a commitment naming it a holder, nor emit a blame.
	shareErr error

	done       chan struct{}
	msgCtx     context.Context // cancelled by signalDone to unblock message-loop goroutines
	cancelMsgs context.CancelFunc

	keystore datastore.Datastore

	epoch       uint64
	algo        tss_helpers.SigningAlgo
	blockHeight uint64

	started   bool
	startLock sync.Mutex

	lastMsg   time.Time
	isReshare bool // true when this is a ReshareDispatcher (use longer timeout)

	// processing counts UpdateFromBytes calls in progress. tss-lib runs the next
	// round's Start (the heavy proofs) inside the Update that completes a round,
	// holding the party lock, so while this node computes no other message is
	// processed and lastMsg stands still. Off mainnet the timeout monitor counts a
	// call in progress as activity (timeoutDecision), so a slow but working node
	// does not time itself out of a session its peers would finish.
	processing atomic.Int64

	failedMsgs     []failedMsg
	failedMsgsLock sync.Mutex

	doneSignalled bool // guards against both timeout and completion racing to signal done
	doneMu        sync.Mutex
}

type failedMsg struct {
	sessionId    string
	participant  Participant
	moniker      string
	bytes        []byte
	isBroadcast  bool
	commiteeType string
	cmtFrom      string
	attempts     int
}

// drainP2pMsg spins up a goroutine that reads from p2pMsg until the channel
// is closed or 30 seconds of inactivity pass. This unblocks any goroutines
// stuck writing to p2pMsg (from party.UpdateFromBytes inside HandleP2P)
// after the message-loop reader has exited.
func (dispatcher *BaseDispatcher) drainP2pMsg() {
	go func() {
		for {
			select {
			case _, ok := <-dispatcher.p2pMsg:
				if !ok {
					return
				}
			case <-time.After(30 * time.Second):
				return
			}
		}
	}()
}

func (dispatcher *BaseDispatcher) signalDone() {
	// Stop message-loop goroutines (reshareMsgs, handleMsgs, endOld receivers, retryFailedMsgs, etc.)
	dispatcher.cancelMsgs()

	dispatcher.doneMu.Lock()
	if dispatcher.doneSignalled {
		dispatcher.doneMu.Unlock()
		return
	}
	dispatcher.doneSignalled = true
	dispatcher.doneMu.Unlock()

	// Drain after the doneMu guard so only one drain goroutine is ever launched
	// per dispatcher, even if both the timeout and completion paths race here.
	dispatcher.drainP2pMsg()

	dispatcher.done <- struct{}{}
}

func (dispatcher *BaseDispatcher) queueFailedMsg(fm failedMsg) {
	dispatcher.failedMsgsLock.Lock()
	dispatcher.failedMsgs = append(dispatcher.failedMsgs, fm)
	dispatcher.failedMsgsLock.Unlock()
}

func (dispatcher *BaseDispatcher) retryFailedMsgs() {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-dispatcher.msgCtx.Done():
			return
		case <-ticker.C:
			dispatcher.failedMsgsLock.Lock()
			toRetry := dispatcher.failedMsgs
			dispatcher.failedMsgs = nil
			dispatcher.failedMsgsLock.Unlock()

			if len(toRetry) == 0 {
				continue
			}

			remaining := make([]failedMsg, 0)
			for _, fm := range toRetry {
				fm.attempts++
				if fm.attempts > TSS_MESSAGE_RETRY_COUNT {
					log.Trace("giving up on message after retries", "to", fm.participant.Account, "attempts", fm.attempts, "sessionId", fm.sessionId)
					continue
				}
				dispatcher.tssMgr.metrics.IncrementMessageRetry()
				err := dispatcher.tssMgr.SendMsg(fm.sessionId, fm.participant, fm.moniker,
					fm.bytes, fm.isBroadcast, fm.commiteeType, fm.cmtFrom)
				if err != nil {
					log.Trace("message retry failed", "attempt", fm.attempts, "to", fm.participant.Account, "err", err)
					remaining = append(remaining, fm)
				} else {
					log.Trace("message retry succeeded", "attempt", fm.attempts, "to", fm.participant.Account, "sessionId", fm.sessionId)
				}
			}

			if len(remaining) > 0 {
				dispatcher.failedMsgsLock.Lock()
				dispatcher.failedMsgs = append(dispatcher.failedMsgs, remaining...)
				dispatcher.failedMsgsLock.Unlock()
			}
		}
	}
}

func (dispatcher *BaseDispatcher) handleMsgs() {
	go func() {
		for {
			var msg btss.Message
			select {
			case <-dispatcher.msgCtx.Done():
				return
			case msg = <-dispatcher.p2pMsg:
			}

			var commiteeType string
			if msg.IsToOldAndNewCommittees() {
				commiteeType = "both"
			} else if msg.IsToOldCommittee() {
				commiteeType = "old"
			} else if !msg.IsToOldCommittee() {
				commiteeType = "new"
			}

			if msg.IsBroadcast() {
				// bcounter = bcounter + 1
				bytes, _, err := msg.WireBytes()
				if err != nil {
					log.Trace("broadcast WireBytes error", "err", err)
				}
				for _, p := range dispatcher.participants {
					if p.Account == dispatcher.tssMgr.config.Get().HiveUsername {
						continue
					}

					go func() {
						err := dispatcher.tssMgr.SendMsg(
							dispatcher.sessionId,
							p,
							msg.WireMsg().From.Moniker,
							bytes,
							true,
							commiteeType,
							"",
						)
						if err != nil {
							log.Trace("SendMsg failed, queuing for retry", "to", p.Account, "err", err)
							dispatcher.queueFailedMsg(failedMsg{
								sessionId:    dispatcher.sessionId,
								participant:  Participant{Account: p.Account},
								moniker:      msg.WireMsg().From.Moniker,
								bytes:        bytes,
								isBroadcast:  true,
								commiteeType: commiteeType,
							})
						}
					}()
				}
			} else {
				for _, to := range msg.GetTo() {
					bytes, _, err := msg.WireBytes()

					if err != nil {
						dispatcher.err = err
					}

					go func() {
						err := dispatcher.tssMgr.SendMsg(dispatcher.sessionId, Participant{
							Account: string(to.Id),
						}, to.Moniker, bytes, false, commiteeType, "")
						if err != nil {
							log.Trace("SendMsg failed, queuing for retry", "to", string(to.Id), "err", err)
							dispatcher.queueFailedMsg(failedMsg{
								sessionId:    dispatcher.sessionId,
								participant:  Participant{Account: string(to.Id)},
								moniker:      to.Moniker,
								bytes:        bytes,
								isBroadcast:  false,
								commiteeType: commiteeType,
							})
						}
					}()
				}
			}
		}
	}()
}

func (dispatcher *BaseDispatcher) startWait() {
	if !dispatcher.started {
		dispatcher.startLock.Lock()
		dispatcher.startLock.Unlock()
	}
}

// unattributableTssCauses are the tss-lib v3 errors whose named culprit is not
// the author of the bad data (TSS-FRAME-1). Each compares a party's value with
// one ANOTHER party supplied, or blames one party for a point summed from every
// party's commitments, so a single lying party can make honest nodes agree on an
// honest culprit. Matched on the cause text, which is fixed in the pinned module
// (tss-lib/v3 v3.0.0); tss_frame1_test.go drives the real rounds to produce the
// ssid, public-key and h1 cases.
var unattributableTssCauses = map[string]bool{
	// ecdsa/resharing round 2: every old party's SSID is compared with old party 0's.
	"ssid mismatch": true,
	// ecdsa+eddsa/resharing round 1: old party 0's key, replaceable by resending
	// its message, is compared with the first one seen; the party whose message
	// is being processed is named.
	"ecdsa pub key did not match what we received previously": true,
	"eddsa pub key did not match what we received previously": true,
	// Same site: the key that fails to parse is old party 0's, the party named is
	// the one being processed.
	"unable to unmarshal the ecdsa pub key": true,
	"unable to unmarshal the eddsa pub key": true,
	// ecdsa keygen round 2 and resharing round 4: the later index is named, so a
	// party that copies an honest party's public h1/h2 frames it.
	"this h1j was already used by another party": true,
	"this h2j was already used by another party": true,
	// ecdsa+eddsa keygen round 3: the sum of every party's commitments fails, the
	// party whose term was being added is named.
	"adding PjVs[c] to Vc[c] resulted in a point not on the curve":             true,
	"adding Vc[c].ScalarMult(z) to BigXj resulted in a point not on the curve": true,
}

// eddsa/resharing round 4 wraps its aggregate-point error (the new party named
// only contributes its index), so it is matched by prefix.
const unattributableTssCausePrefix = "newBigXj.Add(Vc[c].ScalarMult(z))"

func isUnattributableTssCause(cause string) bool {
	return unattributableTssCauses[cause] || strings.HasPrefix(cause, unattributableTssCausePrefix)
}

// recordTssError stores the first btss error (kept for fall-back logging)
// and accumulates each (culprit, cause) pair into tssErrors. Stores
// err.Cause().Error() rather than err.Error() so the recorded text omits
// btss's per-node victim PartyID. Called from HandleP2P goroutines; must
// be safe for concurrent invocation.
func (dispatcher *BaseDispatcher) recordTssError(err *btss.Error) {
	dispatcher.p2pMu.Lock()
	defer dispatcher.p2pMu.Unlock()
	cause := ""
	if c := err.Cause(); c != nil {
		cause = c.Error()
	}
	if dispatcher.dropUnattributableCulprits && isUnattributableTssCause(cause) && len(err.Culprits()) > 0 {
		// TSS-FRAME-1: the session still failed, but nobody is named for it.
		// Keep a culprit-free copy so ErrorResult.Serialize's fallback to
		// tssErr.Culprits() cannot bring the culprit back.
		named := make([]string, 0, len(err.Culprits()))
		for _, c := range err.Culprits() {
			named = append(named, c.GetId())
		}
		log.Warn("tss error names a party that did not author the bad data; not blamed",
			"sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "cause", cause, "wouldHaveBlamed", named)
		err = btss.NewError(err.Cause(), err.Task(), err.Round(), err.Victim())
	}
	if dispatcher.tssErr == nil {
		dispatcher.tssErr = err
	}
	if dispatcher.tssErrors == nil {
		dispatcher.tssErrors = make(map[string]map[string]bool)
	}
	for _, c := range err.Culprits() {
		culprit := string(c.GetId())
		if dispatcher.tssErrors[culprit] == nil {
			dispatcher.tssErrors[culprit] = make(map[string]bool)
		}
		dispatcher.tssErrors[culprit][cause] = true
	}
}

// snapshotTssError returns the stored btss error, the sorted unique culprit
// list (drives the blame bitset), and a deterministic labeled error text
// formatted as "culprit_a: cause1, cause2; culprit_b: cause3". The error
// text and culprit ordering are sorted so that nodes which observed the
// same set of (culprit, cause) pairs produce identical strings; this is
// only consumed locally for logging since BaseCommitment.Metadata is
// stripped by json:"-" before CBOR encoding (see helpers/types.go and
// modules/common/utils.go EncodeDagCbor). The sort still matters for
// cross-node log correlation.
func (dispatcher *BaseDispatcher) snapshotTssError() (*btss.Error, []string, string) {
	dispatcher.p2pMu.Lock()
	defer dispatcher.p2pMu.Unlock()
	culprits := make([]string, 0, len(dispatcher.tssErrors))
	for account := range dispatcher.tssErrors {
		culprits = append(culprits, account)
	}
	sort.Strings(culprits)
	parts := make([]string, 0, len(culprits))
	for _, culprit := range culprits {
		causes := make([]string, 0, len(dispatcher.tssErrors[culprit]))
		for cause := range dispatcher.tssErrors[culprit] {
			causes = append(causes, cause)
		}
		sort.Strings(causes)
		parts = append(parts, fmt.Sprintf("%s: %s", culprit, strings.Join(causes, ", ")))
	}
	errorText := strings.Join(parts, "; ")
	return dispatcher.tssErr, culprits, errorText
}

func (dispatcher *BaseDispatcher) HandleP2P(input []byte, fromStr string, isBrcst bool, cmt string, cmtFrom string) {
	dispatcher.startWait()

	// Don't spawn goroutines for a completed/timed-out session.
	// UpdateFromBytes can block inside tss-lib writing to p2pMsg.
	select {
	case <-dispatcher.msgCtx.Done():
		return
	default:
	}

	sortedIds, _, _ := dispatcher.baseInfo()

	var from *btss.PartyID
	for _, p := range sortedIds {
		if p.Id == fromStr {
			from = p
		}
	}

	if from == nil || dispatcher.party == nil {
		return
	}

	//Filter out any messages to self
	if dispatcher.party.PartyID().Id == from.Id {
		return
	}

	dispatcher.processing.Add(1)
	go func() {
		defer dispatcher.processing.Add(-1)
		// TSS-SIGN-UPDATE-NORECOVER-1 (row 8, fuzz-proven): this goroutine had
		// no recover, so one malformed message from a committee member that
		// makes tss-lib panic killed the WHOLE node process on every honest
		// party of the sign/keygen session (withdrawals and rotations stop).
		// Same handling as the reshare path (N-L4, ReshareDispatcher.HandleP2P):
		// recover, log with the stack, and do NOT route it to recordTssError.
		// A panic happens only on the nodes that received this message, so an
		// ErrorResult there while the rest time out would split the culprit
		// sets and the blame CID (repo CLAUDE.md, SSID-BLAME-FIX). The message
		// is treated as never received: the session proceeds or reaches the
		// shared timeout, exactly as for a dropped message. No party list,
		// Serialize() input or CID changes (TSS checks 1-5 in the fix note).
		defer func() {
			if r := recover(); r != nil {
				log.Error("panic recovered in party UpdateFromBytes (sign/keygen)",
					"sessionId", dispatcher.sessionId, "from", fromStr,
					"panic", r, "stack", string(debug.Stack()))
			}
		}()
		ok, err := dispatcher.party.UpdateFromBytes(input, from, isBrcst)

		log.Trace("update party", "ok", ok, "inputLen", len(input), "from", from.Id)
		if err != nil {
			log.Trace("UpdateFromBytes error", "ok", ok, "err", err)
			dispatcher.recordTssError(err)
		} else {
			dispatcher.p2pMu.Lock()
			dispatcher.lastMsg = time.Now()
			dispatcher.p2pMu.Unlock()
		}
	}()
}

func (dsc *BaseDispatcher) SessionId() string {
	return dsc.sessionId
}

func (dsc *BaseDispatcher) KeyId() string {
	return dsc.keyId
}

func (dsc *BaseDispatcher) Cleanup() {
	if dsc.cancelMsgs != nil {
		dsc.cancelMsgs()
	}
	if !dsc.started {
		// startLock was acquired by TryLock in RunActions but never released
		// by baseStart. Unlock it so any HandleP2P blocked in startWait returns.
		// Use TryLock+Unlock to avoid unlocking an already-unlocked mutex.
		if !dsc.startLock.TryLock() {
			dsc.startLock.Unlock()
		} else {
			// Was already unlocked; re-unlock the one we just acquired.
			dsc.startLock.Unlock()
		}
	}
}

func (dispatcher *BaseDispatcher) baseStart() {
	// Use configurable timeout, longer for reshare operations
	var timeout time.Duration
	if dispatcher.isReshare {
		timeout = dispatcher.tssMgr.sconf.TssParams().ReshareTimeout
	} else {
		timeout = dispatcher.tssMgr.sconf.TssParams().DefaultTimeout
	}

	go dispatcher.retryFailedMsgs()

	dispatcher.lastMsg = time.Now()
	extend := extendTimeoutWhileProcessing(dispatcher.tssMgr.sconf.OnMainnet())
	log.Trace("starting timeout monitor", "sessionId", dispatcher.sessionId, "timeout", timeout, "lastMsg", dispatcher.lastMsg)
	go func() {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		for {
			select {
			case <-dispatcher.msgCtx.Done():
				// Session completed or was cancelled; stop monitoring
				return
			case <-timer.C:
				dispatcher.p2pMu.Lock()
				lastMsg := dispatcher.lastMsg
				dispatcher.p2pMu.Unlock()
				elapsed := time.Since(lastMsg)
				processing := extend && dispatcher.processing.Load() > 0
				if fire, wait := timeoutDecision(elapsed, timeout, processing); !fire {
					// Activity since the timer started, or this node is still
					// processing a message: look again later.
					if processing && elapsed >= timeout {
						log.Debug("session quiet but still processing a message; not timing out yet", "sessionId", dispatcher.sessionId, "elapsed", elapsed, "timeout", timeout)
					}
					timer.Reset(wait)
					continue
				}

				dispatcher.doneMu.Lock()
				if dispatcher.doneSignalled {
					dispatcher.doneMu.Unlock()
					return
				}
				dispatcher.doneSignalled = true
				dispatcher.timeout = true
				dispatcher.doneMu.Unlock()

				log.Warn("session timeout", "sessionId", dispatcher.sessionId, "elapsed", elapsed, "timeout", timeout, "lastMsg", lastMsg)

				dispatcher.cancelMsgs()
				dispatcher.drainP2pMsg()
				dispatcher.done <- struct{}{}
				return
			}
		}
	}()

	dispatcher.started = true
	dispatcher.startLock.Unlock()
}

// timeoutRecheck is how often the timeout monitor looks again while the session
// is quiet but this node is still processing a message.
const timeoutRecheck = time.Second

// maxComputeHold bounds how long past the timeout a message in progress holds
// the session open. A round's computation takes what the hardware needs, not a
// share of the configured timeout: on a 5-node devnet one update ran 24-33s
// against a 20s timeout. The bound only matters for a call that never returns.
var maxComputeHold = 2 * time.Minute

// timeoutDecision says whether the session monitor times the session out now,
// or how long to wait before looking again. The session times out once no
// message has been processed for timeout. A message still being processed
// (processing) counts as activity too, for up to maxComputeHold past the
// timeout, so a call that never returns still times out.
func timeoutDecision(sinceLastMsg, timeout time.Duration, processing bool) (fire bool, wait time.Duration) {
	if sinceLastMsg < timeout {
		return false, timeout - sinceLastMsg
	}
	limit := timeout + maxComputeHold
	if processing && sinceLastMsg < limit {
		return false, min(timeoutRecheck, limit-sinceLastMsg)
	}
	return true, 0
}

// extendTimeoutWhileProcessing reports whether a message in progress holds the
// session timeout off. Off on mainnet, which keeps its timeout as it is.
func extendTimeoutWhileProcessing(onMainnet bool) bool {
	return !onMainnet
}

func (dispatcher *BaseDispatcher) baseInfo() (btss.SortedPartyIDs, *btss.PartyID, *btss.PeerContext) {
	pIds := make([]*btss.PartyID, 0)
	for idx, p := range dispatcher.participants {
		i := big.NewInt(0)
		i = i.SetBytes([]byte(p.Account))

		pi := btss.NewPartyID(p.Account, dispatcher.sessionId, i)
		dispatcher.participants[idx].PartyId = pi

		pIds = append(pIds, pi)
	}
	sortedPids := btss.SortPartyIDs(pIds)
	p2pCtx := btss.NewPeerContext(sortedPids)

	userId := dispatcher.tssMgr.config.Get().HiveUsername

	var selfId *btss.PartyID
	for _, p := range sortedPids {
		if p.Id == userId {
			selfId = p
			break
		}
	}

	return sortedPids, selfId, p2pCtx
}

type KeyGenDispatcher struct {
	BaseDispatcher

	// secretChan chan tss_helpers.KeygenLocalState

	result *KeyGenResult
	// party      btss.Party

}

func (dispatcher *KeyGenDispatcher) Start() error {
	threshold, err := tss_helpers.GetThreshold(len(dispatcher.participants))

	pl := len(dispatcher.participants)

	if err != nil {
		return err
	}

	_, myParty, p2pCtx := dispatcher.baseInfo()

	if myParty == nil {
		log.Verbose("node not in committee", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId)
		return fmt.Errorf("node not part of keygen committee")
	}

	// VR2-08: refuse to start a ceremony that cannot complete.
	//
	// Reshare has had this abort-gate all along; keygen had no readiness check at
	// all, so a DKG whose committee was unreachable started regardless and consumed
	// its entire window before failing — with no signal distinguishing "the network
	// is not there" from "the ceremony went wrong".
	//
	// It cannot cost a ceremony that would have succeeded: below threshold+1
	// reachable, the DKG could not have completed anyway. And it deliberately does
	// NOT exclude the unreachable parties and shrink the committee — that would
	// recompute the threshold from a filtered subset, which reshare's own code warns
	// "produces wrong coefficients and corrupts the key". Delay or abort, never
	// resize.
	//
	// Not below the 0.7.0 line (keygenReadinessGateActive): the 0.3.0 build starts
	// every keygen and reaches its peers by dialling them, so a node that aborts
	// here while a 0.3.0 member starts is the one the failed session blames.
	if dispatcher.tssMgr.keygenReadinessGateActive(dispatcher.blockHeight) {
		reachable := make(map[string]bool, len(dispatcher.participants))
		for _, p := range dispatcher.participants {
			reachable[p.Account] = true
		}
		syncDelay := dispatcher.tssMgr.sconf.TssParams().ReshareSyncDelay
		if !waitForParticipantsReady(dispatcher.tssMgr, dispatcher.sessionId, reachable, syncDelay) {
			log.Warn("keygen aborted: too few participants reachable",
				"sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId,
				"participants", len(dispatcher.participants))
			return fmt.Errorf("keygen aborted: fewer than threshold+1 participants reachable")
		}
	}

	log.Info("starting DKG", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "epoch", dispatcher.epoch, "participants", len(dispatcher.participants), "algo", dispatcher.algo)

	if dispatcher.algo == tss_helpers.SigningAlgoEcdsa {
		end := make(chan *keyGenSecp256k1.LocalPartySaveData)
		// Kick generation off ASYNCHRONOUSLY. Calling it inline would block this
		// goroutine for a FULL PreParamsTimeout doing the generation itself, and
		// awaitPreParams would then wait another full budget on top — a 2x worst
		// case, all of it with tssMgr.lock held. Async keeps the bound at 1x.
		go dispatcher.tssMgr.GeneratePreParams()
		// VR2-18: bounded. A bare receive here blocked forever on an empty/failed
		// pool while holding tssMgr.lock, silently freezing this node's entire TSS
		// participation until restart.
		preParams, ppErr := dispatcher.tssMgr.awaitPreParams(dispatcher.msgCtx, dispatcher.sessionId)
		if ppErr != nil {
			return ppErr
		}
		parameters := btss.NewParameters(btss.S256(), p2pCtx, myParty, pl, threshold)
		applySessionNonce(parameters, dispatcher.sessionId)
		dispatcher.party = keyGenSecp256k1.NewLocalParty(parameters, dispatcher.p2pMsg, end, preParams)

		go dispatcher.handleMsgs()
		time.Sleep(dispatcher.tssMgr.sconf.TssParams().ReshareSyncDelay)
		go func() {
			err := dispatcher.party.Start()
			if err != nil {
				log.Error("keygen party start failed", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "err", err)
				dispatcher.err = err
			}
		}()

		go func() {
			var savedOutput *keyGenSecp256k1.LocalPartySaveData
			select {
			case <-dispatcher.msgCtx.Done():
				return
			case savedOutput = <-end:
			}

			pk := savedOutput.ECDSAPub

			pubKey := btcec.PublicKey{
				Curve: btss.S256(),
				X:     pk.X(),
				Y:     pk.Y(),
			}
			pubBytes := pubKey.SerializeCompressed()

			log.Info("DKG complete", "algo", "ECDSA", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "pubKey", hex.EncodeToString(pubBytes))

			bytes, _ := json.Marshal(savedOutput)

			dispatcher.storeKeygenResult(pubBytes, bytes)
		}()
	} else if dispatcher.algo == tss_helpers.SigningAlgoEddsa {
		end := make(chan *keyGenEddsa.LocalPartySaveData)
		parameters := btss.NewParameters(btss.Edwards(), p2pCtx, myParty, pl, threshold)
		applySessionNonce(parameters, dispatcher.sessionId)
		party := keyGenEddsa.NewLocalParty(parameters, dispatcher.p2pMsg, end)

		dispatcher.party = party

		go dispatcher.handleMsgs()
		time.Sleep(dispatcher.tssMgr.sconf.TssParams().ReshareSyncDelay)

		go func() {
			err := party.Start()
			if err != nil {
				dispatcher.err = err
			}
		}()

		go func() {
			var savedOutput *keyGenEddsa.LocalPartySaveData
			select {
			case <-dispatcher.msgCtx.Done():
				return
			case savedOutput = <-end:
			}

			publicKey := edwards.NewPublicKey(savedOutput.EDDSAPub.X(), savedOutput.EDDSAPub.Y())

			pubBytes := publicKey.SerializeCompressed()

			log.Info("DKG complete", "algo", "EdDSA", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "pubKey", hex.EncodeToString(pubBytes))

			bytes, _ := json.Marshal(savedOutput)

			dispatcher.storeKeygenResult(pubBytes, bytes)
		}()
	}
	dispatcher.baseStart()
	return nil
}

// storeKeygenResult writes this node's share of the new key and records the
// session's success result.
func (dispatcher *KeyGenDispatcher) storeKeygenResult(pubBytes, saved []byte) {
	k := makeKey("key", dispatcher.keyId, int(dispatcher.epoch))
	encKey, err := dispatcher.tssMgr.keystoreEncryptionKey()
	// TSS-KG-1 (0.13.0): keep this keygen's share under its public key, so the
	// share of whichever keygen the chain activates can be found (loadKeyShare).
	// Below the line nothing extra is written.
	if err == nil && dispatcher.keygenShareCheck {
		if cerr := keystorePutEncrypted(context.Background(), dispatcher.tssMgr.keyStore, keygenShareKey(hex.EncodeToString(pubBytes)), saved, encKey); cerr != nil {
			log.Warn("keygen share copy NOT saved", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "err", cerr)
		}
	}
	// From 0.13.0 a keygen that finishes after another keygen activated the key
	// leaves the slot alone: it holds, or will hold, the activated key's share.
	// The activating keygen itself can finish here after its own commitment
	// landed (on a node slower than the 2/3 that signed it); it writes the slot.
	stale := false
	if err == nil && dispatcher.keygenShareCheck {
		if key, kerr := dispatcher.tssMgr.tssKeys.FindKey(dispatcher.keyId); kerr == nil && key.Status != tss_db.TssKeyCreated && key.PublicKey != hex.EncodeToString(pubBytes) {
			stale = true
			log.Warn("keygen finished after the key was activated; slot share kept", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "keyPubKey", key.PublicKey)
		}
	}
	if err == nil && !stale {
		err = keystorePutEncrypted(context.Background(), dispatcher.tssMgr.keyStore, k, saved, encKey)
	}
	if err != nil {
		log.Error("keygen key share NOT saved, not reporting success", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "err", err)
		dispatcher.shareErr = fmt.Errorf("key share not saved: %w", err)
		dispatcher.signalDone()
		return
	}
	log.Info("keystore write OK", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId)

	// 18h: fail CLOSED on an unavailable election, as in storeReshareResult.
	commitment, cErr := dispatcher.tssMgr.setToCommitment(dispatcher.participants, dispatcher.epoch)
	if cErr != nil {
		log.Error("keygen commitment NOT computed, not reporting success", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "err", cErr)
		dispatcher.shareErr = fmt.Errorf("keygen commitment not computed: %w", cErr)
		dispatcher.signalDone()
		return
	}

	dispatcher.result = &KeyGenResult{
		PublicKey:   pubBytes,
		Commitment:  commitment,
		SavedSecret: saved,
		SessionId:   dispatcher.sessionId,
		KeyId:       dispatcher.keyId,

		BlockHeight: dispatcher.blockHeight,
		Epoch:       dispatcher.epoch,
	}
	dispatcher.signalDone()
}

func (dispatcher *KeyGenDispatcher) Done() *promise.Promise[DispatcherResult] {
	return promise.New(func(resolve func(DispatcherResult), reject func(error)) {
		<-dispatcher.done

		if dispatcher.shareErr != nil {
			log.Warn("keygen done: share not saved, not vouching for the session", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "err", dispatcher.shareErr)
			reject(dispatcher.shareErr)
			return
		}

		tssErr, culprits, errorText := dispatcher.snapshotTssError()

		// Success always wins. See ReshareDispatcher.Done for rationale.
		if dispatcher.result != nil {
			if tssErr != nil {
				log.Warn("keygen succeeded despite TSS errors", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "culprits", culprits, "errorText", errorText)
			}
			log.Info("keygen done: success", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId)
			resolve(*dispatcher.result)
			return
		}

		// Prefer btss error path over timeout: protocol-level errors name
		// the actual misbehaving party, whereas timeout WaitingFor() captures
		// the collateral victims blocked waiting for rounds the offender
		// poisoned. See ReshareDispatcher.Done for full rationale.
		if tssErr != nil && len(culprits) > 0 {
			if dispatcher.timeout {
				log.Warn("keygen TSS error (preferred over fired timeout)", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "culprits", culprits, "errorText", errorText)
			} else {
				log.Warn("keygen done: TSS error", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "culprits", culprits, "errorText", errorText)
			}
			resolve(ErrorResult{
				tssMgr:      dispatcher.tssMgr,
				tssErr:      tssErr,
				Culprits:    culprits,
				ErrorText:   errorText,
				SessionId:   dispatcher.sessionId,
				KeyId:       dispatcher.keyId,
				BlockHeight: dispatcher.blockHeight,
				Epoch:       dispatcher.epoch,
			})
			return
		}

		if dispatcher.timeout {
			timeoutCulprits := make([]string, 0)
			for _, p := range dispatcher.party.WaitingFor() {
				timeoutCulprits = append(timeoutCulprits, p.Id)
			}
			log.Warn("keygen done: timeout", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "culprits", timeoutCulprits)
			resolve(TimeoutResult{
				tssMgr: dispatcher.tssMgr,

				Culprits:    timeoutCulprits,
				SessionId:   dispatcher.sessionId,
				KeyId:       dispatcher.keyId,
				BlockHeight: dispatcher.blockHeight,
				Epoch:       dispatcher.epoch,
			})
			return
		}

		// Degenerate: tssErr set but produced no culprits and no timeout.
		// Emit an empty-bitset ErrorResult as a safety default.
		if tssErr != nil {
			log.Warn("keygen TSS error (no culprits, no timeout)", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "err", tssErr.Error())
			resolve(ErrorResult{
				tssMgr:      dispatcher.tssMgr,
				tssErr:      tssErr,
				ErrorText:   errorText,
				SessionId:   dispatcher.sessionId,
				KeyId:       dispatcher.keyId,
				BlockHeight: dispatcher.blockHeight,
				Epoch:       dispatcher.epoch,
			})
			return
		}

		if dispatcher.err != nil {
			log.Warn("keygen done: internal error", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId, "err", dispatcher.err)
			reject(dispatcher.err)
			return
		}

		// Same defensive bail as ReshareDispatcher.Done — done was signalled
		// with no result and no error.
		log.Error("keygen done: signalled with no result and no error", "sessionId", dispatcher.sessionId, "keyId", dispatcher.keyId)
		reject(fmt.Errorf("keygen dispatcher signalled done with no result"))
	})
}

type DispatcherResult interface {
	Type() DispatcherType
	// Serialize packs the result into the commitment the node will BLS-sign and
	// publish.
	//
	// 18h: it returns an error because the two blame shapes compute their bitset
	// with setToCommitment, which can fail when the epoch's election cannot be
	// read -- and a commitment built from a missing election is silently wrong
	// (an empty or under-populated bitset) rather than merely absent. Without an
	// error channel those paths had to choose between killing the process and
	// publishing garbage; now the caller can simply decline to publish.
	// The three success shapes carry an already-computed commitment and never
	// fail, so they return a nil error.
	Serialize() (tss_helpers.BaseCommitment, error)
}

type DispatcherType string

const (
	KeyGenResultType  DispatcherType = "keygen_result"
	KeySignResultType DispatcherType = "sign_result"
	ReshareResultType DispatcherType = "reshare_result"
	ErrorType         DispatcherType = "error_result"
	TimeoutType       DispatcherType = "timeout_result"
)

type KeyGenResult struct {
	tssMgr *TssManager

	PublicKey   []byte
	SavedSecret []byte
	SessionId   string
	KeyId       string
	BlockHeight uint64
	Epoch       uint64
	Commitment  string
}

func (KeyGenResult) Type() DispatcherType {
	return KeyGenResultType
}

func (result KeyGenResult) Serialize() (tss_helpers.BaseCommitment, error) {
	pubKey := hex.EncodeToString(result.PublicKey)

	return tss_helpers.BaseCommitment{
		Type:        "keygen",
		SessionId:   result.SessionId,
		KeyId:       result.KeyId,
		Commitment:  result.Commitment,
		PublicKey:   &pubKey,
		Metadata:    nil,
		BlockHeight: result.BlockHeight,
		Epoch:       result.Epoch,
	}, nil
}

type KeySignResult struct {
	Msg       []byte
	Signature []byte

	KeyId       string
	SessionId   string
	BlockHeight uint64
	Epoch       uint64
}

func (KeySignResult) Type() DispatcherType {
	return KeySignResultType
}

func (result KeySignResult) Serialize() (tss_helpers.BaseCommitment, error) {
	// result.tssMgr.electionDb.GetElectionByHeight()
	return tss_helpers.BaseCommitment{
		Type:        "sign_result",
		SessionId:   result.SessionId,
		KeyId:       result.KeyId,
		Commitment:  "",
		PublicKey:   nil,
		Metadata:    nil,
		BlockHeight: result.BlockHeight,
		Epoch:       result.Epoch,
	}, nil
}

type ReshareResult struct {
	// NewSecret []byte
	// NewSet      []Participant
	Commitment  string
	KeyId       string
	SessionId   string
	NewEpoch    uint64
	BlockHeight uint64
}

func (ReshareResult) Type() DispatcherType {
	return ReshareResultType
}

func (result ReshareResult) Serialize() (tss_helpers.BaseCommitment, error) {
	return tss_helpers.BaseCommitment{
		Type:        "reshare",
		SessionId:   result.SessionId,
		KeyId:       result.KeyId,
		Commitment:  result.Commitment,
		PublicKey:   nil,
		Metadata:    nil,
		BlockHeight: result.BlockHeight,
		Epoch:       result.NewEpoch,
	}, nil
}

type ErrorResult struct {
	tssMgr *TssManager `json:"-"`
	err    error
	tssErr *btss.Error
	// Culprits is the accumulated blame set collected across every btss error
	// observed during the session. When populated it drives the commitment
	// bitset; if empty, Serialize falls back to tssErr.Culprits() for backward
	// compatibility with callers that haven't migrated yet.
	Culprits []string
	// ErrorText is the deterministic, sorted, labeled concatenation of every
	// (culprit, cause) pair observed during the session — see
	// snapshotTssError. Used as Metadata.Error so the recorded text is
	// stable across nodes that observed the same set of errors. Falls back
	// to tssErr.Error() in Serialize when empty (degenerate path).
	ErrorText string

	// Accused and OldEpoch feed the per-accused statements of a failed
	// reshare (POA-8, 0.9.0; see accuse.go). Never part of Serialize().
	Accused  []string
	OldEpoch uint64

	SessionId   string
	KeyId       string
	BlockHeight uint64
	Epoch       uint64
}

func (ErrorResult) Type() DispatcherType {
	return ErrorType
}

func (eres ErrorResult) Serialize() (tss_helpers.BaseCommitment, error) {
	if eres.tssErr != nil {
		blameNodes := eres.Culprits
		if len(blameNodes) == 0 {
			blameNodes = make([]string, 0)
			for _, n := range eres.tssErr.Culprits() {
				blameNodes = append(blameNodes, string(n.GetId()))
			}
		}

		log.Verbose("blame node culprits", "blameNodes", blameNodes)

		err := eres.ErrorText
		if err == "" {
			// Degenerate path: no accumulated (culprit, cause) pairs.
			// Falling back to tssErr.Error() embeds btss's local victim
			// PartyID and is therefore non-deterministic across nodes,
			// but Metadata is stripped from the CID so this only affects
			// the leader's local logs.
			err = eres.tssErr.Error()
		}

		commitment, cErr := eres.tssMgr.setToCommitment(utils.Map(blameNodes, func(arg string) Participant {
			return Participant{
				Account: arg,
			}
		}), eres.Epoch)
		if cErr != nil {
			// 18h: decline to publish. Previously this degraded to an empty
			// blame bitset because Serialize had no error channel -- safe in
			// direction (it accuses nobody) but still a signed commitment
			// asserting something the node could not actually compute. The
			// caller skips the result instead; the session is retried.
			return tss_helpers.BaseCommitment{}, fmt.Errorf("blame commitment for session %s: %w", eres.SessionId, cErr)
		}

		return tss_helpers.BaseCommitment{
			Type:       "blame",
			SessionId:  eres.SessionId,
			KeyId:      eres.KeyId,
			Commitment: commitment,
			Metadata: &tss_helpers.CommitmentMetadata{
				Error: &err,
			},
			BlockHeight: eres.BlockHeight,
			Epoch:       eres.Epoch,
		}, nil
	} else {
		err := eres.err.Error()
		return tss_helpers.BaseCommitment{
			Type:       "blame",
			SessionId:  eres.SessionId,
			KeyId:      eres.KeyId,
			Commitment: "",
			Metadata: &tss_helpers.CommitmentMetadata{
				Error: &err,
			},
			BlockHeight: eres.BlockHeight,
			Epoch:       eres.Epoch,
		}, nil
	}
}

type TimeoutResult struct {
	tssMgr *TssManager `json:"-"`

	Culprits    []string `json:"culprits"`
	SessionId   string   `json:"session_id"`
	KeyId       string   `json:"key_id"`
	BlockHeight uint64
	Epoch       uint64 `json:"epoch"`

	// Accused and OldEpoch feed the per-accused statements of a failed
	// reshare (POA-8, 0.9.0; see accuse.go). Never part of Serialize().
	Accused  []string `json:"-"`
	OldEpoch uint64   `json:"-"`
}

func (TimeoutResult) Type() DispatcherType {
	return TimeoutType
}

func (result TimeoutResult) Serialize() (tss_helpers.BaseCommitment, error) {
	commitment, cErr := result.tssMgr.setToCommitment(utils.Map(result.Culprits, func(arg string) Participant {
		return Participant{
			Account: arg,
		}
	}), result.Epoch)
	if cErr != nil {
		// 18h: decline to publish -- see ErrorResult.Serialize.
		return tss_helpers.BaseCommitment{}, fmt.Errorf("timeout commitment for session %s: %w", result.SessionId, cErr)
	}

	// Mark timeout in metadata so we can distinguish from errors
	timeoutErr := "timeout"
	timeoutReason := fmt.Sprintf("Timeout waiting for %d nodes: %v", len(result.Culprits), result.Culprits)

	return tss_helpers.BaseCommitment{
		Type:       "blame",
		KeyId:      result.KeyId,
		SessionId:  result.SessionId,
		Commitment: commitment,
		PublicKey:  nil,
		Metadata: &tss_helpers.CommitmentMetadata{
			Error:  &timeoutErr,
			Reason: &timeoutReason,
		},
		BlockHeight: result.BlockHeight,
		Epoch:       result.Epoch,
	}, nil
}

// applySessionNonce binds GG20 keygen/resharing rounds to a unique session ID so
// proofs from one session cannot be replayed in another (CVE-2022-47930). The
// nonce is hashed into the tss-lib SSID (round_1 copies it to round.temp.ssidNonce,
// which getSSID folds into the SHA512_256 hash); when unset, tss-lib defaults it to 0.
//
// Effective for: ECDSA keygen, ECDSA resharing, EdDSA keygen.
// NO-OP for: EdDSA resharing — tss-lib v3.0.0's eddsa/resharing package has no
// SessionNonce/ssidNonce/getSSID plumbing, so SetSessionNonce on EdDSA reshare
// params is never read. The calls are left in place for call-site symmetry and to
// take effect automatically if upstream adds support. Acceptable for now because no
// protocol currently uses EdDSA; revisit before enabling EdDSA resharing in production.
func applySessionNonce(params *btss.Parameters, sessionId string) {
	if sessionId == "" {
		return
	}
	sum := sha256.Sum256([]byte(sessionId))
	params.SetSessionNonce(new(big.Int).SetBytes(sum[:]))
}
