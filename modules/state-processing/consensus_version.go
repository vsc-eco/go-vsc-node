package state_engine

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"vsc-node/modules/common/consensusversion"
	"vsc-node/modules/common/params"
	"vsc-node/modules/db/vsc/consensus_state"
	"vsc-node/modules/db/vsc/elections"

	"github.com/libp2p/go-libp2p/core/peer"
)

func isRecoveryAllowlistedCustomJSON(id string) bool {
	switch id {
	case "vsc.recovery_require_version", "vsc.recovery_suspend",
		"vsc.election_result", "vsc.fr_sync":
		return true
	default:
		return false
	}
}

func (se *StateEngine) refreshChainConsensusCache() {
	if se.consensusState == nil {
		return
	}
	st, err := se.consensusState.Get(context.Background())
	if err != nil {
		// Fail CLOSED: a transient consensus-state read error must NOT silently reset
		// the safety flags (BtcKeysignHalted / ProcessingSuspended) to their zero
		// value — retain the last-known cache and retry next block
		// (pruned-methodology F1: halt read-path fail-open).
		return
	}
	se.chainConsensusMu.Lock()
	se.chainConsensusCache = st
	se.chainConsensusMu.Unlock()
}

// gatewaySettlementParity reports whether the gateway settlement-parity rules
// are in force at this Hive block. 0 = INERT, so every network behaves exactly
// as it did before until an operator pins a future height. See
// params.ConsensusParams.GatewaySettlementParityHeight for what the three
// changes are and why they share one gate.
func (se *StateEngine) gatewaySettlementParity(blockHeight uint64) bool {
	if se == nil || se.sconf == nil {
		return false
	}
	h := se.sconf.ConsensusParams().GatewaySettlementParityHeight
	return h > 0 && blockHeight >= h
}

func (se *StateEngine) chainProcessingSuspended() bool {
	se.chainConsensusMu.RLock()
	defer se.chainConsensusMu.RUnlock()
	return se.chainConsensusCache.ProcessingSuspended
}

// BtcKeysignHalted reports whether the governance multisig has frozen BTC TSS
// keysign via vsc.tss_halt (Build Map §5b). Read by the TSS solvency gate
// through the GetScheduler interface. Mirrors chainProcessingSuspended's cache
// read — deterministic once the halt op has been processed on every node.
func (se *StateEngine) BtcKeysignHalted() bool {
	se.chainConsensusMu.RLock()
	defer se.chainConsensusMu.RUnlock()
	return se.chainConsensusCache.BtcKeysignHalted
}

// EvmKeysignHalted reports whether the governance multisig has frozen the EVM
// bridges' vault keysigns via vsc.tss_halt {"keyId":"evm"} (N2). Read by the
// EVM sign gate through GetScheduler, like BtcKeysignHalted.
func (se *StateEngine) EvmKeysignHalted() bool {
	se.chainConsensusMu.RLock()
	defer se.chainConsensusMu.RUnlock()
	return se.chainConsensusCache.EvmKeysignHalted
}

// BtcTheftHalted reports whether the BTC mapping contract's deterministic theft-halt flag
// ("th", M1.1b SPV-proven auto-trip) is set, mirrored into the consensus cache each block by
// refreshBtcTheftHalt. Read by the TSS solvency gate through GetScheduler — a set flag freezes
// BTC keysign exactly like the governance vsc.tss_halt flag. Deterministic once the tripping
// contract output has been processed on every node.
func (se *StateEngine) BtcTheftHalted() bool {
	se.chainConsensusMu.RLock()
	defer se.chainConsensusMu.RUnlock()
	return se.chainConsensusCache.BtcTheftHalted
}

