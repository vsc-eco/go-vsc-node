package params

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	"vsc-node/modules/common/consensusversion"
)

// A transaction consuming 1000 RC (1 HBD equivalent) would generate ~0.002 HBD interest for the protocol
// At 100K gas/RC and 100 RC minimum cost it would take at least 10M gas for a tx to consume more
const CYCLE_GAS_PER_RC = 100_000

// MAX_TX_COMPUTE_RC is the most RC of WebAssembly instructions one contract
// call may spend, its nested contracts.call tree included (consensus 0.19.0,
// row 4 COMPUTE-SLOT-OVERRUN-1). It is a hard cap in RC whatever rc_limit the
// payer sets: before it, a payer with enough RC (returned over 5 days) could
// buy an arbitrarily long call. It counts WasmEdge instruction cost, never
// time, so every node stops a call at the same instruction.
//
// Host calls (storage, ledger, crypto, the nested-call overhead) are charged
// in RC by their own prices and are not counted here, so write-heavy bridge
// calls are unaffected. Every host call also runs instructions, so the cap
// bounds them too. A host call that costs much more node time per RC than
// instructions is underpriced and gets a higher price (EPHEM_CALL_BASE_GAS).
//
// Measured 11-30 on the real-wasm suites: the heaviest legitimate call, BTC
// migrateVault, used 700 RC of instructions; the heaviest EVM bridge call 84.
const MAX_TX_COMPUTE_RC = 3_000

// MAX_TX_INSTR_COST is MAX_TX_COMPUTE_RC in WasmEdge instruction cost.
const MAX_TX_INSTR_COST = MAX_TX_COMPUTE_RC * CYCLE_GAS_PER_RC

// MAX_SLOT_CALL_RC is the RC that user contract calls may use in one slot
// (consensus 0.20.0, COMPUTE-PER-BLOCK-UNBOUNDED-1). MAX_TX_COMPUTE_RC bounds
// one call; nothing bounded how many run in a slot, so calls a payer could
// afford kept every node busy past the slot (90 capped calls stalled a devnet
// ~10 min). Once a slot's calls have used this much, the slot's later calls
// fail before they run and are charged the 100 RC minimum of a call that fails
// before it runs; the next slot starts again from zero. Calls signed by the
// network's oracle DIDs are not counted. A call counts at its RcUsed, storage
// included, so a storage-heavy call uses the budget too.
//
// Measured on mainnet, 28 days to Hive 112,324,529 (RC-record deltas and dry
// runs): the busiest slots' user calls used 11,360 RC, a bot's 10 claim_pool
// calls, and run in order against this budget no call of those 28 days would
// have been refused. A call is counted at its full RC: a host-call loop that
// holds a node 7-12.5 s pays 46k RC or more, so it is the only call of its
// slot. At the instruction rate of a capped call (3,000 RC in ~4.2 s),
// 15,000 RC is ~21 s of a 30 s slot.
const MAX_SLOT_CALL_RC = 15_000

// Areweave does $10.5 per GB we can use less b/c we charge for reads and modifications as well
// 19 RCs per new written byte ($4/GB)
// 1 RC per read or modified byte ($0.21/GB)
//
// WRITE_IO_GAS_RC_COST is the price up to consensus 0.15.0. Do NOT read it on
// a pricing path: read WriteIoGasRcCost(active), which returns the price in
// force at the transaction's height.
const WRITE_IO_GAS_RC_COST = 19
const READ_IO_GAS_RC_COST = 1

// WRITE_IO_GAS_RC_COST_V0_15 is the price of a new stored byte from consensus
// 0.15.0 (consensusversion.WriteIoPriceCutActive): the same as a byte read or
// rewritten, and the same as a byte of contract log, which is stored for good
// as well.
const WRITE_IO_GAS_RC_COST_V0_15 = 1

// Size bounds of the objects a block hands to other nodes, from consensus
// 0.16.0 (consensusversion.SlotObjectSizeBoundActive). A node that did not
// build a block fetches each of these from a peer in one message, so each is
// kept within the message limit. In normal use they are far below these
// bounds.
const (
	// One contract's output for one block: its calls' return values, error
	// messages and logs, plus MAX_OUTPUT_RESULT_OVERHEAD for each call.
	MAX_CONTRACT_OUTPUT_BYTES = 1 << 20
	// The block's ledger record, plus MAX_OPLOG_ENTRY_OVERHEAD for each entry.
	MAX_BLOCK_OPLOG_BYTES = 1 << 20
	// One stored contract value.
	MAX_STATE_VALUE_BYTES = 1 << 20
	// One stored contract key. A full directory shard holds 256 keys.
	MAX_STATE_KEY_BYTES = 1 << 10
	// The revert symbol of a failed call (contract-chosen text) as recorded in
	// the output.
	MAX_ERROR_SYMBOL_BYTES = 256
	// Wallet (L2) transactions one block may carry. Each adds an entry to the
	// block itself and to its ledger record, whatever it does; Hive
	// transactions are bounded by Hive's block size already.
	MAX_BLOCK_L2_TXS = 4096

	// What a call's entry in an output costs beyond its strings (field names,
	// encoding, its id in the output's inputs list), and an oplog entry beyond
	// its strings and amount. Generous, so the estimate stays above the size.
	MAX_OUTPUT_RESULT_OVERHEAD = 128
	MAX_OPLOG_ENTRY_OVERHEAD   = 96
)

// WriteIoGasRcCost is the RC charged for each new stored byte of contract
// state under the chain-active consensus version. It is the one place the
// price is chosen: the state engine and the dry run resolve `active` at the
// transaction's block height and hand the result to the execution context
// (contract_execution_context.WithIoWriteRcCost), which carries it into nested
// contract calls.
//
// A later price is one more case here on a new version line. Only a lower
// price is safe to add this way: callers size rc_limit from what a call cost
// before the switch, so after a decrease their limits are merely generous,
// while after an increase they would be too low and the call would fail for
// its whole limit.
func WriteIoGasRcCost(active consensusversion.Version) int {
	if consensusversion.WriteIoPriceCutActive(active) {
		return WRITE_IO_GAS_RC_COST_V0_15
	}
	return WRITE_IO_GAS_RC_COST
}

const EPHEM_IO_GAS = 100

// EPHEM_CALL_BASE_GAS is charged on every ephem_db host call (get, set, rm)
// from consensus 0.19.0 (EPHEM-CALL-UNDERPRICED-1), on top of EPHEM_IO_GAS per
// byte. Without it a short key cost about 0.007 RC per call, while the call
// took as long as a db.get_object charged 2 RC: a loop of them held a node
// about 10 s for 3,500 RC, more node time per RC than plain instructions. With
// it an ephem_db call costs about as much node time per RC as tss.get_key
// (also 0.1 RC). Cosmos prices its transient store the same way: a flat cost
// per access plus a per-byte cost.
const EPHEM_CALL_BASE_GAS = CYCLE_GAS_PER_RC / 10

// contracts.info (consensus 0.21.0). CONTRACT_INFO_GAS is the whole price of a
// call: 20 RC, what about 28 ms of instructions cost, for two indexed reads that
// took 0.7 ms and 2.5 ms on a contract with 558 stored versions. It is flat
// because the work is: the answer is bounded (CONTRACT_INFO_MAX_BUILDS), and a
// router asks twice on every swap through a self-listed pool, where the per-byte
// state price came to more than the rest of the swap.
//
// CONTRACT_INFO_MAX_ROWS bounds the versions one call reads: an owner can queue
// name-only updates without a fee, so a contract's history has no natural end.
// CONTRACT_INFO_MAX_BUILDS bounds the builds one answer lists. Over either, the
// answer names no build and says "too_many", which no approval list contains.
// Mainnet 2026-12-23: 104 contracts, at most 14 versions and 12 builds (the BTC
// bridge), at most 5 for any pool or token.
const (
	CONTRACT_INFO_GAS        = 20 * CYCLE_GAS_PER_RC
	CONTRACT_INFO_MAX_ROWS   = 64
	CONTRACT_INFO_MAX_BUILDS = 8
)

// 2,000 HIVE
var CONSENSUS_MINIMUM = int64(2_000_000)

var MAINNET_ID = "vsc-mainnet"

var GATEWAY_WALLET = "vsc.gateway"

var FR_VIRTUAL_ACCOUNT = "system:fr_balance"

var DAO_WALLET = "hive:vsc.dao"

// ProtocolSlashBurnAccount is the ledger owner for safety-slash amounts that are
// not paid as restitution. Rows are audit-only: they must not increase spendable
// HIVE (see state engine balance aggregation and GetBalance op-type rules).
//
// HISTORICAL: matured slash residual USED to land here (destroyed). It now lands
// on ProtocolSlashReserveAccount instead (the slash-reserve workstream). This
// account is retained only so any pre-existing burn rows keep resolving; no new
// rows are written to it (safety slashing has never fired on any network — no
// activation height has been pinned, see SafetySlashActivationHeight — so there
// are none in practice).
var ProtocolSlashBurnAccount = "system:protocol_slash_burn"

// ProtocolSlashReserveAccount is the keyless insurance reserve. This is a
// DESTINATION CHANGE ONLY: the safety-slash residual (the part not paid as
// restitution at slash time) lands here INSTEAD of being burned. No key, no
// multisig, no owner — only state-engine rules ever write it, and there is NO
// extraction path: value never leaves this account. It is a permanent retained
// INSURANCE backstop, recoverable in principle only by a future,
// separately-designed make-whole mechanism (none exists or ships here). It is
// NOT part of the V/E collateral computation (modules/incentive-pendulum
// collateral_int.go): collateral is the HIVE_CONSENSUS bond, and nothing reads
// this reserve into E, V, or s. Like THORChain's Reserve (which is a retained
// treasury, not collateral — the bond is collateral there too), this is a held
// insurance pool, not over-collateralization.
//
// Rows MUST NOT increase spendable HIVE: the op-type LedgerTypeSafetySlashReserve
// is excluded from BOTH balance-aggregation sites (the GetBalance allow-list AND
// the UpdateBalances snapshot deny-list switch), exactly like the burn account it
// replaces. The ONLY observable difference from burning is that the value is
// retained (recoverable later) rather than destroyed.
//
// WHY no make-whole here: the only live slash triggers are equivocation
// (double-block-sign) and invalid-block-proposal — consensus-integrity faults
// with NO fund victim (orphaned txs re-execute; rejected-block txs never
// executed). Both THORChain and Polkadot route non-theft slashes to a
// Reserve/treasury with no victim payout; only THEFT (a real vault outflow) has
// a victim+amount to make whole, and VSC has no theft detector. An earlier draft
// added a victim-payout extraction here; a full audit proved its harm-proof was
// structurally dead (AnchoredId can never equal the slash tx id for a slashed
// block) and that the faults have no victims, so it was removed. Reserve =
// backstop only, until a real theft detector is built as a separate workstream.
var ProtocolSlashReserveAccount = "system:protocol_slash_reserve"

