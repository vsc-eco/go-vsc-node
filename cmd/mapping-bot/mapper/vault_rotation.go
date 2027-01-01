package mapper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"vsc-node/lib/btcvault"
)

// ---------------------------------------------------------------------------
// BTC vault-rotation-v2 migration driver.
//
// The contract is PULL-driven: it only BUILDS a migration sweep when someone
// calls migrateVault, and getMigrationInputs deliberately returns at most
// MaxMigrationInputs UTXOs per call ("the caller drains it in successive
// tranches"). Nothing in the bot drove that loop, so a rotated-out generation
// kept most of its BTC forever: the sweep never got built, the generation never
// drained, retireVault could never advance it (the fund-gate correctly refuses a
// still-funded generation), and the committee's bond stayed locked.
//
// Broadcasting and settling are already generic over pending spends
// (HandleUnmap → HandleConfirmations → confirmSpend), so a migration sweep rides
// that existing pipeline for free once it exists. This file supplies only the
// missing DRIVING side: build the next tranche, fall back to writeOffDust when a
// residual is uneconomic to sweep, and advance the lifecycle once drained.
// ---------------------------------------------------------------------------

// vaultOpMinInterval bounds how often the driver may issue a vault op. Every op
// costs RC, and both the "waiting for the purge grace" and "fee reserve is
// empty" states would otherwise re-issue a doomed call on every block.
const vaultOpMinInterval = 2 * time.Minute

// redriveStaleBlocks mirrors the contract's RedriveStaleBlocks (the L1-block age at
// which a never-confirming sweep may be re-driven). The contract enforces its own gate;
// the driver only avoids issuing a redrive it knows the contract will refuse. Kept one
// block ABOVE the contract value so the driver never races the contract's own boundary.
const redriveStaleBlocks = 13

// firstSeenSweep tracks the contract height at which the driver first held each
// in-flight sweep txid fully signed (see signedSweeps), so its stale window starts
// when the sweep can first be broadcast, never earlier than the contract's own clock
// (contract LastHeight minus the sweep's build height). Process-global, mutex-guarded.
var (
	sweepSeenMu    sync.Mutex
	firstSeenSweep = map[string]uint64{}
)

// noteSweepsInFlight records first-seen heights for the currently in-flight sweeps and
// forgets any that have settled (no longer in flight), then returns the txids that are
// now stale enough to re-drive (in flight since >= redriveStaleBlocks ago).
func noteSweepsInFlight(inFlight []string, height uint64) []string {
	sweepSeenMu.Lock()
	defer sweepSeenMu.Unlock()

	live := make(map[string]struct{}, len(inFlight))
	var stale []string
	for _, txId := range inFlight {
		live[txId] = struct{}{}
		seen, ok := firstSeenSweep[txId]
		if !ok {
			firstSeenSweep[txId] = height
			continue
		}
		if height >= seen && height-seen >= redriveStaleBlocks {
			stale = append(stale, txId)
		}
	}
	// Forget settled sweeps so a recycled txid can't inherit a stale first-seen.
	for txId := range firstSeenSweep {
		if _, ok := live[txId]; !ok {
			delete(firstSeenSweep, txId)
		}
	}
	return stale
}

// vaultOpRcLimit is the RC limit attached to the vault ops specifically.
//
// The bot ships one global RcLimit for every L2 tx (default 10_000). Vault ops are
// an order of magnitude heavier than the bot's ordinary calls — SPV verification +
// secp256k1 + per-generation P2WSH derivation — and the devnet harness has to raise
// rc_limit to ~8M for them ("map/SPV + secp256k1 + per-generation address derivation
// is gas-heavy and blows the 500k default"). At the default limit every migrateVault
// would abort with a cost-limit-exceeded and the rotation would never move.
//
// rc_limit is a CEILING, not a charge — the tx is billed for the gas it actually
// uses — so raising it for these ops costs nothing when they are cheap. It is scoped
// to the vault ops rather than raised globally on purpose: a high rc_limit reserves
// HBD against RC on the caller, which surfaces as a spurious insufficient-balance on
// ops that DO move HBD. The vault ops move none.
const vaultOpRcLimit uint64 = 8_000_000

// rcLimitFor returns the RC limit to attach to an action, raising it for the vault
// ops while leaving every existing action on the operator's configured value.
func (b *Bot) rcLimitFor(action string) uint64 {
	configured := b.BotConfig.RcLimit()
	if !isVaultOp(action) {
		return configured
	}
	if configured > vaultOpRcLimit {
		return configured
	}
	return vaultOpRcLimit
}

