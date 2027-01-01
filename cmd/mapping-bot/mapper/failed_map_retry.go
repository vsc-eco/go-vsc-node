package mapper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"vsc-node/cmd/mapping-bot/database"
	"vsc-node/lib/btcvault"

	"github.com/btcsuite/btcd/chaincfg"
)

// BOT-DEADLETTER-PURGE-STUCK-1 (BTC side, the THORChain way). A map refused on
// chain was recorded for a manual /retry and never tried again, and nothing
// held or warned before its generation's purge, after which the contract no
// longer credits the address (the reverse of the EVM bot, whose dead letters
// held every purge until the operator acted). Now:
//   - a map refused for a condition of the moment (the contract paused, the bot
//     short of RC) is not recorded and keeps its block, as a full slot does
//     (callWithRetry). A failure whose reason cannot be read is recorded
//     and tried again like any other;
//   - a map that ran out of its RC limit is sent once more with the limit
//     doubled (never above callAboveCapCeiling), then recorded, and not mapped
//     again by the bot: its instruction prices it, so it fails the same way;
//   - any other recorded map is mapped again by the bot, 1 h doubling to 24 h,
//     when a dry run takes it and while the contract is unpaused, until its
//     deposit's generation is purged (RetryFailedMaps);
//   - a recorded map whose generation is within 7 days of its purge, or past it,
//     is an ERROR and a /health issue (PurgeAlarms). Past the purge it is hand
//     recovery: the key is kept and the coins stay at the address;
//   - a recorded map whose block is below the contract's prune floor is hand
//     recovery too, whatever its generation still says. The contract verifies a
//     map against the header it holds at that height (verifyTransaction reads
//     "b-<height>"), pruning deletes it, and addBlocks only takes headers in
//     sequence from the tip, so the proof can never be rebuilt. Retrying is a
//     guaranteed on-chain refusal that is charged anyway, and the alarm used to
//     send the operator to /retry for it (testnet, Dec 2026: two generation-25
//     deposits ~17,000 blocks under the floor, told to retry for weeks).

// The node's and the contract's texts for a map refused for a condition of the
// moment (go-vsc-node state-processing; btc-mapping-contract main.go).
const (
	errContractPausedText = "contract is paused"
	errRcNotMetText       = "minimum RC requirement is not met"
	errCostLimitText      = "cost limit exceeded"
)

// errMapRetryLater: a map was refused for a condition that passes; it was not
// recorded and its block is kept for the next cycle.
var errMapRetryLater = errors.New("map refused for a condition of the moment")

// passingMapFailure says why a FAILED map should be sent again on a later cycle
// rather than recorded, or "".
func passingMapFailure(msg string, _ error) string {
	switch {
	case strings.Contains(msg, errContractPausedText):
		return "the contract was paused"
	case strings.Contains(msg, errRcNotMetText):
		return "the bot was short of RC"
	}
	return ""
}

// failedMapRenew: the store drops a record 30 days after its failure (datastore.go). A
// deposit's is written anew before that until it is credited: it is
// all that is left to find the coin by.
const failedMapRenew = 7 * 24 * time.Hour

type rcBoostKey struct{}

// withRcBoost marks a call to declare twice its sized RC limit (a map that ran
// out of its limit, sent once more).
func withRcBoost(ctx context.Context) context.Context {
	return context.WithValue(ctx, rcBoostKey{}, true)
}

func rcBoosted(ctx context.Context) bool {
	v, _ := ctx.Value(rcBoostKey{}).(bool)
	return v
}

// mapRetryBackoff is the wait before a failed map's try n: 1 h doubling to
// 24 h, so a deposit failing for the whole ~30-day mainnet purge grace costs
// about 34 failed maps.
func mapRetryBackoff(n int) time.Duration {
	if n < 1 {
		n = 1
	}
	if n > 6 {
		return 24 * time.Hour
	}
	return min(time.Hour<<(n-1), 24*time.Hour)
}