// ProtocolSlashPendingBurnAccount holds the liquid HIVE residual of a safety
// slash during the challenge window (until BurnDelayBlocks passes), then
// FinalizeMaturedSafetySlashBurns promotes it to ProtocolSlashReserveAccount
// (destination change — no longer burned). Not spendable (excluded from balance
// aggregation). Name kept ("...BurnPending") for compatibility.
var ProtocolSlashPendingBurnAccount = "system:protocol_slash_burn_pending"

// ProtocolSlashFinalizeCursorAccount stores the single-row scan cursor used by
// FinalizeMaturedSafetySlashBurns. The cursor's value (in the From field) is
// the lowest emission BlockHeight at which any pending burn row could still be
// unfinalized. On every UpdateBalances tick, the finalizer scans only
// [cursor, blockHeight] instead of [0, blockHeight], so the cost is bounded by
// the active pending-row window rather than chain length. Account is balance-
// neutral (every row has Amount=0); it exists purely as a meta marker.
var ProtocolSlashFinalizeCursorAccount = "system:protocol_slash_finalize_cursor"

// ───── Legacy negative-balance remediation ─────
//
// LedgerShortfallAccount is the counterparty for the one-time write-off of the
// legacy negative spendable balances (see LEDGER_REMEDIATION_HEIGHT). Ten
// mainnet accounts were over-debited between ~2025-08 and ~2026-02 by the
// stale-overstated-balance bug in GetBalance (fixed 2026-06-20): the spend
// check read a balance that had not yet subtracted a landed debit, so a second
// debit of the same funds was admitted. The over-paid value already left the
// system on L1, so each negative is a realized loss, not a collectible debt.
//
// Writing the negatives off single-sided would erase the record of that loss,
// so the credit is booked double-entry against this account.
//
// Note its ledger_balances row reads 0, not the total: the paired debit is a
// protocol-meta type (LedgerTypeRemediationDebit), deliberately excluded from
// every spendable fold so the write-off does not park a fresh permanent
// negative on a system account. The audit trail is the raw remediation_debit
// rows in the ledger collection, which are never removed.
var LedgerShortfallAccount = "system:ledger_shortfall"

// LEDGER_REMEDIATION_HEIGHT is the mainnet activation height (Hive L1 block) at
// which the accounts in LEDGER_REMEDIATIONS have any remaining negative
// spendable balance written off. Below this height replay is byte-identical to
// the pre-fix binary, so witnesses can upgrade across the rollout window
// without diverging; at exactly this height every witness emits the same
// records atomically.
//
// This survives a reindex by construction: the emission is code on the
// deterministic replay path, not a database edit, so every replay re-derives
// the identical records (ids are fixed, StoreLedger upserts on id).
//
// 0 disables the remediation (testnet/devnet, and mainnet until the height is
// pinned). MUST be set to a height comfortably in the future of the deploy
// decision before release — see PENDULUM_FEE_FIX_HEIGHT for the convention
// (~6h / 7200 blocks @3s).
//
// ⚠ MUST BE A MULTIPLE OF SlotLength (10). The emission is driven from
// se.slotStatus.SlotHeight, which CalculateSlotInfo floors to a multiple of
// SlotLength, so a height off a boundary is first reached at the NEXT one.
//
// (It does not "silently never fire" — that was true only under the original
// exact-equality gate. Under the current `blockHeight < target` gate a
// misaligned pin still applies, one slot late. The reason to keep it aligned is
// that the activation block then matches the slot every node actually applies
// in, so the on-time/late distinction is exact.)
// TestLedgerRemediation_HeightMustBeOnASlotBoundary enforces this at CI time.
// PINNED 2026-08-19: head was 109,153,951; +57,600 blocks = 48 h at 3s,
// floored to a slot boundary. Re-pinned from the 08-18 value to restore a
// full 48 h rollout window — the earlier pin had eroded to ~31 h while the
// PR sat in draft.
//
// The window is the whole safety mechanism: the fleet must be on this code
// BEFORE the height, because a node that passes it on the old binary keeps
// the negative (GetBalance is snapshot-anchored) and must be reindexed.
// Note the clock starts when the docker-publish workflow finishes publishing
// ghcr.io/vsc-eco/go-vsc-node:main AFTER the merge — not at the merge itself.
// Verify adoption with `localNodeInfo { git_commit }` during the window;
// that is ~48 cycles of the fleet's hourly watchtower poll, and it is clear
// of the next interest claim (~109,788,523).
var LEDGER_REMEDIATION_HEIGHT uint64 = 109211550

// LedgerRemediation names one (account, asset) whose negative balance is
// written off at LEDGER_REMEDIATION_HEIGHT.
//
// The credited amount is NOT taken from this table: it is the account's
// outstanding negative as of LEDGER_REMEDIATION_HEIGHT-1, so every listed
// balance ends at exactly zero. A fixed amount would GIFT spendable value to
// any account whose debt was meanwhile absorbed by a new deposit (the negative
// self-collects). Expected is the value observed on 2026-08-17: documentation,
// logged and compared so drift is visible, never used to decide the credit.
// There is deliberately no ceiling — raising a negative to zero never gives the
// account spendable funds, so a ceiling would only risk leaving a residual that
// needed a second coordinated deploy to clear.
type LedgerRemediation struct {
	Account  string
	Asset    string
	Expected int64
}

// LEDGER_REMEDIATIONS is the full set, from the on-chain fold on 2026-08-17.
// Totals: 456.999 HIVE, 114.847 HBD, 10.015 hive_consensus.
var LEDGER_REMEDIATIONS = []LedgerRemediation{
	{Account: "hive:dhedge", Asset: "hbd_savings", Expected: 283},
	{Account: "hive:louis88", Asset: "hbd_savings", Expected: 20000},
	{Account: "hive:knossi", Asset: "hbd_savings", Expected: 63000},
	{Account: "hive:rivalzzz.magi", Asset: "hbd_savings", Expected: 31564},
	{Account: "hive:fyn", Asset: "hive", Expected: 181999},
	{Account: "hive:louis.random", Asset: "hive", Expected: 273000},
	{Account: "hive:neuropoeta", Asset: "hive", Expected: 1000},
	{Account: "hive:buzzer11", Asset: "hive", Expected: 1000},
	{Account: "hive:tanzil2024", Asset: "hive_consensus", Expected: 10000},
	{Account: "hive:martusamak", Asset: "hive_consensus", Expected: 15},
}

// MaxSafetySlashBurnDelayBlocks caps BurnDelayBlocks to avoid uint64 maturity
// overflow and unbounded pending queues. ~115 days at 3s/block.
const MaxSafetySlashBurnDelayBlocks uint64 = 3_333_333

var RC_RETURN_PERIOD uint64 = 120 * 60 * 20 // 5 day cool down period for RCs
// MAX_TSS_COMMITMENTS_PER_TX bounds how many TSS commitments one custom_json
// transaction may carry.
//
// M-1: the ingest loop does real work per element — a staleness check, a DB
// lookup, a CID hash, a BLS circuit deserialisation and a pairing verification —
// and had no length check whatsoever. One cheap transaction carrying a few
// hundred thousand entries therefore made every node in the network do all of it:
// a fleet-wide denial of service with no privilege required.
//
// Set far above any legitimate bundle. A real one carries at most one commitment
// per committee member per ceremony, and committees are tens of members, so this
// cap cannot bite honest traffic — which matters, because the bundle is rejected
// wholesale rather than truncated.
const MAX_TSS_COMMITMENTS_PER_TX = 256

// RC_HIVE_FREE_AMOUNT is the free-RC allowance for Hive accounts (10 HBD worth),
// used by all networks (mainnet/testnet/devnet/mocknet).
//
// VR2-17: this used to be MUTATED at process start by system-config.FromNetwork
// (devnet/mocknet raised it to 1_000_000). Because it is a package-level var that
// feeds consensus-critical RC accounting — the WASM gas budget
// (transactions.go: gas = min(availableGas, RcLimit)) and the HBD-exclusion
// reservation in PullBalance — two nodes on the SAME network that disagreed on it
// computed DIFFERENT contract results, hence different block CIDs, and never
// reached quorum: a fleet-wide STALL (devnet-proven). The value is now carried
// per-network on SystemConfig (RcHiveFreeAmount()), which every node derives
// identically from its network config, and is deliberately NOT exposed to
// -sysconfig overrides so no single operator can diverge it.
//
// Do NOT read this directly on a consensus path — read SystemConfig.RcHiveFreeAmount().
var RC_HIVE_FREE_AMOUNT int64 = 10_000
var MINIMUM_RC_LIMIT uint64 = 50

// BTC_SOLVENCY_CHECK_EVERY is the BTC solvency watch's checkpoint interval in
// Hive blocks (N4, ~10 minutes, about one Bitcoin block): witnesses check at
// each multiple of it and a vote counts only within the interval after its
// checkpoint. Consensus-relevant (the state engine's tally), so a constant.
const BTC_SOLVENCY_CHECK_EVERY uint64 = 200

var CONTRACT_DEPLOYMENT_FEE int64 = 10_000 // 10 HBD per contract
var CONTRACT_DEPLOYMENT_FEE_START_HEIGHT uint64 = 99410000
var CONTRACT_UPDATE_HEIGHT uint64 = 102100000

// PENDULUM_FEE_FIX_HEIGHT is the mainnet activation height (Hive L1 block) for
// the 2026-06 pendulum swap-fee overcharge fix (CLP-leg scaling + total-fee
// clamp in incentive-pendulum/wasm). Below this height the applier reproduces
// the pre-fix fee math bit-for-bit so witnesses can upgrade across the rollout
// window without diverging; at/after it every witness switches to the bounded
// fee atomically. ~6h after the 2026-06-18 deploy decision (head ≈107,389,200 +
// 7200 blocks @3s; cf. ELECTION_INTERVAL = 6*60*20). Mainnet only — testnet and
// devnet run the fix immediately (Config.ActivationHeight 0).
var PENDULUM_FEE_FIX_HEIGHT uint64 = 107_396_400

// PENDULUM_WHITELIST_V2_HEIGHT is the mainnet activation height (Hive L1 block)
// for the expanded pendulum pool whitelist (adds HBD:LASSECASH).
//
// Still consensus-affecting even though this particular addition is swap-only
// (Collateral: false, so P and therefore the fee split do not move): below the
// height every node REFUSES a LASSECASH swap, at/after it every node accepts
// one. Witnesses on either side of the height would disagree about whether the
// transaction succeeded at all. A future addition marked Collateral would
// additionally shift P — hence the same coordinated-height treatment for both.
//
// RE-PINNED 2026-09-29 (third pin that day): head 110,337,627 +403,200 blocks
// (14 DAYS at 3 s), Tue 13 Oct ~14:00 UTC.
//
// Widens the ~2-day window merged minutes earlier. That one was cut short on
// the assumption the release would ship straight after the merge, but the
// blocker is still open: CircleCI publishes no image because the
// docker-hub-creds context is not granted to the pushing user, and the GitHub
// Actions replacement is not merged yet. A two-day height with no build behind
// it just expires like the four before it, and an expired height fails OPEN —
// the addition goes live the moment a node upgrades, which is precisely the
// staggered rollout this gate exists to prevent. Two weeks is sized for the
// release actually reaching every witness, not for the mechanical minimum.
//
// Previously: 09-29 110,391,000 (+2 d) and 110,734,900 (+14 d), 09-27
// 110,338,100 (+48 h), 09-23 +1 d from 110,193,400, 09-22 from head
// 110,135,804 +57,600, after the original 09-20 pin eroded to ~8 h — cf. the
// 0.3.0 rollout, where un-upgraded nodes dropped the committee 18 -> 12.
//
// NOTE: the develop branch deliberately carries a DIFFERENT, shorter height.
// This constant is consensus input, so the branch a binary is built from
// decides when the addition activates — binaries from the two branches must
// never be mixed on one network.
//
// RE-PIN AGAIN BEFORE RELEASE if this window erodes too. A height already in
// the past makes the addition immediate on upgrade, i.e. exactly the staggered
// rollout this exists to prevent — the gate fails open, and silently.
// Mainnet only — testnet and devnet apply their lists immediately (height 0).
var PENDULUM_WHITELIST_V2_HEIGHT uint64 = 110_741_000