// refreshBtcTheftHalt mirrors the BTC mapping contract's "th" theft-halt flag into the
// consensus cache each block (M1.1b, Design C — the anti-theft auto-trip's node consumer).
// DETERMINISTIC: every node reads the SAME committed contract output at `height` and writes
// the identical consensus_state. FAIL-SAFE: a transient per-node datalayer/Mongo blip KEEPS
// the last cached value (never resets the safety flag; a rare per-node lag is harmless — the
// keysign gate needs 100% of parties, so a node that missed the halt just stalls the sign,
// never forks). Writes consensus_state only on a CHANGE (no per-block write). The gate then
// reads the mirrored bool with zero I/O — as robust as the governance flag.
func (se *StateEngine) refreshBtcTheftHalt(height uint64) {
	if se.consensusState == nil || !se.btcKeysignHaltActive(height) {
		return
	}
	btcContract := se.sconf.OracleParams().ContractId("BTC")
	if btcContract == "" {
		return // no BTC contract on this network → nothing to mirror
	}
	var transient error
	read := se.btcContractStateReaderAtStrict(btcContract, height, &transient)
	// "th" == btc-mapping-contract constants.BtcTheftHaltKey (a contract-owned key; the node
	// reads it by literal, as it does "s"/"v"). Set by reportUnauthorizedSpend, cleared by
	// clearTheftHalt.
	raw, found := read("th")
	if transient != nil {
		// Per-node datalayer/Mongo blip → KEEP the last value, retry next block (mirrors
		// refreshChainConsensusCache's fail-closed). Never un-halt on a transient error.
		return
	}
	// Any non-empty "th" is a halt. ★ CROSS-REPO LOCK-STEP (M1.1b council L-3): this relies
	// on the contract CLEARING by DELETION (clearTheftHalt → StateDeleteObject("th") → absent
	// → found=false). If the contract ever "cleared" by writing "0"/"false", this would read
	// len>0 and stay HALTED — which fails SAFE (toward the halt, governance-recoverable, never
	// toward signing), but the two repos MUST keep "clear ⇒ key absent."
	halted := found && len(raw) > 0
	se.chainConsensusMu.RLock()
	cur := se.chainConsensusCache.BtcTheftHalted
	se.chainConsensusMu.RUnlock()
	if halted == cur {
		return // unchanged → no consensus_state write
	}
	h := uint64(0)
	if halted {
		h = height
	}
	if err := se.consensusState.SetBtcTheftHalt(context.Background(), halted, h); err != nil {
		// ERROR: this node did NOT apply the theft-halt mirror update; it may keep signing
		// while others freeze (a self-healing stall, not a fork) until a later block succeeds.
		log.Error("M1.1b: SetBtcTheftHalt FAILED — theft-halt mirror not updated on this node",
			"halted", halted, "height", height, "err", err)
		return
	}
	se.refreshChainConsensusCache()
}

// EvmBridgeHalted reports whether the EVM bridge contract's own theft flag ("th")
// or custody flag ("si") is set, mirrored by refreshEvmBridgeHalts. Read by the
// EVM sign gate through GetScheduler, like BtcTheftHalted.
func (se *StateEngine) EvmBridgeHalted(contract string) bool {
	se.chainConsensusMu.RLock()
	defer se.chainConsensusMu.RUnlock()
	return slices.Contains(se.chainConsensusCache.EvmBridgeHalted, contract)
}

// evmTheftHaltKey and evmSolvencyHaltKey are the EVM bridge contract's theft and
// custody flags (account-mapping constants.TheftHaltKey, SolvencyHaltKey). Any
// value halts; the contract clears them by deleting them.
const (
	evmTheftHaltKey    = "th"
	evmSolvencyHaltKey = "si"
)

// refreshEvmBridgeHalts mirrors each rotating EVM bridge's "th" and "si" flags
// into the consensus cache, as refreshBtcTheftHalt mirrors the BTC contract's
// "th" (CG-1). The EVM sign gate used to read them from Mongo and the datalayer
// at sign time and count a failed read as a halt; an EVM vault signature needs
// every listed signer, so one node's read error stopped it on every node. Here
// a read error on one bridge keeps that bridge's last value and is retried next
// block, and consensus_state is written only on a change.
//
// It runs at the END of ProcessBlock(height) and reads the last output at or
// below height. The consumer launches the TSS tick for height+1 only after
// ProcessBlock(height) has returned, so that tick reads the flags as of the
// output committed at or before height on every node: what the old sign-time
// read at bh-1 gave.
func (se *StateEngine) refreshEvmBridgeHalts(height uint64) {
	if se.consensusState == nil {
		return
	}
	bridges := se.evmRotatingContracts(height)
	se.chainConsensusMu.RLock()
	cur := slices.Clone(se.chainConsensusCache.EvmBridgeHalted)
	se.chainConsensusMu.RUnlock()
	if len(bridges) == 0 && len(cur) == 0 {
		return
	}
	next := make([]string, 0, len(bridges))
	for _, c := range bridges { // sorted (EvmBridgeContractIds)
		var transient error
		read := se.btcContractStateReaderAtStrict(c, height, &transient)
		if transient != nil {
			log.Warn("CG-1: EVM bridge halt flags unreadable on this node; keeping the last value", "contract", c, "height", height, "err", transient)
			if slices.Contains(cur, c) {
				next = append(next, c)
			}
			continue
		}
		for _, key := range []string{evmTheftHaltKey, evmSolvencyHaltKey} {
			if raw, found := read(key); found && len(raw) > 0 {
				next = append(next, c)
				break
			}
		}
	}
	if slices.Equal(next, cur) {
		return
	}
	if err := se.consensusState.SetEvmBridgeHalted(context.Background(), next); err != nil {
		log.Error("CG-1: SetEvmBridgeHalted failed; EVM bridge halt mirror not updated on this node", "halted", next, "height", height, "err", err)
		return
	}
	se.refreshChainConsensusCache()
}