// All driver state is process-global and touched from the block-loop goroutine,
// so it is mutex-guarded rather than assumed single-threaded.
var (
	vaultOpMu        sync.Mutex
	lastVaultOpAt    = map[string]time.Time{}
	feeReserveWarned = map[string]bool{}
	// awaitingReshare remembers the key ids the operator was already told the
	// driver is waiting on, so the wait is reported once, not every cycle.
	awaitingReshare = map[string]bool{}
	// notOwner latches per contract: the vault ops are owner-only, so if this bot's
	// identity is not the owner, NO retry will ever succeed. Keep issuing them and we
	// just burn RC on guaranteed rejections.
	notOwner = map[string]time.Time{}
)

// markNotOwner latches the not-owner condition and reports whether this is the first
// time we have seen it (so the operator gets one loud message, not one per block).
func markNotOwner(contractId string) bool {
	vaultOpMu.Lock()
	defer vaultOpMu.Unlock()
	if at, ok := notOwner[contractId]; ok && time.Since(at) < notOwnerRecheck {
		return false
	}
	notOwner[contractId] = time.Now()
	return true
}

// notOwnerRecheck is how long the not-owner latch holds before the driver tries
// again. BOT-LATCH-1 (testnet 2026-10-06): the latch used to last for the life of
// the process, so a bot appointed operator after it started never drove a vault
// op until someone restarted it. The refusal now comes from a dry run that costs
// no RC, so re-checking is free.
const notOwnerRecheck = 10 * time.Minute

func isNotOwnerLatched(contractId string) bool {
	vaultOpMu.Lock()
	defer vaultOpMu.Unlock()
	at, ok := notOwner[contractId]
	return ok && time.Since(at) < notOwnerRecheck
}

// mayIssueVaultOp rate-limits vault ops per contract.
func mayIssueVaultOp(contractId string) bool {
	vaultOpMu.Lock()
	defer vaultOpMu.Unlock()
	if last, ok := lastVaultOpAt[contractId]; ok && time.Since(last) < vaultOpMinInterval {
		return false
	}
	lastVaultOpAt[contractId] = time.Now()
	return true
}

// warnFeeReserveOnce returns true the first time it is called for a contract
// after a successful migrate, so a stuck fee reserve is reported loudly but not
// on every single cycle.
func warnFeeReserveOnce(contractId string) bool {
	vaultOpMu.Lock()
	defer vaultOpMu.Unlock()
	if feeReserveWarned[contractId] {
		return false
	}
	feeReserveWarned[contractId] = true
	return true
}

// noteVaultPaused records the pause flag the driver last saw and reports whether
// it just became paused, so a pause is logged once.
var vaultPausedSeen bool

func noteVaultPaused(paused bool) bool {
	vaultOpMu.Lock()
	defer vaultOpMu.Unlock()
	was := vaultPausedSeen
	vaultPausedSeen = paused
	return paused && !was
}

// isAwaitingReshare reports whether migrateVault refused because the active
// generation's key has not been reshared since its keygen (or the node cannot
// report it yet).
func isAwaitingReshare(err error) bool {
	return err != nil && strings.Contains(err.Error(), "has not been reshared since its keygen")
}

// noteAwaitingReshare reports whether this is the first cycle the driver holds a
// migration back for keyId's first reshare.
func noteAwaitingReshare(keyId string) bool {
	vaultOpMu.Lock()
	defer vaultOpMu.Unlock()
	if awaitingReshare[keyId] {
		return false
	}
	awaitingReshare[keyId] = true
	return true
}

// activeKeyReshared reports whether the ACTIVE generation's key has been reshared
// since its keygen: the newest keygen/reshare commitment the node holds for it is a
// reshare. It also returns that key id.
func (b *Bot) activeKeyReshared(ctx context.Context, contractId string, vaults []btcvault.Vault) (string, bool, error) {
	for _, v := range vaults {
		if v.Status != btcvault.VaultStatusActive {
			continue
		}
		keyId := contractId + "-" + btcvault.VaultKeyName(v.Generation)
		typ, found, err := b.gql().FetchLatestKeyCommitmentType(ctx, keyId)
		if err != nil {
			return keyId, false, err
		}
		return keyId, found && typ == "reshare", nil
	}
	return "", false, errors.New("no active generation in the vault registry")
}

