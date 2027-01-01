package consensusversion

// feature_gates.go houses the "is feature X active?" resolvers for consensus
// features whose rollout is coordinated by the CHAIN-ACTIVE CONSENSUS VERSION
// (the election version floor) rather than a fixed L1 height.
//
// Each resolver takes the ALREADY-RESOLVED chain-active version at the relevant
// decision point and answers a single feature question. The caller resolves
// that version deterministically from on-chain state — e.g.
// StateEngine.ActiveConsensusVersion(blockHeight) (== ResultVersion of the
// election active at that height), or, for an election being built, the prior
// ratified election's version — so every node and signer reaches the identical
// verdict (Constraint 3: identical committee / state / CID).
//
// Why version-gated (not height-gated): the floor can only rise to a target
// once a stake-supermajority of witnesses attests it is RUNNING that version
// (see election-proposer GenerateFullElection + ConsensusVersionActivation*).
// So a feature cannot activate before the network is actually running code that
// implements it — this removes the height gate's deploy footgun ("every witness
// must run a binary carrying the height BEFORE the chain reaches it, or upgraded
// and not-yet-upgraded nodes diverge across the gap"). A laggard simply does not
// drag the floor up, rather than silently forking mid-gap.
//
// Per-network rollout is therefore expressed through the consensus-version floor
// (ConsensusParams.ConsensusVersionFloor{Epoch,Major,Consensus} / a
// vsc.propose_consensus_version), NOT a per-feature activation height.

// V0_2_0 is the consensus version line at which the v0.2.0 release batch
// activates. Every consensus-affecting change shipping in v0.2.0 keys off this
// single version so the network has ONE coordinated activation, driven by the
// election floor reaching 0.2.0. try/catch ICC (TryCatchICCVersion) and the
// pendulum LP-floor (incentive-pendulum LPFloorActivation) gate on this same
// line; the resolvers below are the rest of the batch.
var V0_2_0 = Version{Major: 0, Consensus: 2, NonConsensus: 0}

// Version0_2_0Active reports whether the v0.2.0 release batch is in force given
// the chain-active consensus version. `active` is resolved by the caller from
// the on-chain election (deterministic, replay-correct). Below the line every
// v0.2.0 rule is inert and behavior stays byte-identical to 0.1.0, so old and
// new binaries interoperate until the floor reaches 0.2.0.
func Version0_2_0Active(active Version) bool {
	return active.MeetsConsensusMin(V0_2_0)
}

// WitnessKeyStrictActive reports whether the election build should strictly
// enforce consensus + gateway key admission (audit H-6): exclude any witness
// whose consensus BLS key or gateway secp256k1 key fails its proof-of-possession,
// and dedupe the committee by each key (keeping the account-lexicographically-
// first witness on a collision).
//
// Resolve `active` from the PRIOR ratified election's version (the chain-active
// version at the election anchor), NOT the version this election is about to
// adopt — that keeps the gate out of the version-rise readiness loop (no
// circular dependency) and gives the network one full epoch after the floor
// crosses 0.2.0 for witnesses to (re-)announce a valid PoP before the gate bites,
// which is exactly the safety the prior dedicated height was hand-positioned to
// provide.
func WitnessKeyStrictActive(active Version) bool {
	// TEMPORARILY DISABLED (2026-06-22) — emergency liveness fix. The H-6 strict
	// PoP gate starved the mainnet committee below the floor at epoch 1699,
	// halting elections (1698 was the last election produced). Returning false
	// reverts to the pre-0.2.0 warn-only key behavior so the committee re-fills
	// and elections resume. RE-ENABLE (restore the line below) once witnesses
	// have re-announced valid consensus + gateway-key PoPs.
	return false
	// return Version0_2_0Active(active)
}

// ContractUpdateTimelockActive reports whether the contract-update timelock (and
// its cancel_contract_update op) is in force given the chain-active consensus
// version. Resolve `active` from the version active at the update's submit
// height (StateEngine.ActiveConsensusVersion(submitHeight)); below the line
// updates stay immediate so a full reindex reproduces historical state.
func ContractUpdateTimelockActive(active Version) bool {
	return Version0_2_0Active(active)
}

// GatewayDecentralizationActive reports whether a gateway key rotation should
// REMOVE the vsc.dao owner-authority backstop (audit A3-2), given the chain-
// active consensus version. Resolve `active` from the version active at the
// rotation height (ResultVersion of the election at that height).
func GatewayDecentralizationActive(active Version) bool {
	return Version0_2_0Active(active)
}

// V0_3_0 is the consensus version line at which the v0.3.0 witness-vote
// GOVERNANCE batch activates. Every consensus-affecting change in v0.3.0 keys off
// this single version so the network has ONE coordinated activation, driven by
// the election floor reaching 0.3.0.
var V0_3_0 = Version{Major: 0, Consensus: 3, NonConsensus: 0}

// Version0_3_0Active reports whether the v0.3.0 batch is in force given the
// chain-active consensus version. `active` is resolved by the caller from the
// on-chain election (deterministic, replay-correct). Below the line every v0.3.0
// rule is inert and behavior stays byte-identical to 0.2.0, so old and new
// binaries interoperate until the floor reaches 0.3.0.
func Version0_3_0Active(active Version) bool {
	return active.MeetsConsensusMin(V0_3_0)
}

// GovernanceActionsActive reports whether the witness-vote governance ops
// (vsc.slash_restore, vsc.reserve_payout, vsc.reserve_vote) are in force given
// the chain-active consensus version. Resolve `active` from the version active at
// the op's block height (StateEngine.ActiveConsensusVersion(blockHeight)); below
// the line the ops are ignored on every node, so a full reindex reproduces
// historical state and a laggard is excluded from the committee rather than
// applying the ops over a chain that didn't.
func GovernanceActionsActive(active Version) bool {
	return Version0_3_0Active(active)
}

// SafetySlashBurnDelay7dActive reports whether a new safety slash uses the
// extended 7-day pending-burn window (vs the original 3 days), given the chain-
// active consensus version. Resolve `active` from the version active at the
// SLASH's own height (StateEngine.ActiveConsensusVersion(slashHeight)) so the
// stored maturity (slashHeight + delay) recomputes identically on replay; below
// the line the window stays 3 days. It shares the v0.3.0 line with the governance
// ops it backs, so both flip together.
func SafetySlashBurnDelay7dActive(active Version) bool {
	return Version0_3_0Active(active)
}

// V0_4_0 is the consensus version line at which the v0.4.0 safety/correctness
// batch activates. Every consensus-affecting change in v0.4.0 keys off this single
// version so the network has ONE coordinated activation, driven by the election
// floor reaching 0.4.0.
var V0_4_0 = Version{Major: 0, Consensus: 4, NonConsensus: 0}

// Version0_4_0Active reports whether the v0.4.0 batch is in force given the
// chain-active consensus version. `active` is resolved by the caller from the
// on-chain election (deterministic, replay-correct). Below the line every v0.4.0
// rule is inert and behavior stays byte-identical to 0.3.0, so old and new
// binaries interoperate until the floor reaches 0.4.0.
func Version0_4_0Active(active Version) bool {
	return active.MeetsConsensusMin(V0_4_0)
}

// MinMembersGuardActive reports whether the GV4-3 sub-MinMembers election-reject
// guard is enforced given the chain-active consensus version: the state engine
// rejects an incoming election whose new committee has < MinMembers members before
// persisting it (see TxElectionResult.ExecuteTx), so a degenerate committee can
// never drive consensus.GenerateSchedule into witnessList[slot % 0] (a divide-by-
// zero chain halt). Resolve `active` from the version active at the election's
// submit height (StateEngine.ActiveConsensusVersion(tx.Self.BlockHeight)); below
// the line the reject is inert so replay of pre-activation history (which on
// mainnet includes valid 7-member elections) is byte-identical. A sub-MinMembers
// election is never legitimate, so the guard can only ever reject degenerate input.
func MinMembersGuardActive(active Version) bool {
	return Version0_4_0Active(active)
}

// UnstakeHbdDirectionFixActive reports whether the F14 fix is in force given the
// chain-active consensus version: an offchain unstake_hbd op builds TxUnstakeHbd
// (releases stake) instead of the legacy TxStakeHbd (which wrongly STAKED — the
// 0.3.0 behavior). Resolve `active` from the version active at the op's anchored
// height (StateEngine.ActiveConsensusVersion(anchoredHeight)); below the line the
// legacy stake direction is preserved so a full reindex reproduces historical
// ledger state. The L1 vsc.unstake_hbd path was already correct and is unaffected.
func UnstakeHbdDirectionFixActive(active Version) bool {
	return Version0_4_0Active(active)
}

// V0_5_0 is the consensus version line at which the v0.5.0 consensus-delegation
// batch activates. Every consensus-affecting change in v0.5.0 keys off this single
// version so the network has ONE coordinated activation, driven by the election
// floor reaching 0.5.0.
var V0_5_0 = Version{Major: 0, Consensus: 5, NonConsensus: 0}

// Version0_5_0Active reports whether the v0.5.0 batch is in force given the
// chain-active consensus version. `active` is resolved by the caller from the
// on-chain election (deterministic, replay-correct). Below the line every v0.5.0
// rule is inert and behavior stays byte-identical to 0.4.0, so old and new
// binaries interoperate until the floor reaches 0.5.0.
func Version0_5_0Active(active Version) bool {
	return active.MeetsConsensusMin(V0_5_0)
}

// DelegatedStakeActive reports whether per-delegator consensus stake/unstake
// semantics are in force given the chain-active consensus version: consensus_stake
// records a per-edge delegation balance (asset "delegation", composite owner
// "from::to") in addition to the unchanged node hive_consensus credit, and
// consensus_unstake authorizes against the SIGNER's edge + debits the node bond,
// so a delegator can always reclaim their own delegated bond and the operator can
// never touch it. Resolve `active` from the version active at the op's block
// height (StateEngine.ActiveConsensusVersion(blockHeight), or the election the tx
// handler already read — see state_engine.DelegatedStakeActiveForElection); below
// the line the legacy hive_consensus-holder unstake path runs byte-identically so
// a full reindex reproduces historical ledger state.
func DelegatedStakeActive(active Version) bool {
	return Version0_5_0Active(active)
}