// btcKeysignHaltActive reports whether the BTC keysign halts (vsc.tss_halt and the
// "th" theft-flag mirror) are in force at height: from the 0.7.0 line
// (consensusversion.BtcKeysignHaltActive). Below it neither is applied, as on the
// 0.3.0 build. Without an election store there is no active version, so neither.
func (se *StateEngine) btcKeysignHaltActive(height uint64) bool {
	if se.electionDb == nil {
		return false
	}
	return consensusversion.BtcKeysignHaltActive(se.ActiveConsensusVersion(height))
}

// ProcessingSuspendedForPool is used by the transaction pool to reject offchain txs.
func (se *StateEngine) ProcessingSuspendedForPool() bool {
	return se.chainProcessingSuspended()
}

// forcedActivation returns a copy of the cached recovery override (or nil).
func (se *StateEngine) forcedActivation() *consensus_state.VersionProposal {
	se.chainConsensusMu.RLock()
	defer se.chainConsensusMu.RUnlock()
	if se.chainConsensusCache.ForcedActivation == nil {
		return nil
	}
	s := *se.chainConsensusCache.ForcedActivation
	return &s
}

// versionProposals returns a copy of the cached normal-proposal set.
func (se *StateEngine) versionProposals() []consensus_state.VersionProposal {
	se.chainConsensusMu.RLock()
	defer se.chainConsensusMu.RUnlock()
	if len(se.chainConsensusCache.VersionProposals) == 0 {
		return nil
	}
	out := make([]consensus_state.VersionProposal, len(se.chainConsensusCache.VersionProposals))
	copy(out, se.chainConsensusCache.VersionProposals)
	return out
}

// ForcedActivationForHeight returns the recovery override only if it was recorded
// before blk. Height-addressable so all signers resolve the identical floor → CID.
func (se *StateEngine) ForcedActivationForHeight(blk uint64) *consensus_state.VersionProposal {
	s := se.forcedActivation()
	if s == nil || s.BlockHeight >= blk {
		return nil
	}
	return s
}

// VersionProposalsForHeight returns the candidate proposals recorded before blk
// (height-addressable). Expiry is NOT applied here — the election builder evaluates
// liveness against the election epoch deterministically.
func (se *StateEngine) VersionProposalsForHeight(blk uint64) []consensus_state.VersionProposal {
	all := se.versionProposals()
	out := all[:0]
	for _, p := range all {
		if p.BlockHeight < blk {
			out = append(out, p)
		}
	}
	return out
}

// upsertVersionProposal writes p into the proposal set keyed by proposer (one slot
// each, replacing any prior entry from the same proposer) and persists. The state
// engine processes blocks serially, so this read-modify-write is race-free.
func (se *StateEngine) upsertVersionProposal(p consensus_state.VersionProposal) {
	props := se.versionProposals()
	replaced := false
	for i := range props {
		if props[i].Proposer == p.Proposer {
			props[i] = p
			replaced = true
			break
		}
	}
	if !replaced {
		props = append(props, p)
	}
	// CONSENSUS-STATE-WRITE-NOFAILSTOP-1 (row 39): fail-stop. A failed write
	// left this proposal out of the cache and the NEXT upsert rewrote the set
	// without it, losing it on this node until its proposer re-proposed (its
	// election CID then differed every epoch). A whole-set write, safe to repeat.
	blockingRetry("consensusState.SetVersionProposals(upsert)", func() error {
		return se.consensusState.SetVersionProposals(context.Background(), props)
	})
	se.refreshChainConsensusCache()
}

// electionAtHeight returns the election active at `height`, memoizing the
// exact-height result so repeated in-block reads (per-tx ActiveConsensusVersion,
// etc.) hit the cache instead of the DB. Safe for concurrent readers (mutex);
// onElectionStored clears the entry so an election stored mid-block is picked
// up by subsequent reads at the same height.
func (se *StateEngine) electionAtHeight(height uint64) (elections.ElectionResult, error) {
	se.electionCacheMu.Lock()
	defer se.electionCacheMu.Unlock()
	if se.electionCacheHit && se.electionCacheHeight == height {
		return se.electionCacheResult, nil
	}
	result, err := se.electionDb.GetElectionByHeight(height)
	if err != nil {
		return result, err
	}
	se.electionCacheResult = result
	se.electionCacheHeight = height
	se.electionCacheHit = true
	return result, nil
}