// clearFeeReserveWarning re-arms the warning once a migrate succeeds again.
func clearFeeReserveWarning(contractId string) {
	vaultOpMu.Lock()
	defer vaultOpMu.Unlock()
	delete(feeReserveWarned, contractId)
}

// redriveHeldBack reports whether a stale sweep must NOT be re-driven (BOT-REDRIVE-1).
//
// A fee bump cannot help a sweep Bitcoin refuses for a missing or spent input. The
// contract wants ONE re-drive before such a sweep can be abandoned, and counts the
// abandon wait (SweepAbandonBlocks) from the group's latest build, so re-driving it
// every stale window kept that wait from ever ending: on the shared testnet vault
// the phantom legacy coin would have been re-driven ~every 13 blocks, each a TSS
// signature and ~10,000 RC, until the 64-member group cap. Re-drive it once, then
// leave it for abandonSweep. A sweep stuck on fee is re-driven as before.
func (b *Bot) redriveHeldBack(ctx context.Context, txId string) bool {
	if !refusedForMissingInputs(txId) {
		return false
	}
	redriven, err := b.sweepAlreadyRedriven(ctx, txId)
	if err != nil {
		b.L.Debug("vault rotation: cannot read the sweep's spend group; not re-driving this cycle", "txId", txId, "error", err)
		return true
	}
	if redriven && warnUnprovableOnce("redrive-"+txId) {
		b.L.Warn("vault rotation: a sweep's input is missing or already spent on Bitcoin and it was re-driven once; "+
			"a fee bump cannot help, so it is left for abandonSweep (permissionless, SweepAbandonBlocks after its last build)", "txId", txId)
	}
	return redriven
}

// signedSweeps narrows the in-flight sweeps to those this bot already holds fully
// signed (sent, or signed and waiting to post). The re-drive clock must not run
// while the TSS signatures are still being collected: a large sweep can take longer
// to sign than the stale window (testnet 2026-10-11: 17 inputs, ~49 min), and
// re-driving it right after its first broadcast only burns fee reserve, signatures
// and RC (BOT-REDRIVE-2). A sweep Bitcoin refuses to post is still held fully signed,
// so the one re-drive abandonSweep requires (BOT-REDRIVE-1) still happens.
func (b *Bot) signedSweeps(ctx context.Context, inFlight []string) ([]string, error) {
	sent, err := b.stateDB().GetSentTransactionIDs(ctx)
	if err != nil {
		return nil, err
	}
	pending, err := b.stateDB().GetFullySignedPendingTransactions(ctx)
	if err != nil {
		return nil, err
	}
	ready := make(map[string]struct{}, len(sent)+len(pending))
	for _, id := range sent {
		ready[id] = struct{}{}
	}
	for _, tx := range pending {
		ready[tx.TxID] = struct{}{}
	}
	out := make([]string, 0, len(inFlight))
	for _, txId := range inFlight {
		if _, ok := ready[txId]; ok {
			out = append(out, txId)
		}
	}
	return out, nil
}

// isUneconomicResidual reports whether migrateVault refused because what's left
// of the retiring generation cannot pay for its own sweep. That is NOT a
// transient failure: retrying forever would never drain it. The escape hatch is
// writeOffDust, which force-retires a provably un-sweepable residual.
func isUneconomicResidual(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "too small to cover the sweep fee") ||
		strings.Contains(msg, "fee exceeds half the tranche value")
}

// retireNoTransitions is what the contract's retireVault returns when it advanced
// no generation (retireResultString, btc-mapping-contract vault_lifecycle.go).
const retireNoTransitions = "retire: no generation transitions"

// errRetireNoTransition: the retireVault dry run would change nothing, so nothing
// is submitted (BOT-RETIRE-1). A drained generation sits Inactive for the purge
// grace (144 BTC blocks, ~24 h on mainnet) and retireVault succeeds as a no-op in
// that window; submitted every vaultOpMinInterval it cost ~1,070 RC per call on
// testnet 2026-10-06, about 770,000 a day against a mainnet bot of 469,000.
var errRetireNoTransition = errors.New("retireVault would advance no generation yet")

// migrateNothingPrefix is what HandleMigrateVault returns (with a NIL error, i.e. a
// successful dry run) when a target generation exists but this tranche would sweep
// nothing - every remaining input is already in flight (btc-mapping-contract
// migration.go: "nothing to migrate for generation <n>"). Prefix-matched because the
// gen number is appended.
const migrateNothingPrefix = "nothing to migrate for generation "