// V0_7_0 is the consensus version line at which the POA ADMISSION batch
// activates: the seat registry gate on candidacy, the vsc.admit_vote op, flat
// seat-weight, the churn cap, and the collateral exit-halt. Every
// consensus-affecting change in the batch keys off this one version so the
// network has ONE coordinated activation, driven by the election floor reaching
// 0.7.0.
//
// Why 0.7.0 and not 0.4.0: the version line is a FLEET-WIDE namespace, not a
// per-branch one. 0.4.0/0.5.0 are taken by the delegated-consensus-stake batch
// on origin/develop and 0.6.0 by the vault-protection batch on
// origin/feat/vault-protection. Reusing a taken line would mean that, after a
// merge, one floor rise silently activates two unrelated batches at once — the
// exact coordinated-activation property this mechanism exists to provide. 0.7.0
// is the first line free across all three branches (verified by grepping
// V0_[0-9]+_[0-9]+ on each).
var V0_7_0 = Version{Major: 0, Consensus: 7, NonConsensus: 0}

// Version0_7_0Active reports whether the POA admission batch is in force given
// the chain-active consensus version. `active` is resolved by the caller from
// on-chain state (deterministic, replay-correct). Below the line every POA rule
// is inert and behavior stays byte-identical, so old and new binaries
// interoperate until the floor reaches 0.7.0.
func Version0_7_0Active(active Version) bool {
	return active.MeetsConsensusMin(V0_7_0)
}

// PoaAdmissionOpsActive reports whether the POA admission op (vsc.admit_vote) is
// dispatched. Resolve `active` from the version active at the OP's block height
// (StateEngine.ActiveConsensusVersion(blockHeight)), exactly as
// GovernanceActionsActive does for the witness-vote governance trio it is
// modelled on; below the line the op is ignored on every node, so a full reindex
// reproduces historical state.
func PoaAdmissionOpsActive(active Version) bool {
	return Version0_7_0Active(active)
}

// PoaSeatGateActive reports whether election candidacy is restricted to ratified
// POA seats (an allowlist), rather than being open to any sufficiently staked
// witness.
//
// Resolve `active` from the PRIOR ratified election's version — NOT the version
// this election is about to adopt. Two reasons, both load-bearing: it keeps the
// gate out of the version-rise readiness loop (no circular dependency), and it
// gives the network one full epoch after the floor crosses 0.7.0 before the gate
// bites. That epoch of slack is not cosmetic — the structurally identical H-6
// strict-key admission gate starved the mainnet committee below the floor at
// epoch 1699 and halted elections; it is still disabled today (see
// WitnessKeyStrictActive above). A membership gate is the highest-consequence
// change shape in this codebase and is treated accordingly: this gate is also
// inert while the registry is empty, and it runs BEFORE the bond floor guard so
// it can never be the last membership-shrinking step.
func PoaSeatGateActive(active Version) bool {
	return Version0_7_0Active(active)
}

// PoaFlatWeightActive reports whether every ratified seat carries exactly
// params.PoaSeatWeight of election weight, instead of weight tracking the
// account's HIVE_CONSENSUS bond 1:1. Stake keeps its other roles (the MinStake
// eligibility floor, the bond-maturity window, the established-member grace, and
// being the slashable bond) — only its role as consensus WEIGHT is removed, so
// a 2/3 threshold means two-thirds of SEATS rather than two-thirds of stake.
//
// Resolve `active` from the prior ratified election's version, for the same
// determinism reason as PoaSeatGateActive: the weight map is an input to the
// election CID, so every signer regenerating the election must resolve the
// identical verdict or the CIDs diverge and BLS cannot aggregate.
func PoaFlatWeightActive(active Version) bool {
	return Version0_7_0Active(active)
}

// PoaChurnCapActive reports whether the per-election new-member churn cap is in
// force via the POA batch. The pre-existing cap (ConsensusParams
// MaxNewMembersPerElection) is gated on MaxNewMembersActivationHeight, which is
// 0 — inert — on every shipped network, so it is dead code today. Activating it
// off this version gate instead means no future height has to be pinned, which
// removes the documented mis-pin footgun (a bare cap value lets old-binary
// cap=0 and new-binary cap=N nodes compute different member sets for the same
// election). A pinned MaxNewMembersActivationHeight still wins where present.
//
// Resolve `active` from the prior ratified election's version.
func PoaChurnCapActive(active Version) bool {
	return Version0_7_0Active(active)
}

// V0_8_0 is the consensus version line at which the BTC vault-rotation-v2 batch
// activates.
//
// Why 0.8.0: the line is a fleet-wide namespace, not a per-branch one. 0.4.0 and
// 0.5.0 belong to the delegated-consensus-stake batch, 0.6.0 to
// feat/vault-protection, and 0.7.0 to the POA admission batch — so 0.8.0 is the
// first line free across every branch. Reusing a taken line would mean one floor
// rise silently activates two unrelated batches at once, which is exactly the
// coordinated-activation property this mechanism exists to provide.
//
// The ordering is deliberate and not merely numeric: POA (0.7.0) is the staged
// answer to seat-vs-stake weighting, and vault-rotation-v2 follows it.
var V0_8_0 = Version{Major: 0, Consensus: 8, NonConsensus: 0}

// VaultRotationV2Active reports whether the BTC vault-rotation-v2 batch is in
// force given the chain-active consensus version. Below the line every v2 rule is
// inert and behaviour stays byte-identical, so old and new binaries interoperate
// until the floor reaches 0.8.0.
//
// This replaces a BARE ACTIVATION HEIGHT as the coordination mechanism. A height
// pin carries the rolling-upgrade footgun this package exists to remove: every
// witness must be running a binary that carries the pinned height BEFORE the chain
// reaches it, or upgraded and not-yet-upgraded nodes compute different results
// across the gap. The version floor cannot rise until a stake-supermajority
// attests it is RUNNING the code, so a laggard simply fails to drag the floor up
// instead of silently diverging.
//
// Resolve `active` from the version active at the decision point's block height
// (StateEngine.ActiveConsensusVersion(blockHeight)) so a replay recomputes the
// identical verdict.
//
// The explicit ConsensusParams.VaultRotationV2ActivationHeight pin still wins
// where it is set, exactly as PoaChurnCapActive leaves MaxNewMembersActivationHeight
// authoritative. That is what keeps ephemeral networks working: a fresh-genesis
// devnet has no stored election yet, so ActiveConsensusVersion returns 0.0.0 and a
// floor-only gate would be inert at genesis — where the height pin is true from
// block 1. The pin is 0 (disabled) on every shipped network and must stay 0 on
// mainnet, where the attested floor is the only intended path.
func VaultRotationV2Active(active Version) bool {
	return Version0_8_0Active(active)
}

// Version0_8_0Active reports whether the 0.8.0 release batch is in force. Feature
// resolvers on this line delegate here, mirroring Version0_7_0Active, so the line
// is stated once and each call site still reads by FEATURE.
func Version0_8_0Active(active Version) bool {
	return active.MeetsConsensusMin(V0_8_0)
}

// ForcedFloorRespectsQuorumActive reports whether a FORCED version-floor advance
// (ConsensusParams.PinnedVersionFloor / a recovery vsc.propose_consensus_version)
// must still satisfy the H-3/C-2 outgoing-committee quorum guard.
//
// The override was written to bypass BOTH guards, and bypassing them is not the
// same kind of act. The stake-readiness guard measures whether enough of the NEW
// committee's stake has ANNOUNCED the target — a willingness question, and exactly
// the thing an operator should be able to overrule to drag a network past nodes
// that will not upgrade. The H-3/C-2 guard measures whether the OUTGOING committee
// still retains reshare quorum at the target, and that is not a willingness
// question: both signing and resharing are gated on this same floor, so advancing
// past the outgoing committee filters its share-holders below threshold and the
// BTC vault freezes. No later override recovers from that — the shares needed to
// reshare are exactly what the advance filtered out.
//
// So the override keeps its purpose (bypass readiness) and loses the part it could
// never undo. Overruling a guard you cannot recover from is not a recovery lever;
// it is the event you would need to recover FROM.
//
// Version-gated like every other fold here: resolveVersionFloor's output is part
// of the election, so changing which floor a forced proposal produces would alter
// historical elections on a reindex and diverge the CID. Below the line the
// original bypass-both behaviour runs byte-identically.
//
// Resolve `active` from the PRIOR ratified election's version, matching
// BlsWeightDedupActive at the same call site, so the gate stays out of the
// version-rise readiness loop.
func ForcedFloorRespectsQuorumActive(active Version) bool {
	return Version0_8_0Active(active)
}

// BlsWeightDedupActive reports whether committee weight folds collapse duplicate
// BLS keys to a single seat (B13).
//
// A committee holding the same key at two seats produces an aggregate that
// VERIFIES by construction — BlsCircuit walks the keyset by index while
// signatures are keyed by DID, so one honest signature is credited at both
// indices and the aggregate pairs correctly as 2S against 2P. The signature check
// therefore cannot catch it; only the weight fold can, and every fold must do it
// identically or they disagree about whether a block or commitment carries
// quorum.
//
// Version-gated because these folds are consensus accept/reject gates: the
// election-ratification and block-validation folds decide whether a historical
// block or election was VALID, so changing them ungated would flip past verdicts
// during a reindex and fork the chain. Below the line the old fold runs
// byte-identically.
//
// Deliberately NOT WitnessKeyStrictActive. That flag also excludes witnesses
// whose proof-of-possession fails, and enabling it once already starved the
// mainnet committee below the election floor and halted elections (epoch 1699).
// Reusing it would tie this weight fix to that liveness risk and let the PoP
// re-announcement campaign block a fund-safety fix; a separate line keeps the two
// rollouts independent.
//
// Resolve `active` from the PRIOR ratified election's version wherever the result
// feeds an election being built, so the gate stays out of the version-rise
// readiness loop.
func BlsWeightDedupActive(active Version) bool {
	return Version0_8_0Active(active)
}

// TssCommitmentBundleCapActive reports whether an oversized vsc.tss_commitment
// bundle is rejected outright (M-1).
//
// The ingest loop does a staleness check, a DB lookup, a CID hash, a BLS circuit
// deserialisation and a pairing verification PER ELEMENT, off an unauthenticated
// custom_json payload that carried no length check — so one cheap transaction
// could impose all of it on every node.
//
// Version-gated because dropping a transaction's commitments changes indexed
// state: an ungated flip would make a reindex of any historical oversized bundle
// diverge. It is named separately from BlsWeightDedupActive despite resolving to
// the same line, so each call site still reads by FEATURE rather than by batch.
func TssCommitmentBundleCapActive(active Version) bool {
	return Version0_8_0Active(active)
}

// PoaExitHaltActive reports whether the collateral exit-halt binds: a seat's
// consensus bond stays unwithdrawable until PoaExitHaltBlocks after it LEAVES
// the elected set. Resolve `active` from the version active at the height the
// halt is evaluated (StateEngine.ActiveConsensusVersion(height)) so a held or
// released payout recomputes identically on replay.
func PoaExitHaltActive(active Version) bool {
	return Version0_7_0Active(active)
}