// electionAtHeightOrBlock is electionAtHeight for consensus paths (block
// validation, key lifecycle): a transient read error blocks and retries
// (fail-stop) instead of returning, and only a deterministic miss (no election
// below the height, an undecodable or unencodable record) is an error, the same
// on every node. BLOCKSKIP-READERR-1 (row 42): a transient election read in
// TxProposeBlock validation returned BlockSkip on that node only, so it never
// applied that L2 block while its peers did, and nothing replays it.
// electionAtHeight itself stays non-blocking for its display caller.
func (se *StateEngine) electionAtHeightOrBlock(height uint64, what string) (elections.ElectionResult, error) {
	var out elections.ElectionResult
	var miss error
	blockingRetry(fmt.Sprintf("electionAtHeight(%d) [%s]", height, what), func() error {
		r, err := se.electionAtHeight(height)
		if err != nil && !isDeterministicReadMiss(err) {
			return err
		}
		out, miss = r, err
		return nil
	})
	return out, miss
}

// onElectionStored records that a new election was persisted: the produce-block
// schedule memo is dropped (a mid-round election changes the schedule for later
// slots), the height election cache is cleared, and the latest-election mirror
// (which the schedule memo's hit check compares its election against) is
// refreshed so it never lags the DB. Called from the vsc.election_result
// handler. Harmless when nothing was actually written; if the store itself
// failed, the mirror may describe a phantom latest, which only degrades
// schedule-memo hits into recomputes (still correct) until the next successful
// store.
func (se *StateEngine) onElectionStored(elecResult elections.ElectionResult) {
	se.electionStoredEpoch.Store(elecResult.Epoch + 1)
	se.scheduleRoundStart = 0
	se.scheduleCached = nil
	se.latestElectionEpoch = elecResult.Epoch
	se.latestElectionBh = elecResult.BlockHeight
	se.latestElectionSeeded = true
	se.electionCacheMu.Lock()
	se.electionCacheHit = false
	se.electionCacheMu.Unlock()
}

// ActiveConsensusVersion returns the chain-active consensus triple at a block height,
// sourced purely from the on-chain election (deterministic and height-addressable).
//
// ★ FAIL-STOP, NOT FAIL-OPEN. This previously returned the zero Version on ANY read
// error, which silently reported "consensus 0.0.0" and therefore turned EVERY gate
// resolved through it OFF for that block on that node alone. Those gates are not
// cosmetic: IsPoaExitHalted (poa_seats.go) resolves through here and decides whether
// a consensus bond payout is HELD (state_engine.go, transactions.go). So a single
// transient Mongo blip on one node made it release a bond its peers refused — a
// divergent, fund-moving TxResult with no error surfaced anywhere. Silent one-node
// ledger divergence is the worst failure mode available; a stall is strictly better.
//
// The transient/deterministic split is load-bearing IN BOTH DIRECTIONS, and copies
// the reasoning already written at bond_lock.go isTransientReadErr:
//
//   - mongo.ErrNoDocuments is a DETERMINISTIC absence. GetElectionByHeight queries
//     block_height $lt height, so before the first election is processed EVERY block
//     legitimately has no election below it. Retrying that would wedge every node at
//     genesis, forever, on every network. It must return the zero Version, which is
//     the correct pre-genesis answer.
//   - ANY OTHER error is a per-node infra blip. Retrying is what prevents the fork.
//
// Callers on API/display paths must NOT use this; see displayActiveConsensusVersion.
func (se *StateEngine) ActiveConsensusVersion(blockHeight uint64) consensusversion.Version {
	var elec elections.ElectionResult
	var found bool
	blockingRetry("ActiveConsensusVersion.GetElectionByHeight", func() error {
		e, err := se.electionDb.GetElectionByHeight(blockHeight)
		if err != nil {
			if isTransientReadErr(err) {
				return err // blip: block and retry rather than diverge
			}
			// Deterministic absence: no election below this height yet.
			found = false
			return nil
		}
		elec, found = e, true
		return nil
	})
	if !found {
		return consensusversion.Version{}
	}
	return elections.ResultVersion(elec)
}

// displayActiveConsensusVersion is the NON-BLOCKING variant for API/display paths.
// It deliberately keeps the old fail-open behaviour: a display value is not a
// consensus decision, and blocking an API handler on a DB blip is its own outage.
// Never use this on a path that affects state.
func (se *StateEngine) displayActiveConsensusVersion(blockHeight uint64) consensusversion.Version {
	elec, err := se.electionAtHeight(blockHeight)
	if err != nil {
		return consensusversion.Version{}
	}
	return elections.ResultVersion(elec)
}