// errMigrateNoop: the migrateVault dry run succeeds but would build no sweep (F8), so
// skip the broadcast - otherwise the bot posts a do-nothing migrateVault on chain every
// cycle, burning RC. Mirrors errRetireNoTransition; recognised by isNothingToMigrate so
// the caller treats it as the benign "nothing to do" case.
var errMigrateNoop = errors.New("migrateVault would sweep nothing yet")

// isNothingToMigrate reports the benign "nothing to migrate this cycle" cases: no
// retiring/draining generation at all (a hard refusal), or a target exists but the dry
// run would build no sweep (errMigrateNoop, F8).
func isNothingToMigrate(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errMigrateNoop) {
		return true
	}
	return strings.Contains(err.Error(), "no retiring or draining vault to migrate")
}

// isNotOwner reports that the contract refused the op because the caller is not the
// contract owner.
//
// migrateVault / retireVault / writeOffDust are ALL owner-only (checkOwner), but the
// bot submits L2 transactions as its own did:pkh identity (BotEthPrivKey). Unless the
// contract's owner IS that DID, every vault op the driver issues is rejected — the
// rotation silently never progresses while the bot burns RC retrying. This is a
// deployment-level precondition, not something the bot can fix at runtime, so the
// driver latches and reports it instead of hammering the chain.
func isNotOwner(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "must be performed by the contract owner")
}

// vaultAction is what one driver cycle decided to do.
type vaultAction int

const (
	// vaultNoop: no vault registry, no superseded generation, or a sweep is
	// already in flight and being settled by the spend pipeline.
	vaultNoop vaultAction = iota
	// vaultMigrate: a superseded generation still holds UTXOs → build the next tranche.
	vaultMigrate
	// vaultRetire: every superseded generation is drained → advance draining →
	// inactive → purged.
	vaultRetire
)

// supersededFundHolding returns the generations whose BTC must be migrated to the
// successor before they can retire. Mirrors the contract's isFundHoldingStatus
// minus Active — INACTIVE is included deliberately: a late/reorg deposit can
// re-fund an emptied generation, and it must be swept again rather than escape.
func supersededFundHolding(vaults []btcvault.Vault) []btcvault.Vault {
	out := make([]btcvault.Vault, 0, len(vaults))
	for _, v := range vaults {
		if v.Status == btcvault.VaultStatusRetiring ||
			v.Status == btcvault.VaultStatusDraining ||
			v.Status == btcvault.VaultStatusInactive {
			out = append(out, v)
		}
	}
	return out
}

// decideVaultAction is the whole policy of the driver, kept pure so it can be
// tested without a chain: given the vault registry, how many UTXOs each
// generation still holds, and whether a sweep is already in flight, decide the
// single next step. Returns the still-funded generations for logging.
func decideVaultAction(vaults []btcvault.Vault, counts map[uint32]int, sweepInFlight bool) (vaultAction, []btcvault.Vault) {
	superseded := supersededFundHolding(vaults)
	if len(superseded) == 0 {
		return vaultNoop, nil
	}

	stillFunded := make([]btcvault.Vault, 0, len(superseded))
	for _, v := range superseded {
		if counts[v.Generation] > 0 {
			stillFunded = append(stillFunded, v)
		}
	}
	if len(stillFunded) == 0 {
		// Drained — the contract's fund-gate will now let retireVault advance it.
		return vaultRetire, nil
	}
	// B: a re-funded INACTIVE gen (a late deposit landed on an emptied gen's still-matchable
	// address) is fund-holding again, but migrateVault only sweeps RETIRING/DRAINING, so it
	// would return "nothing to migrate" and the gen would never drain. retireVault's
	// ReconcileRetiringVaults REVERTs it INACTIVE->DRAINING (a status-only op, no fund move),
	// after which an ordinary migrate cycle sweeps it. Run retire first whenever a funded gen
	// is INACTIVE; it is a no-op for a funded RETIRING/DRAINING gen, so an in-flight sweep is
	// undisturbed (and this cannot stack tranches — retireVault builds no sweep).
	for _, v := range stillFunded {
		if v.Status == btcvault.VaultStatusInactive {
			return vaultRetire, stillFunded
		}
	}
	if sweepInFlight {
		// Never stack tranches: a second sweep while one is unconfirmed draws the fee
		// reserve down twice and races the same UTXO set.
		return vaultNoop, stillFunded
	}
	return vaultMigrate, stillFunded
}