// V0_9_0 is the version line of the POA fix batch: corrections to 0.7.0 rules
// found on the live testnet after 0.7.0 had already activated there.
//
// Why a NEW line and not a change to 0.7.0: the testnet has run 0.7.0 with the
// original rules since epoch 1261, so rewriting 0.7.0 would make a node
// replaying that history compute different balances than the chain it joins,
// and a fleet mid-upgrade would split. Below 0.9.0 every 0.7.0 rule keeps its
// original behaviour byte for byte. 0.8.0 is taken by the vault-rotation-v2
// batch; 0.9.0 is free on every branch (grepped V0_[0-9]+_0 across all 87).
// A network that has not reached 0.7.0 (mainnet) can raise its floor straight
// to 0.9.0 and activate both batches together.
var V0_9_0 = Version{Major: 0, Consensus: 9, NonConsensus: 0}

// Version0_9_0Active reports whether the POA fix batch is in force given the
// chain-active consensus version.
func Version0_9_0Active(active Version) bool {
	return active.MeetsConsensusMin(V0_9_0)
}

// PoaHaltOnBondedNodeActive reports whether the submission-time collateral
// exit-halt and retiring-member bond lock also test the account whose bond an
// unstake actually debits. Since the delegated-stake batch (0.5.0) that is the
// NODE (the unstake's `to`), not the signer: testing only the signer let a
// delegator (for example an operator's own alt) pull collateral out from under
// a halted seat (POA-5). The release-time holds are deliberately left alone: the
// bond leaves hive_consensus when the unstake is accepted and a slash only
// reaches hive_consensus, so holding a pending payout protects nothing and would
// only freeze a delegator's already-unbonded funds. Resolve `active` from the
// version active at the transaction's height, exactly like PoaExitHaltActive.
func PoaHaltOnBondedNodeActive(active Version) bool {
	return Version0_9_0Active(active)
}

// PoaAdmissionReopenActive reports whether an EXPIRED admission proposal
// re-opens as a fresh round on the next vote, instead of barring its
// (candidate, owner) pair forever. The proposal id is derived from the pair
// alone, deliberately, so votes converge on one proposal; without a way back
// from "expired", a candidate who missed the window could only ever be admitted
// under a different owner string, and the one-owner-one-seat check is exact on
// that string (POA-7). Resolve `active` from the version active at the VOTE's
// block height, like PoaAdmissionOpsActive.
func PoaAdmissionReopenActive(active Version) bool {
	return Version0_9_0Active(active)
}

// PoaElectorateDropsDepartedActive reports whether a seat stops voting on
// admissions once it has been out of every ratified election for a whole
// departure window (params EffectivePoaVoteDeparture, ten exit-halt windows).
// Below 0.9.0 every seat ever admitted votes forever, so after more than a
// third of seats leave the live set can never reach 2/3 again (POA-3). A seat
// that is only temporarily out of the committee keeps its vote for the window.
// Resolve `active` from the version active at the height the electorate is
// built.
func PoaElectorateDropsDepartedActive(active Version) bool {
	return Version0_9_0Active(active)
}

// PoaStarvationTopUpActive reports how the seat gate is decided. Below 0.9.0
// the gate is judged on the seats among the candidates before the stake and
// version filters: if too few, it is skipped for that epoch and every matured
// staker becomes a candidate at flat seat weight, limited only by the churn cap
// (POA-2); if enough, it applies, and a seat later lost to those filters can
// leave the committee under MinMembers, aborting the election on every retry
// (POA-9). At 0.9.0 the decision is taken after those filters, on the
// survivors: enough seats and the gate applies; too few and every seat is kept
// and only as many unseated candidates as it takes to reach MinMembers are
// admitted, members of the previous committee first, then by matured stake.
// The version-floor readiness ratio is computed over the seats whenever they
// can form the committee. Resolve `active` from the PRIOR ratified election's
// version, like PoaSeatGateActive: the member set is CID input, so every
// signer must reach the identical verdict.
func PoaStarvationTopUpActive(active Version) bool {
	return Version0_9_0Active(active)
}

// PoaBondLockedWhileShareFundedActive reports whether the POA-1 bond lock is in
// force. While any BTC vault generation is in a fund-holding status (Active,
// Retiring, Draining or Inactive, whatever its balance), an unstake is refused
// if the bonded account (the signer, or the node of a delegated unstake) is an
// electable witness, made a witness announcement within the exit-halt window,
// is in the election active at that height, or is a party of any keygen or
// reshare of such a generation. A reshare keeps the key, so every past
// committee's share still signs while the generation can hold funds. The lock
// ends only once those generations are rotated out and purged, which is
// owner-driven: if the vault owner never rotates, the lock never ends. Resolve
// `active` from the version active at the unstake's height.
func PoaBondLockedWhileShareFundedActive(active Version) bool {
	return Version0_9_0Active(active)
}

// TssPerAccusedBlameActive reports whether a failed reshare also produces one
// statement per accused party ("reshare_accuse"), each landing on its own 2/3
// BLS quorum, and whether landed statements leave the accused out of the next
// reshare of that key (POA-8). The existing blame commitment is unchanged.
// Resolve `active` from the version active at the session height.
func TssPerAccusedBlameActive(active Version) bool {
	return Version0_9_0Active(active)
}

// TssUnattributableCulpritsDroppedActive reports whether a tss-lib error that
// names a party other than the author of the bad data is recorded without that
// party (TSS-FRAME-1). Those checks compare a party's value against one ANOTHER
// party supplied (old party 0's SSID, a replaceable round-1 public key, the first
// copy of an h1/h2 value), so one lying party makes honest nodes agree on an
// honest culprit and the blame lands, feeding the per-key blame rule and the ban
// score. Below 0.9.0 the culprit is kept, byte for byte. Resolve `active` from
// the version active at the session height, like TssPerAccusedBlameActive: the
// culprit set is CID input, so every signer must decide the same way.
func TssUnattributableCulpritsDroppedActive(active Version) bool {
	return Version0_9_0Active(active)
}

// TssSessionShapeActive reports whether the TSS session-shape changes made after
// the 0.3.0 build are in force: the participant-set tag on reshare session ids
// (B9), the in-flight ceremony locks and reshare deferral (VR2-09), the
// four-reshares-per-rotate window, the keygen-retry blame window and the
// 50,000-row blame-window limit. Each one changes which sessions a node starts,
// what it names them or who it puts in them, so a node on the 0.3.0 build and an
// upgraded node form different sessions and every session they share fails;
// below 0.8.0 the failures land as blames and get the node that has not upgraded
// banned. Below the line an upgraded node starts, names and fills every session
// exactly as the 0.3.0 build does. The same line also holds the changes that alter
// when a node starts a session or whether it is counted ready for one: the batch
// pre-parameter pool and pooled reshare sets (TSS-BATCH-1, B1), the keygen
// readiness abort (VR2-08) and the election height readiness attestations are
// checked against (L2-2).
//
// Why the 0.7.0 line: testnet's floor is already 0.7.0 and its committee runs all
// of these, so they stay in force there unchanged, while mainnet (0.3.0) keeps the
// 0.3.0 shapes until its floor rises, which drops every member below the target
// first. Resolve `active` from the version active at the session height.
func TssSessionShapeActive(active Version) bool {
	return Version0_7_0Active(active)
}

// BtcKeysignHaltActive reports whether the BTC keysign halts are in force: the
// governance vsc.tss_halt op and the mirror of the BTC mapping contract's "th"
// theft flag, either of which makes a node skip issuing BTC vault keysigns. The
// 0.3.0 build has neither, so a halt set on an upgraded node would stop it signing
// while 0.3.0 members still sign; below the line an upgraded node ignores the op
// and does not read the flag. Same 0.7.0 line as TssSessionShapeActive: testnet's
// committee already runs both. Resolve `active` from the version active at the
// block being processed.
func BtcKeysignHaltActive(active Version) bool {
	return Version0_7_0Active(active)
}

// TssKeyLifecycleActive reports whether the key-lifecycle rules made after the
// 0.3.0 build are in force: a reshare extends an expiring key's expiry (BRK-8) and
// the deprecation clock stops while the chain is processing-suspended (BRK-5).
// Both change a key's stored status, which contracts read (tss key status, keysign
// refusal for a key that is not active), so a node on the 0.3.0 build and an
// upgraded node would hold different key state; below the line an upgraded node
// keeps the 0.3.0 rule. Same 0.7.0 line as TssSessionShapeActive, for the same
// reason: testnet's committee already runs both rules. Resolve `active` from the
// version active at the block being processed.
func TssKeyLifecycleActive(active Version) bool {
	return Version0_7_0Active(active)
}

// PoaBootstrapFromPriorCommitteeActive reports whether the one-time seat
// bootstrap seeds the registry from the committee that was in force BEFORE the
// transition, instead of from the transition election itself. The transition
// election is still built under the old rules (prior version below the POA
// line): no seat gate, no churn cap, and on mainnet no legacy new-member cap
// either. Seeding from it handed a permanent seat to any witness that staked and
// enabled just before the floor rose, and dropped any incumbent that had not
// upgraded in time, since the version-rise readiness filter leaves it out of the
// transition election and bootstrap never runs again. Resolve `active` from the
// version of the election being processed (the transition election), like the
// seat-maintenance path itself, so a network that bootstrapped at 0.7.0
// replays that bootstrap byte for byte.
func PoaBootstrapFromPriorCommitteeActive(active Version) bool {
	return Version0_9_0Active(active)
}

// PoaBootstrapProvesKeysActive reports whether the one-time seat bootstrap
// verifies each founding member's consensus-key and gateway-key proof of
// possession before writing its seat, and refuses to seed if fewer than
// MinMembers can prove both. Seats are permanent, so an unproven key must not be
// enshrined. Resolve `active` from the version of the election being processed,
// like PoaBootstrapFromPriorCommitteeActive: testnet bootstrapped at 0.7.0
// without this check, and its bootstrap must replay byte for byte.
func PoaBootstrapProvesKeysActive(active Version) bool {
	return Version0_9_0Active(active)
}