// mapRetryState is a failed deposit's retry schedule, by its Bitcoin txid (the
// record's L2 id changes with every retry). In memory: after a restart the
// next try is 1 h after the record's last failure.
type mapRetryState struct {
	failures int // retries that failed
	next     time.Time
	stopped  bool // its address is no longer credited: hand recovery
}

const (
	// failedMapRetryPassBudget bounds one pass: each retry waits for its result.
	failedMapRetryPassBudget = 3 * time.Minute
	// maxFailedMapRetriesPerPass keeps a pass short when many maps are due.
	maxFailedMapRetriesPerPass = 2
)

// failedDeposit is what a recorded map's deposit pays to, read again now.
type failedDeposit struct {
	tx         string
	block      uint64
	found      bool     // an output is to a deposit address the bot knows
	creditable bool     // and the contract still credits it
	gens       []uint32 // the generations of the creditable outputs
	outs       []int    // their vouts
}

func (b *Bot) failedDepositOf(ctx context.Context, td *VerificationRequest) (failedDeposit, error) {
	tx, err := decodeMapTx(td)
	if err != nil {
		return failedDeposit{}, err
	}
	d := failedDeposit{tx: tx.TxID(), block: td.BlockHeight}
	for i, out := range tx.TxOut {
		for _, addr := range b.extractAddresses(out.PkScript) {
			t, ok, err := b.lookupDeposit(ctx, addr)
			if err != nil {
				return failedDeposit{}, err
			}
			if !ok {
				continue
			}
			d.found = true
			if t.Creditable {
				d.creditable = true
				d.gens = append(d.gens, t.Generation)
				d.outs = append(d.outs, i)
			}
		}
	}
	return d, nil
}

// purgeGraceBlocks mirrors the contract's VaultPurgeGraceBlocks: one CSV period
// (4,320 blocks, ~30 days) on mainnet, 144 elsewhere. The purge comes no
// sooner than InactiveHeight plus this (PURGE-GRIEF-1 can only make it later).
func (b *Bot) purgeGraceBlocks() uint64 {
	if b.ChainParams != nil && b.ChainParams.Name == chaincfg.MainNetParams.Name {
		return 4_320
	}
	return 144
}

// purgeAlertBlocks: 7 days of blocks ahead of the purge on mainnet; elsewhere
// the whole grace.
func (b *Bot) purgeAlertBlocks() uint64 {
	if b.ChainParams != nil && b.ChainParams.Name == chaincfg.MainNetParams.Name {
		return 7 * 144
	}
	return b.purgeGraceBlocks()
}

// depositUnprovable reports whether a deposit's block is below the contract's
// prune floor, so its header is gone and no map for it can ever be verified.
// An unreadable floor (set false) decides nothing, exactly as in the
// confirmSpend pass: never call a deposit unrecoverable on a failed read.
func depositUnprovable(block, pruneFloor uint64, set bool) bool {
	return set && block < pruneFloor
}

// failedMapPurgeAlarm is the alarm for a recorded map whose deposit may be lost
// to a purge, or "".
func (b *Bot) failedMapPurgeAlarm(d failedDeposit, vaults []btcvault.Vault, height uint64, pruneFloor uint64, pruneFloorSet bool) string {
	// Terminal whatever the generation says, and checked first for that reason:
	// a credited generation does not help once the header is pruned.
	if depositUnprovable(d.block, pruneFloor, pruneFloorSet) {
		return fmt.Sprintf("BOT-DEADLETTER-PURGE-STUCK-1: deposit %s (block %d) failed to map and its block is below the contract's prune floor (%d), so the header its proof needs is gone and no map can be verified: recover it by hand (the key is kept, the coins stay at the address; one the contract holds goes out with releaseHold)",
			d.tx, d.block, pruneFloor)
	}
	if !d.creditable {
		return fmt.Sprintf("BOT-DEADLETTER-PURGE-STUCK-1: deposit %s (block %d) failed to map and its address is no longer credited (its generation is purged): recover it by hand (the key is kept, the coins stay at the address; one the contract holds goes out with releaseHold)",
			d.tx, d.block)
	}
	for _, gen := range d.gens {
		for _, v := range vaults {
			if v.Generation != gen || v.Status != btcvault.VaultStatusInactive || v.InactiveHeight == 0 {
				continue
			}
			at := uint64(v.InactiveHeight) + b.purgeGraceBlocks()
			if height+b.purgeAlertBlocks() >= at {
				return fmt.Sprintf("BOT-DEADLETTER-PURGE-STUCK-1: deposit %s (block %d) to generation %d is not credited and the generation may purge from BTC height %d (contract at %d): map it before then (/retry)",
					d.tx, d.block, gen, at, height)
			}
		}
	}
	return ""
}