// reportNotOwner latches and explains the deployment-level precondition that stops
// the driver dead. It is deliberately loud: the symptom otherwise is a rotation that
// simply never finishes, with the committee's bond locked and the retiring
// generation's BTC still sitting in an abandoned vault.
func (b *Bot) reportNotOwner(contractId, action string) {
	if !markNotOwner(contractId) {
		return
	}
	b.L.Error("vault rotation DISABLED: this bot is not the contract owner, so the vault ops are rejected",
		"action", action, "contract", contractId)
	b.L.Error("vault rotation: migrateVault/retireVault/writeOffDust are owner-only (checkOwner), but the bot " +
		"submits L2 transactions as its own did:pkh identity. Nothing will drain a rotated-out generation until " +
		"either (a) the contract owner is set to this bot's DID, or (b) these three ops are made permissionless " +
		"like confirmSpend (they are deterministic and self-validating: the sweep's outputs must pay the committed " +
		"successor, retire is fund-gated, and the dust write-off is gated on provable un-sweepability). Until then " +
		"a rotation stalls half-drained and the committee's consensus bond stays locked.")
}

// reserveForSweeps (sats) is what a key change needs of the fee reserve, which has no income
// of its own: on 13 November 43 coins took 11,822 sats, at 2 to 3 sat/vB.
const reserveForSweeps = 25_000

// redriveStuck has the contract raise the fee of a sweep or withdrawal that Bitcoin has
// not mined yet. The contract's own
// staleness gate is the final arbiter, so an early call is simply refused, and it pays the
// higher fee only from what its reserve does not need for sweeps in flight. Those of the
// next key change come out of the same reserve, so for withdrawals reserveForSweeps stays.
func (b *Bot) redriveStuck(ctx context.Context, contractId string) {
	spends, err := b.gql().FetchTxSpends(ctx)
	if err != nil {
		b.L.Debug("vault rotation: cannot read pending spends for stuck-payment detection", "error", err)
		return
	}
	pending := make([]string, 0, len(spends))
	for txId := range spends {
		pending = append(pending, txId)
	}
	if len(pending) == 0 {
		noteSweepsInFlight(nil, 0)
		return
	}
	h, err := b.FetchContractHeight(ctx)
	var signed, sweeps []string
	if err == nil {
		signed, err = b.signedSweeps(ctx, pending)
	}
	if err == nil {
		sweeps, err = b.InFlightSweepTxIds(ctx, pending)
	}
	if err != nil {
		b.L.Debug("vault rotation: cannot read the contract height or signed payments for stuck-payment detection", "error", err)
		return
	}
	stale := noteSweepsInFlight(signed, h)
	// Sweeps first: they hold up everybody, a withdrawal one person.
	sort.SliceStable(stale, func(i, j int) bool {
		return slices.Contains(sweeps, stale[i]) && !slices.Contains(sweeps, stale[j])
	})
	for _, txId := range stale {
		if b.redriveHeldBack(ctx, txId) {
			continue
		}
		// Only the group's newest member may be re-driven. The contract accepts a
		// re-drive of any member whose own build is stale and out-bids the group's
		// highest fee every time, so re-driving the replaced original again each
		// cycle would escalate the fee up to the member cap (BOT-REDRIVE-2).
		if superseded, gerr := b.sweepSuperseded(ctx, txId); gerr != nil || superseded {
			if gerr != nil {
				b.L.Debug("vault rotation: cannot read the payment's spend group; not re-driving this cycle", "txId", txId, "error", gerr)
			}
			continue
		}
		// One Bitcoin already confirmed only waits for its confirmSpend; a
		// re-drive can never confirm (its inputs are spent) and only burns TSS
		// signatures and RC. A txid Bitcoin does not know reads as unconfirmed.
		if mined, cerr := b.Chain.Client.GetTxStatus(txId); cerr != nil || mined {
			if cerr != nil {
				b.L.Debug("vault rotation: cannot read the payment's Bitcoin status; not re-driving this cycle", "txId", txId, "error", cerr)
			}
			continue
		}
		// Withdrawals have their own clock, so that many of them never hold up a key change.
		op := contractId
		if !slices.Contains(sweeps, txId) {
			op += "/withdrawal"
		}
		if !mayIssueVaultOp(op) {
			continue
		}
		if op != contractId {
			left, rate, _, ferr := b.FetchFeeSupply(ctx)
			// What the raise costs at most (HandleRedriveUnmap): the rate, or 2 sat/vB above the last
			// fee, and a change output too small to keep. A signed input adds about 60 vB.
			left -= max(rate, 2)*int64(len(spends[txId].Tx)+100*len(spends[txId].UnsignedSigHashes)) + 546
			if ferr != nil || left < reserveForSweeps {
				b.L.Warn("vault rotation: a withdrawal is stuck and its fee is not raised, the fee reserve is kept for the next key change: topUpFeeReserve", "txId", txId, "reserveAfterIt", left, "keep", reserveForSweeps, "error", ferr)
				continue
			}
		}
		b.L.Warn("vault rotation: a payment is stuck (unconfirmed past the stale window), re-driving at a higher fee", "txId", txId, "sweep", op == contractId)
		if _, rerr := b.callWithRetry(ctx, json.RawMessage(txId), "redriveSpend", broadcastRetryAttempts); rerr != nil {
			if isNotOwner(rerr) {
				b.reportNotOwner(contractId, "redriveSpend")
				return
			}
			b.L.Warn("vault rotation: redriveSpend of a stuck payment failed (will retry next cycle)", "txId", txId, "error", rerr)
		}
	}
}