// PENDULUM_WHITELIST_V3_HEIGHT is the mainnet activation height (Hive L1 block)
// for the third pendulum pool addition (adds HBD:STARPRO).
//
// Same rules as PENDULUM_WHITELIST_V2_HEIGHT: consensus input, swap-only
// (Collateral: false, so P and the fee split do not move). Below the height every
// node refuses a STARPRO swap, at/after it every node accepts one, so every
// witness must run a build carrying it before the height.
//
// Pinned 2026-11-18 from head 111,773,503 + 86,497 blocks (~3 days at 3 s),
// ~2026-11-21 15:10 UTC. It ships as a one-commit image on top of the running
// mainnet build, which the witnesses pick up automatically. RE-PIN BEFORE RELEASE
// if the window erodes: a height already in the past makes the addition live the
// moment a node upgrades (fails open). Every build that carries this addition
// must use the same height. Mainnet only; testnet and devnet apply their lists
// immediately (height 0).
var PENDULUM_WHITELIST_V3_HEIGHT uint64 = 111_860_000

// PENDULUM_WHITELIST_V4_HEIGHT is the mainnet activation height (Hive L1 block)
// for the fourth pendulum pool addition (adds 3SP:HBD, the 3Speak Points pool).
//
// Same rules as PENDULUM_WHITELIST_V2_HEIGHT: consensus input, swap-only
// (Collateral: false, so P, V, s and the LP/node fee split do not move). Below
// the height every node refuses a 3SP swap with "contract not whitelisted" (as
// mainnet does today, e.g. tx a64b8d6d), at/after it every node accepts one, so
// every witness must run a build carrying it before the height.
//
// Pinned 2026-12-02 from head 112,177,730 + 28,770 blocks (~24 h at 3 s),
// ~2026-12-03 17:07 UTC. The 24 h window is deliberate and it is short for a
// fleet upgrade: the image must already be building when this merges. It ships
// as a one-commit image on top of the running
// mainnet build, which the witnesses pick up automatically. RE-PIN BEFORE RELEASE
// if the window erodes: a height already in the past makes the addition live the
// moment a node upgrades (fails open), which is the staggered-rollout divergence
// the gate exists to prevent. Every build that carries this addition must use the
// same height. Mainnet only; testnet and devnet apply their lists immediately
// (height 0).
var PENDULUM_WHITELIST_V4_HEIGHT uint64 = 112_206_500

// EVM_MAINNET_HEIGHT is the mainnet activation height (Hive L1 block) of the
// EVM bridge launch. From it, on every node:
//   - the EVM bridge vsc1BqoXD32CWWx9UBfh18TnN7Es85RBut2Uhr is a consensus
//     input (OracleParams.EvmBridgeFromHeight["ETH"]: custody, bond lock, the
//     vault's signing rules);
//   - it may create its TSS vault key (tssKeyContractAllowlistAdditions);
//   - the ETH:HBD and HBD:USDC pools swap and count as collateral
//     (pendulumPoolAdditions).
//
// Pinned 2026-11-19 from head 111,809,396 + 10,604 blocks (~9 h at 3 s),
// ~2026-11-20 06:50 CET. Every witness must run a build carrying it before the
// height: below it every node ignores the bridge and refuses a swap through
// the two pools, at/after it every node takes both. RE-PIN BEFORE RELEASE if
// the window erodes: a height already in the past makes these live the moment
// a node upgrades (fails open). Every build that carries them must use the
// same height. Mainnet only; testnet and devnet use their own lists.
var EVM_MAINNET_HEIGHT uint64 = 111_820_000

// TESTNET_PENDULUM_3POOL_HEIGHT is the testnet Hive L1 block from which the three
// pools of the testnet 3-pool campaign (BTC/HBD, ETH/HBD and HBD/USDC on dex-contracts
// main 2ae12d3, deployed 2026-11-12 by hive:magi.contracts) pass the pendulum swap gate.
// Testnet only, and consensus input like PENDULUM_WHITELIST_V2_HEIGHT: below it every
// node refuses a swap through them, at and after it every node accepts one, so every
// testnet node must run a build carrying it before the height. Pinned 2026-11-12 from
// testnet head 8,163,848 + 28,800 blocks (~24 h at 3 s). Re-pin if the rollout slips
// past it: a height already passed makes the addition live the moment a node upgrades.
var TESTNET_PENDULUM_3POOL_HEIGHT uint64 = 8_192_650

// TESTNET_PENDULUM_EVM_COLLATERAL_HEIGHT is the testnet Hive L1 block from which the
// testnet ETH:HBD and HBD:USDC pools also count as pendulum collateral (geometry P),
// as mainnet's do from EVM_MAINNET_HEIGHT (MainnetConfig, Collateral: true). Until
// it they stay swap-only, as since TESTNET_PENDULUM_3POOL_HEIGHT. Testnet only and
// consensus input: every testnet node must run a build carrying it before the
// height, or it computes a different fee split at the first swap after it. Pinned
// 2026-11-29 from testnet head 8,667,593 (13:17 UTC) + ~132,400 blocks (~4.6 days at
// 3 s, ~2026-12-04 01:20 CET). Re-pin if the rollout slips past it.
var TESTNET_PENDULUM_EVM_COLLATERAL_HEIGHT uint64 = 8_800_000

var CONTRACT_CALL_MAX_RECURSION_DEPTH = 20

// NESTED_CALL_OVERHEAD_GAS is the gas a contracts.call (nested or try/catch)
// costs on top of what the callee itself uses, from consensus 0.17.0
// (consensusversion.NestedCallOverheadActive; EPHEM-SNAPSHOT-AMPLIFY-1 / H36,
// the multiplier of COMPUTE-SLOT-OVERRUN-1). Each nested call builds a fresh
// WasmEdge VM, registers the host modules and (try) snapshots state and
// ledger, measured at ~3.3 ms per call (T110 bench 2026-11-24, 100 try calls =
// 328 ms) while it was charged only the callee's few thousand gas cycles —
// about 50x under the price of plain compute (1.46 ms per RC = 100,000 gas).
// 250,000 gas = 2.5 RC ~ 3.6 ms at that price. A router -> pool -> mapping
// swap pays it twice (+5 RC).
const NESTED_CALL_OVERHEAD_GAS uint = 250_000

// ───── Contract update timelock ─────
//
// A vsc.update_contract is queued and only takes effect after this many Hive L1
// blocks (3s/block) have passed since it was submitted. During the window the
// previously-active code keeps running; the active version at any height H is
// the newest one whose activation_height <= H (see contracts.ContractById).
//
// This is a CONSENSUS RULE enforced on the deterministic state-processing replay
// path, so it MUST be identical on every node. The value is therefore network-
// baked in system-config and intentionally NOT exposed via -sysconfig overrides:
// no single operator can shorten it (a custom binary just forks that node off
// consensus, since the honest supermajority won't sign its divergent state).

// CONTRACT_UPDATE_TIMELOCK_BLOCKS is the mainnet timelock: 57,600 blocks ≈ 48h.
var CONTRACT_UPDATE_TIMELOCK_BLOCKS uint64 = 57_600

// CONTRACT_UPDATE_TIMELOCK_BLOCKS_TESTNET is the shorter delay used on test
// networks (testnet/devnet) so the timelock is exercisable: 30 blocks ≈ 90s.
// Mocknet uses 0 (disabled) so the in-process e2e harness keeps its immediate-
// update mechanics.
//
// The timelock's ACTIVATION (vs. its duration here) is gated on the chain-active
// consensus version reaching 0.2.0 (consensusversion.ContractUpdateTimelockActive),
// driven per-network by the ConsensusVersionFloor* in system-config — not a
// dedicated height.
var CONTRACT_UPDATE_TIMELOCK_BLOCKS_TESTNET uint64 = 30

// review2 LOW #70/#110: contract-call payloads were only UTF-8 checked,
// with no explicit length cap — the node implicitly relied on Hive's
// ~8KB custom_json limit. Cap explicitly so the bound is enforced
// deterministically by the node itself, independent of the L1 path.
var MAX_CONTRACT_PAYLOAD_SIZE = 8 * 1024 // bytes

// Maximum age (in Hive L1 blocks) for a TSS commitment's self-declared
// BlockHeight relative to the carrying transaction's block. Commitments
// older than this are rejected to prevent replay of stale aggregate BLS
// signatures against long-retired elections. 28800 blocks ≈ 24 hours at
// 3s/block, matching tss.BLAME_EXPIRE.
var TSS_COMMITMENT_MAX_STALENESS = uint64(28800)

// Mainnet TSS key indexing
var TSS_INDEX_HEIGHT uint64 = 102_083_000

// Election once every 6 hours on mainnet
var ELECTION_INTERVAL = uint64(6 * 60 * 20)

// CONSENSUS_UNSTAKE_LOCK_EPOCHS is the unbond period: a consensus_unstake is held
// this many election epochs before the HIVE is released (~30h at
// ELECTION_INTERVAL). Consensus rule — identical on every node.
var CONSENSUS_UNSTAKE_LOCK_EPOCHS uint64 = 5

// DELEGATION_DOWNGRADE_LOCK_EPOCHS defers an ADVERSE delegation-mode change
// (leaving Share, which strips delegators' on-chain reward share) so delegators
// get at least a full unbond window to exit before the change takes effect. Set
// to the unbond period plus one epoch of reaction margin.
var DELEGATION_DOWNGRADE_LOCK_EPOCHS uint64 = CONSENSUS_UNSTAKE_LOCK_EPOCHS + 1