// vaultRegistry reads the vault registry (tests replace it).
func (b *Bot) vaultRegistry(ctx context.Context) ([]btcvault.Vault, error) {
	if b.vaultRegistryFn != nil {
		return b.vaultRegistryFn(ctx)
	}
	return b.FetchVaultRegistry(ctx)
}

// RetryFailedMaps maps again the recorded maps that are due, and sets the
// purge alarms. Runs every cycle; a read it cannot make decides nothing.
func (b *Bot) RetryFailedMaps() {
	ctx, cancel := context.WithTimeout(context.Background(), failedMapRetryPassBudget)
	defer cancel()
	recs, err := b.failedTxDB().GetAll(ctx)
	if err != nil {
		b.L.Warn("failed-map retry: cannot read the failed transactions; trying next cycle", "err", err)
		return
	}
	var maps []database.FailedVscTx
	for _, r := range recs {
		if r.Action == "map" {
			maps = append(maps, r)
		}
	}
	if len(maps) == 0 {
		b.forgetMapRetries(nil)
		b.setPurgeAlarms(nil)
		return
	}
	if err := b.refreshDepositIndex(ctx); err != nil {
		b.L.Warn("failed-map retry: cannot read the deposit addresses; trying next cycle", "err", err)
		return
	}
	vaults, verr := b.vaultRegistry(ctx)
	hs, herr := b.gql().FetchLastHeight(ctx)
	height, perr := strconv.ParseUint(hs, 10, 64)
	alarmsKnown := verr == nil && herr == nil && perr == nil
	// Read on its own terms: an unreadable floor must not suppress the generation
	// alarms, it must only stop this pass calling anything unprovable.
	pruneFloor, pruneFloorSet, pferr := b.gql().FetchPruneFloor(ctx)
	if pferr != nil {
		pruneFloorSet = false
		b.L.Warn("failed-map retry: contract prune floor unreadable; no deposit is judged unprovable this pass", "err", pferr)
	}
	var alarms []string
	live := map[string]bool{}
	gateChecked, hold, rcLow, tried := false, false, false, 0
	for _, rec := range maps {
		var in MappingInputData
		if err := json.Unmarshal(rec.Payload, &in); err != nil || in.TxData == nil {
			continue
		}
		if time.Since(rec.FailedAt) > failedMapRenew {
			_ = b.recordFailedTx(ctx, rec.TxId, "map", rec.Payload)
		}
		d, err := b.failedDepositOf(ctx, in.TxData)
		if err != nil {
			b.L.Warn("failed-map retry: cannot read a recorded map's deposit; trying next cycle", "txId", rec.TxId, "err", err)
			alarmsKnown = false // its alarm is unknown: keep the last ones
			continue
		}
		live[d.tx] = true
		if alarmsKnown {
			if a := b.failedMapPurgeAlarm(d, vaults, height, pruneFloor, pruneFloorSet); a != "" {
				alarms = append(alarms, a)
			}
		}
		if strings.HasPrefix(rec.TxId, database.MapTooLarge) {
			continue // no map can carry it: the operator's, alerted on only
		}
		st := b.mapRetryStateFor(d.tx, rec.FailedAt)
		if st.stopped {
			continue
		}
		// Before the generation check: the proof, not the credit, is what has run
		// out here, and every further try is refused on chain and charged anyway.
		if depositUnprovable(d.block, pruneFloor, pruneFloorSet) {
			if warnUnprovableOnce("floor-" + d.tx) {
				b.L.Error("BOT-DEADLETTER-PURGE-STUCK-1: a failed map's block is below the contract's prune floor, so its proof cannot be rebuilt; no more retries, recover it by hand",
					"btcTxId", d.tx, "blockHeight", d.block, "pruneFloor", pruneFloor, "txId", rec.TxId)
			}
			continue
		}
		if !d.creditable {
			st.stopped = true
			b.L.Error("BOT-DEADLETTER-PURGE-STUCK-1: a failed map's deposit address is no longer credited (its generation is purged); no more retries, recover it by hand",
				"btcTxId", d.tx, "blockHeight", d.block, "txId", rec.TxId)
			continue
		}
		due := !time.Now().Before(st.next) && tried < maxFailedMapRetriesPerPass
		if !due && len(maps) > 20 {
			continue // many: only those due are asked about
		}
		if obs, err := b.gql().FetchObservedAtHeight(ctx, d.block); err == nil && len(d.outs) > 0 && allObserved(obs, d.tx, d.outs) {
			_, sweep, err := b.heldFor(ctx, d.tx, slices.Max(d.outs)+1)
			if err != nil {
				continue // not known: the record stays
			}
			if !sweep {
				b.L.Info("failed map not needed: the deposit was credited", "btcTxId", d.tx, "txId", rec.TxId)
				b.mapped(ctx, &in) // perhaps by this bot, whose call landed after it stopped waiting
				b.clearFailedTxs(ctx, []string{rec.TxId})
				delete(live, d.tx)
				continue
			}
		}
		if !due {
			continue
		}
		if !gateChecked {
			gateChecked = true
			// Retries wait while the contract is paused (BOT-PAUSE-1: every map
			// is refused on chain, and charged; a flag that cannot be read holds
			// them too) and while the bot's RC is low (the sendHomeRcReserve
			// pattern; an unreadable balance does not hold them).
			if paused, perr := b.gql().FetchPaused(ctx); perr != nil || paused {
				hold = true
				b.L.Warn("failed-map retry: retries wait, the contract is paused or its pause flag cannot be read", "paused", paused, "err", perr)
			} else if rc, known, rcErr := b.gql().FetchAccountRC(ctx, b.botEthDID.String()); rcErr == nil && known && rc < sendHomeRcReserve {
				rcLow = true
				b.L.Warn("failed-map retry: retries wait, the bot's RC is below the reserve", "rc", rc, "reserve", sendHomeRcReserve)
			}
		}
		// One that waits for RC goes out once the bot can pay it (callContractL2 looks).
		if hold || rcLow && !strings.HasPrefix(rec.TxId, database.MapWaits) {
			continue
		}
		// A map that ran out of its RC limit, also with the limit doubled
		// (callWithRetry), is priced by the deposit's instruction: sent again it
		// fails the same way and is charged its whole limit each time, so a
		// crafted deposit would drain the bot's RC on every backoff (row 96d
		// bounded it to one map). The operator's (/retry), alerted on near the
		// purge, as the EVM bot never sends a map over the dry-run cap.
		var msg string
		var merr error
		if !strings.HasPrefix(rec.TxId, database.MapWaits) { // that one was never sent
			msg, merr = b.gql().FetchTransactionError(ctx, rec.TxId)
		}
		if strings.Contains(msg, errCostLimitText) {
			st.stopped = true
			b.L.Error("BOT-DEADLETTER-PURGE-STUCK-1: a failed map ran out of its RC limit (its instruction prices it); not retried, the operator's (/retry)",
				"btcTxId", d.tx, "blockHeight", d.block, "txId", rec.TxId)
			continue
		}
		// Every record is tried, in a dry run first:
		// one the contract still refuses there costs nothing. When the
		// node cannot say why the map failed, only a dry run that passes sends it.
		tried++
		in2 := refitStoredPayload("map", rec.Payload)
		sim, serr := b.gql().SimulateContractCall(ctx, b.botEthDID.String(), b.BotConfig.ContractId(), "map", string(in2), simulateRcCap)
		if serr == nil && !sim.Success && strings.Contains(sim.ErrMsg, "not swept yet") {
			st.next = time.Now().Add(time.Hour) // only a matter of time: no longer and longer waits
			continue
		}
		if serr == nil && !sim.Success && (sim.Err != "gas_limit_hit" || merr != nil) || serr != nil && merr != nil {
			st.failures++
			st.next = time.Now().Add(mapRetryBackoff(st.failures + 1))
			b.L.Warn("failed-map retry: still refused in a dry run, or not to be judged; not sent", "btcTxId", d.tx, "txId", rec.TxId, "reason", sim.ErrMsg, "err", errors.Join(serr, merr))
			continue
		}
		allowed, err := b.failedTxDB().TryMarkRetrying(ctx, rec.TxId, retryTxThrottle)
		if err != nil || !allowed {
			continue // another instance (or an operator's /retry) has it
		}
		b.L.Info("BOT-DEADLETTER-PURGE-STUCK-1: mapping a failed deposit again", "btcTxId", d.tx, "txId", rec.TxId, "try", st.failures+1)
		b.proveSenderBeforeMap(ctx, &in)
		newTxId, rerr := b.callWithRetry(ctx, in2, "map", broadcastRetryAttempts)
		switch {
		case rerr == nil:
			b.clearFailedTxs(ctx, []string{rec.TxId})
			b.mapped(ctx, &in)
			delete(live, d.tx)
		case errors.Is(rerr, ErrTxFailed):
			if newTxId != "" && newTxId != rec.TxId {
				b.clearFailedTxs(ctx, []string{rec.TxId}) // the new failure is recorded
			}
			st.failures++
			st.next = time.Now().Add(mapRetryBackoff(st.failures + 1))
		default: // not sent, or no final result: the record stays, next try on the same backoff
			st.next = time.Now().Add(mapRetryBackoff(st.failures + 1))
			b.L.Warn("failed-map retry: the map did not land; trying again later", "btcTxId", d.tx, "err", rerr)
		}
	}
	b.forgetMapRetries(live)
	if alarmsKnown {
		b.setPurgeAlarms(alarms)
	}
}