// PoaTransitionChurnCapActive reports whether the POA churn cap also applies to
// the transition election: the one whose prior version is below the POA line
// while the floor it adopts is at or above it. No seat exists yet when it is
// built, so the seat gate cannot filter it, and bootstrap seats only the
// committee before it. Without a cap, any number of witnesses that staked and
// announced just before the floor rose sit in it for one epoch, stake-weighted,
// and hold shares from that epoch's reshares. Resolve `active` from the floor the
// transition election adopts, the version bootstrap reads. A network already past
// its transition (testnet, at 0.7.0) never builds one again.
func PoaTransitionChurnCapActive(active Version) bool {
	return Version0_9_0Active(active)
}

// TssReshareKeepsThresholdActive reports whether a reshare is refused when its
// new party set would leave a key that fewer than a majority of the current
// committee can sign (threshold+1 <= electionSize/2). The new key's threshold follows
// the number of parties that actually take part, and parties are dropped for
// readiness, blame, bans and POA-8 accusations, all of which an attacker can
// push honest members into. Below 0.9.0 the only floor was the 2/3 BLS commit
// quorum, so a landed reshare among fewer parties permanently lowered how many
// shares it takes to sign that key. Resolve `active` from the version active at
// the session height, like TssPerAccusedBlameActive.
func TssReshareKeepsThresholdActive(active Version) bool {
	return Version0_9_0Active(active)
}

// TssBanYieldsToQuorumActive reports whether a banned member that is ready is
// let back into a reshare or signing session when the members left after bans,
// per-key blame and readiness are too few for the session to complete (signing:
// threshold+1 holders; reshare: threshold+1 old holders and enough new parties
// to land the commitment). The ban cap only guaranteed threshold+1 members after
// BANS; one more member not ready (offline, upgrading, short of pre-params)
// stalled every reshare until the ban aged out of the blame window, days later,
// even after the banned node was fixed (testnet, epochs 1297-1325). Banned
// members come back lowest blame score first, only as many as needed, and never
// one blamed on this key. Resolve `active` from the version active at the
// session height.
func TssBanYieldsToQuorumActive(active Version) bool {
	return Version0_9_0Active(active)
}

// GatewayEqualWeightsActive reports whether gateway keys whose election weights
// are all equal each get multisig weight 1, instead of an equal share of the
// 10000-unit budget. Under POA flat weight every seat has the same election
// weight, and 10000 does not divide evenly: at 18 keys ten get 556 and eight
// 555 (ties broken by account name), so whether 12 or 13 signers reach the 2/3
// threshold depends on which ones sign, and some six-key sets can block a
// rotation that the elections bar (12 of 18) would let through. Resolve
// `active` from the version of the election the rotation is built for, like
// GatewayDecentralizationActive: every cosigner must build the identical
// account_update.
func GatewayEqualWeightsActive(active Version) bool {
	return Version0_9_0Active(active)
}

// SettlementClosedSlotsActive reports whether pendulum reward reductions score only
// the L2 slots that had closed before each tick (state-processing tickSlotRange).
// Below it, the slot that ends at the tick was scored too, and its block does not
// exist yet when the settlement is composed at that height (ELECT-50). Resolve
// `active` at the tick height: the proposer, every signer and every re-deriving
// node read the same election there.
func SettlementClosedSlotsActive(active Version) bool {
	return Version0_9_0Active(active)
}

// V0_10_0 is the version line of the pre-mainnet fix batch. A new line rather
// than an addition to 0.9.0, because the testnet has run 0.9.0 since epoch 1358:
// changing what 0.9.0 computes would make a node replaying that history diverge
// from the chain it joins, and split a fleet mid-upgrade. Mainnet, still below
// 0.9.0, raises its floor straight to 0.10.0 and activates every batch together.
var V0_10_0 = Version{Major: 0, Consensus: 10, NonConsensus: 0}

// Version0_10_0Active reports whether the pre-mainnet fix batch is in force
// given the chain-active consensus version.
func Version0_10_0Active(active Version) bool {
	return active.MeetsConsensusMin(V0_10_0)
}

// Sp1WorkPricingActive reports whether sp1_verify_groth16 is charged by work
// (a base for the pairing checks plus a per-byte charge for the public inputs)
// instead of a flat cost that let a loop of verifications overrun a slot.
// Resolve `active` at the transaction's height.
func Sp1WorkPricingActive(active Version) bool {
	return Version0_10_0Active(active)
}

// ApplySkipsHandledTxActive reports whether block apply skips a listed
// transaction that an earlier block already handled, or one listed twice in the
// same block, instead of running its contract writes again. Resolve `active`
// at the block's height.
func ApplySkipsHandledTxActive(active Version) bool {
	return Version0_10_0Active(active)
}

// V0_11_0 is the version line of the key-custody batch: funds move only to a
// vault key the committee has already handed on once, and the holders of the
// active vault key can still sign and hand it on after leaving the election. A
// new line rather than an addition to 0.10.0, because the testnet already runs
// 0.10.0. Mainnet can raise its floor straight to 0.11.0.
var V0_11_0 = Version{Major: 0, Consensus: 11, NonConsensus: 0}

// Version0_11_0Active reports whether the key-custody batch is in force given
// the chain-active consensus version.
func Version0_11_0Active(active Version) bool {
	return active.MeetsConsensusMin(V0_11_0)
}

// V0_12_0 is the line after the key-custody batch. A new line rather than an
// addition to 0.11.0 because the testnet already runs 0.11.0: a behaviour tied to
// an active line would switch per node during a rolling upgrade. Binaries
// announce it from this batch on (version.go currentConsensus); every rule on it
// is inert until the chain floor reaches it.
var V0_12_0 = Version{Major: 0, Consensus: 12, NonConsensus: 0}

// Version0_12_0Active reports whether the 0.12.0 line is in force given the
// chain-active consensus version.
func Version0_12_0Active(active Version) bool {
	return active.MeetsConsensusMin(V0_12_0)
}

// TssAccuseYieldsToFloorActive reports whether a POA-8 accusation exclusion is
// dropped when it would leave the new committee below what the reshare needs
// (the commit quorum or the Item-4 threshold floor, whichever is higher), the
// same minimum banned members are let back in for (TssBanYieldsToQuorumActive).
// Without it a 4-member committee could not rotate a key for a whole blame window
// after one accusation (P8, testnet 2026-10-22): leaving the accused out made the
// floor refuse every attempt, and only a success would have cleared it.
func TssAccuseYieldsToFloorActive(active Version) bool {
	return Version0_12_0Active(active)
}

// TssAccuseStackActive reports whether POA-8 accusation exclusions stack within a
// key's rotation: up to two accused parties stay out of the retries instead of one,
// an accused party already off both lists (not ready, blamed, banned) takes no
// slot, and the selection stops where the next party would take either committee
// below its minimum. With one exclusion, two members that attest ready and then
// fail kept every attempt failing (the exclusion alternated between them); on
// mainnet (0.3 blames, epochs 1898-2203) 18 epochs had exactly two such members
// in a reshare the floor allows. The cost: a member that starves one honest party
// per attempt gets that party accused (never itself), so it can keep two honest
// parties out instead of one. Signers needed once it lets the key land: 10 of 16
// either way, 10 of 17 (11 before), 11 of 18 (12 before), 12 of 19 either way;
// never below the threshold floor. On the 0.12.0 line with the rest of the batch;
// the testnet already runs 0.12.0, so its nodes move to this build together
// (builds disagree whenever an accusation is live, not only with two).
func TssAccuseStackActive(active Version) bool {
	return Version0_12_0Active(active)
}

// TssKeyAllowlistActive reports whether tss.create_key is restricted to the
// contracts on the network's TSS key allowlist (KEY-SPAM-1 / 18j).
//
// Gated because it changes which transactions succeed: an un-gated rollout
// would have upgraded nodes rejecting a create_key that un-upgraded nodes
// accept, which forks.
//
// Pinned to 0.14.0, NOT the 0.13.0 EVM line it was first written against. The
// testnet has ACTIVATED 0.13 (epoch 1500, running develop head 3b4c95f6), so a
// rule newly added to that line is in force the instant one node takes the
// build while its peers have not. There is no coordination window left on 0.13,
// and that window is the whole reason this is version-gated. It stays paired
// with TssPerKeyFamilyBanActive on one line so a mixed fleet cannot disagree
// about one and not the other. Inert on mainnet (0.12) and on the testnet until
// the floor reaches 0.14.
func TssKeyAllowlistActive(active Version) bool {
	return Version0_14_0Active(active)
}

// TssPerKeyFamilyBanActive reports whether the TSS ban score is computed PER KEY
// FAMILY rather than across every key at once (18an).
//
// Without it, BlameScore sums the blames of every key in an epoch and the
// resulting ban excludes a witness from keygen, signing AND reshare of EVERY
// key. Once the EVM bridge holds keys, a witness with an EVM-only fault is
// blamed in every EVM session, can cross the ban threshold, and is then removed
// from the BTC vault's committee too -- though its BTC shares are perfectly
// good. The reverse holds as well.
//
// Gated because it changes a TSS party-list input: two nodes disagreeing about
// who is banned build different party lists and the session fails on an SSID
// mismatch.
//
// Pinned to 0.14.0, NOT the 0.13.0 EVM line it was first written against, and
// this is the sharper of the pair: unlike the key allowlist it has no config
// escape, so nothing makes it inert on a network whose floor is at or above its
// line. The testnet is AT 0.13 (epoch 1500, develop head 3b4c95f6), so on 0.13
// the first node to take this build would score bans per family while its peers
// still scored them globally -- exactly the SSID mismatch above. 0.14 restores
// the coordination window on both chains.
func TssPerKeyFamilyBanActive(active Version) bool {
	return Version0_14_0Active(active)
}

// PeerIdPoPActive reports whether a witness announcement that carries a peer_id
// must prove possession of that peer's libp2p key (lib/peerpop) to be stored (B1).
// Without it any account could announce another member's peer id and make TSS
// attribute that member's round messages to the wrong account. A new line, like
// every ingest change: below it a reindex stores exactly what it stored before.
func PeerIdPoPActive(active Version) bool {
	return Version0_12_0Active(active)
}

// HivePrefixRecipientActive reports whether a deposit memo "to=hive:<name>" is checked
// on the name alone and falls back to the sender as given (DEP-PREFIX-1). Before it a
// 12-16 character name failed the check and the deposit was credited to
// "hive:hive:<sender>", an account nobody controls. An ingest change, so a new line:
// below it a reindex credits exactly what it credited before. Resolve `active` at the
// deposit's block height.
func HivePrefixRecipientActive(active Version) bool {
	return Version0_12_0Active(active)
}