type ConsensusParams struct {
	MinStake             int64  `json:"minStake,omitempty"`
	MinMembers           int    `json:"minMembers,omitempty"`
	MinSpSigners         int    `json:"minSpSigners,omitempty"`
	MinRcLimit           uint64 `json:"minRcLimit,omitempty"`
	TssIndexHeight       uint64 `json:"tssIndexHeight,omitempty"`
	ElectionInterval     uint64 `json:"electionInterval,omitempty"`
	ElectionDupeFixEpoch uint64 `json:"electionDupeFixEpoch,omitempty"`

	// PendulumSeedEpoch bootstraps the pendulum settlement chain on a network
	// that pre-dates inlined settlement. On startup, if the pendulum_settlements
	// collection is empty, the state engine seeds a single marker for this epoch
	// so GetLatestSettledEpoch() returns a value every node agrees on — without
	// it, an in-place upgrade leaves latestSettledEpoch at 0 and the proposer's
	// canHold gate deadlocks. Must be a fixed network-wide constant (same on
	// every node, reindex or not). 0 means "no seed" — correct for fresh chains
	// built from genesis with the settlement code already present.
	PendulumSeedEpoch uint64 `json:"pendulumSeedEpoch,omitempty"`

	// EvmAddressChecksumHeight gates EIP-55 checksum normalization of EVM
	// destination addresses on gateway deposits. A deposit at
	// BlockHeight >= this value has its resolved did:pkh:eip155 owner
	// normalized to the canonical EIP-55 (mixed-case) checksum form, so
	// that the same Ethereum address can no longer fragment a balance
	// across multiple case-variant DIDs. Below this height the legacy
	// behavior is preserved: the owner keeps the exact casing from the
	// deposit memo.
	//
	// MUST be a fixed network-wide constant (identical on every node,
	// reindex or not) set to a height STRICTLY ABOVE the current chain
	// head before rollout. A height at or below an already-processed block
	// is a consensus footgun: live nodes credited those historical
	// deposits verbatim, but a fresh reindex would credit them normalized,
	// so the two would diverge. 0 disables normalization entirely (legacy
	// verbatim behavior) — the correct default until an operator pins the
	// activation height for a deploy.
	EvmAddressChecksumHeight uint64 `json:"evmAddressChecksumHeight,omitempty"`

	// NOTE: the v0.2.0 release batch is no longer gated by a dedicated activation
	// HEIGHT. Every consensus-affecting change shipping in v0.2.0 now gates on the
	// CHAIN-ACTIVE CONSENSUS VERSION reaching 0.2.0 (consensusversion.V0_2_0 and
	// the WitnessKeyStrictActive / ContractUpdateTimelockActive /
	// GatewayDecentralizationActive resolvers in
	// modules/common/consensusversion/feature_gates.go), the same mechanism
	// try/catch and the pendulum LP-floor already use. Per-network rollout is
	// therefore driven by the consensus-version floor below
	// (ConsensusVersionFloor{Epoch,Major,Consensus} / a vsc.propose_consensus_version),
	// which only rises once a stake-supermajority is attested running 0.2.0 — so
	// the old "pin a height strictly above head or fork across the gap" footgun is
	// gone. To roll out v0.2.0: raise ConsensusVersionFloorConsensus to 2 at a
	// future epoch boundary (mainnet); ephemeral nets pin the floor low.

	// RecoveryMultisigAccounts are Hive account names (no hive: prefix) authorized to post
	// vsc.recovery_suspend and vsc.recovery_require_version.
	RecoveryMultisigAccounts []string `json:"recoveryMultisigAccounts,omitempty"`
	// RecoveryMultisigThreshold is M in M-of-N (distinct accounts from RecoveryMultisigAccounts in required_auths).
	RecoveryMultisigThreshold int `json:"recoveryMultisigThreshold,omitempty"`
	// ConsensusVersionActivationNum/Den is the stake fraction (Num/Den) of the current committee
	// that must already announce a scheduled target version before it activates at its epoch.
	// Defaults to 4/5 (80%) when unset.
	ConsensusVersionActivationNum uint64 `json:"consensusVersionActivationNum,omitempty"`
	ConsensusVersionActivationDen uint64 `json:"consensusVersionActivationDen,omitempty"`

	// ConsensusVersionFloorEpoch / ...Major / ...Consensus pin a deterministic consensus
	// version floor WITHOUT an on-chain proposal or stake-readiness guard (the "simple
	// rollout" path). At/after ConsensusVersionFloorEpoch, every election's version floor
	// rises to {ConsensusVersionFloorMajor, ConsensusVersionFloorConsensus}, so any witness
	// announcing a lower major.consensus is excluded from the committee (and, downstream,
	// from TSS gating). Use this when the operator knows out-of-band that the supermajority
	// will be upgraded by the activation epoch, so the propose/activation path's stake
	// readiness guard is unnecessary.
	//
	// MUST be a fixed network-wide constant (identical on every node, reindex or not). The
	// target (Major/Consensus) is read from config — NOT from the node's own RunningVersion —
	// so the floor is a pure function of config + newEpoch and does not depend on which version
	// the node itself runs; every node resolves the identical floor (deriving it from
	// RunningVersion instead could diverge across a mixed-version fleet). A witness whose
	// announced version is below the resolved floor is simply excluded. Epoch 0 disables the pin
	// (the floor then moves only via the propose/recovery paths). Set the epoch to the first
	// post-rollout election epoch (typically PendulumSeedEpoch + 1).
	ConsensusVersionFloorEpoch     uint64 `json:"consensusVersionFloorEpoch,omitempty"`
	ConsensusVersionFloorMajor     uint64 `json:"consensusVersionFloorMajor,omitempty"`
	ConsensusVersionFloorConsensus uint64 `json:"consensusVersionFloorConsensus,omitempty"`

	// BondInclusionWindowBlocks (W) is the bond inclusion window: a witness's
	// HIVE_CONSENSUS counts toward the election only once held continuously for
	// W blocks (mainnet 86,400 ≈ 3 days). See modules/election-proposer/
	// bond_maturity.go. W==0 means the maturity gate is disabled (point-in-time,
	// legacy behavior) even if the activation height below is reached.
	BondInclusionWindowBlocks uint64 `json:"bondInclusionWindowBlocks,omitempty"`
	// BondInclusionActivationHeight gates the window: elections at
	// blockHeight >= this value apply the maturity gate; below it — and when 0 —
	// the legacy raw HIVE_CONSENSUS read is used (so 0 = inert / no behavior
	// change, the safe default until an operator pins a deploy height). Kept as
	// its OWN height (NOT folded into the v0.2.0 version line) because the window
	// must activate only after a committee has formed — see BondInclusionActive. MUST
	// be a fixed network-wide constant set STRICTLY ABOVE the current head, on an
	// epoch boundary, with >=3d lead, identical on every node (reindex or not):
	// a height at/below an already-processed block diverges live vs reindex —
	// same consensus footgun as EvmAddressChecksumHeight.
	BondInclusionActivationHeight uint64 `json:"bondInclusionActivationHeight,omitempty"`
	// BondInclusionSampleCount is the number of min-over-window samples used to
	// compute matured stake. Values < 2 are floored to 2 by the gate so a
	// mis-set/zero value can never silently collapse the window to a
	// point-in-time read.
	BondInclusionSampleCount int `json:"bondInclusionSampleCount,omitempty"`

	// VaultRotationV2ActivationHeight gates the BTC TSS vault-rotation-v2 cutover
	// (Build Map §7 N1 — reshare→fresh-keygen-per-generation rotation for the BTC
	// vault key only). Like BondInclusionActivationHeight it MUST be a fixed
	// network-wide constant set strictly above the current head on an epoch
	// boundary, identical on every node, or live-vs-reindex diverges. 0 = disabled
	// (inert; the safe default — no behaviour change until governance pins a height
	// and ALL nodes run the same binary at/after it).
	//
	// HARD GO-LIVE PRECONDITION (M1.3 council-converged, 3 independent lenses —
	// do NOT treat a non-zero value as "rotation is safe to enable"): this flag
	// ships only the NODE half — it gate-offs BTC reshare. The fresh keygen is
	// triggered by a CONTRACT "create" TssOp (spine S1), and the old→new fund
	// sweep + old-share destruction are also spine work. Pinning a height before
	// those exist and are DEVNET-PROVEN (with signing continuity across a
	// rotation) makes the BTC key stop resharing with NO keygen replacement → it
	// rotates to neither → the vault FREEZES as the committee churns members out.
	// Precondition to pin: (a) contract emits fresh-keyId "create" per generation,
	// (b) old→new migration sweep, (c) old-share destruction — all built + proven.
	//
	// ADDITIONAL DEPLOY-ORDERING PRECONDITIONS (S3 methodology, do NOT pin without):
	//   (d) MaxNewMembersActivationHeight is ALSO pinned/active — the S3.4 V-A
	//       liveness argument (a churned-out retiring committee can't sign the
	//       migration) relies on the churn cap slowing membership drift; with the
	//       cap inert, that mitigation is vacuous. Pin the cap (or ship the V-A
	//       lifecycle fix) at/before this height.
	//   (e) OracleParams().ContractId("BTC") is populated — an empty BTC contract
	//       id makes isBtcVaultKey false, silently disabling S3 output scoping AND
	//       the M1.1a solvency halt AND the M1.3 reshare-skip TOGETHER (fail-open
	//       on theft-prevention). Verify it is set on the target network.
	//   (f) DONE (BRK-1 + BRK-4b — contract feat/vault-rotation-s1 @ a5cf0a0): the
	//       migration confirm flow is reorg-hardened — swept inputs are deleted at
	//       CONFIRM not build (settleMigrationSweep, under the sweep's SPV proof), the
	//       next rotation is gated on a pending unconfirmed sweep (inputs stay in the
	//       registry → AnyFundedSupersededGen true → NN#3 refuses createKey), and the
	//       in-flight migration confirm is pause-EXEMPT (BRK-4b). Fee is CHECK-at-build /
	//       DEBIT-at-confirm so no confirm aborts post-L1. Council-proven (5 lenses:
	//       conservation, state-machine, adversarial, determinism, fail-safe) —
	//       conserving, deterministic, no reachable permanent brick / fund loss.
	//   (g) the check-SIGNATURE-before-activate ceremony (M1.3b) is built — the new
	//       generation's activation must gate on a PRODUCED + consensus-verified
	//       test signature, not just keygen agreement (attestPrimaryKey), or funds
	//       can route into an agreed-but-UNSIGNABLE new vault (brick council FS3-1).
	//   (h) ★ CRITICAL for S5: fund-gated retirement must delete a generation's
	//       shares ONLY on SPV-proven ZERO L1 balance — NEVER on the contract
	//       registry being empty. delete-at-build (item f) can leave a stranded
	//       gen reading registry-empty while funds are still on L1; a registry-
	//       emptiness retire would then destroy its shares = PERMANENT LOSS (brick
	//       council FS5-1). Today safe only because KeyRetirementEnabled=false makes
	//       all deletion dead code; S5 must preserve the SPV-zero gate.
	//   (i) MaxBlockRetention (contract) is raised ≥ CSV backup timelock + max reorg
	//       depth — else a pending sweep or a CSV-backup recovery outlasts header
	//       retention and becomes unverifiable/unreconcilable (FS1/FS2/FS4/FS5 H-3).
	//   (j) under ProcessingSuspended the unconditional epoch deprecation clock must
	//       NOT deprecate a fund-holding gen while renewKey is blocked (freeze the
	//       clock for fund-holding gens, or allow-list renewKey during suspend) —
	//       else a long suspend forces an un-curable deprecation (FS1-FS2).
	//   (k) the fleet runs the BRK-5/BRK-8 binary UNIFORMLY before any Epochs>0 (v2)
	//       key is minted or reshared — BRK-5 (suspend freezes deprecation) and
	//       BRK-8 (reshare extends expiry) change consensus key-lifecycle timing
	//       once Epochs>0; inert on today's legacy Epochs==0 keys (a rolling upgrade
	//       today is byte-identical), but a heterogeneous fleet would diverge in the
	//       v2 era. Same all-nodes-same-height discipline as this flag (brick-fix
	//       determinism lens).
	//   (l) the migration DUST-ESCAPE is handled — a sub-sweep-fee dust deposit to a
	//       superseded gen's still-matchable address is credited (S1.4) but can NEVER be
	//       swept (buildMigrationTransaction V-1/V5-4 fee abort), and BRK-1's registry-
	//       based NN#3 then FREEZES all rotation until that gen drains, so an unprivileged
	//       dust deposit can wedge rotation (BRK-1 council state-machine N1; funds-safe —
	//       L1 + CSV, but a liveness DoS). Pre-existing, but BRK-1 makes rotation-liveness
	//       depend on it. Ship the V-1 dust-burn / reserve-subsidy (or a min-deposit floor
	//       / prune the residual via the S5 SPV-zero gate) before pinning a height.
	//       Also fund FeeSupply — calcVscFee is 0 today, so the BRK-1 build-time fee
	//       reserve check rejects EVERY sweep (fail-safe can't-start, not stuck-on-L1);
	//       rotation cannot complete until the migration fee model is funded.
	//   (m) #11 bond-lock. FAIL-STOP reads: DONE — IsBondLockedRetiringMember drives a
	//       CONSENSUS tx outcome (TxConsensusUnstake), so its reads now block/retry on
	//       a TRANSIENT per-node infra error via GetLastOutputStrict/GetElectionStrict
	//       + blockingRetry (isTransientReadErr treats mongo.ErrNoDocuments as
	//       deterministic absence; datalayer reads block via the online bitswap
	//       blockservice), concluding "not-locked" ONLY from a read that SUCCEEDED and
	//       showed genuine (all-nodes-identical) absence — no fail-open divergence/fork
	//       (council determinism F2). (m1) FRONT-RUN hold-release: DONE — the
	//       matured-consensus_unstake release path (state_engine.go) HOLDS (defers,
	//       never loses) a payout whose BONDED account (carried as Params["from"] on
	//       the unstake action) is still a bond-locked retiring committee member, via
	//       the same fail-stop predicate; it releases automatically once the gen
	//       drains. So a member cannot cash out its bond ahead of finishing the
	//       migration (it still holds the key's TSS share via V-A). ONE ITEM STILL
	//       OPEN: (m2) a #11 lock/hold RELEASES only when a gen leaves the
	//       fund-holding set, which is S5's job → S5 (item h) must exist before a
	//       member can be locked, else the lock/hold is permanent.
	// STATUS: (a)-(e) tracked/unbuilt (spine); (f) DONE (BRK-1/BRK-4b); (g) DONE
	// (BRK-2 check-sig ceremony); (h) enforced by the S5 SPV-zero rule; (i) DONE
	// (MaxBlockRetention=4608, BRK-4a); (j) DONE (BRK-5 suspend-freeze); (k) DONE
	// (BRK-5/8 fleet deploy-order note); (l) tracked (V-1 dust + fee model); (m)
	// fail-stop + (m1) front-run hold-release DONE; (m2) S5 lock-release tracked.
	VaultRotationV2ActivationHeight uint64 `json:"vaultRotationV2ActivationHeight,omitempty"`

	// PendulumSlipParityHeight (Hive L1 block) switches the pendulum swap fee to
	// THORChain's rule: fee = max(slip fee, floor), the slip fee x²·Y/(x+X)²
	// charged in full (THORChain x/thorchain/swap_current.go CalcLiquidityFee,
	// GetSwapCalc) with our protocol tier (8 bps × stabilizer m) as the floor
	// (THORChain's floor is L1SlipMinBps, 10 bps live), and no total-fee clamp.
	// It replaces the 2026-06 fix's 1/16 slip leg and 1% clamp, which made large
	// swaps cheap to make and paid LPs almost nothing for them. 0 = INERT (the
	// current fee math) on every network until an operator pins a future height
	// that every witness runs; compile-time consensus value, no version gate.
	// DEPLOY ORDER: only after deposit swaps carry min_amount_out (the BTC
	// mapping contract that refunds to refund_to, then Altera's
	// DEPOSIT_SWAP_REFUNDS_ACTIVE), and with Altera's swapCalc switching to the
	// same rule at the same height (its quotes set min_amount_out).
	// ALSO REQUIRED FIRST: dex-router-v2's payout-return floor must measure the
	// pool's real round-trip cost (returnMin/newReturnFloor), not the trader's
	// pre-slip input less returnSlipBps. Without slip parity the 1% total-fee
	// clamp kept a round trip inside that 5% allowance; parity removes the clamp,
	// so any swap large against its pool costs MORE to round-trip than the floor
	// permits and a refused payout's refund can never be swapped back — it sits
	// in the hold, flat for a day (PayoutFloorFor) and then decaying 5%/day
	// (PayoutFloorDays). Devnet SWAP-SAFETY S8: 2 HBD against 50 HBD of depth
	// costs 7.67%, the old floor allowed 5.00%, and the floor was unfillable the
	// moment it was written. Pinned without a devnet by
	// contracts/dex-router-v2/return_floor_test.go.
	PendulumSlipParityHeight uint64 `json:"pendulumSlipParityHeight,omitempty"`

	// GatewaySettlementParityHeight (Hive L1 block) makes the gateway's
	// settlement bookkeeping say exactly what was paid. 0 = INERT, the safe
	// default; every network ships 0 until an operator pins a future height.
	//
	// Pay-once on the gateway rests on ONE signal: the mined `vsc.actions`
	// header turning each listed action into status "complete". There is no
	// per-withdrawal in-flight lock (c9a86798 added one, cc6b7d33 reverted it
	// because cosigners stranded withdrawals in "processing" when the leader's
	// broadcast failed), so losing that signal means the action stays "pending",
	// is re-selected by GetPendingActions every action tick (~60 s), and is PAID
	// AGAIN -- the 2026-05 mainnet shape, 34 duplicate action groups / 68 extra
	// payouts. Three of the ways it is lost cannot be fixed node-locally because
	// they change what the chain records, so they gate here:
	//
	//   A  state-processing: a `vsc.actions` header whose JSON fails to decode
	//      was skipped by a bare `if err == nil`, costing settlement for the
	//      WHOLE FLEET (every node agrees, so every node re-pays). Gated: if the
	//      ops list survived the decode error, settle from it anyway. Unknown and
	//      malformed `cleared_ops` degrades safely -- IndexActions ignores an
	//      undecodable bitmap and every unstake takes the full delay.
	//   B  state-processing: settlement was also skipped while the chain was
	//      processing-suspended, although the gateway keeps paying through a
	//      suspension and `vsc.fr_sync` right beside it has no such gate.
	//      A suspension must stop new user intent, not the bookkeeping that
	//      records payouts already made. Gated: settle regardless of suspension.
	//      (Latent today -- RecoveryMultisigAccounts is populated nowhere, so
	//      vsc.recovery_suspend is refused -- but armed by one config line.)
	//   C  gateway/multisig: executeActions appended an action id to executedOps
	//      BEFORE its own skip guards (non-"hive:" destination, unformattable
	//      amount), so a withdrawal the gateway deliberately did NOT pay still
	//      settled to "complete". The user's L2 debit already happened, so that
	//      is value gone with nothing pending and nothing to retry -- the
	//      opposite failure to A and B. Gated: append only where the op is
	//      produced. (Latent today: the only non-"hive:" destinations are
	//      eth:/did:pkh: for assets eth and usdc, which are not core-ledger
	//      assets, so GetBalance returns 0 and the withdrawal is refused for
	//      insufficient balance. Armed the moment anything credits eth or usdc
	//      in the core ledger.)
	//
	// WHY ONE GATE FOR ALL THREE: B changes how a header is interpreted and C
	// changes what a header contains. Flipping them apart would have nodes
	// settling a batch built under the other rule. C also re-indexes
	// executedOps, whose POSITIONS are the bit indexes of the ClearedOps bitmap
	// (multisig.go: bs.SetBit(&bs, idx, 1)), so a mixed fleet computes different
	// cleared sets and different txids and payouts stall until it converges.
	//
	// DEPLOY DISCIPLINE: same as BondInclusionActivationHeight -- pin a height
	// far enough out that every node is upgraded before it, never a height in
	// the past (a reindex would then replay history under the new rule and
	// diverge from nodes that did not).
	//
	// The node-local half of this bug class is NOT gated and ships
	// unconditionally: ExecuteComplete returns its error and its callers
	// fail-stop (ledger.go, ledger_system.go, state_engine.go), and
	// reconcilePendingActions reports an action left pending past its payout
	// window. Those change no chain state.
	GatewaySettlementParityHeight uint64 `json:"gatewaySettlementParityHeight,omitempty"`

	// MaxNewMembersPerElection (audit F6 / THORChain NumberOfNewNodesPerChurn)
	// caps how many NEW members (accounts not in the previous ratified election)
	// the bond inclusion gate admits in a single election. The maturity window
	// staggers INDIVIDUAL stakers, but a coordinated cohort that all matures on
	// the same boundary would otherwise enter atomically in ONE election — a
	// majority flip with no per-epoch reaction window. The cap admits only the
	// highest-effective-stake subset of new entrants per election; the rest
	// wait for subsequent elections, so a hostile cohort enters GRADUATED (a
	// few seats per epoch) instead of all at once. 0 == disabled (no cap — the
	// safe inert default; only meaningful when the bond gate is active, and
	// only consulted then). It does NOT cap incumbents or floor-guard
	// backfills (those are not "new"), so it can never fight the floor guard.
	MaxNewMembersPerElection int `json:"maxNewMembersPerElection,omitempty"`

	// MaxNewMembersActivationHeight gates the churn cap's 0→N cutover (pruned-
	// methodology, 4-lens: the cap change is a consensus-critical ELECTION input).
	// Like BondInclusionActivationHeight / VaultRotationV2ActivationHeight, the cap
	// is INERT until this height is pinned and reached, so the value change flips on
	// EVERY node at one deterministic block — NOT at whenever each node swaps
	// binaries. A bare value (no height) lets a rolling upgrade run old-binary
	// (cap=0) and new-binary (cap=N) nodes side by side, computing DIFFERENT election
	// member sets for the same election → BLS won't aggregate → the epoch/rotation
	// stalls (a determinism break in the election mechanism underlying blocks/TSS/
	// oracle). Pin a FUTURE epoch-boundary height with lead time, identical on every
	// node. 0 = disabled (inert; the safe default — the cap does nothing until pinned).
	MaxNewMembersActivationHeight uint64 `json:"maxNewMembersActivationHeight,omitempty"`

	// BondInclusionEstablishedGraceBlocks is the established-member exception to
	// the inclusion window (operator requirement). A witness that has served as
	// a RATIFIED committee member in at least one past election ("established")
	// does NOT have to re-pass the 3-day window for the stake it was already
	// ratified for — even if it drops out — for up to this many blocks of
	// absence (2 weeks @ 3s = 403,200). The exempt amount is capped at
	// min(current balance, last-ratified weight), so it can ONLY restore
	// already-earned, already-ratified power — NEW stake (top-ups, or anyone's
	// fresh deposits) still goes through the window, and an account-sale cannot
	// fast-track new stake. The exception is purely ADDITIVE (effective stake =
	// max(matured, grandfather, established)); it can never lower a member's
	// stake or evict an established member who still holds their bond. Gone for
	// LONGER than this grace ⇒ the exception expires and the member must
	// re-mature. 0 == disabled. Only consulted when the bond gate is active.
	BondInclusionEstablishedGraceBlocks uint64 `json:"bondInclusionEstablishedGraceBlocks,omitempty"`

	// SafetySlashWindows is the schedule of half-open [Start, End) block-height
	// ranges over which verifiable-fault PRINCIPAL slashing (the HIVE_CONSENSUS
	// bond debit in slashForEvidenceIfPolicyAllows → SafetySlashConsensusBond) is
	// IN FORCE. Outside every window the detectors still run and log but never
	// touch the ledger. Semantics (see SafetySlashActive):
	//   - empty / nil → slashing is never active (inert; the safe default).
	//   - End == 0    → open-ended: active from Start onward. Only the FINAL
	//                   window may be open-ended.
	//   - End != 0    → active for Start <= h < End (End exclusive).
	// An on→off→on cycle is expressed by closing the current window (set its End)
	// and APPENDING a new one — never by editing an existing entry. Kept as its OWN
	// per-network schedule (NOT folded into the v0.2.0 version line) because
	// principal slashing is on a more cautious maturity timeline than the rest of
	// v0.2.0 and must be stageable independently.
	//
	// CONSENSUS-CRITICAL: the slash changes ledger state, so every boundary MUST be
	// a fixed network-wide constant, identical on every node (reindex or not). Any
	// boundary at or below current chain head is FROZEN history — live nodes already
	// ran each past block's slash/no-slash path, so a reindex on a binary that moved
	// a past boundary would debit (or skip) different bonds and diverge, exactly
	// like EvmAddressChecksumHeight. Only ever APPEND a window, or set the End of the
	// final still-future window, STRICTLY ABOVE chain head, with every witness
	// upgraded BEFORE Hive reaches it. A malformed schedule (overlapping, out of
	// order, or mid-list open-ended) is rejected by ValidSafetySlashWindows, which
	// is asserted against every shipped config in tests.
	SafetySlashWindows []HeightWindow `json:"safetySlashWindows,omitempty"`

	// GovernanceProposalExpiryBlocks is how long a witness-vote governance
	// proposal (vsc.slash_restore / vsc.reserve_payout) stays open to collect
	// approvals, in L1 blocks. A proposal that has not crossed the 2/3 threshold
	// by creationBlock+this is closed. For a slash_restore the effective window
	// is additionally capped to the slash's remaining pending time
	// (min(expiry, maturity−creation) — see governance.EffectiveExpiry); it never
	// extends the slash's fixed maturity. CONSENSUS-CRITICAL: the tally/expiry
	// decision changes ledger state, so this is a fixed network-wide constant
	// every node shares. 0 falls back to DefaultGovernanceProposalExpiryBlocks.
	GovernanceProposalExpiryBlocks uint64 `json:"governanceProposalExpiryBlocks,omitempty"`

	// VersionProposalExpiryEpochs is the hard deadline (in election epochs) for a
	// vsc.propose_consensus_version candidate: a proposal that has not been adopted
	// by creationEpoch+this is pruned at election build. Long enough to schedule a
	// rollout in advance and let the fleet upgrade (~2 weeks at 6h/epoch), short
	// enough that stale candidates don't linger. 0 falls back to
	// DefaultVersionProposalExpiryEpochs.
	VersionProposalExpiryEpochs uint64 `json:"versionProposalExpiryEpochs,omitempty"`

	// VersionProposalFastFailEpochs is the no-traction window: a candidate older
	// than this that has attracted no stake beyond its own proposer is pruned early
	// (kills junk/poison well before the hard deadline). 0 falls back to
	// DefaultVersionProposalFastFailEpochs.
	VersionProposalFastFailEpochs uint64 `json:"versionProposalFastFailEpochs,omitempty"`

	// ---- POA admission batch (consensus version 0.7.0) ----
	//
	// These four are consensus-critical ELECTION/LEDGER inputs, but unlike
	// BondInclusion*/VaultRotationV2*/MaxNewMembers* they carry NO dedicated
	// activation height: the whole POA batch activates off the chain-active
	// consensus version (consensusversion.Version0_7_0Active), which is the
	// repo's preferred idiom — a feature cannot switch on before a stake
	// supermajority attests it is RUNNING code that implements it, so a laggard
	// is excluded from the committee rather than silently forking across a
	// height gap. See modules/common/consensusversion/feature_gates.go.

	// PoaAdmitVoteWindowBlocks is how long a vsc.admit_vote proposal stays open
	// to collect seat approvals, in L1 blocks (~3 days at 3s/block on mainnet).
	// A proposal that has not crossed the ceil(2/3) seat threshold by
	// openHeight+this is closed and the candidate is not seated. 0 falls back to
	// DefaultPoaAdmitVoteWindowBlocks.
	PoaAdmitVoteWindowBlocks uint64 `json:"poaAdmitVoteWindowBlocks,omitempty"`

	// PoaExitHaltBlocks is the collateral exit-halt: how long after a seat LEAVES
	// the elected set its consensus bond stays unwithdrawable, in L1 blocks (~3
	// days at 3s/block on mainnet). It closes "steal, leave the set, pull the
	// collateral and run" — the halt must exceed (theft-detection latency +
	// slash-execution time). It composes as a MAX with the existing 5-epoch
	// unstake maturity, it does not replace it. 0 falls back to
	// DefaultPoaExitHaltBlocks.
	PoaExitHaltBlocks uint64 `json:"poaExitHaltBlocks,omitempty"`

	// PoaMaxNewMembersPerElection is the POA churn cap: how many NEW members a
	// single election may admit once the POA batch is active. It exists because
	// MaxNewMembersPerElection is gated on MaxNewMembersActivationHeight, which
	// is 0 (inert) on every shipped network — so the pre-existing cap is dead
	// code today. This one activates off the version gate instead, so no future
	// height has to be pinned (and mis-pinning it cannot split the member set).
	// If MaxNewMembersActivationHeight is ever pinned, that value wins and this
	// is not consulted. 0 falls back to DefaultPoaMaxNewMembersPerElection.
	PoaMaxNewMembersPerElection int `json:"poaMaxNewMembersPerElection,omitempty"`
}