func allObserved(obs ObservedSet, tx string, outs []int) bool {
	for _, i := range outs {
		if !obs.Has(tx, i) {
			return false
		}
	}
	return true
}

func (b *Bot) mapRetryStateFor(tx string, failedAt time.Time) *mapRetryState {
	b.mapRetryMu.Lock()
	defer b.mapRetryMu.Unlock()
	if b.mapRetry == nil {
		b.mapRetry = map[string]*mapRetryState{}
	}
	st, ok := b.mapRetry[tx]
	if !ok {
		st = &mapRetryState{next: failedAt.Add(mapRetryBackoff(1))}
		b.mapRetry[tx] = st
	}
	return st
}

// forgetMapRetries drops the schedules of deposits no longer recorded.
func (b *Bot) forgetMapRetries(live map[string]bool) {
	b.mapRetryMu.Lock()
	defer b.mapRetryMu.Unlock()
	for tx := range b.mapRetry {
		if !live[tx] {
			delete(b.mapRetry, tx)
		}
	}
}

func (b *Bot) setPurgeAlarms(alarms []string) {
	b.mapRetryMu.Lock()
	defer b.mapRetryMu.Unlock()
	was := map[string]bool{}
	for _, a := range b.purgeAlarms {
		was[a] = true
	}
	for _, a := range alarms {
		if !was[a] {
			b.L.Error(a)
		}
	}
	b.purgeAlarms = alarms
}

// PurgeAlarms returns the recorded maps whose deposit may be lost to a purge
// (a /health issue).
func (b *Bot) PurgeAlarms() []string {
	b.mapRetryMu.Lock()
	defer b.mapRetryMu.Unlock()
	return append([]string(nil), b.purgeAlarms...)
}