// HandleVaultRotation drives one step of the BTC vault-rotation lifecycle. It is
// a no-op on any contract without a vault registry (dash/ltc/... and a
// pre-rotation BTC deploy), so it is safe to call unconditionally from the block
// loop.
func (b *Bot) HandleVaultRotation() {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	contractId := b.BotConfig.ContractId()

	// The vault ops are owner-only. If this bot is not the owner, no amount of
	// retrying will ever succeed — stay out of the way rather than burn RC.
	if isNotOwnerLatched(contractId) {
		return
	}

	// A paused contract refuses every vault op. Skip the cycle instead of reporting
	// each refusal as a stuck rotation (BOT-PAUSE-1). An unreadable flag goes on: the
	// ops are dry-run first, so a refusal still costs nothing.
	if paused, perr := b.gql().FetchPaused(ctx); perr == nil && paused {
		if noteVaultPaused(true) {
			b.L.Info("vault rotation: contract is paused; the driver waits for the unpause")
		}
		return
	}
	noteVaultPaused(false)

	vaults, err := b.FetchVaultRegistry(ctx)
	if err != nil {
		// Fail CLOSED and loudly: an unreadable registry means we cannot tell
		// whether a generation is waiting to be drained. Do NOT treat it as "nothing
		// to do".
		b.L.Warn("vault rotation: cannot read the vault registry — skipping this cycle", "error", err)
		return
	}
	if len(vaults) == 0 {
		return // not a vault contract, or no rotation has ever happened
	}

	// Before a new tranche is built, and without a key change too.
	b.redriveStuck(ctx, contractId)
	cancel() // it can take all of its time: the steps below get their own
	ctx, cancel = context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	if len(supersededFundHolding(vaults)) == 0 {
		return // single active generation — nothing to drain
	}

	counts, err := b.FetchGenUtxoCounts(ctx)
	if err != nil {
		b.L.Warn("vault rotation: cannot read the utxo registry — skipping this cycle", "error", err)
		return
	}

	// VR2-05: alarm on an empty fee reserve BEFORE the sweep is refused for it.
	//
	// topUpFeeReserve is the only path into FeeSupply, and migrateVault refuses
	// outright when the reserve cannot cover the miner fee. That refusal is
	// correct — it stops user principal being eroded to pay fees — but an operator
	// who starts a rotation against an empty reserve only finds out once the sweep
	// is already refused, with the generation now retiring and no way forward until
	// someone funds it. The testnet vault sat at FeeSupply=0 with ten stale pending
	// spends for exactly this reason.
	//
	// A warning, not a refusal: the contract is the authority on whether a specific
	// sweep is affordable, and blocking the cycle here would add a second, weaker
	// gate that could wrongly stall a rotation the contract would have allowed.
	if feeSupply, _, known, feeErr := b.FetchFeeSupply(ctx); feeErr != nil {
		b.L.Warn("vault rotation: cannot read the fee reserve", "error", feeErr)
	} else if known && feeSupply <= 0 {
		b.L.Warn("vault rotation: the fee reserve is EMPTY — migrateVault will refuse "+
			"every sweep until topUpFeeReserve funds it, and the generation will sit "+
			"retiring meanwhile", "feeSupply", feeSupply)
	}

	// A sweep already in flight is being broadcast + settled by the existing
	// HandleUnmap/HandleConfirmations pipeline; we must not stack another tranche
	// on top of it.
	txSpends, err := b.gql().FetchTxSpends(ctx)
	if err != nil {
		b.L.Warn("vault rotation: cannot read pending spends — skipping this cycle", "error", err)
		return
	}
	pending := make([]string, 0, len(txSpends))
	for txId := range txSpends {
		pending = append(pending, txId)
	}
	inFlightSweeps, err := b.InFlightSweepTxIds(ctx, pending)
	if err != nil {
		b.L.Warn("vault rotation: cannot check for an in-flight sweep — skipping this cycle", "error", err)
		return
	}
	inFlight := len(inFlightSweeps) > 0

	action, stillFunded := decideVaultAction(vaults, counts, inFlight)

	switch action {
	case vaultNoop:
		if inFlight {
			b.L.Debug("vault rotation: a migration sweep is already in flight — waiting for it to settle")
		}
		return

	case vaultRetire:
		if why := b.retireWait(ctx, vaults, counts); why != "" {
			b.L.Info("vault rotation: retireVault waits", "reason", why)
			return
		}
		// retireVault is a no-op-tolerant sweeper, so re-issuing is safe. While the
		// 144-block purge grace elapses it would advance nothing: its dry run then
		// returns errRetireNoTransition and nothing is submitted (BOT-RETIRE-1); the
		// rate limit bounds the dry runs.
		if !mayIssueVaultOp(contractId) {
			return
		}
		if _, err := b.callWithRetry(ctx, json.RawMessage(`{}`), "retireVault", broadcastRetryAttempts); err != nil {
			if isNotOwner(err) {
				b.reportNotOwner(contractId, "retireVault")
				return
			}
			b.L.Debug("vault rotation: retireVault made no transition (expected while the purge grace elapses)", "error", err)
			return
		}
		b.L.Info("vault rotation: retireVault issued — superseded generation(s) drained, advancing lifecycle")
		return
	}

	// vaultMigrate
	//
	// No funds move to the new key until it has been reshared once. Its
	// check-signature only proves it signs with the committee that made it; a
	// reshare proves it can be handed to a changed committee, and the keygen
	// committee keeps its own shares as a second copy (shares are never deleted).
	// Before that, members leaving the election can strand everything moved to it
	// until the backup key's timelock. Only the active key reshares, so this waits
	// at most until the epoch after its keygen. The owner can still call
	// migrateVault by hand.
	if keyId, reshared, rerr := b.activeKeyReshared(ctx, contractId, vaults); rerr != nil {
		b.L.Warn("vault rotation: cannot tell whether the active key has been reshared; not migrating this cycle", "error", rerr)
		return
	} else if !reshared {
		if noteAwaitingReshare(keyId) {
			b.L.Warn("vault rotation: waiting for the new active key's first reshare before moving funds to it; "+
				"until then withdrawals larger than what it holds wait too", "keyId", keyId)
		}
		return
	}
	if !mayIssueVaultOp(contractId) {
		return
	}
	for _, v := range stillFunded {
		b.L.Info("vault rotation: superseded generation still holds funds — building the next migration tranche",
			"generation", v.Generation, "utxos", counts[v.Generation], "status", v.Status)
	}

	_, err = b.callWithRetry(ctx, json.RawMessage(`{}`), "migrateVault", broadcastRetryAttempts)
	if err == nil {
		b.L.Info("vault rotation: migrateVault issued — the sweep will be TSS-signed, broadcast and settled by the spend pipeline")
		clearFeeReserveWarning(contractId)
		return
	}

	if isNothingToMigrate(err) {
		return // raced a concurrent settle; nothing to do
	}

	// The contract holds the migration until the active key has been reshared
	// since its keygen, and the node reports that only from consensus 0.11.0.
	// Waiting, not failing: report it once.
	if isAwaitingReshare(err) {
		if noteAwaitingReshare("contract:" + contractId) {
			b.L.Warn("vault rotation: the contract holds the migration until the active key has been reshared "+
				"since its keygen (reported by the network from consensus 0.11.0)", "error", err)
		}
		return
	}

	if isNotOwner(err) {
		b.reportNotOwner(contractId, "migrateVault")
		return
	}

	// The residual cannot pay for its own sweep. Retrying migrateVault forever
	// would never drain it and the generation could never retire — force-retire the
	// provably un-sweepable dust instead.
	if isUneconomicResidual(err) {
		b.L.Warn("vault rotation: residual is uneconomic to sweep — writing off the dust so the drain can complete", "error", err)
		if _, werr := b.callWithRetry(ctx, json.RawMessage(`{}`), "writeOffDust", broadcastRetryAttempts); werr != nil {
			b.L.Error("vault rotation: writeOffDust FAILED — the generation cannot drain and rotation is stuck; operator action required", "error", werr)
		}
		return
	}

	// Anything else (most commonly: the fee reserve is empty, which only a BTC
	// deposit to the active vault via topUpFeeReserve can fix — the bot cannot).
	b.L.Error("vault rotation: migrateVault failed — the rotation cannot progress until this is resolved", "error", err)
	if warnFeeReserveOnce(contractId) {
		b.L.Error("vault rotation: if this is a fee-reserve failure, the operator must fund the FeeSupply " +
			"(a BTC deposit to the ACTIVE vault's untagged address, then topUpFeeReserve) — no sweep can be built without it")
	}
}