// POA admission batch defaults (used when a network pins no explicit value).
const (
	// ~3 days at 3s/block.
	DefaultPoaAdmitVoteWindowBlocks uint64 = 3 * 28800
	// ~3 days at 3s/block. Must exceed theft-detection + slash-execution latency.
	DefaultPoaExitHaltBlocks uint64 = 3 * 28800
	// One new seat per election interval: a suspicious admission wave is visible
	// and reactable rather than atomic.
	DefaultPoaMaxNewMembersPerElection int = 1
)

// PoaSeatWeight is the consensus weight of one ratified POA seat. It is a
// CONSTANT, deliberately not configurable: the whole point of flat seat-weight
// is that no per-network knob can reintroduce stake-proportional weight (a whale
// holding >=2/3 of stake otherwise holds >=2/3 of forging weight, which is the
// capture vector POA exists to close). 1 keeps every ceil(2W/3) threshold in the
// codebase exact on small integers — with 20 seats, 2/3 resolves to 14.
const PoaSeatWeight uint64 = 1

// EffectivePoaAdmitVoteWindow is the admit-vote window in force, falling back to
// the default when a network pins nothing. Pure function of config — every node
// resolves it identically.
func (cp ConsensusParams) EffectivePoaAdmitVoteWindow() uint64 {
	if cp.PoaAdmitVoteWindowBlocks == 0 {
		return DefaultPoaAdmitVoteWindowBlocks
	}
	return cp.PoaAdmitVoteWindowBlocks
}

