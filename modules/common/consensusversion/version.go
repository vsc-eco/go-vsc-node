// Package consensusversion defines the triple consensus version major.consensus.non_consensus.
package consensusversion

import (
	"fmt"
	"strconv"
)

// Canonical consensus version of THIS source tree, in the major.consensus.non_consensus
// model. These are the single source of truth for both the on-chain witness announcement
// and TSS gossip readiness.
//
// SOURCE CONSTANTS ON PURPOSE — the version is a property of the code, not of the build
// environment. It is deliberately NOT injected via -ldflags, so every build of this
// source advertises the same triple and the advertised version always equals the version
// the binary actually implements; a build cannot accidentally (or maliciously) claim a
// version it does not run. Bump these in the SAME commit that changes consensus behavior.
//
// Coordination is on Major.Consensus only (the election floor / ConsensusParams);
// NonConsensus is informational and not coordinated.
//
// History:
//   - 0.0.0 — pre-versioning. Binaries without version support announce this implicitly;
//     while the election floor is 0.0, 0.0.0 and newer interoperate.
//   - 0.1.0 — pendulum settlement rollout. The Consensus 0→1 bump is what lets the floor
//     rise to exclude pre-pendulum (0.0.0) nodes from the committee and TSS once a
//     vsc.propose_consensus_version activates (see docs/consensus-upgrades.md).
//   - 0.2.0 — the Consensus 1→2 bump gates TWO independent consensus changes, both
//     activated together when the election floor reaches 0.2.0:
//     (a) try/catch inter-contract calls (ICCallOptions.Try): a caught revert returns a
//     structured outcome + rolls back to a savepoint instead of trapping. Until the
//     floor reaches 0.2.0 the Try flag is IGNORED and a reverting callee traps as
//     before. See TryCatchICCVersion.
//     (b) pendulum LP minimum-floor (B12): the swap-fee split caps the node fraction at
//     BpsScale − MinFractionBps (including on the under-secured cliff), so liquidity
//     providers always retain a minimum share of every pot. Gated on this line via
//     pendulum.LPFloorActivation.
//     Until 0.2.0 is chain-active both behaviors are inert and splits/call semantics stay
//     byte-identical to 0.1.0, so old and new binaries interoperate until activation.
//   - 0.3.0 — the Consensus 2→3 bump gates the witness-vote GOVERNANCE batch, all
//     activated together when the election floor reaches 0.3.0 (consensusversion.V0_3_0):
//     (a) the vsc.slash_restore / vsc.reserve_payout / vsc.reserve_vote ops
//     (GovernanceActionsActive) — below the line the ops are inert on every node;
//     (b) the extended 7-day safety-slash pending window (SafetySlashBurnDelay7dActive),
//     which backs (a) by giving witnesses time to gather a slash_restore quorum before
//     the residual matures. Until 0.3.0 is chain-active the ops are ignored and the
//     pending window stays 3 days, so old and new binaries interoperate until activation.
//   - 0.4.0 — the Consensus 3→4 bump gates a safety/correctness batch, all activated
//     together when the election floor reaches 0.4.0 (consensusversion.V0_4_0):
//     (a) GV4-3 sub-MinMembers election reject (MinMembersGuardActive) — the state
//     engine rejects an incoming election whose new committee is below MinMembers
//     before persisting it, so a degenerate (e.g. empty) committee can never drive
//     consensus.GenerateSchedule into a divide-by-zero chain halt; below the line the
//     reject is inert so replay of pre-activation history is byte-identical;
//     (b) F14 offchain unstake_hbd direction fix (UnstakeHbdDirectionFixActive) — an
//     offchain unstake_hbd builds TxUnstakeHbd (releases stake) instead of TxStakeHbd
//     (the 0.3.0 behavior that wrongly STAKED); below the line the legacy stake
//     direction is preserved so old and new binaries interoperate until activation.
//   - 0.5.0 — the Consensus 4→5 bump gates the consensus DELEGATION batch, all activated
//     together when the election floor reaches 0.5.0 (consensusversion.V0_5_0):
//     (a) per-delegator consensus stake/unstake (DelegatedStakeActive) — a per-edge
//     delegation balance (asset "delegation", composite owner "from::to") records who
//     staked onto which node, so a delegator (not the node operator) can always
//     reclaim their own delegated bond and the operator can never touch it; a slash on
//     the node is shared pro-rata across its delegators (released = gross × bond/total,
//     against the slash-immune per-node gross total), and a one-time backfill
//     reconstructs edges from historical stake records so pre-activation stakes become
//     reclaimable;
//     (b) delegator pendulum rewards — a share-mode node's pendulum reward is split
//     pro-rata to its delegators inside the attested, BLS-signed settlement record
//     (per-delegator entries sum to the node's unchanged amount, rounding remainder to
//     the operator), so payouts come from the signed record;
//     (c) operator opt-in delegation modes (deactivated|share|custom, published in the
//     node announcement) — third-party delegation (from != to) is rejected unless the
//     node opted in; self-stake and unstaking an existing delegation are never gated.
//     The node's aggregate hive_consensus still feeds election weight + pendulum bond
//     unchanged. Below the line all three behaviors are inert and the legacy
//     hive_consensus-holder paths run byte-identically, so old and new binaries
//     interoperate until activation.
//   - 0.7.0 — the Consensus 5→7 bump gates the POA ADMISSION batch, all activated
//     together when the election floor reaches 0.7.0 (consensusversion.V0_7_0): the
//     seat-registry gate on candidacy, vsc.admit_vote, flat seat-weight, the churn
//     cap, and the collateral exit-halt. Skipping 0.6.0 is deliberate: that line is
//     reserved for feat/vault-protection's batch, so 0.7.0 is the first line free
//     across every branch (see feature_gates.go V0_7_0). Reusing a taken line would
//     mean one floor rise silently activates two unrelated batches at once — the
//     exact coordinated-activation property this mechanism exists to provide.
//     Until 0.7.0 is chain-active every POA rule is inert and behaviour stays
//     byte-identical, so old and new binaries interoperate until activation.
//   - 0.8.0 — the Consensus 7→8 bump gates the BTC VAULT-ROTATION-V2 batch
//     (consensusversion.V0_8_0): the per-generation keygen cutover, the BRK-2
//     SignatureVerified contract-output field, keygen-exclusion scoring, the
//     keyId-reuse rejection, and the retiring-member bond lock. These previously
//     coordinated on a bare ConsensusParams.VaultRotationV2ActivationHeight, which
//     carries the rolling-upgrade footgun this mechanism exists to remove. The
//     height pin is retained as an override for ephemeral networks (a fresh-genesis
//     devnet has no election yet, so the floor gate is inert at block 1) and is 0
//     on every shipped network. Until 0.8.0 is chain-active every v2 rule is inert
//     and behaviour stays byte-identical, so old and new binaries interoperate.
//   - 0.9.0 — the Consensus 8→9 bump gates the POA FIX batch
//     (consensusversion.V0_9_0): corrections to 0.7.0 rules found on the live
//     testnet after 0.7.0 had activated there (the exit-halt and bond lock key on
//     the bonded node, an expired admission can re-open, a departed seat stops
//     voting, a starved committee is topped up to the floor instead of opened).
//     A new line rather than a change to 0.7.0, so a node replaying the testnet's
//     0.7.0 history reproduces it byte for byte. Until 0.9.0 is chain-active
//     every fix is inert and old and new binaries interoperate.
//   - 0.10.0: the Consensus 9→10 bump gates the PRE-MAINNET FIX batch
//     (consensusversion.V0_10_0): SP1 proof checks are priced by work instead
//     of a flat cost (Sp1WorkPricingActive), and block apply skips a
//     transaction an earlier block already handled, or one listed twice in the
//     same block (ApplySkipsHandledTxActive). Two rules once drafted for this
//     batch are deliberately NOT gated on this line: requiring an account's
//     active authority for the system/money operations that pull a balance is
//     enforced unconditionally in the state engine (the system-tx vs
//     posting-only-user-op split at state_engine.go, not a version gate), and
//     the one-block-per-slot skip was dropped as unnecessary - re-applying a
//     produce_block is consensus-safe without it (see the removal note in
//     feature_gates.go). A new line rather than a change to 0.9.0 because the
//     testnet already runs 0.9.0, so a node replaying that history must
//     reproduce it. Mainnet raises its floor from 0.3.0 straight to 0.10.0.
//     Until 0.10.0 is chain-active every fix is inert and old and new binaries
//     interoperate.
//   - 0.11.0: the Consensus 10→11 bump gates the KEY-CUSTODY batch
//     (consensusversion.V0_11_0): contracts can see whether a TSS key has been
//     reshared since its keygen (a fifth TssGetKey field), so the BTC vault moves
//     funds only to a key the committee has already handed on once; and the
//     holders of the active vault key stay able to sign and reshare it after
//     they leave the election (the retiring-key V-A rule, extended to the active
//     key; their bond is already locked by POA-1 from 0.9.0). A new line because
//     the testnet already runs 0.10.0. Mainnet
//     can raise its floor from 0.3.0 straight to 0.11.0. Until 0.11.0 is
//     chain-active every rule is inert and old and new binaries interoperate.
//   - 0.12.0: the Consensus 11→12 bump gates the TSS-PARTY batch
//     (consensusversion.V0_12_0): a POA-8 accusation exclusion yields when it
//     would leave a reshare below the commit quorum or the threshold floor
//     (TssAccuseYieldsToFloorActive), a witness announcement that carries a
//     peer_id must prove it holds that peer's libp2p key (PeerIdPoPActive), and a
//     pending BTC vault key is reshared once its check-signature has verified,
//     before activation (PendingKeyReshareActive), and a deposit memo naming
//     "hive:<account>" is checked on the account name (HivePrefixRecipientActive). A new
//     line because the testnet already runs 0.11.0. Until 0.12.0 is chain-active
//     every rule is inert and old and new binaries interoperate. Added after the
//     testnet reached 0.12.0: POA-8 accusation exclusions stack to two
//     (TssAccuseStackActive), so testnet nodes take that build together: while
//     an accusation is live the two builds can pick different parties, form
//     different sessions and both fail until every node runs the same build.
//   - 0.13.0 (consensusversion.V0_13_0): the EVM bridge batch. The key-custody
//     rules cover the EVM bridge's vault key (OracleParams.EvmBridgeContracts,
//     each bridge from its EvmBridgeFromHeight): its holders stay able to sign
//     and reshare it after they leave the election, and their bond stays
//     locked while it holds funds (EvmVaultCustodyActive). A keygen for a key
//     an earlier keygen activated is dropped (KeygenOnceActive, TSS-KG-1). A
//     new line because 0.12.0 ships first without the EVM bridge. Inert until
//     0.13.0 is chain-active.
//   - 0.14.0 (consensusversion.V0_14_0): the post-0.12 fix batch, three rules
//     activated together.
//     (a) the settlement-attestation fix (REWARD-ATTEST-1,
//     SettlementAttestationQuorumActive): pendulum reward scoring stops docking
//     a committee member for a block whose signers already met the bar the
//     block leader waits for (dids.LeaderSigsComplete, 90% of the folded
//     committee weight). The leader never waits for every member — at 16 seats
//     it stops at 14 — so two seats were absent from every healthy block and
//     were charged 25 bps each for it. Live on mainnet: in epoch 2221 all 16
//     seats were docked, 3% to 66%, none at zero;
//     (b) the TSS key allowlist (18j, TssKeyAllowlistActive) and
//     (c) the per-key-family TSS ban score (18an, TssPerKeyFamilyBanActive),
//     both first written against 0.13.0 and moved here.
//     A new line rather than an addition to 0.13.0 because the TESTNET HAS
//     ACTIVATED 0.13 (epoch 1500, develop head 3b4c95f6): amending an active
//     line diverges a replay of that history, and a rule added to one has no
//     rollout window — the first node to take the build enforces it alone. See
//     V0_14_0 in feature_gates.go for what a mainnet floor rise past 0.13
//     therefore also carries. Inert until 0.14.0 is chain-active, so settled
//     history re-derives byte-identically.
//   - 0.15.0 (consensusversion.V0_15_0): the storage write price. A contract's
//     new stored bytes cost 1 RC a byte instead of 19 (WriteIoPriceCutActive,
//     params.WriteIoGasRcCost); bytes read or rewritten stay at 1. At 19 a
//     withdrawal to a Bitcoin address cost more than the 10,000 RC a Hive
//     account gets for free, two thirds of it for the 400 bytes it stores.
//     With it, a call is never charged more RC than it was given to spend
//     (RcChargeCappedAtLimitActive): a call that ran out used to be charged
//     the whole storage operation that took it past its rc_limit. A new line
//     because mainnet runs 0.14.0. Inert until 0.15.0 is chain-active, so
//     settled history re-executes at the price it was charged.
//   - 0.16.0 (consensusversion.V0_16_0): bounds on what a block hands to other
//     nodes (SlotObjectSizeBoundActive, BlockL2TxCapActive), kept within the
//     per-message fetch limit; a failed transaction publishes none of its
//     calls' results (FailedTxPublishesNoResultsActive); a contract reached
//     through contracts.call is held to the caller's TSS key allowlist
//     (TssKeyAllowlistNestedActive). A line of its own after 0.15.0, so a
//     network already on 0.15.0 switches these on at one agreed height. Inert
//     until 0.16.0 is chain-active, so settled history re-executes identically.
//   - 0.17.0 (consensusversion.V0_17_0): DEPOSIT-REFUND-1 and the 11-28 fix
//     phase (NEW-GW-3 pull auth, H7 canonical dedup, report-replay guard,
//     C-13 halt, nested-call overhead, withdraw payability, TSS content
//     session ids). Inert until 0.17.0 is chain-active.
//   - 0.18.0 (consensusversion.V0_18_0): RC-TREADMILL-1. An account is charged
//     only RC it actually has, and a slot that charged it nothing leaves its RC
//     record alone. Every failure path charges a flat RC without asking whether
//     the payer can pay it, and the clamp that stops the stored total exceeding
//     the payer's ceiling re-stamps the record at the closing slot, which
//     re-anchors the return schedule for the whole frozen total. A Hive account
//     with no HBD has only the 10,000 free allowance, returning at 0.069 RC a
//     block — under a re-anchor less than 15 blocks later the truncating divide
//     returns nothing at all, so the account's RC never came back while it kept
//     retrying. A new line rather than an addition to 0.15.0 (the batch mainnet
//     raises its floor to next) or 0.17.0 (an unrelated rule). Inert until
//     0.18.0 is chain-active, so settled history re-executes to the RC it froze.
//   - 0.19.0 (consensusversion.V0_19_0): the wasm admission guard (row 5c,
//     NATIVE-P2P-KEYSHARE-REACH-1). Before WasmEdge (C++, inside the process
//     that holds the TSS shares) parses a contract module, a pure-Go check
//     (modules/wasm/guard) admits only what Magi contracts use and refuses the
//     rest with a fixed reason. It changes which calls fail, so it is
//     consensus. Inert until 0.19.0 is chain-active.
//   - 0.20.0 (consensusversion.V0_20_0): the audit fixes after 0.19.0 (ephem_db
//     base price, the hbd_savings intent parse, and the rules that follow them
//     in feature_gates.go). A new line because 0.19.0 is already active on
//     testnet; mainnet raises its floor from 0.18.0 straight to 0.20.0. Inert
//     until 0.20.0 is chain-active.
//   - 0.21.0 (consensusversion.V0_21_0): self-listing. The host call
//     contracts.info, and the swap-fee gate by approved pool build. A new line
//     because mainnet runs 0.20.0. Inert until 0.21.0 is chain-active.
//   - 0.22.0 (consensusversion.V0_22_0): an election result and a key commitment
//     are posted by a member of the committee. An election lists the members'
//     secp256k1 keys, and their votes carry a signature with these next to BLS. A
//     node then announces a new gateway key. A new line because mainnet runs
//     0.21.0. Inert until chain-active.
const (
	currentMajor        uint64 = 0
	currentConsensus    uint64 = 22
	currentNonConsensus uint64 = 0
)