// retireWait says why retireVault must not go out this cycle, or "" (I-26,
// the BTC side of the EVM testnet loss of 11-04). retireVault purges an
// Inactive generation once the contract height is past its grace, and a
// purged generation's deposits are no longer matched. A deposit in a block
// the contract can already map (contract height >= block + confirmations) but
// that this bot has not mapped yet would be lost to that purge, so while a
// generation is Inactive the bot does not retire until it has mapped every
// mappable block. A deposit in the last confirmations' blocks before the purge
// height is not covered here; that is the contract's purge margin. An
// unreadable height waits.
func (b *Bot) retireWait(ctx context.Context, vaults []btcvault.Vault, counts map[uint32]int) string {
	// One that holds coins again is not closed by this call but opened for the next sweep:
	// nothing waits for that, least of all the deposit that sweep is for.
	vaults = slices.DeleteFunc(slices.Clone(vaults), func(v btcvault.Vault) bool { return counts[v.Generation] > 0 })
	inactive := false
	for _, v := range vaults {
		inactive = inactive || v.Status == btcvault.VaultStatusInactive
	}
	if !inactive {
		return "" // nothing this call can purge
	}
	hs, err := b.gql().FetchLastHeight(ctx)
	if err != nil {
		return "contract height unreadable: " + err.Error()
	}
	h, err := strconv.ParseUint(hs, 10, 64)
	if err != nil {
		return fmt.Sprintf("contract height %q unreadable", hs)
	}
	next, err := b.stateDB().GetBlockHeight(ctx)
	if err != nil {
		return "map cursor unreadable: " + err.Error()
	}
	if h >= b.contractHeightNeededFor(next) {
		return fmt.Sprintf("block %d is mappable at contract height %d but not mapped yet", next, h)
	}
	return b.failedDepositWait(ctx, vaults, h)
}