// EffectivePoaExitHalt is the collateral exit-halt in force, falling back to the
// default when a network pins nothing. Pure function of config.
func (cp ConsensusParams) EffectivePoaExitHalt() uint64 {
	if cp.PoaExitHaltBlocks == 0 {
		return DefaultPoaExitHaltBlocks
	}
	return cp.PoaExitHaltBlocks
}

// PoaVoteDepartureHalts is how many exit-halt windows a seat keeps its
// admission vote after it stops being seated (POA-3, consensus 0.9.0). Long
// enough that an outage taking honest seats out of the committee for days does
// not hand the 2/3 bar to the seats that stayed; short enough that a seat set
// which lost members for good can admit again (mainnet ~30 days, testnet ~2.5
// days).
const PoaVoteDepartureHalts = 10

// EffectivePoaVoteDeparture is the admission-vote departure window in blocks:
// PoaVoteDepartureHalts exit-halt windows, saturating instead of wrapping.
func (cp ConsensusParams) EffectivePoaVoteDeparture() uint64 {
	h := cp.EffectivePoaExitHalt()
	if h > ^uint64(0)/PoaVoteDepartureHalts {
		return ^uint64(0)
	}
	return h * PoaVoteDepartureHalts
}

// EffectivePoaMaxNewMembers is the POA churn cap in force. A negative pin is
// treated as "unset" rather than as a cap of 0 (which would mean "admit nobody,
// ever" — a silent liveness stop), so a mis-signed config cannot wedge admission.
func (cp ConsensusParams) EffectivePoaMaxNewMembers() int {
	if cp.PoaMaxNewMembersPerElection <= 0 {
		return DefaultPoaMaxNewMembersPerElection
	}
	return cp.PoaMaxNewMembersPerElection
}

// DefaultGovernanceProposalExpiryBlocks is the fallback proposal voting window
// (~3 days at 3s/block) used when a network pins no explicit value.
const DefaultGovernanceProposalExpiryBlocks uint64 = 3 * 28800

// DefaultVersionProposalExpiryEpochs (~2 weeks at 6h/epoch) is the fallback
// hard deadline for a consensus-version proposal.
const DefaultVersionProposalExpiryEpochs uint64 = 56

// DefaultVersionProposalFastFailEpochs (~2 days at 6h/epoch) is the fallback
// no-traction window after which a candidate with no stake beyond its proposer is pruned.
const DefaultVersionProposalFastFailEpochs uint64 = 8

const (
	// SafetySlashBurnDelay3dBlocks is the original ~3-day pending-burn window
	// (mirrors safetyslash.DefaultSafetySlashBurnDelayBlocks; kept here to avoid a
	// params→safety_slash import just for the gate). Used below the v0.3.0 line.
	SafetySlashBurnDelay3dBlocks uint64 = 3 * 28800
	// SafetySlashBurnDelay7dBlocks is the extended ~7-day pending-burn window, in
	// force once the chain-active consensus version reaches 0.3.0 (the v0.3.0
	// governance batch — see consensusversion.SafetySlashBurnDelay7dActive). The
	// 7d/3d choice is resolved in state-processing from the version active at the
	// slash's own height, NOT a raw activation height, so it flips in lockstep with
	// the governance slash_restore op it backs.
	SafetySlashBurnDelay7dBlocks uint64 = 7 * 28800
)