// ActiveConsensusVersionOnce is ActiveConsensusVersion with ONE database
// attempt, for a read-only API path that must answer exactly what the chain
// would (a dry run picks its contract-call gates from it): the same version on
// success, the zero version on a deterministic absence, and the transient error
// itself instead of blocking, so the caller reports "database unavailable".
// Never use it on a path that affects state.
func (se *StateEngine) ActiveConsensusVersionOnce(blockHeight uint64) (consensusversion.Version, error) {
	e, err := se.electionDb.GetElectionByHeight(blockHeight)
	if err != nil {
		if isTransientReadErr(err) {
			return consensusversion.Version{}, err
		}
		return consensusversion.Version{}, nil
	}
	return elections.ResultVersion(e), nil
}

// DisplayActiveConsensusVersion is displayActiveConsensusVersion for API
// packages (gql): it never blocks and fails open to the zero version. A display
// path that needs a consensus rule's switch (a wallet showing what the engine
// enforces) resolves the version here, never through ActiveConsensusVersion.
func (se *StateEngine) DisplayActiveConsensusVersion(blockHeight uint64) consensusversion.Version {
	return se.displayActiveConsensusVersion(blockHeight)
}

// VaultRotationV2InForce is the SINGLE definition of "is the BTC
// vault-rotation-v2 batch active at this height", shared by every gate site so
// they can never drift apart. Two nodes disagreeing here compute different
// contract-execution output and different block CIDs, which is a stall, so the
// answer has to come from one place.
//
// Two inputs, deliberately:
//
//   - the chain-active consensus version (the attested election floor). This is
//     the intended mainnet path: the floor cannot rise to 0.8.0 until a
//     stake-supermajority attests it is RUNNING code that implements the batch, so
//     a laggard fails to drag the floor up rather than silently diverging across a
//     rolling upgrade. That is the whole reason this batch moved off a bare height.
//
//   - ConsensusParams.VaultRotationV2ActivationHeight, retained as an override,
//     exactly as PoaChurnCapActive leaves MaxNewMembersActivationHeight
//     authoritative. It is what keeps ephemeral networks working: a fresh-genesis
//     devnet has no stored election, so ActiveConsensusVersion returns 0.0.0 and a
//     floor-only gate would be INERT at block 1 — where the height pin is true
//     immediately. The pin is 0 (disabled) on all four shipped networks and must
//     stay 0 on mainnet, where the attested floor is the only intended path.
func VaultRotationV2InForce(cp params.ConsensusParams, blockHeight uint64, active consensusversion.Version) bool {
	return cp.VaultRotationV2Enabled(blockHeight) || consensusversion.VaultRotationV2Active(active)
}

// KeyCustodyInForce reports whether the 0.11.0 key-custody rules are in force at
// this height (TssGetKey's reshared field; active-key holders signing outside
// the election). Same two inputs as VaultRotationV2InForce: the chain-active
// version, and the vault-rotation-v2 height pin, so an ephemeral network that
// pins vault rotation (a fresh devnet has no floor to raise) runs the custody
// rules with it. The pin is 0 on every shipped network.
func KeyCustodyInForce(cp params.ConsensusParams, blockHeight uint64, active consensusversion.Version) bool {
	return cp.VaultRotationV2Enabled(blockHeight) || consensusversion.KeyResharedFlagActive(active)
}

// vaultRotationV2InForce is the StateEngine-side form. It short-circuits on the
// height pin so a pinned ephemeral network never pays for the election read that
// resolving the chain-active version costs.
func (se *StateEngine) vaultRotationV2InForce(blockHeight uint64) bool {
	if se.sconf == nil {
		return false
	}
	cp := se.sconf.ConsensusParams()
	if cp.VaultRotationV2Enabled(blockHeight) {
		return true
	}
	return VaultRotationV2InForce(cp, blockHeight, se.ActiveConsensusVersion(blockHeight))
}

// delegatedStakeActive reports whether per-delegator consensus stake/unstake
// semantics are in force at this height (the v0.5.0 batch — see
// consensusversion.DelegatedStakeActive). Below the line the legacy
// hive_consensus-holder unstake path runs byte-identically. Sourced from
// ActiveConsensusVersion (on-chain election) so every node agrees.
func (se *StateEngine) delegatedStakeActive(blockHeight uint64) bool {
	return consensusversion.DelegatedStakeActive(se.ActiveConsensusVersion(blockHeight))
}

// DelegatedStakeActiveForElection is the same 0.5.0 gate evaluated against an
// already-read election, for the consensus_stake/unstake tx handlers which hold
// an ElectionResult from the StateEngine interface's fail-stop election read.
func DelegatedStakeActiveForElection(elec elections.ElectionResult) bool {
	return consensusversion.DelegatedStakeActive(elections.ResultVersion(elec))
}