// TryCatchICCVersion is the minimum chain-active consensus version at which the
// try/catch inter-contract-call semantics (ICCallOptions.Try) take effect. Below
// it a Try call behaves exactly like a legacy call (a reverting callee traps the
// caller), so activation is fully coordinated by the election version floor. It
// is part of the v0.2.0 batch, so it is the same line as V0_2_0 (see
// feature_gates.go) — kept as its own named var so the try/catch gate reads by
// FEATURE at its call site.
var TryCatchICCVersion = V0_2_0

// ParseComponent parses a numeric version-component string, defaulting to 0 when
// empty/invalid. Retained for the announcement payload helper; the running version itself
// is no longer parsed from build-time strings (see RunningVersion).
func ParseComponent(raw string) uint64 {
	if raw == "" {
		return 0
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0
	}
	return v
}

// RunningVersion returns this binary's consensus triple, compiled in from the source
// constants above (not injected via ldflags), so it is identical for every build of this
// source tree.
func RunningVersion() Version {
	return Version{
		Major:        currentMajor,
		Consensus:    currentConsensus,
		NonConsensus: currentNonConsensus,
	}
}

// Version is the canonical on-chain / wire representation.
type Version struct {
	Major        uint64 `json:"major"         bson:"version_major,omitempty"`
	Consensus    uint64 `json:"consensus"     bson:"version_consensus,omitempty"`
	NonConsensus uint64 `json:"non_consensus" bson:"version_non_consensus,omitempty"`
}