// HeightWindow is a half-open [Start, End) range of L1 block heights. End == 0
// means open-ended (no upper bound). Used by SafetySlashWindows to schedule
// on/off cycles of a consensus rule; see ValidSafetySlashWindows for the
// well-formedness invariant a schedule of these must satisfy.
type HeightWindow struct {
	Start uint64 `json:"start"`
	End   uint64 `json:"end,omitempty"`
}

// ───── Named activation predicates (Ethereum ChainConfig style) ─────
//
// Each height-gated rule on ConsensusParams gets a single named predicate so the
// "is feature X active at this height" question lives in one place — including the
// `0 == disabled` convention where it applies. Use these at the call site instead
// of bare numeric comparisons, so a future tweak to a gate's semantics (e.g. `>`
// vs `>=`, or pulling in a network check) is a one-line edit, not a grep.

// EvmAddressChecksumActive returns true at blockHeight when EIP-55 normalization
// of EVM destination addresses on gateway deposits should be applied. Zero
// height means the feature is disabled entirely (legacy verbatim casing).
func (cp ConsensusParams) EvmAddressChecksumActive(blockHeight uint64) bool {
	return cp.EvmAddressChecksumHeight != 0 && blockHeight >= cp.EvmAddressChecksumHeight
}

// NOTE: the v0.2.0 batch resolvers (Version0_2_0Active / WitnessKeyStrictActive /
// ContractUpdateTimelockActive / GatewayDecentralizationActive) moved to
// modules/common/consensusversion/feature_gates.go and now take the chain-active
// consensus version (resolved from the on-chain election) instead of a block
// height — see V0_2_0 there. SafetySlashActive and BondInclusionActive keep their
// OWN heights below because they must be stageable independently of the v0.2.0
// version line (see each predicate's note).

// SafetySlashActive reports whether verifiable-fault principal (HIVE_CONSENSUS
// bond) slashing is in force at blockHeight — true iff blockHeight falls within
// one of the configured SafetySlashWindows. An empty schedule is never active; a
// final window with End == 0 is active from its Start onward. Call sites gate the
// ledger debit on this so the decision is a pure function of (schedule, height)
// and replays identically on every node. Assumes a well-formed schedule
// (ValidSafetySlashWindows); the lookup itself tolerates any slice but a
// malformed schedule's meaning is only defined once it passes validation.
func (cp ConsensusParams) SafetySlashActive(blockHeight uint64) bool {
	for _, w := range cp.SafetySlashWindows {
		if blockHeight >= w.Start && (w.End == 0 || blockHeight < w.End) {
			return true
		}
	}
	return false
}

// ValidSafetySlashWindows reports an error if the SafetySlashWindows schedule is
// malformed. Well-formed means a sorted list of disjoint half-open [Start, End)
// intervals in which every window is non-empty (Start < End) and only the FINAL
// window may be open-ended (End == 0). An empty schedule is valid (slashing never
// active). Because the slash debit is replay-derived, a malformed schedule would
// diverge nodes, so this is asserted against every shipped network config in
// tests — a bad constant fails the build rather than forking the chain at runtime.
func (cp ConsensusParams) ValidSafetySlashWindows() error {
	ws := cp.SafetySlashWindows
	for i, w := range ws {
		last := i == len(ws)-1
		if w.End == 0 {
			if !last {
				return fmt.Errorf("safety slash window %d {start:%d}: only the final window may be open-ended (End == 0)", i, w.Start)
			}
			continue // open-ended final window: nothing after it to order against
		}
		if w.End <= w.Start {
			return fmt.Errorf("safety slash window %d: End (%d) must be greater than Start (%d)", i, w.End, w.Start)
		}
		if !last && w.End > ws[i+1].Start {
			return fmt.Errorf("safety slash windows %d and %d overlap or are out of order: End %d > next Start %d", i, i+1, w.End, ws[i+1].Start)
		}
	}
	return nil
}

// GovernanceProposalExpiry returns the configured proposal voting window in L1
// blocks, falling back to DefaultGovernanceProposalExpiryBlocks when unset (0).
func (cp ConsensusParams) GovernanceProposalExpiry() uint64 {
	if cp.GovernanceProposalExpiryBlocks == 0 {
		return DefaultGovernanceProposalExpiryBlocks
	}
	return cp.GovernanceProposalExpiryBlocks
}

// VersionProposalExpiry returns the consensus-version-proposal hard deadline in
// epochs, falling back to DefaultVersionProposalExpiryEpochs when unset (0).
func (cp ConsensusParams) VersionProposalExpiry() uint64 {
	if cp.VersionProposalExpiryEpochs == 0 {
		return DefaultVersionProposalExpiryEpochs
	}
	return cp.VersionProposalExpiryEpochs
}

// VersionProposalFastFail returns the no-traction window in epochs, falling back
// to DefaultVersionProposalFastFailEpochs when unset (0).
func (cp ConsensusParams) VersionProposalFastFail() uint64 {
	if cp.VersionProposalFastFailEpochs == 0 {
		return DefaultVersionProposalFastFailEpochs
	}
	return cp.VersionProposalFastFailEpochs
}

// BondInclusionActive reports whether the bond inclusion-window maturity gate
// applies to an election generated at blockHeight. Unlike the version-gated
// v0.2.0 batch, the bond window keeps its OWN activation height: it must activate
// only AFTER a committee has formed and witnesses have a full window of stake
// history — activating it the instant the floor reaches 0.2.0 (which ephemeral
// nets pin low) would leave fresh stake unmatured. So activationHeight==0 disables
// it entirely (legacy raw HIVE_CONSENSUS read); otherwise it applies at
// blockHeight >= activationHeight. NOTE: the window length W
// (BondInclusionWindowBlocks) being 0 also disables the maturity requirement even
// when active — handled inside maturedConsensusStake — so callers gate on this
// predicate AND pass W through.
func (cp ConsensusParams) BondInclusionActive(blockHeight uint64) bool {
	return cp.BondInclusionActivationHeight != 0 && blockHeight >= cp.BondInclusionActivationHeight
}

// VaultRotationV2Enabled reports whether the BTC TSS vault-rotation-v2 cutover is
// live at blockHeight (Build Map §7 N1). Deterministic: a pure function of the
// per-network activation height, so every node flips identically. 0 = disabled
// (inert). When true, the BTC vault key rotates by fresh keygen-per-generation
// instead of reshare — PER-KEYID (only the BTC vault key; other chains keep
// reshare, so the shared committee/reshare loop is not frozen).
func (cp ConsensusParams) VaultRotationV2Enabled(blockHeight uint64) bool {
	return cp.VaultRotationV2ActivationHeight != 0 && blockHeight >= cp.VaultRotationV2ActivationHeight
}

// MaxNewMembersActive reports whether the churn cap is in force at blockHeight.
// Deterministic pure function of the per-network activation height, so the 0→N
// cutover flips identically on every node (mirrors BondInclusionActive /
// VaultRotationV2Enabled). 0 = disabled (inert).
func (cp ConsensusParams) MaxNewMembersActive(blockHeight uint64) bool {
	return cp.MaxNewMembersActivationHeight != 0 && blockHeight >= cp.MaxNewMembersActivationHeight
}

// EffectiveMaxNewMembers is the churn cap in force at blockHeight: the configured
// MaxNewMembersPerElection once MaxNewMembersActive, else 0 (disabled). Election
// enforcement MUST read this, never the raw field, so a rolling binary upgrade
// cannot split the election member set before the pinned cutover height.
func (cp ConsensusParams) EffectiveMaxNewMembers(blockHeight uint64) int {
	if cp.MaxNewMembersActive(blockHeight) {
		return cp.MaxNewMembersPerElection
	}
	return 0
}

// TssIndexed returns true at blockHeight when TSS state should be indexed for this
// network. Callers that need network-aware gating (e.g. "only gate on testnet")
// should keep their explicit OnTestnet/OnMainnet check around this predicate.
func (cp ConsensusParams) TssIndexed(blockHeight uint64) bool {
	return blockHeight >= cp.TssIndexHeight
}

// ElectionDupeFixActive returns true at epoch when the election-result dedup
// fix is in force. Below this epoch the legacy behavior (no dedup) applies.
func (cp ConsensusParams) ElectionDupeFixActive(epoch uint64) bool {
	return epoch >= cp.ElectionDupeFixEpoch
}

// PendulumSeedConfigured returns true when this network has a pendulum
// settlement bootstrap epoch configured (i.e. PendulumSeedEpoch != 0). Used to
// gate the one-time bootstrap marker write on chains that pre-date settlement.
func (cp ConsensusParams) PendulumSeedConfigured() bool {
	return cp.PendulumSeedEpoch != 0
}

// PinnedVersionFloor returns the config-pinned consensus floor that applies to an election
// creating newEpoch, or the zero version when no pin applies (ConsensusVersionFloorEpoch is
// 0, or newEpoch precedes it). Deterministic: a pure function of network config and newEpoch
// that does not depend on the node's own running version, so every node resolves the identical
// floor. The election proposer raises its floor to this value and never lowers an already-higher
// floor.
func (cp ConsensusParams) PinnedVersionFloor(newEpoch uint64) consensusversion.Version {
	if cp.ConsensusVersionFloorEpoch == 0 || newEpoch < cp.ConsensusVersionFloorEpoch {
		return consensusversion.Version{}
	}
	return consensusversion.Version{
		Major:     cp.ConsensusVersionFloorMajor,
		Consensus: cp.ConsensusVersionFloorConsensus,
	}
}

type TssParams struct {
	ReshareSyncDelay      time.Duration `json:"reshareSyncDelay,omitempty"`
	ReshareTimeout        time.Duration `json:"reshareTimeout,omitempty"`
	DefaultTimeout        time.Duration `json:"defaultTimeout,omitempty"`
	MessageRetryDelay     time.Duration `json:"messageRetryDelay,omitempty"`
	BufferedMessageMaxAge time.Duration `json:"bufferedMessageMaxAge,omitempty"`
	RpcTimeout            time.Duration `json:"rpcTimeout,omitempty"`
	CommitDelay           time.Duration `json:"commitDelay,omitempty"`
	WaitForSigsTimeout    time.Duration `json:"waitForSigsTimeout,omitempty"`
	RotateInterval        uint64        `json:"rotateInterval,omitempty"`
	SignInterval          uint64        `json:"signInterval,omitempty"`
	ReadinessOffset       uint64        `json:"readinessOffset,omitempty"`
	// PreParamsTimeout is the maximum time to spend generating Paillier
	// key pairs and safe primes for TSS. Defaults to 1 minute if zero.
	// Set higher (e.g. 10m) in test/CI environments where multiple nodes
	// compete for CPU and prime generation takes longer.
	PreParamsTimeout time.Duration `json:"preParamsTimeout,omitempty"`
	// SolvencyGapSats is the BTC solvency watch's tolerance (N4, from 0.13.0;
	// modules/oracle/chain/solvency_watch.go): a witness votes insolvent only
	// when the confirmed, unreserved UTXOs of the BTC contract's book that its
	// own bitcoind no longer has add up to MORE than this many satoshis. A
	// witness's own threshold for its vote, not a consensus input: the halt is
	// decided by 2/3 of the weight voting the same way.
	// Handled by the reflection Marshal/Unmarshal above as a uint64 field.
	SolvencyGapSats uint64 `json:"solvencyGapSats,omitempty"`
}