// TssMinimumConsensusVersion implements the tss.GetScheduler extension: the minimum
// major/consensus triple for TSS at this Hive height (the election-active version).
func (se *StateEngine) TssMinimumConsensusVersion(blockHeight uint64) consensusversion.Version {
	return se.ActiveConsensusVersion(blockHeight)
}

// ElectionMinimumVersion returns the version required for TSS/election participation at this epoch.
func (se *StateEngine) ElectionMinimumVersion(e *elections.ElectionResult) consensusversion.Version {
	if e == nil {
		return consensusversion.Version{}
	}
	return elections.ResultVersion(*e)
}

// DisplayConsensusVersion returns the string to show in APIs: provisional during suspended recovery.
func (se *StateEngine) DisplayConsensusVersion() string {
	active := se.displayActiveConsensusVersion(uint64(se.BlockHeight))
	if se.chainProcessingSuspended() {
		return consensusversion.FormatProvisional(active)
	}
	return active.Format()
}

// executeProposeConsensusVersion records an epoch-scheduled version switch. Any committee
// member may propose; a strictly-higher target replaces an existing schedule (monotone, no
// permanent lock). The switch only activates at its epoch once the stake-readiness guard
// passes during election build (see election-proposer GenerateFullElection).
func (se *StateEngine) executeProposeConsensusVersion(tx *TxProposeConsensusVersion) {
	if se.consensusState == nil {
		return
	}
	if tx.NetId != "" && tx.NetId != se.sconf.NetId() {
		return
	}
	elec, err := se.electionDb.GetElectionByHeight(tx.Self.BlockHeight)
	if err != nil {
		return
	}
	proposer := firstHiveAuth(tx.Self.RequiredAuths)
	if proposer == "" {
		return
	}
	// Proposer must be a current committee member. Normalize the "hive:" prefix on
	// both sides so a prefixed member still matches the bare auth account.
	found := false
	for _, m := range elec.Members {
		if strings.TrimPrefix(m.Account, "hive:") == proposer {
			found = true
			break
		}
	}
	if !found {
		return
	}
	target := coordinationTarget(consensusversion.Version{Major: tx.Major, Consensus: tx.Consensus})
	// Target must advance beyond the currently active version.
	if target.Cmp(elections.ResultVersion(elec)) <= 0 {
		return
	}
	// Self-version gate: a proposer may only propose up to the version it is
	// ANNOUNCING (i.e. running) — "upgrade your node before proposing it to the
	// network." Read the proposer's witness record at this height; reject if its
	// announced triple does not meet the target. Deterministic (on-chain witness
	// record at a fixed height, identical on every node). A read error drops the op
	// (like the election read above); a missing record skips the gate — a real
	// committee member always has an announcement, so this only relaxes test paths.
	if se.witnessDb != nil {
		bh := tx.Self.BlockHeight
		w, werr := se.witnessDb.GetWitnessAtHeight(proposer, &bh)
		if werr != nil {
			return
		}
		if w != nil && !w.ConsensusVersionTriple().MeetsConsensusMin(target) {
			return
		}
	}
	// Activation epoch: default to the next epoch; reject targets aimed at the past/current.
	activationEpoch := tx.ActivationEpoch
	if activationEpoch == 0 {
		activationEpoch = elec.Epoch + 1
	}
	if activationEpoch <= elec.Epoch {
		return
	}
	// One candidate slot per proposer (re-proposing replaces your own). There is no
	// "strictly higher than the standing schedule" rule, so a high junk target can no
	// longer block a legitimate lower one — each candidate is adopted (or not) by the
	// readiness guard on its own merits, and garbage-collected at expiry / no-traction.
	se.upsertVersionProposal(consensus_state.VersionProposal{
		Target:          target,
		ActivationEpoch: activationEpoch,
		CreationEpoch:   elec.Epoch,
		ExpiryEpoch:     elec.Epoch + se.sconf.ConsensusParams().VersionProposalExpiry(),
		Forced:          false,
		Proposer:        proposer,
		TxId:            tx.Self.TxId,
		BlockHeight:     tx.Self.BlockHeight,
	})
}