// PendingKeyReshareActive reports whether a PENDING BTC vault generation whose
// BRK-2 check-signature has verified is reshared before activation (VR2-12), so
// its first reshare lands while the old generation still serves withdrawals and
// migration can start right after activation. Below it a pending generation is
// never reshared (VR2-10). A new line: a node resharing the pending key while its
// peers skip it would time the session out and blame them. Resolve `active` at
// the reshare's block height.
func PendingKeyReshareActive(active Version) bool {
	return Version0_12_0Active(active)
}

// KeyResharedFlagActive reports whether TssGetKey appends a fifth field, "1"
// once the key's epoch has moved past the keygen that created it (it has been
// reshared at least once), else "0". The BTC vault contract refuses to start a
// migration into a key that has not. Resolve `active` at the transaction's
// height.
func KeyResharedFlagActive(active Version) bool {
	return Version0_11_0Active(active)
}

// ActiveKeyHoldersBoundActive reports whether the holders named by the newest
// keygen/reshare commitment of the ACTIVE BTC vault generation stay
// readiness/signing-eligible after leaving the election, as a retiring
// generation's committee already does (V-A), so the active key can still sign
// and be reshared to the members who replaced them. Their bond is already held
// by POA-1 (PoaBondLockedWhileShareFundedActive). The gossip receive path then
// also accepts a pending generation's keygen committee from outside the
// election (emitted since VR2-10, never accepted). Resolve `active` at the
// decision height.
func ActiveKeyHoldersBoundActive(active Version) bool {
	return Version0_11_0Active(active)
}

// V0_13_0 is the EVM bridge line: the key-custody rules extended to the EVM
// bridge's vault key (C1, C2) and the keygen-once rule (TSS-KG-1). A new line
// because the TSS-PARTY batch ships 0.12.0 first, without the EVM bridge; a
// behaviour tied to an active line would switch per node during a rolling
// upgrade. Binaries announce it from this batch on (version.go
// currentConsensus); every rule on it is inert until the chain floor reaches it.
var V0_13_0 = Version{Major: 0, Consensus: 13, NonConsensus: 0}

// Version0_13_0Active reports whether the 0.13.0 line is in force given the
// chain-active consensus version.
func Version0_13_0Active(active Version) bool {
	return active.MeetsConsensusMin(V0_13_0)
}

// EvmVaultCustodyActive reports whether the EVM bridge's vault key (the
// "primary" TSS key of each OracleParams.EvmBridgeContracts contract, from its
// EvmBridgeFromHeight) gets the
// key-custody rules of the active BTC vault key: the holders named by its
// newest keygen/reshare commitment stay readiness/signing-eligible after leaving
// the election (C1, as ActiveKeyHoldersBoundActive), and while the key exists
// those holders, the current committee and every electable or recently active
// witness cannot unstake their bond (C2, as POA-1). Resolve `active` at the
// decision height.
func EvmVaultCustodyActive(active Version) bool {
	return Version0_13_0Active(active)
}

// EvmVaultRotationActive (0.13.0, A01): the EVM bridge's vault rolls keys like
// the BTC vault. Each EVM bridge contract's vault registry ("v", the BTC layout,
// keys "primary"/"primaryv<N>") drives the same rules as the BTC registry: a
// superseded generation is not reshared and signs only sweeps that pay the
// active generation (output scoping), the parties of every keygen/reshare of a
// funded generation keep their bonds locked (POA-1), and a pending
// generation's check signature is enqueued and marked (BRK-2). Resolve `active`
// at the decision height.
func EvmVaultRotationActive(active Version) bool {
	return Version0_13_0Active(active)
}

// BtcSolvencyWatchActive (0.13.0, N4): witnesses check that every confirmed,
// unreserved UTXO the BTC mapping contract has registered is still unspent on
// their own bitcoind and vote "vsc.btc_solvency" when they see otherwise; 2/3
// of the election's weight voting insolvent at a checkpoint halts BTC vault
// keysigns (BtcSolvencyHalted) until 2/3 vote solvent, as THORChain's
// solvency checker halts a chain. Below the line the vote op is ignored and the
// flag is never set. Resolve `active` from the version active at the block
// being processed.
func BtcSolvencyWatchActive(active Version) bool {
	return Version0_13_0Active(active)
}

// StableSwapActive (0.13.0): a pool system-config lists in StablePools prices
// its swaps on the StableSwap invariant (two assets, Curve's integer form)
// instead of the constant product, with the slip fee measured on that curve.
// Every other pool is unchanged. Below the line a listed pool's swap is
// refused: its contract only accepts the stable curve. Resolve `active` at the
// swap's block.
func StableSwapActive(active Version) bool {
	return Version0_13_0Active(active)
}

// BigSwapAmountsActive (0.13.0): system.pendulum_apply_swap_fees reads the
// swap amounts and reserves as big integers and answers in them (SP-0d).
// Before it they had to fit int64, so a pool of an 18-decimal asset (ETH in
// wei) refused every swap once a reserve passed ~9.22 of it. The node-share
// HBD credit is still an int64 ledger amount. Resolve `active` at the swap's
// block.
func BigSwapAmountsActive(active Version) bool {
	return Version0_13_0Active(active)
}

// KeygenOnceActive (0.13.0): a keygen commitment for a key that an earlier
// keygen already activated is neither stored nor applied (TSS-KG-1), and a
// node signs and reshares with the share of the keygen the chain activated.
// Keygen re-runs while a key is still "created", so several keygens can
// succeed before the first commitment lands; storing the later rows let a
// later keygen's shares take over a key whose on-chain pubkey is the first's,
// which can then never sign. Resolve `active` at the commitment's block (A)
// and at the session height (B).
func KeygenOnceActive(active Version) bool {
	return Version0_13_0Active(active)
}

// (OneBlockPerSlotActive removed: re-applying a produce_block is consensus-safe
// without it. A same-CID re-post in a FRESH Hive envelope is in fact admitted by
// ValidateDetailed within the slot window - only a byte-identical Hive tx is
// dup-rejected by Hive, not a re-sign with a new expiration - but the
// re-application is harmless to durable state: ContractOutput.Ingest re-runs
// contractState.IngestOutput from the authoritative anchored output idempotently
// (same StateMerkle/results), ledger ops dedupe on their own ids, and the
// se.Flush() it triggers clears ONLY the block-producer assembly scratch
// (TempOutputs/ContractResults/TxOutput/TxOutIds, consumed solely by MakeOplog/
// MakeOutputs) - never durable contract/ledger/nonce state. A DIFFERENT block for
// the same slot is the equivocation path that already slashes. The only residual
// is a bounded slot-window liveness-griefing of a producer's in-flight scratch,
// never demonstrated to cost a slot; if a devnet A/B ever demonstrates it, re-add a
// 0.11-gated skip here keyed on the stored header's BlockContent (same CID) with a
// different Hive tx Id, so own-block restart-reprocess still runs.)

// V0_14_0 is the version line of THIS batch: the settlement-attestation fix
// (REWARD-ATTEST-1, SettlementAttestationQuorumActive), the TSS key allowlist
// (18j, TssKeyAllowlistActive) and the per-key-family ban score (18an,
// TssPerKeyFamilyBanActive).
//
// A new line rather than an addition to 0.13.0, and not because 0.13 *may* be
// adopted somewhere: the testnet is ALREADY RUNNING IT — epoch 1500, develop
// head 3b4c95f6, active_consensus_line 0.13. Amending a line a chain has
// activated makes a node replaying that history diverge from the chain it
// joins, and leaves a newly added rule with no rollout window at all: the first
// node to take the build enforces it while its peers do not. 0.13 is therefore
// frozen as the EVM bridge line exactly as the testnet has been running it, and
// everything this batch adds lands here instead. 18j and 18an were written
// against 0.13 before that activation and were moved here for the same reason.
//
// Mainnet, active on 0.12, raises its floor once and takes 0.13 and 0.14
// together. That bundling is not avoidable — floors are monotone and no unused
// line is left below 0.13 — but 0.13 is not unproven code: it has carried
// testnet chain history since epoch 1500. The 0.13 rules a mainnet rise would
// also switch on are BtcSolvencyWatchActive, StableSwapActive,
// BigSwapAmountsActive and KeygenOnceActive; the EVM-vault ones need
// OracleParams.EvmBridgeContracts and StableSwapActive needs a pool in
// StablePools, so those stay inert there.
//
// Binaries announce this line from this batch on (version.go currentConsensus);
// every rule on it is inert until the chain floor reaches it.
var V0_14_0 = Version{Major: 0, Consensus: 14, NonConsensus: 0}

// Version0_14_0Active reports whether the 0.14.0 line is in force given the
// chain-active consensus version.
func Version0_14_0Active(active Version) bool {
	return active.MeetsConsensusMin(V0_14_0)
}

// SettlementAttestationQuorumActive (0.14.0, REWARD-ATTEST-1) reports whether
// pendulum reward-attestation scoring skips a block whose recorded signers
// already met the bar the leader waits for (dids.LeaderSigsComplete: 90% of the
// folded committee weight, and more than 2/3 of the election weight).
//
// Below the line every committee member is expected to sign every block. The
// leader never waits for every member: on the 16-seat mainnet committee it
// stops at 14, so two seats are absent from every healthy block and which two
// is a matter of network latency. The result was live on mainnet — in epoch
// 2221 all 16 seats were docked, 3% to 66%, none of them at zero — so honest
// witnesses were paying for signatures nobody waited for. Above the line only a
// block broadcast BELOW the bar (the leader's collection window timed out)
// scores its absentees.
//
// Resolve `active` at the TICK height, the same height buildTickInputs resolves
// the committee at: the election proposer, every signer and every node
// re-deriving the settlement later read the same election and the same gate
// there, so the re-derived record byte-matches.
func SettlementAttestationQuorumActive(active Version) bool {
	return Version0_14_0Active(active)
}

// SelfInjectionTrustedSelfActive (0.14.0, SELF-INJECTION-1): after decoding any
// transaction/op, the engine rebuilds its TxSelf (TxId, BlockHeight, Index,
// RequiredAuths, ...) from the trusted block/envelope context, so an
// attacker-controlled payload "Self" key can no longer overwrite the
// Hive-enforced signer and spoof the auth check. Below the line the legacy
// decode is preserved verbatim (the payload "Self" is honored exactly as a
// pre-0.14 node did), so a replay of pre-activation history is byte-identical.
// Resolve `active` at the op's own block height.
func SelfInjectionTrustedSelfActive(active Version) bool {
	return Version0_14_0Active(active)
}