// failedDepositWait: a failed deposit to a vault that would close is still on record
// (closed, it can never be credited). It waits from the end of the
// grace (a few blocks early, the contract may be further when the call runs) and for
// purgeAlertBlocks at most; before that end the call is still needed for the other old
// vaults.
func (b *Bot) failedDepositWait(ctx context.Context, vaults []btcvault.Vault, height uint64) string {
	closing := map[uint32]bool{}
	for _, v := range vaults {
		closes := uint64(v.InactiveHeight) + b.purgeGraceBlocks()
		if v.Status == btcvault.VaultStatusInactive && height+6 >= closes && height < closes+b.purgeAlertBlocks() {
			closing[v.Generation] = true
		}
	}
	if len(closing) == 0 {
		return ""
	}
	if err := b.refreshDepositIndex(ctx); err != nil { // right after a start it is empty
		return "the deposit addresses are unreadable: " + err.Error()
	}
	recs, err := b.failedTxDB().GetAll(ctx)
	if err != nil {
		return "the failed deposits are unreadable: " + err.Error()
	}
	for _, r := range recs {
		var in MappingInputData
		if r.Action != "map" || json.Unmarshal(r.Payload, &in) != nil || in.TxData == nil {
			continue
		}
		d, err := b.failedDepositOf(ctx, in.TxData)
		if err != nil {
			return "a failed deposit is unreadable: " + err.Error()
		}
		for _, gen := range d.gens {
			if closing[gen] {
				return fmt.Sprintf("deposit %s to generation %d failed to map and is still on record", d.tx, gen)
			}
		}
	}
	return ""
}