// MarshalJSON serializes TssParams with durations as human-readable
// strings (e.g. "5s", "2m") and uint64 fields as numbers.
func (t TssParams) MarshalJSON() ([]byte, error) {
	m := make(map[string]interface{})
	v := reflect.ValueOf(t)
	rt := v.Type()
	for i := 0; i < rt.NumField(); i++ {
		tag := rt.Field(i).Tag.Get("json")
		key, _, _ := strings.Cut(tag, ",")
		field := v.Field(i)
		switch field.Kind() {
		case reflect.Int64: // time.Duration
			dur := field.Interface().(time.Duration)
			if dur != 0 {
				m[key] = dur.String()
			}
		case reflect.Uint64:
			val := field.Uint()
			if val != 0 {
				m[key] = val
			}
		}
	}
	return json.Marshal(m)
}

// UnmarshalJSON deserializes TssParams from a JSON object where
// durations are human-readable strings and intervals are numbers.
// Only fields present in the JSON are overwritten.
func (t *TssParams) UnmarshalJSON(data []byte) error {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return err
	}
	v := reflect.ValueOf(t).Elem()
	rt := v.Type()
	for i := 0; i < rt.NumField(); i++ {
		tag := rt.Field(i).Tag.Get("json")
		key, _, _ := strings.Cut(tag, ",")
		raw, ok := m[key]
		if !ok {
			continue
		}
		field := v.Field(i)
		switch field.Kind() {
		case reflect.Int64: // time.Duration
			var s string
			if err := json.Unmarshal(raw, &s); err != nil {
				return fmt.Errorf("field %s: expected duration string: %w", key, err)
			}
			d, err := time.ParseDuration(s)
			if err != nil {
				return fmt.Errorf("field %s: %w", key, err)
			}
			field.Set(reflect.ValueOf(d))
		case reflect.Uint64:
			var n uint64
			if err := json.Unmarshal(raw, &n); err != nil {
				return fmt.Errorf("field %s: expected number: %w", key, err)
			}
			field.SetUint(n)
		}
	}
	return nil
}

var DefaultTssParams = TssParams{
	ReshareSyncDelay:      5 * time.Second,
	ReshareTimeout:        2 * time.Minute,
	DefaultTimeout:        1 * time.Minute,
	MessageRetryDelay:     1 * time.Second,
	BufferedMessageMaxAge: 1 * time.Minute,
	RpcTimeout:            30 * time.Second,
	CommitDelay:           5 * time.Second,
	WaitForSigsTimeout:    6 * time.Second,
	// 100,000 sats = 0.001 BTC. A conservative in-flight/rounding tolerance for
	// the BTC keysign SIGNAL fail-safe: small relative to the vault's holdings
	// yet large enough to swallow an uncredited deposit or mempool-lag blip so
	// the local probe never spuriously freezes signing. Used by mainnet, testnet
	// AND devnet (all take DefaultTssParams — system-config.go:257/352/420); only
	// mocknet takes MocknetTssParams, which sets the same value below. It is inert
	// on networks with no BTC oracle contract because the gate short-circuits when
	// OracleParams().ContractId("BTC") is empty. The primary, durable freeze is
	// the deterministic vsc.tss_halt FLAG, not this tolerance.
	SolvencyGapSats: 100_000,
}

// DevnetTssParams (RV re-verify): devnet is an isolated, ephemeral network
// (fresh per run, all nodes share this exact config), so the wall-clock cost of
// a devnet run is dominated by TSS timeouts, NOT by CPU — a reshare that fails
// or stalls waits out the full 2-minute ReshareTimeout before the retry. These
// slashed timeouts make devnet/regression runs converge in seconds instead of
// minutes. Safe because every devnet node reads the same values (deterministic),
// and mainnet/testnet keep DefaultTssParams untouched. WaitForSigsTimeout stays
// at 6s so BLS signature collection is not starved on a slow local node.
var DevnetTssParams = TssParams{
	ReshareSyncDelay:      1 * time.Second,
	ReshareTimeout:        20 * time.Second,
	DefaultTimeout:        15 * time.Second,
	MessageRetryDelay:     500 * time.Millisecond,
	BufferedMessageMaxAge: 30 * time.Second,
	RpcTimeout:            10 * time.Second,
	CommitDelay:           1 * time.Second,
	WaitForSigsTimeout:    6 * time.Second,
	SolvencyGapSats:       100_000,
}

var MocknetTssParams = TssParams{
	ReshareSyncDelay:      1 * time.Second,
	ReshareTimeout:        2 * time.Minute,
	DefaultTimeout:        1 * time.Minute,
	MessageRetryDelay:     500 * time.Millisecond,
	BufferedMessageMaxAge: 30 * time.Second,
	RpcTimeout:            10 * time.Second,
	CommitDelay:           1 * time.Second,
	WaitForSigsTimeout:    6 * time.Second,
	// Same BTC keysign solvency tolerance as DefaultTssParams, so mocknet (the
	// only config that uses these params — system-config.go:472) calibrates
	// identically once vault addresses are configured. Inert until the M1.1b
	// observation is wired.
	SolvencyGapSats: 100_000,
}

type OracleParams struct {
	// ChainContracts maps chain symbols (e.g. "BTC") to their
	// relay mapping contract IDs.
	ChainContracts map[string]string `json:"chainContracts,omitempty"`

	// ZKVerifierChains lists chain symbols whose headers are provided by
	// a ZK prover submitting directly to a verifier contract. When a chain
	// is in this map, the oracle skips BLS relay for it.
	ZKVerifierChains map[string]string `json:"zkVerifierChains,omitempty"`

	// EvmBridgeContracts maps EVM chain symbols (e.g. "ETH") to the bridge
	// (account-mapping evm-mapping-contract) contract IDs. Each bridge's vault
	// is its "primary" TSS key, which the key-custody rules cover from 0.13.0
	// (consensusversion.EvmVaultCustodyActive). Consensus input: every node of a
	// network must carry the same map, as with ChainContracts["BTC"].
	EvmBridgeContracts map[string]string `json:"evmBridgeContracts,omitempty"`

	// EvmBridgeFromHeight is, per symbol of EvmBridgeContracts, the Hive block
	// height from which that bridge is a consensus input (C-R2). A bridge that
	// a later build adds would otherwise change unstake results (C2) on the
	// nodes that run that build from the moment they start it. Ship a bridge
	// with a height the chain has not reached; nodes still on an older build
	// at that height stop agreeing, as at any consensus upgrade. A bridge with
	// no height is never a consensus input, and a node refuses to start with
	// one (ValidateEvmBridges).
	//
	// DEPLOY ORDER (GLAM-1, any Glamsterdam-priced chain): the bridge owner MUST
	// set the default ETH payout gas limit with setETHGasLimit (ETHGasLimitKey,
	// "egl", an Operational proposal) BEFORE the bridge pays anyone. The payout
	// gas falls back to the unmap's own gas_limit, then egl, then
	// constants.ETHTransferGas = 21,000 — and 21,000 only pays a transfer to an
	// account that ALREADY EXISTS. Under EIP-8037 state-creation pricing a
	// transfer that CREATES its recipient costs ~207,000, so with egl unset every
	// swap payout to a fresh wallet mines status 0 and loses its fee (the value
	// is held/refunded, so nothing is stolen). Live on Sepolia since 2026-10-06;
	// no mainnet date yet. Devnet SWAP-SAFETY S10/S11 failed exactly this way
	// while S9 passed, because S9 pays the depositor, an address that exists.
	// 250,000 is the value the harness and the contract default both use.
	EvmBridgeFromHeight map[string]uint64 `json:"evmBridgeFromHeight,omitempty"`

	// Deprecated: use ChainContracts["BTC"] instead.
	BtcContractId string `json:"btcContractId,omitempty"`

	// BtcL1BaseURL: UNUSED. It fed the staged M1.1b balance probe, which never
	// shipped (it parsed the binary supply "s" as a decimal and summed a static
	// address list). The N4 solvency watch reads each witness's own bitcoind
	// (the oracle's chain RPC) instead. Kept so existing sysconfig files load.
	BtcL1BaseURL string `json:"btcL1BaseURL,omitempty"`

	// BtcVaultAddresses: UNUSED (see BtcL1BaseURL). The N4 watch reads the
	// contract's UTXO registry ("r"/"u-", lib/btcvault/utxo.go) instead of an
	// address list. Kept so existing sysconfig files load.
	BtcVaultAddresses []string `json:"btcVaultAddresses,omitempty"`
}

// HasZKVerifier returns true if the given chain uses ZK proof verification
// instead of oracle BLS relay.
func (o OracleParams) HasZKVerifier(symbol string) bool {
	if o.ZKVerifierChains == nil {
		return false
	}
	_, ok := o.ZKVerifierChains[symbol]
	return ok
}

// EvmBridgeContractIds returns the id of each EVM bridge contract that is a
// consensus input at height (its EvmBridgeFromHeight is set and <= height),
// sorted so every node iterates them in one order.
func (o OracleParams) EvmBridgeContractIds(height uint64) []string {
	ids := make([]string, 0, len(o.EvmBridgeContracts))
	for sym, c := range o.EvmBridgeContracts {
		if from, ok := o.EvmBridgeFromHeight[sym]; c != "" && ok && from <= height {
			ids = append(ids, c)
		}
	}
	sort.Strings(ids)
	return ids
}

// EvmVaultKeyIds returns the TSS key id of each EVM bridge's vault
// (<contract id>-primary) that is a consensus input at height (its
// EvmBridgeFromHeight is set and <= height), sorted so every node iterates
// them in one order.
func (o OracleParams) EvmVaultKeyIds(height uint64) []string {
	ids := make([]string, 0, len(o.EvmBridgeContracts))
	for sym, c := range o.EvmBridgeContracts {
		if from, ok := o.EvmBridgeFromHeight[sym]; c != "" && ok && from <= height {
			ids = append(ids, c+"-primary")
		}
	}
	sort.Strings(ids)
	return ids
}

// ValidateEvmBridges refuses an EVM bridge without an activation height
// (EvmBridgeFromHeight), which would otherwise never be a consensus input.
func (o OracleParams) ValidateEvmBridges() error {
	for sym, c := range o.EvmBridgeContracts {
		if _, ok := o.EvmBridgeFromHeight[sym]; c != "" && !ok {
			return fmt.Errorf("EVM bridge %s (%s) has no evmBridgeFromHeight", sym, c)
		}
	}
	return nil
}

// ContractId returns the relay contract ID for the given chain symbol.
// Falls back to the legacy BtcContractId field for BTC.
func (o OracleParams) ContractId(symbol string) string {
	if o.ChainContracts != nil {
		if id, ok := o.ChainContracts[symbol]; ok {
			return id
		}
	}
	if symbol == "BTC" {
		return o.BtcContractId
	}
	return ""
}