// V0_15_0 is the version line of what a contract call is charged: the storage
// write price (WriteIoPriceCutActive) and the charge of a call that runs out
// (RcChargeCappedAtLimitActive). A new line rather than an addition to 0.14.0,
// because mainnet has run 0.14.0 since epoch 2245: changing what 0.14.0 charges
// would make a node replaying that history charge a different RC than the chain
// did, and split a fleet mid-upgrade. The testnet, active on 0.13, raises its
// floor once and takes 0.14 and 0.15 together.
//
// Binaries announce this line from this batch on (version.go currentConsensus);
// the rules on it are inert until the chain floor reaches it.
var V0_15_0 = Version{Major: 0, Consensus: 15, NonConsensus: 0}

// Version0_15_0Active reports whether the 0.15.0 line is in force given the
// chain-active consensus version.
func Version0_15_0Active(active Version) bool {
	return active.MeetsConsensusMin(V0_15_0)
}

// WriteIoPriceCutActive (0.15.0) reports whether a contract's new stored bytes
// are charged the 0.15.0 price (params.WRITE_IO_GAS_RC_COST_V0_15) instead of
// the original 19 RC a byte.
//
// The price decides how much RC a call uses, and so whether it finishes inside
// its rc_limit and how much of the payer's RC is frozen afterwards: two nodes
// charging different prices end up with different results for the same call.
// Below the line every node charges the original price, so settled history
// re-executes unchanged. Resolve `active` at the transaction's own block
// height; the value is read through params.WriteIoGasRcCost.
func WriteIoPriceCutActive(active Version) bool {
	return Version0_15_0Active(active)
}

// RcChargeCappedAtLimitActive (0.15.0) reports whether a contract call is never
// charged more RC than it was given to spend: min(the payer's available RC,
// the call's rc_limit).
//
// A storage operation is charged after it ran, so the one that takes a call
// past its budget is billed in full. Below this line a call that ran out was
// charged that whole amount: with rc_limit 1,000, one 1 MB log cost the payer
// 1,000,036 RC. From 0.15.0 the charge stops at the budget, which is what
// rc_limit says it is. Below the line the old charge is
// kept, so settled history re-executes to the RC it froze. Resolve `active` at
// the transaction's own block height.
func RcChargeCappedAtLimitActive(active Version) bool {
	return Version0_15_0Active(active)
}

// V0_16_0 is the version line of the consensus bounds on what a block hands to
// other nodes and on what a failed or nested call can start: the slot object
// size bounds (SlotObjectSizeBoundActive), the wallet-transaction cap per block
// (BlockL2TxCapActive), a failed transaction publishing no results
// (FailedTxPublishesNoResultsActive) and the nested TSS key allowlist
// (TssKeyAllowlistNestedActive). A line of its own, after 0.15.0, so a network
// that already runs 0.15.0 switches these on at one agreed height when its
// floor reaches 0.16.0; a network below 0.15 raises its floor once and takes
// both lines together.
//
// Binaries announce this line from this batch on (version.go currentConsensus);
// the rules on it are inert until the chain floor reaches it.
var V0_16_0 = Version{Major: 0, Consensus: 16, NonConsensus: 0}

// Version0_16_0Active reports whether the 0.16.0 line is in force given the
// chain-active consensus version.
func Version0_16_0Active(active Version) bool {
	return active.MeetsConsensusMin(V0_16_0)
}

// SlotObjectSizeBoundActive (0.16.0) reports whether the objects a block hands
// to other nodes are kept well under the size a node can fetch from a peer in
// one message (go-libp2p's limit):
//   - a contract's output for a block (its calls' return values, error
//     messages and logs) at most params.MAX_CONTRACT_OUTPUT_BYTES: a call that
//     would take it over fails, and a failed call's error message is cut to
//     what still fits;
//   - the block's ledger record (oplog) at most params.MAX_BLOCK_OPLOG_BYTES;
//   - one stored contract value at most params.MAX_STATE_VALUE_BYTES and one
//     key at most params.MAX_STATE_KEY_BYTES (a full directory shard holds 256
//     keys).
//
// A node that did not build a block fetches these objects from its peers, so
// keeping each within the message limit keeps every node able to fetch it.
// Each bound changes which calls succeed, so it is consensus. Resolve `active`
// at the transaction's own block height.
func SlotObjectSizeBoundActive(active Version) bool {
	return Version0_16_0Active(active)
}

// BlockL2TxCapActive (0.16.0) caps the wallet (L2) transactions one block
// carries at params.MAX_BLOCK_L2_TXS: a producer takes no more, and a signer
// refuses a block with more. Each transaction adds a fixed entry to the block
// and to its ledger record, so the cap keeps those objects within the fetch
// limit. Resolve `active` at the block's slot height.
func BlockL2TxCapActive(active Version) bool {
	return Version0_16_0Active(active)
}

// FailedTxPublishesNoResultsActive (0.16.0) reports whether a transaction that
// fails publishes none of its calls' successful results, and whether applying
// a block starts no TSS operation from a failed result. The invariant: a
// reverted transaction's side effects (state, ledger, and the output its calls
// produced) are all dropped together, so none of them outlives the revert.
// Below the line the prior behaviour is kept, so settled history re-executes
// identically. Resolve `active` at the transaction's block height
// (ExecuteBatch) and at the block's height (ingesting its outputs).
func FailedTxPublishesNoResultsActive(active Version) bool {
	return Version0_16_0Active(active)
}

// TssKeyAllowlistNestedActive (0.16.0) reports whether a contract reached
// through contracts.call is held to the TSS key-creation allowlist of the
// transaction that called it, the same allowlist the top-level call is held
// to. Below this line the nested context carried no allowlist.
func TssKeyAllowlistNestedActive(active Version) bool {
	return Version0_16_0Active(active)
}

// V0_17_0 is the 0.17.0 consensus line (DEPOSIT-REFUND-1). Binaries announce it
// from the release that sets version.go currentConsensus to 17; every rule on it
// is inert until the chain floor reaches it.
var V0_17_0 = Version{Major: 0, Consensus: 17, NonConsensus: 0}

// Version0_17_0Active reports whether the 0.17.0 line is in force given the
// chain-active consensus version.
func Version0_17_0Active(active Version) bool {
	return active.MeetsConsensusMin(V0_17_0)
}

// FailedTxDepositRefundActive (0.17.0) reports whether a Hive transaction that
// deposits to the gateway and whose Magi operations fail sends the deposit back
// to the sender's Hive account (DEPOSIT-REFUND-1; THORChain refunds a failed
// inbound to its sender). Below the line the deposit stays credited on Magi,
// apart from the failed call, so settled history re-executes to the same
// balances. Resolve `active` at the deposit's block height.
func FailedTxDepositRefundActive(active Version) bool {
	return Version0_17_0Active(active)
}

// PullRequiresCallerActiveAuthActive (0.17.0, NEW-GW-3 POSTING-AUTH-DRAW)
// reports whether a contract may pull a user account's balance (hive.draw /
// transfer.allow intents) only when that account itself signed the
// transaction with ACTIVE authority. Below the line PullBalance asked only that
// SOME active signer be present, so a transaction carrying an unrelated active
// key plus the victim's POSTING authority, with the victim as caller, moved the
// victim's funds. Hive's own rule is that posting authority never moves funds,
// and Magi's native vsc.transfer already requires the debited account in
// required_auths. Pulls from a contract's own balance (nested calls, caller
// "contract:...") are unchanged. It changes which calls succeed, so it is
// consensus. Resolve `active` at the transaction's block height.
func PullRequiresCallerActiveAuthActive(active Version) bool {
	return Version0_17_0Active(active)
}

// TssHaltStrictActive (0.17.0, C-13 TSS-HALT-MISFIRE) reports whether a
// vsc.tss_halt op must state `active` explicitly and name a known keyId.
// Below the line an op that OMITTED `active` decoded as false and silently
// UNHALTED, and keyId was matched exactly and case-sensitively, so "EVM" fell
// through to the BTC branch: the emergency halt misfired in the emergency it
// exists for. From the line such an op is refused (no flag changes) and keyId
// is matched case-insensitively against "", "btc", "evm", "btc_solvency". It
// changes what an op does, so it is consensus. Resolve `active` at the op's
// block height.
func TssHaltStrictActive(active Version) bool {
	return Version0_17_0Active(active)
}

// ActionReportReplayGuardActive (0.17.0, REPORT-REPLAY-DOUBLE-CREDIT-1) reports
// whether settling a vsc.actions report ignores an action that is already
// complete and never re-writes a stake/unstake credit row that already exists.
// Below the line IndexActions re-wrote `<id>#out` with the NEW report's height
// whatever the action's status: a second report of the same id re-dated a row
// the incremental balance snapshot had already absorbed, so it counted twice
// (unbacked, withdrawable HBD; core-run-proven 0.15 + 0.16). THORChain marks an
// observed tx done and ignores every later observation of it. It changes what
// a report credits, so it is consensus. Resolve `active` at the report's block.
func ActionReportReplayGuardActive(active Version) bool {
	return Version0_17_0Active(active)
}

// ApplyCanonicalDedupActive (0.17.0, H7 TX-MALLEABILITY-1 / L2-DOUBLE-EXEC-1 /
// NONCE-EQUAL-DOUBLE-1) reports whether block apply runs a signed L2
// transaction at most once per block by its CONTENT: the in-block dedup key is
// the CID of the canonical re-encoding (the bytes the signature is verified
// over, OffchainTransaction.ToBlock), not the submitted CID, and a second
// transaction with the same signer set and nonce in one block is skipped. The
// decoder accepts non-canonical DAG-CBOR (a non-minimal integer, an
// indefinite-length map) that re-canonicalises to the signed body, so one
// signed transaction had several valid submitted CIDs and a rogue producer
// could list two of them to run the victim's operation twice. Honest producers
// never list either (they dedup by signer nonce), so this refuses nothing an
// honest block carries. It changes which listed transactions run, so it is
// consensus. Resolve `active` at the block's height.
func ApplyCanonicalDedupActive(active Version) bool {
	return Version0_17_0Active(active)
}

// NestedCallOverheadActive (0.17.0, EPHEM-SNAPSHOT-AMPLIFY-1 / H36) reports
// whether every contracts.call is charged params.NESTED_CALL_OVERHEAD_GAS on
// top of the callee's own gas. It changes what calls cost (and so which calls
// fit their rc_limit), so it is consensus. Resolve `active` at the
// transaction's block height.
func NestedCallOverheadActive(active Version) bool {
	return Version0_17_0Active(active)
}