// Cmp compares a to b lexicographically (major, then consensus, then non_consensus).
// Returns -1 if a < b, 0 if equal, +1 if a > b.
func (a Version) Cmp(b Version) int {
	if a.Major != b.Major {
		if a.Major < b.Major {
			return -1
		}
		return 1
	}
	if a.Consensus != b.Consensus {
		if a.Consensus < b.Consensus {
			return -1
		}
		return 1
	}
	if a.NonConsensus != b.NonConsensus {
		if a.NonConsensus < b.NonConsensus {
			return -1
		}
		return 1
	}
	return 0
}

// AtLeast returns true if v >= min in the componentwise sense (all fields).
func (v Version) AtLeast(min Version) bool {
	return v.Major >= min.Major && v.Consensus >= min.Consensus && v.NonConsensus >= min.NonConsensus
}

// MeetsConsensusMin returns true if v is compatible with committee / TSS for the given
// chain-adopted minimum (major and consensus must be >= min; non_consensus ignored).
func (v Version) MeetsConsensusMin(min Version) bool {
	return v.Major >= min.Major && v.Consensus >= min.Consensus
}

// Format renders as major.consensus.non_consensus.
func (v Version) Format() string {
	return fmt.Sprintf("%d.%d.%d", v.Major, v.Consensus, v.NonConsensus)
}

// FormatProvisional returns major.(consensus+1).0-p for display during recovery-before-activation,
// using the last adopted triple as the baseline (per protocol spec).
func FormatProvisional(lastAdopted Version) string {
	return fmt.Sprintf("%d.%d.%d-p", lastAdopted.Major, lastAdopted.Consensus+1, 0)
}

// FromLegacy maps the historical single protocol_version field to consensus component.
func FromLegacy(protocolVersion uint64) Version {
	return Version{Major: 0, Consensus: protocolVersion, NonConsensus: 0}
}

// MaxComponentwise returns the componentwise maximum of a and b.
func MaxComponentwise(a, b Version) Version {
	out := a
	if b.Major > out.Major {
		out.Major = b.Major
	}
	if b.Consensus > out.Consensus {
		out.Consensus = b.Consensus
	}
	if b.NonConsensus > out.NonConsensus {
		out.NonConsensus = b.NonConsensus
	}
	return out
}