func (se *StateEngine) executeRecoverySuspend(tx *TxRecoverySuspend) {
	p := se.sconf.ConsensusParams()
	if !VerifyRecoveryMultisig(p, tx.Self.RequiredAuths) {
		// GV-H5: a silent return here hid the fact that on a network whose
		// ConsensusParams omit the recovery roster, the emergency stop is inert.
		// Make the two failure modes distinguishable and loud.
		if !RecoveryMultisigConfigured(p) {
			log.Warn("vsc.recovery_suspend had NO EFFECT: no recovery multisig is configured for this network — "+
				"the on-chain emergency stop is INERT (GV-H5). Populate RecoveryMultisigAccounts and "+
				"RecoveryMultisigThreshold in the network ConsensusParams to enable it.",
				"txId", tx.Self.TxId, "requiredAuths", tx.Self.RequiredAuths)
		} else {
			log.Warn("vsc.recovery_suspend rejected: required_auths do not meet the recovery multisig threshold",
				"txId", tx.Self.TxId, "threshold", p.RecoveryMultisigThreshold, "requiredAuths", tx.Self.RequiredAuths)
		}
		return
	}
	if se.consensusState == nil {
		return
	}
	if err := se.consensusState.SetProcessingSuspended(context.Background(), true); err != nil {
		log.Warn("SetProcessingSuspended failed", "err", err)
		return
	}
	se.refreshChainConsensusCache()
}

// executeRecoveryRequireVersion clears suspension and schedules a Forced switch (skips the
// stake-readiness guard) that activates at the next election epoch (multisig only).
func (se *StateEngine) executeRecoveryRequireVersion(tx *TxRecoveryRequireVersion) {
	p := se.sconf.ConsensusParams()
	if !VerifyRecoveryMultisig(p, tx.Self.RequiredAuths) {
		// GV-H5: see executeRecoverySuspend — surface an unconfigured roster loudly
		// rather than silently dropping the recovery transaction.
		if !RecoveryMultisigConfigured(p) {
			log.Warn("vsc.recovery_require_version had NO EFFECT: no recovery multisig is configured for this network — "+
				"the on-chain emergency stop is INERT (GV-H5). Populate RecoveryMultisigAccounts and "+
				"RecoveryMultisigThreshold in the network ConsensusParams to enable it.",
				"txId", tx.Self.TxId, "requiredAuths", tx.Self.RequiredAuths)
		} else {
			log.Warn("vsc.recovery_require_version rejected: required_auths do not meet the recovery multisig threshold",
				"txId", tx.Self.TxId, "threshold", p.RecoveryMultisigThreshold, "requiredAuths", tx.Self.RequiredAuths)
		}
		return
	}
	if se.consensusState == nil {
		return
	}
	if !se.chainProcessingSuspended() {
		return
	}
	elec, err := se.electionDb.GetElectionByHeight(tx.Self.BlockHeight)
	if err != nil {
		return
	}
	target := coordinationTarget(consensusversion.Version{Major: tx.Major, Consensus: tx.Consensus})
	s := &consensus_state.VersionProposal{
		Target:          target,
		ActivationEpoch: elec.Epoch + 1,
		CreationEpoch:   elec.Epoch,
		Forced:          true,
		Proposer:        firstHiveAuth(tx.Self.RequiredAuths),
		TxId:            tx.Self.TxId,
		BlockHeight:     tx.Self.BlockHeight,
	}
	if err := se.consensusState.SetForcedActivationAndClearSuspension(context.Background(), s); err != nil {
		log.Warn("SetForcedActivationAndClearSuspension failed", "err", err)
		return
	}
	se.refreshChainConsensusCache()
}

// PruneVersionProposalsAfterElection garbage-collects the candidate set + recovery
// override once a ratified election makes a new floor canonical. It drops proposals
// that are adopted/sub-floor (target <= floor), past their hard deadline
// (expiryEpoch <= epoch), or have no traction beyond their own proposer past the
// fast-fail window. Deterministic: it reads only the ratified election (members,
// weights, per-member announced versions) + the proposal set, so every node prunes
// identically. This is the wiring that replaces the never-called ClearScheduledActivation.
func (se *StateEngine) PruneVersionProposalsAfterElection(elec elections.ElectionResult) {
	if se.consensusState == nil {
		return
	}
	floor := elections.ResultVersion(elec)
	epoch := elec.Epoch
	fastFail := se.sconf.ConsensusParams().VersionProposalFastFail()

	// Clear the recovery override once it has been adopted (target <= floor).
	if f := se.forcedActivation(); f != nil && f.Target.Cmp(floor) <= 0 {
		if err := se.consensusState.SetForcedActivation(context.Background(), nil); err != nil {
			log.Warn("clear forced activation failed", "err", err)
		} else {
			se.refreshChainConsensusCache()
		}
	}

	props := se.versionProposals()
	if len(props) == 0 {
		return
	}
	kept := props[:0]
	changed := false
	for _, p := range props {
		drop := false
		switch {
		case p.Target.Cmp(floor) <= 0: // adopted or sub-floor → auto-cancel
			drop = true
		case p.ExpiryEpoch != 0 && epoch >= p.ExpiryEpoch: // hard deadline
			drop = true
		case fastFail > 0 && epoch >= p.CreationEpoch+fastFail &&
			versionProposalReadyWeight(elec, p.Target) <= electionMemberWeightOf(elec, p.Proposer):
			drop = true // no traction beyond the proposer
		}
		if drop {
			changed = true
			continue
		}
		kept = append(kept, p)
	}
	if !changed {
		return
	}
	// Row 39: fail-stop (see upsertVersionProposal).
	blockingRetry("consensusState.SetVersionProposals(prune)", func() error {
		return se.consensusState.SetVersionProposals(context.Background(), kept)
	})
	se.refreshChainConsensusCache()
}