// WithdrawHivePayableActive (0.17.0, NEW-GW-2 at admission) reports whether
// vsc.withdraw refuses, up front, a HIVE/HBD withdrawal Hive could never pay: a
// destination that fails hived's account-name rule, or a memo of 2048+ bytes or
// not valid UTF-8. Below the line such a withdrawal was accepted (Magi's
// HIVE_REGEX admits 2-character segments, and the memo was not checked), the
// user's balance was debited, and the gateway's whole payout batch failed on
// Hive. Refused here the user keeps the funds and gets an error. It changes
// which withdrawals succeed, so it is consensus. Resolve `active` at the
// withdrawal's block height.
func WithdrawHivePayableActive(active Version) bool {
	return Version0_17_0Active(active)
}

// WithdrawRefundActive (0.17.0, row 11 NEW-GW-2 funds + #329 C, owner 11-28:
// "never lost, never stuck") reports whether a withdrawal the gateway can never
// pay on Hive (no such account, a destination that is not a Hive account, an
// amount it cannot format) is REFUNDED to its sender's Magi balance. The
// gateway lists it under refunded_ops in the vsc.actions header and every node
// credits it back when it ingests that header. Below the line it was settled as
// paid with no transfer (its amount stayed in the gateway wallet) or, under
// GatewaySettlementParityHeight, left pending for ever. It changes the header
// and the ledger, so it is consensus: the gateway resolves it from the election
// at the batch height, the ingest at the header's block height.
func WithdrawRefundActive(active Version) bool {
	return Version0_17_0Active(active)
}

// DelegatedUnstakeHoldActive (0.17.0, SC-09 / DELEG-HOLD-1) reports whether a
// consensus_unstake payout's release-time holds (the bond-locked retiring
// member hold and the POA exit-halt) apply to the BONDED NODE of a
// delegated-era record. Delegated-era unstake records (0.5.0 on, every
// unstake on mainnet today, self-unstakes included) carry Params {epoch,
// node} and no "from", and the holds read only "from", so at release time
// nothing was ever held: the request-time refusal alone (POA-5) could be
// beaten by unstaking while comfortably seated, the ordering the hold exists
// to close. It changes which payouts are released at a slot, so it is
// consensus; resolve `active` at the slot's end height.
func DelegatedUnstakeHoldActive(active Version) bool {
	return Version0_17_0Active(active)
}

// StateKeySlashRefusedActive (0.17.0, NESTED-KEY-1) reports whether a contract
// state write whose key contains "/" is refused. Such a key is stored as a
// nested directory, and the state loader recognises a subdirectory only by the
// protobuf codec while directory nodes are dag-pb, so after one slot every
// nested key read as missing and the next write under the prefix dropped the
// rest of it: silent state loss. No deployed contract in the repos writes such
// a key. It changes which writes succeed, so it is consensus.
func StateKeySlashRefusedActive(active Version) bool {
	return Version0_17_0Active(active)
}

// TssContentSessionIdsActive (0.17.0, TSS-SESSION-IDX-SHIFT-1) reports whether
// a TSS session is named by its CONTENT instead of its position in this node's
// action list: sign-{bh}-m{sha256(msg)[:8] hex}-{keyId}, keygen-{bh}-{keyId},
// reshare-{bh}-{keyId}, with identical actions in one tick run once. The list
// is built per node and some entries are node-local skips (a FindKey read
// error, a deferred reshare, the local queue), so one skip shifted the
// position-based id of every LATER action on that node: those sessions
// mismatched their peers', timed out, and WaitingFor blamed an honest node
// (devnet-proven 11-25). The session id is also the tss-lib SessionNonce
// (applySessionNonce -> SSID) and is inside every commitment's CID, so every
// node must switch at one height. Resolve `active` from the version active at
// the session height (TssMinimumConsensusVersion(bh)).
func TssContentSessionIdsActive(active Version) bool {
	return Version0_17_0Active(active)
}

// IntentLimitsStrictActive (0.17.0, INTENT-LIMIT-SCALE-1 / -OVERFLOW-UNLIMITED-1)
// reports whether a transfer.allow limit for hive/hbd is read at the asset's own
// 3 decimals (more fractional digits, or a `decimals` arg other than 3, allows
// nothing) and an unparseable or overflowing limit allows nothing. Below the
// line "10.0000" HBD allowed 100 HBD and an int64 overflow allowed everything.
// It changes which pulls succeed, so it is consensus.
func IntentLimitsStrictActive(active Version) bool {
	return Version0_17_0Active(active)
}

// StakeSystemDestinationRefusedActive (0.17.0, FR-SYNC-SKEW-1) reports whether
// vsc.stake_hbd / vsc.unstake_hbd refuse a system: destination, as transfers
// always have. Below the line anyone could stake 0.001 HBD to
// system:fr_balance and keep the gateway's reserve rebalance from running.
// It changes which transactions succeed, so it is consensus.
func StakeSystemDestinationRefusedActive(active Version) bool {
	return Version0_17_0Active(active)
}

// DepositBehindOp0Active (0.17.0, H17 DEPOSIT-OP0-SKIP-1) reports whether a
// gateway transfer at op 1 or later of a Hive transaction whose op 0 is an
// account_update or a contract create / update is processed as an ordinary
// deposit (the op-0 branch skipped the whole transaction, so it was credited
// to nobody; an underpaid or HIVE contract fee the same). It changes ledger
// state, so it is consensus.
func DepositBehindOp0Active(active Version) bool {
	return Version0_17_0Active(active)
}

// V0_18_0 is the 0.18.0 consensus line (RC-TREADMILL-1): what an account is
// charged for a transaction it cannot pay for. Binaries announce it from the
// release that sets version.go currentConsensus to 18; the rule on it is inert
// until the chain floor reaches it.
//
// A new line rather than an addition to 0.15.0 — the other line about what a
// call is charged — because 0.15.0 is the batch mainnet raises its floor to
// next, and amending a line a fleet is about to activate gives the rule no
// rollout window. Not 0.17.0 either: that line is DEPOSIT-REFUND-1, and one
// floor rise should not activate an unrelated rule nobody tested alongside it.
// 0.16.0 is left as the 0.17.0 batch left it, unclaimed here, in case a branch
// in flight is holding it.
var V0_18_0 = Version{Major: 0, Consensus: 18, NonConsensus: 0}

// Version0_18_0Active reports whether the 0.18.0 line is in force given the
// chain-active consensus version.
func Version0_18_0Active(active Version) bool {
	return active.MeetsConsensusMin(V0_18_0)
}

// UnaffordableRcNotChargedActive (0.18.0, RC-TREADMILL-1) reports whether an
// account is charged only RC it actually has, and whether a slot that charged
// it nothing leaves its RC record alone.
//
// Every failure path charges a flat RC — 100 for a call the engine refused, 50
// for a transaction it could not decode — without asking whether the payer can
// pay it. UpdateRcMap then clamps the stored frozen total to the payer's
// ceiling (balance + the free allowance) and re-stamps it at the closing slot,
// which re-anchors the RC_RETURN_PERIOD schedule for the whole total. For a
// Hive account with no HBD the ceiling is the 10,000 free allowance alone, so a
// few calls pin the total at it; from then on the account is charged RC it does
// not have, and the re-anchor restarts its return. 10,000 RC returns at 0.069
// RC a block, which CalculateFrozenBal's truncating divide drops to zero
// whenever the next re-anchor lands under 15 blocks later: the account never
// regains a single RC for as long as it keeps trying, and a retry every hour is
// enough to hold it there for ever.
//
// Skipping the part of a charge the payer cannot cover costs nothing in
// deterrence: it is the part the clamp already threw away. What changes is that
// an account with nothing left is no longer written at all, so the return it has
// already earned survives and its RC comes back on schedule.
//
// Below the line the flat charge is added verbatim, so settled history
// re-executes to the RC it froze. Resolve `active` at the transaction's own
// block height (the closing slot's, for a charge with no transaction height of
// its own).
func UnaffordableRcNotChargedActive(active Version) bool {
	return Version0_18_0Active(active)
}

// SlotAwareRcGateActive (0.18.0, RC-SLOT-GATE-1) reports whether the RC a slot
// has already charged an account counts against what the next transaction of
// that slot may spend.
//
// A transaction's RC is charged into the engine's in-memory RC map and only
// folded into the payer's RC record when the slot closes, so the gate in front
// of a contract call — rcSession.CanConsume, which reads the committed record
// and the slot's ledger — cannot see it. Every transaction of a slot is
// therefore handed the payer's full RC as its gas budget: an account with
// 10,000 RC can buy ten times that in execution by splitting its calls across
// the ten blocks of one slot. The clamp in UpdateRcMap takes the account's
// whole RC at the end of it, once, however many budgets were handed out. From
// 0.18.0, where an unaffordable charge is skipped entirely
// (UnaffordableRcNotChargedActive), it would get the extra calls for nothing at
// all, so the two rules belong on one line.
//
// Below the line the budget is computed from the committed record alone, so
// settled history re-executes with the gas it was given. Resolve `active` at
// the transaction's own block height.
func SlotAwareRcGateActive(active Version) bool {
	return Version0_18_0Active(active)
}

// OpsGatedOnRcActive (0.18.0, RC-UNGATED-OPS-1) reports whether an operation
// other than a contract call is refused when its payer cannot pay for it.
//
// A contract call is gated: without the 100 RC minimum the engine refuses it
// before running any code. A transfer, withdraw, stake or unstake is not. Each
// one charges a fixed RC when it is done — 100 or 200 — and nothing asks first
// whether the payer has it, so an account with no RC left keeps transferring:
// the charge lands on a total the clamp has already pinned at the account's
// ceiling, where it changes nothing. RC is the only thing rationing these
// operations, and it was rationing nothing.
//
// From 0.18.0 an operation whose payer cannot cover its success-path cost fails
// before it runs, and is charged nothing for the refusal (a charge for a
// refusal is what RC-TREADMILL-1 is about). Deposits are never gated: a deposit
// is money arriving, it is credited when the block is read, and it is the thing
// that gives an account RC in the first place.
//
// Below the line the operation runs unpriced, as it always did, so settled
// history re-executes to the same balances. Resolve `active` at the operation's
// own block height.
func OpsGatedOnRcActive(active Version) bool {
	return Version0_18_0Active(active)
}