// versionProposalReadyWeight sums the election weight of members whose announced
// version meets target — the same readiness basis the election proposer uses.
func versionProposalReadyWeight(elec elections.ElectionResult, target consensusversion.Version) uint64 {
	// B13: seats sharing a BLS key are one signing entity and get one seat's
	// weight, first occurrence winning — the same rule dids.FoldSignedWeight
	// applies. Members arrive account-sorted, so first-wins is the
	// lexicographically-first account. Gated on the version this election was
	// ratified under: this weight prunes version proposals from consensus state,
	// so an ungated change would drop different proposals on a reindex.
	dedup := consensusversion.BlsWeightDedupActive(elections.ResultVersion(elec))
	seen := make(map[string]bool, len(elec.Members))
	var total uint64
	for i, m := range elec.Members {
		if dedup {
			if seen[m.Key] {
				continue
			}
			seen[m.Key] = true
		}
		if elections.MemberConsensusVersion(m, elec).MeetsConsensusMin(target) {
			total += electionWeightAt(elec, i)
		}
	}
	return total
}

// electionMemberWeightOf returns account's election weight (0 if not a member).
func electionMemberWeightOf(elec elections.ElectionResult, account string) uint64 {
	acct := strings.TrimPrefix(account, "hive:")
	for i, m := range elec.Members {
		if strings.TrimPrefix(m.Account, "hive:") == acct {
			return electionWeightAt(elec, i)
		}
	}
	return 0
}

// electionWeightAt returns Weights[i], or 1 for an unweighted election.
func electionWeightAt(elec elections.ElectionResult, i int) uint64 {
	if len(elec.Weights) == len(elec.Members) && i < len(elec.Weights) {
		return elec.Weights[i]
	}
	return 1
}

func firstHiveAuth(auths []string) string {
	if len(auths) == 0 {
		return ""
	}
	return strings.TrimPrefix(auths[0], "hive:")
}

// coordinationTarget normalizes a version to the coordinated major.consensus (non_consensus
// is informational and not coordinated).
func coordinationTarget(v consensusversion.Version) consensusversion.Version {
	return consensusversion.Version{Major: v.Major, Consensus: v.Consensus}
}

// ElectionMemberPeers maps the libp2p peer id of every member of the election
// in force at bh to its Hive account, from chain state (the election and the
// witness table at bh). Topic validators use it to bind an authenticated
// pubsub author to the account a message claims to come from (H21 / NEW-GW-5
// flood guard, modules/p2p/admission). A read error returns it, and the
// caller keeps its previous map; a member with no witness record or no peer id
// is simply absent.
func (se *StateEngine) ElectionMemberPeers(bh uint64) (map[peer.ID]string, error) {
	if se == nil || se.electionDb == nil || se.witnessDb == nil {
		return nil, fmt.Errorf("state engine not wired")
	}
	election, err := se.electionDb.GetElectionByHeight(bh)
	if err != nil {
		return nil, err
	}
	members := election.Members
	// The previous committee too: around an election both sign and produce
	// (the new one from its first slot, the old one finishing its own), and a
	// rebuild can trail the switch by a few blocks.
	if election.BlockHeight > 0 {
		if prev, perr := se.electionDb.GetElectionByHeight(election.BlockHeight - 1); perr == nil {
			members = append(append([]elections.ElectionMember{}, members...), prev.Members...)
		}
	}
	out := make(map[peer.ID]string, len(members))
	for _, member := range members {
		w, err := se.witnessDb.GetWitnessAtHeight(member.Account, &bh)
		if err != nil {
			return nil, err
		}
		if w == nil || w.PeerId == "" {
			continue
		}
		id, err := peer.Decode(w.PeerId)
		if err != nil {
			continue
		}
		out[id] = member.Account
	}
	return out, nil
}

// ElectionsStoredMark changes whenever this node stores a new election
// (0 until the first). Readers on other goroutines (topic flood guards) use it
// to rebuild their member maps at once instead of on their next interval.
func (se *StateEngine) ElectionsStoredMark() uint64 {
	if se == nil {
		return 0
	}
	return se.electionStoredEpoch.Load()
}