// FrozenRcCappedAtCeilingActive (0.18.0, RC-CEILING-OVERHANG-1) reports whether
// an account's frozen RC is capped at what the account can owe before the
// return is applied to it.
//
// Frozen RC is stored as one absolute amount at one height, while the most an
// account can owe — its ceiling — is derived from its HBD balance plus the free
// allowance. The stored amount is clamped against that ceiling only when it is
// written, by a slot the account was charged in. An account that moves its HBD
// out afterwards is left owing far more than its new ceiling, and because the
// return is `stored amount * elapsed / RC_RETURN_PERIOD`, nothing at all
// becomes available until that whole stored total has decayed back under the
// ceiling: for an account that had spent a large balance's worth of RC, close
// to the full five days. It cannot be re-clamped out of that state either,
// because the clamp runs only for an account a slot charged, and a charge needs
// RC it no longer has.
//
// From 0.18.0 the stored amount is capped at the ceiling and the return is
// applied to the capped figure, so the account owes at most what it could owe
// and its RC comes back in proportion: an account left holding only the free
// allowance recovers at the free tier's rate instead of not at all.
//
// The cap is a view of the record, not a rewrite of it, so a balance that comes
// back brings its RC obligation back with it on the same schedule it would have
// had — there is nothing to gain by moving a balance out and back.
//
// Below the line the return is applied to the stored amount as it always was,
// so settled history re-executes to the same budgets. Resolve `active` at the
// height the RC is being read for.
func FrozenRcCappedAtCeilingActive(active Version) bool {
	return Version0_18_0Active(active)
}

// V0_19_0 is the 0.19.0 consensus line (row 5c, NATIVE-P2P-KEYSHARE-REACH-1):
// the wasm admission guard. Binaries announce it from the release that sets
// version.go currentConsensus to 19; the rule on it is inert until the chain
// floor reaches it.
var V0_19_0 = Version{Major: 0, Consensus: 19, NonConsensus: 0}

// Version0_19_0Active reports whether the 0.19.0 line is in force given the
// chain-active consensus version.
func Version0_19_0Active(active Version) bool {
	return active.MeetsConsensusMin(V0_19_0)
}

// WasmAdmissionGuardActive (0.19.0, row 5c) reports whether a contract module
// must pass modules/wasm/guard before WasmEdge loads it: a call, a nested
// contracts.call and a dry run all run the check, so a module the guard
// refuses fails every call with WASM_GUARD_REFUSED and a fixed reason instead
// of reaching the C++ loader. Every module live or queued on mainnet at 11-30
// (95 codes) is admitted. Below the line nothing is checked, so settled
// history re-executes unchanged.
func WasmAdmissionGuardActive(active Version) bool {
	return Version0_19_0Active(active)
}

// TxComputeBudgetActive (0.19.0, row 4 COMPUTE-SLOT-OVERRUN-1) reports whether
// a contract call and every contract it reaches through contracts.call share
// one instruction budget, params.MAX_TX_INSTR_COST. A nested call gets what is
// left of its caller's budget and what it used comes off the caller's, the
// way gas already flows. Before the line each VM was bounded only by the gas
// the payer's RC bought, so a loop of nested calls multiplied a call's node
// time. Exceeding the budget stops the call with GAS_LIMIT_HIT, as running out
// of gas does.
func TxComputeBudgetActive(active Version) bool {
	return Version0_19_0Active(active)
}

// ContractCodeBoundToProofActive (0.19.0, CONTRACT-CODE-UNBOUND-HALT-1) reports
// whether vsc.create_contract and a code-changing vsc.update_contract must name
// the storage proof's own CID as their code. Before, the proof was verified but
// never compared with the code, so a contract could point at code nobody holds,
// and its first call left every node waiting for that code with no deadline.
func ContractCodeBoundToProofActive(active Version) bool {
	return Version0_19_0Active(active)
}

// V0_20_0 is the 0.20.0 consensus line: the audit fixes that follow 0.19.0
// (ephem pricing, the hbd_savings intent parse and the batch after them). A new
// line rather than more rules on 0.19.0 because 0.19.0 is already active on
// testnet: a rule added to an active line takes effect the moment one node runs
// the new binary, so a rolling update would split the chain. Binaries announce
// it from the release that sets version.go currentConsensus to 20; every rule on
// it is inert until the chain floor reaches it. A network still below 0.19.0
// (mainnet) raises its floor straight to 0.20.0 and gets both lines at once.
var V0_20_0 = Version{Major: 0, Consensus: 20, NonConsensus: 0}

// Version0_20_0Active reports whether the 0.20.0 line is in force given the
// chain-active consensus version.
func Version0_20_0Active(active Version) bool {
	return active.MeetsConsensusMin(V0_20_0)
}

// EphemCallPricedActive (0.20.0, EPHEM-CALL-UNDERPRICED-1) reports whether
// every ephem_db host call is charged params.EPHEM_CALL_BASE_GAS on top of its
// per-byte cost. Below it a call with a short key cost almost nothing, so a
// loop of them bought more node time per RC than plain instructions.
func EphemCallPricedActive(active Version) bool {
	return Version0_20_0Active(active)
}

// SavingsIntentLimitsStrictActive (0.20.0, SAVINGS-INTENT-LIMIT-SCALE-1)
// reports whether a transfer.allow limit on hbd_savings is read with the same
// strict parse 0.17.0 gave hive and hbd (IntentLimitsStrictActive). hbd_savings
// is pullable too (ledger-system transferableAssetTypes), but its limit kept the
// old parse: "10.0000" allowed 100, decimals=6 allowed 1000x, and a limit that
// overflowed allowed everything.
func SavingsIntentLimitsStrictActive(active Version) bool {
	return Version0_20_0Active(active)
}

// PendulumAprWithheldActive (0.20.0, PENDULUM-WARMUP-APR-DIVERGE-1) reports
// whether the two HBD APR keys a contract reads (pendulum.hbd_interest_rate_bps
// and _ok) read 0 / false on every node. The tracker learns a witness's APR only
// when that witness publishes properties and keeps it for the node's uptime, so
// a node restarted since the last publish reads nothing while a long-running
// node reads the rate: a contract that read the key got different outputs on
// the two sides and the block was refused. No contract reads the keys (none of
// the 95 mainnet codes, 12-03), and every mainnet node reads 0 / false today, so
// nobody is worse off. A persisted, block-processed APR record can bring the
// rate back when a contract needs it.
func PendulumAprWithheldActive(active Version) bool {
	return Version0_20_0Active(active)
}

// GatewayDustLastActive (0.20.0, GATEWAY-DUST-STARVE-1) reports whether the
// gateway's payout batch takes every pending action that is not a Hive
// withdrawal below ledger GatewayDustBelow first, and the dust only in what is
// left of the batch. The batch is the oldest 100 pending actions, so 5,000
// withdrawals of 0.001 (RC only, the HBD comes back to their sender) put every
// Hive payout about 50 minutes behind. Nothing is refused: dust is still paid
// when there is room. It changes which actions a batch carries, so resolve
// `active` from the election in force at the batch height.
func GatewayDustLastActive(active Version) bool {
	return Version0_20_0Active(active)
}

// SlotCallBudgetActive (0.20.0, COMPUTE-PER-BLOCK-UNBOUNDED-1) reports whether
// a slot's user contract calls share params.MAX_SLOT_CALL_RC: once the slot's
// calls have used it, later calls in that slot fail before they run and are
// charged the 100 RC minimum of a call that fails before it runs. Calls signed
// by an oracle DID are neither counted nor refused. Resolve `active` from the
// call's block height.
func SlotCallBudgetActive(active Version) bool {
	return Version0_20_0Active(active)
}

// TxSelfCopyActive (0.20.0) reports whether ToTransaction gives the ops their
// own copy of the transaction's TxSelf slices instead of the header's. Resolve
// `active` from the height the transaction is anchored at.
func TxSelfCopyActive(active Version) bool {
	return Version0_20_0Active(active)
}

// V0_21_0 is the 0.21.0 consensus line: self-listing. A contract can read who
// owns another contract and which builds it ever ran (ContractInfoActive), and
// a pool may charge the swap fee because of the build it runs, not only because
// its id is listed (PoolBuildGateActive). A line of its own because 0.20.0 is
// already active on mainnet.
//
// Binaries announce this line from this batch on (version.go currentConsensus);
// every rule on it is inert until the chain floor reaches it.
var V0_21_0 = Version{Major: 0, Consensus: 21, NonConsensus: 0}

// Version0_21_0Active reports whether the 0.21.0 line is in force given the
// chain-active consensus version.
func Version0_21_0Active(active Version) bool {
	return active.MeetsConsensusMin(V0_21_0)
}

// ContractInfoActive (0.21.0) reports whether contracts may call the host
// function contracts.info. Below the line the function is not registered in the
// VM at all, so a module that imports it fails to instantiate with the same
// error text and gas as on a binary that has never heard of it; registering it
// early would let upgraded nodes run a contract the others refuse. Resolve
// `active` at the transaction's block height.
func ContractInfoActive(active Version) bool {
	return Version0_21_0Active(active)
}

// PoolBuildGateActive (0.21.0) reports whether a contract may call
// system.pendulum_apply_swap_fees because the build it runs is on the network's
// approved pool build list (system-config PendulumPoolBuildsAt). Below the line
// only the pool id list opens that call. It changes which swaps succeed, so it
// is consensus. The collateral list, whose reserves enter the pendulum
// geometry, is not affected. Resolve `active` at the transaction's block height.
func PoolBuildGateActive(active Version) bool {
	return Version0_21_0Active(active)
}

// ContractFeeToMagiDaoActive (0.21.0) reports whether the 10 HBD fee of a new
// contract or of a code update is credited to magi.dao. Below the line it goes
// to vsc.dao, which owned the DAO's contracts until 24.12.2026. It changes
// ledger rows, so it is consensus. Resolve `active` at the block height of the
// transaction.
func ContractFeeToMagiDaoActive(active Version) bool {
	return Version0_21_0Active(active)
}

// V0_22_0: only a member of the committee may post its election result and its
// key commitments, and an election lists its members' secp256k1 keys.
var V0_22_0 = Version{Major: 0, Consensus: 22, NonConsensus: 0}

// Version0_22_0Active reports whether the 0.22.0 line is in force given the
// chain-active consensus version.
func Version0_22_0Active(active Version) bool {
	return active.MeetsConsensusMin(V0_22_0)
}

// CommitteePosterActive (0.22.0) reports whether vsc.election_result and
// vsc.tss_commitment are posted by a member of the signing committee.
func CommitteePosterActive(active Version) bool {
	return Version0_22_0Active(active)
}

// ElectionVoteKeysActive (0.22.0) reports whether an election lists each member's
// gateway key (secp256k1). The votes of a committee that is listed with them count
// only when signed with that key next to the BLS key (dids.VerifyVote). Resolve
// `active` from the version of the electing committee: every node that signs or
// checks such a vote then runs 0.22.0. The committee that activates 0.22.0 was
// elected without them and still votes with BLS alone.
func ElectionVoteKeysActive(active Version) bool {
	return Version0_22_0Active(active)
}
