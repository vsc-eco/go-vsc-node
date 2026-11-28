package ledgerSystem

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"vsc-node/lib/vsclog"
	"vsc-node/modules/common"
	"vsc-node/modules/common/params"
	systemconfig "vsc-node/modules/common/system-config"
	ledger_db "vsc-node/modules/db/vsc/ledger"

	ethcommon "github.com/ethereum/go-ethereum/common"
	"go.mongodb.org/mongo-driver/mongo"
)

//Implementation notes:
//The ledger system should operate using a real oplog and virtual ledger
//For example, a deposit record has no oplog, but a virtual ledger op indicating deposit success
//Where as a transfer has an oplog signaling intent, which can be parsed into correct ledger ops to update balance.

// Transaction execution process:
// - Inclusion (hive or vsc)
// - Execution which produces (oplog)
// - Ledger update (virtual ledger)
// In summary:
// 1. TX execution -> 2. Oplog -> 3. Ledger update (locally calculated value)

var log = vsclog.Module("ledger")

// Hive produces one block every 3 seconds → 365.25 * 24 * 3600 / 3 blocks per year.
const HIVE_BLOCKS_PER_YEAR = uint64(10_519_200)

type ledgerSystem struct {
	BalanceDb ledger_db.Balances
	LedgerDb  ledger_db.Ledger
	ClaimDb   ledger_db.InterestClaims

	//Bridge actions are side effects that require secondary (outside of execution) processing to complete
	//Some examples are withdrawals, and stake/unstake operations. Other future operations might be applicable as well
	//Anything that requires on chain processing to complete
	ActionsDb ledger_db.BridgeActions

	// sconf is the network's system config. Per-network activation heights
	// (EvmAddressChecksumHeight, etc.) are read through it
	sconf systemconfig.SystemConfig
}

const (
	// PendulumNodesHBDBucket is the single global HBD-only bucket holding the
	// cumulative node-runner share since the last epoch close. The swap-time
	// SDK method credits it; the epoch settlement op drains it. The bucket is
	// stored as the Owner field on each LedgerRecord; the asset column ("hbd")
	// is queried separately, so the constant stays asset-suffix-free.
	PendulumNodesHBDBucket = "pendulum:nodes"
)

func (ls *ledgerSystem) PendulumDistribute(
	toAccount string,
	amount int64,
	txID string,
	blockHeight uint64,
) LedgerResult {
	if strings.TrimSpace(toAccount) == "" {
		return LedgerResult{Ok: false, Msg: "invalid destination"}
	}
	if amount <= 0 {
		return LedgerResult{Ok: false, Msg: "invalid amount"}
	}
	if txID == "" {
		return LedgerResult{Ok: false, Msg: "missing tx id"}
	}
	available := ls.PendulumBucketBalance(PendulumNodesHBDBucket, blockHeight)
	if available < amount {
		return LedgerResult{Ok: false, Msg: "insufficient pendulum nodes bucket balance"}
	}
	// SETTLE family: fail-stop on the write. Both rows are upserts by a
	// deterministic id, so a retry after a partial write lands the same two
	// rows once; returning Ok:false here left the epoch unsettled (wedge).
	blockingRetry(fmt.Sprintf("PendulumDistribute(%s)", txID), func() error {
		return ls.LedgerDb.StoreLedger(ledgerDistributeRows(txID, toAccount, amount, blockHeight)...)
	})
	return LedgerResult{Ok: true, Msg: "success"}
}

func ledgerDistributeRows(txID, toAccount string, amount int64, blockHeight uint64) []ledger_db.LedgerRecord {
	return []ledger_db.LedgerRecord{
		{
			Id:          txID + "#distribute_debit#" + toAccount,
			TxId:        txID,
			BlockHeight: blockHeight,
			Amount:      -amount,
			Asset:       "hbd",
			Owner:       PendulumNodesHBDBucket,
			Type:        "pendulum_distribute",
		},
		{
			Id:          txID + "#distribute_credit#" + toAccount,
			TxId:        txID,
			BlockHeight: blockHeight,
			Amount:      amount,
			Asset:       "hbd",
			Owner:       toAccount,
			Type:        "pendulum_distribute",
		},
	}
}

const (
	// LedgerTypeSafetySlashConsensus debits HIVE_CONSENSUS bond for safety faults.
	LedgerTypeSafetySlashConsensus = "safety_slash_consensus"
	// LedgerTypeSafetySlashHiveBurn is audit-only; must not count as spendable HIVE.
	LedgerTypeSafetySlashHiveBurn = "safety_slash_hive_burn"
	// LedgerTypeSafetySlashReserve credits the safety-slash residual to the
	// keyless insurance reserve (ProtocolSlashReserveAccount) INSTEAD of burning
	// it (destination change). The reserve is a keyless, no-owner INSURANCE
	// backstop with no extraction path — value never leaves it; it is NOT part
	// of the V/E collateral computation (the bond is collateral). Audit-only:
	// MUST be excluded from both spendable-HIVE aggregation sites (GetBalance
	// allow-list AND UpdateBalances deny-list switch), exactly like the burn
	// op-type, or the reserve would mint spendable HIVE.
	LedgerTypeSafetySlashReserve = "safety_slash_reserve"
	// LedgerTypeSafetySlashHiveBurnPending holds delayed burn on ProtocolSlashPendingBurnAccount.
	LedgerTypeSafetySlashHiveBurnPending = "safety_slash_hive_burn_pending"
	// LedgerTypeSafetySlashHiveBurnPendingRelease nets out pending when promoting to final burn.
	LedgerTypeSafetySlashHiveBurnPendingRelease = "safety_slash_hive_burn_pending_release"
	// LedgerTypeSafetySlashHiveBurnPendingFinalized marks a pending row as promoted (idempotency).
	LedgerTypeSafetySlashHiveBurnPendingFinalized = "safety_slash_hive_burn_pending_finalized"
	// LedgerTypeSafetySlashHiveBurnPendingCancelled marks a pending row as
	// cancelled before maturity. Paired with LedgerTypeSafetySlashHiveBurnPendingRelease
	// so the pending account nets to 0 and FinalizeMaturedSafetySlashBurns
	// will skip the row even if the cursor revisits it.
	LedgerTypeSafetySlashHiveBurnPendingCancelled = "safety_slash_hive_burn_pending_cancelled"
	// LedgerTypeSafetySlashConsensusReverse re-credits HIVE_CONSENSUS bond
	// previously debited by SafetySlashConsensusBond. Aggregated by
	// LedgerState.GetBalance(hive_consensus). Idempotent per (slashTxID,
	// kind, account) tuple.
	LedgerTypeSafetySlashConsensusReverse = "safety_slash_consensus_reverse"
	// LedgerTypeSafetySlashBurnFinalizeCursor is a single-row meta marker
	// (Owner=ProtocolSlashFinalizeCursorAccount, Amount=0, From=cursor height
	// as a decimal string) used by FinalizeMaturedSafetySlashBurns to bound
	// its scan window. Replaced (upserted by Id) every tick the cursor moves.
	LedgerTypeSafetySlashBurnFinalizeCursor = "safety_slash_burn_finalize_cursor"

	// safetySlashFinalizeCursorRowID is the deterministic Id used for the
	// single cursor row. Repeating writes upsert the same row.
	safetySlashFinalizeCursorRowID = "safety_slash_burn_finalize_cursor"

	// LedgerTypeReservePayoutDebit is the FIRST-EVER debit of the keyless
	// insurance reserve. A governance-approved payout (vsc.reserve_payout, ratified
	// by a 2/3 witness vote) removes value FROM ProtocolSlashReserveAccount as a
	// negative `hive` row. It is a protocol-meta row (excluded from spendable
	// balance, like the reserve credit it draws down) and is paired 1:1 with a
	// LedgerTypeReservePayoutCredit on the recipient so total `hive` supply is
	// conserved: held reserve value becomes spendable on the recipient, never
	// minted. The reserve is no longer a one-way sink — but the ONLY way out is a
	// supermajority-voted payout, capped at the reserve's available balance.
	LedgerTypeReservePayoutDebit = "reserve_payout_debit"
	// LedgerTypeReservePayoutCredit credits the payout recipient with SPENDABLE
	// `hive` (the make-whole disbursement). NOT a meta type — GetBalance must count
	// it so the recipient can use the funds.
	LedgerTypeReservePayoutCredit = "reserve_payout_credit"
	// LedgerTypeWithdrawRefund credits a withdrawal's amount back to its sender
	// when the gateway refunds it instead of paying it (WithdrawRefundActive).
	// Spendable, NOT a meta type. Row id = the withdrawal's id + "#refund".
	LedgerTypeWithdrawRefund = "withdraw_refund"

	// LedgerTypeRemediationCredit is the one-time write-off of a legacy negative
	// spendable balance (see params.LEDGER_REMEDIATION_HEIGHT). NOT a meta type
	// — GetBalance MUST count it, since correcting the account's balance is the
	// entire point.
	LedgerTypeRemediationCredit = "remediation_credit"
	// LedgerTypeRemediationDebit is the paired entry on the keyless
	// params.LedgerShortfallAccount, recording value the protocol over-paid.
	// Meta, exactly like LedgerTypeReservePayoutDebit: the shortfall account has
	// no key and no transfer path, and counting it would park a permanent
	// negative spendable balance on a system account — the very artifact this
	// remediation exists to clear. The rows remain queryable as the audit trail.
	LedgerTypeRemediationDebit = "remediation_debit"
)

// IsProtocolMetaLedgerType reports whether a ledger record type is a
// protocol-internal meta row that must NOT count toward any spendable balance.
// These are the burn / pending-burn / finalize-cursor / restitution-claim queue
// rows: they live on protocol-owned accounts and represent bookkeeping state,
// never spendable funds on a user's own account.
//
// This is the SINGLE source of truth for that exclusion set. Both
// LedgerState.GetBalance's incremental delta and state_engine.UpdateBalances'
// snapshot fold must use it, so the two can never drift apart — the drift
// between an exclude-list fold and an allow-list delta was the CRIT-1
// double-spend.
func IsProtocolMetaLedgerType(t string) bool {
	switch t {
	case LedgerTypeSafetySlashHiveBurn,
		// LedgerTypeSafetySlashReserve is the keyless insurance-reserve credit:
		// held, never spendable. It MUST be excluded here so the residual does not
		// count as spendable HIVE on system:protocol_slash_reserve (the reserve has
		// no key and no transfer path; a future consensus-level mover sums these
		// rows to pay funds back to the witness/victims, which is the only way value
		// ever leaves the reserve). Replaces the removed restitution-claim rows,
		// which were deleted with the victim-restitution machinery — their cases
		// here were left dangling (referencing now-undefined constants), which broke
		// the build AND silently dropped the reserve from the exclusion set.
		LedgerTypeSafetySlashReserve,
		LedgerTypeSafetySlashHiveBurnPending,
		LedgerTypeSafetySlashHiveBurnPendingRelease,
		LedgerTypeSafetySlashHiveBurnPendingFinalized,
		LedgerTypeSafetySlashHiveBurnPendingCancelled,
		LedgerTypeSafetySlashBurnFinalizeCursor,
		// The reserve-payout DEBIT is held bookkeeping on the keyless reserve
		// account — never spendable there. (The paired CREDIT on the recipient is
		// deliberately NOT here: it is the spendable disbursement.)
		LedgerTypeReservePayoutDebit,
		// Keyless bookkeeping on system:ledger_shortfall — see the constant.
		LedgerTypeRemediationDebit:
		return true
	default:
		return false
	}
}

func normalizeHiveConsensusAccount(a string) string {
	a = strings.TrimSpace(a)
	if a == "" {
		return ""
	}
	if strings.HasPrefix(a, "hive:") {
		return a
	}
	return "hive:" + a
}

// SafetySlashConsensusBond removes up to SlashBps/10000 of the account's current
// HIVE_CONSENSUS bond. The full slashed amount is the residual, which lands in
// the keyless reserve on params.ProtocolSlashReserveAccount (destination change
// — no longer burned; the reserve is a retained backstop with no extraction
// path). There is no victim payout: the only slashable faults are
// consensus-integrity faults with no fund victim.
// Deterministic ledger ids make replay idempotent.
func (ls *ledgerSystem) SafetySlashConsensusBond(p SafetySlashConsensusParams) LedgerResult {
	acct := normalizeHiveConsensusAccount(p.Account)
	if acct == "" || strings.TrimSpace(p.TxID) == "" || strings.TrimSpace(p.EvidenceKind) == "" {
		return LedgerResult{Ok: false, Msg: "invalid safety slash params"}
	}
	if p.SlashBps <= 0 || p.SlashBps > 10000 {
		return LedgerResult{Ok: false, Msg: "invalid slash bps"}
	}
	if ls.BalanceDb == nil || ls.LedgerDb == nil {
		return LedgerResult{Ok: false, Msg: "ledger not configured"}
	}

	// ★ B9: NEVER RECOMPUTE A SLASH THAT IS ALREADY WRITTEN.
	//
	// safetyEvidenceSeen (state_engine) is an in-process map with no
	// persistence and no rehydration — unlike the double-sign map, which has
	// rehydrateDoubleSignMap — so after a restart the same evidence is admitted
	// again and this function re-runs. Its own doc comment says that is safe
	// because the ledger ids are deterministic and Mongo upserts by id, so a
	// redundant call "rewrites the same row instead of double-debiting".
	//
	// That is correct about double-debiting and SILENT ABOUT AMOUNT DRIFT. The
	// bond below is a SNAPSHOT read (GetBalanceRecord), slashAmt is derived from
	// it and then capped at it, and the debit id is fixed. So if the first
	// debit has already been folded into a snapshot this read can see, the
	// second pass computes a SMALLER slash and the upsert OVERWRITES the
	// correct larger debit with it. A validator's punishment silently shrinks,
	// with no governance action and nothing in the logs to distinguish it from
	// a normal duplicate-evidence no-op. The row is not versioned, so the
	// original amount is not recoverable.
	//
	// Checking for the existing debit closes it regardless of crash timing or
	// map state, which a rehydration would not: rehydration narrows the window,
	// this removes it.
	// The guard must be FAIL-STOP, not best-effort. Written as
	// `err == nil && existing != nil`, a transient read failure silently
	// disabled it and the slash was recomputed from an already-folded snapshot —
	// the exact amount-drift overwrite the guard exists to prevent, gated on
	// per-node DB luck. Block until the read succeeds instead.
	//
	// It must also require the COMPLETE record set, not just the debit.
	// StoreLedger is non-atomic per record, so a crash between the
	// hive_consensus debit and its paired hive-asset row (reserve, or
	// pending-burn when a challenge window is configured) leaves the bond
	// debited with the value nowhere. Short-circuiting on the debit alone would
	// then block every future replay from ever writing that second row — and
	// the hive_consensus filter cannot even see it. Only skip when both legs
	// are present.
	var forcedSlashAmt int64 // non-zero => completing a half-applied slash; do not recompute
	baseIDForGuard := p.TxID + "#safety_slash#" + p.EvidenceKind
	debitID := baseIDForGuard + "#consensus_debit#" + acct
	// NOTE the owner argument: the companion leg is owned by the protocol
	// reserve / pending-burn account, NOT by the slashed account, so querying
	// under `acct` would never find it and the guard would never engage.
	rowExists := func(owner, asset, id string) bool {
		var found bool
		blockingRetry(fmt.Sprintf("SafetySlashConsensusBond.replayGuard(%s)", id), func() error {
			rows, err := ls.LedgerDb.GetLedgerRange(owner, p.BlockHeight, p.BlockHeight, asset)
			if err != nil {
				return err
			}
			if rows == nil {
				return fmt.Errorf("nil ledger range for %s at %d", owner, p.BlockHeight)
			}
			found = false
			for _, r := range *rows {
				if r.Id == id {
					found = true
					break
				}
			}
			return nil
		})
		return found
	}
	if rowExists(acct, "hive_consensus", debitID) {
		// The companion leg lands on the reserve immediately, or on the
		// pending-burn account when a challenge window is configured — owned by
		// that protocol account, not by acct.
		companion := baseIDForGuard + "#reserve#" + acct
		companionOwner := params.ProtocolSlashReserveAccount
		if p.BurnDelayBlocks != 0 {
			companion = baseIDForGuard + "#hive_burn_pending#" + acct
			companionOwner = params.ProtocolSlashPendingBurnAccount
		}
		if rowExists(companionOwner, "hive", companion) {
			log.Info("SafetySlashConsensusBond: slash fully recorded; not recomputing",
				"account", acct, "debit", debitID, "companion", companion)
			return LedgerResult{Ok: true, Msg: "safety slash already recorded"}
		}
		// Completing the missing leg must NOT recompute the amount: falling
		// through to the normal recompute re-derives slashAmt from a bond
		// snapshot that already folded this debit, producing a SMALLER figure
		// that upserts over the correct one (-100,000 to -90,000).
		//
		// But it must ALSO not hand-build the companion record. The pending-burn
		// variant carries the maturity height in `From`, and
		// FinalizeMaturedSafetySlashBurns ParseUints that field, `continue`s on
		// error WITHOUT updating minUnfinalized, then advances the cursor past
		// the row — so a companion written without `From` is unreachable forever
		// and the slashed HIVE is stranded on the pending account, never
		// promoted to the reserve. BurnDelayBlocks is non-zero on mainnet, so
		// that is the production branch.
		//
		// So: reuse the normal construction path below (which computes maturity,
		// applies the MaxSafetySlashBurnDelayBlocks clamp and the overflow
		// check) but force the amount to the figure already on disk.
		blockingRetry("SafetySlashConsensusBond.readRecordedDebit("+debitID+")", func() error {
			rows, err := ls.LedgerDb.GetLedgerRange(acct, p.BlockHeight, p.BlockHeight, "hive_consensus")
			if err != nil {
				return err
			}
			if rows == nil {
				return fmt.Errorf("nil ledger range for %s at %d", acct, p.BlockHeight)
			}
			for _, r := range *rows {
				if r.Id == debitID {
					forcedSlashAmt = -r.Amount // stored negative
					return nil
				}
			}
			return fmt.Errorf("debit row %s vanished between reads", debitID)
		})
		log.Warn("SafetySlashConsensusBond: debit present but companion leg missing; re-applying from the recorded amount",
			"account", acct, "debit", debitID, "companion", companion, "amount", forcedSlashAmt)
	}

	// When completing a half-applied slash the amount is already fixed by the
	// row on disk, so the entire bond-derivation below is skipped. It must be:
	// the "zero consensus bond" and "slash rounds to zero" guards both RETURN,
	// and by this point the bond legitimately reads 0 (the debit that landed is
	// exactly what drove it there). Falling through would bail out before the
	// forced amount was ever applied, leaving the companion reserve/pending-burn
	// leg unwritten forever with the bond already debited.
	var slashAmt int64
	if forcedSlashAmt > 0 {
		slashAmt = forcedSlashAmt
	} else {
		// Fail-stop read (GV-H1): a read error taken as "no bond" would skip the
		// slash on this node only.
		bondRecord := func(height uint64) *ledger_db.BalanceRecord {
			var rec *ledger_db.BalanceRecord
			blockingLedgerRead(fmt.Sprintf("GetBalanceRecord(%s @%d)", acct, height), func() error {
				var err error
				rec, err = ls.BalanceDb.GetBalanceRecord(acct, height)
				return err
			})
			return rec
		}
		rec := bondRecord(p.BlockHeight)
		if rec == nil || rec.HIVE_CONSENSUS <= 0 {
			if p.BlockHeight > 0 {
				rec = bondRecord(p.BlockHeight - 1)
			}
		}
		if rec == nil || rec.HIVE_CONSENSUS <= 0 {
			return LedgerResult{Ok: false, Msg: "zero consensus bond"}
		}
		bond := rec.HIVE_CONSENSUS

		// slashAmt = bond·SlashBps/10000, computed overflow-safe. The naive
		// `bond*SlashBps` overflows int64 once bond > MaxInt64/10000 (~9.2e14
		// sats, far above HIVE supply, so unreachable today) and would wrap
		// negative, silently turning a real slash into a "rounds to zero" no-op
		// (a guilty validator goes unslashed). Splitting the division avoids the
		// large intermediate product — exact integer floor, identical result, no
		// overflow, deterministic.
		slashAmt = (bond/10000)*int64(p.SlashBps) + ((bond%10000)*int64(p.SlashBps))/10000
		if slashAmt <= 0 {
			return LedgerResult{Ok: false, Msg: "slash rounds to zero"}
		}
		if slashAmt > bond {
			slashAmt = bond
		}
	}

	// The full slashed amount is the residual; it is committed to the keyless
	// reserve (immediately, or via the pending challenge window below).
	burnAmt := slashAmt

	baseID := p.TxID + "#safety_slash#" + p.EvidenceKind
	records := []ledger_db.LedgerRecord{
		{
			Id:          baseID + "#consensus_debit#" + acct,
			TxId:        p.TxID,
			BlockHeight: p.BlockHeight,
			Amount:      -slashAmt,
			Asset:       "hive_consensus",
			Owner:       acct,
			Type:        LedgerTypeSafetySlashConsensus,
		},
	}
	if burnAmt > 0 {
		if p.BurnDelayBlocks == 0 {
			// Destination change: residual lands in the keyless reserve, not the
			// burn sink. Id keeps the baseID prefix so alreadyFinalizedToReserveAmt
			// (the reverse cap) sees it.
			records = append(records, ledger_db.LedgerRecord{
				Id:          baseID + "#reserve#" + acct,
				TxId:        p.TxID,
				BlockHeight: p.BlockHeight,
				Amount:      burnAmt,
				Asset:       "hive",
				Owner:       params.ProtocolSlashReserveAccount,
				Type:        LedgerTypeSafetySlashReserve,
			})
		} else {
			delay := p.BurnDelayBlocks
			if delay > params.MaxSafetySlashBurnDelayBlocks {
				delay = params.MaxSafetySlashBurnDelayBlocks
			}
			maturity := p.BlockHeight + delay
			if maturity < p.BlockHeight {
				return LedgerResult{Ok: false, Msg: "slash burn maturity overflow"}
			}
			records = append(records, ledger_db.LedgerRecord{
				Id:          baseID + "#hive_burn_pending#" + acct,
				TxId:        p.TxID,
				BlockHeight: p.BlockHeight,
				Amount:      burnAmt,
				Asset:       "hive",
				Owner:       params.ProtocolSlashPendingBurnAccount,
				From:        strconv.FormatUint(maturity, 10),
				Type:        LedgerTypeSafetySlashHiveBurnPending,
			})
		}
	}
	ls.storeLedgerOrFail("SafetySlashConsensusBond.StoreLedger", records...)
	return LedgerResult{Ok: true, Msg: "success"}
}

// readSafetySlashFinalizeCursor returns the lowest emission BlockHeight at
// which any pending burn row could still be unfinalized. Zero on first run or
// if the cursor has not been written yet, which makes the caller fall back to
// scanning from height 0 the first time. The cursor is a single ledger row on
// ProtocolSlashFinalizeCursorAccount, upserted by safetySlashFinalizeCursorRowID,
// so reads always return at most one row.
func (ls *ledgerSystem) readSafetySlashFinalizeCursor() uint64 {
	if ls.LedgerDb == nil {
		return 0
	}
	recs, err := ls.LedgerDb.GetLedgerRange(
		params.ProtocolSlashFinalizeCursorAccount,
		0,
		// math.MaxInt64, NOT math.MaxUint64: on a real MongoDB ledger a uint64
		// above math.MaxInt64 marshals to a BSON int64 that two's-complement-wraps
		// to -1, so `block_height $lte -1` matches ZERO rows — the cursor read then
		// always returns 0 and the finalize scan silently restarts from height 0
		// every tick (the cursor optimization is dead). MaxInt64 is a valid BSON
		// int64 and dwarfs any real Hive block height. Mirrors maxLedgerScanHeight
		// in state-processing/safety_slash_chain_ops.go (same bug class, same fix).
		math.MaxInt64,
		"hive",
		ledger_db.LedgerOptions{OpType: []string{LedgerTypeSafetySlashBurnFinalizeCursor}},
	)
	if err != nil || recs == nil || len(*recs) == 0 {
		return 0
	}
	// Single-row upsert; if more than one is observed (shouldn't happen),
	// take the latest by BlockHeight as a defensive fallback.
	var latestHeight uint64
	var latestCursor uint64
	for _, r := range *recs {
		if r.BlockHeight < latestHeight {
			continue
		}
		c, perr := strconv.ParseUint(strings.TrimSpace(r.From), 10, 64)
		if perr != nil {
			continue
		}
		latestHeight = r.BlockHeight
		latestCursor = c
	}
	return latestCursor
}

// storeLedgerOrFail is the fail-stop wrapper for consensus-relevant ledger
// writes whose caller reports success to a governance/consensus path.
//
// Four call sites previously did `ls.LedgerDb.StoreLedger(...)` with the return
// value DISCARDED and then returned Ok:true. Because StoreLedger loops per
// record and returns on the first error (leaving earlier records already
// written — see the atomicity note there), a two-legged write can half-apply:
// the debit lands, the credit does not, and the caller reports success. For a
// governance-approved reserve payout that means the reserve is debited and the
// recipient is never credited, with nothing in the logs.
//
// Blocking until the write succeeds is the same trade the rest of this file
// makes (blockingRetry): a stuck node is recoverable, a node that silently
// disagrees about a balance is not.
func (ls *ledgerSystem) storeLedgerOrFail(what string, records ...ledger_db.LedgerRecord) {
	blockingRetry(what, func() error {
		return ls.LedgerDb.StoreLedger(records...)
	})
}

// writeSafetySlashFinalizeCursor upserts the cursor row to scanFrom. Called
// only when the new value is strictly greater than the current cursor so we
// never go backward and never write a no-op row.
func (ls *ledgerSystem) writeSafetySlashFinalizeCursor(blockHeight, scanFrom uint64) {
	if ls.LedgerDb == nil {
		return
	}
	ls.storeLedgerOrFail("writeSafetySlashFinalizeCursor",
		ledger_db.LedgerRecord{
			Id:          safetySlashFinalizeCursorRowID,
			BlockHeight: blockHeight,
			Amount:      0,
			Asset:       "hive",
			Owner:       params.ProtocolSlashFinalizeCursorAccount,
			From:        strconv.FormatUint(scanFrom, 10),
			Type:        LedgerTypeSafetySlashBurnFinalizeCursor,
		})
}

// FinalizeMaturedSafetySlashBurns promotes pending slash burn rows whose maturity
// height (stored in From) is <= blockHeight. Idempotent per pending row.
//
// Bounded scan: instead of scanning [0, blockHeight] every block, this reads a
// persisted cursor (lowest emission height that could still hold an unfinalized
// pending row) and scans only [cursor, blockHeight]. After processing, the
// cursor advances to the minimum emission height of any row that is still
// unfinalized in the window, or to blockHeight+1 if all rows in the window are
// done. Cursor never moves backward, so concurrent finalization paths and
// replays converge to the same final state.
func (ls *ledgerSystem) FinalizeMaturedSafetySlashBurns(blockHeight uint64) {
	if ls.LedgerDb == nil || blockHeight == 0 {
		return
	}
	pendingAcct := params.ProtocolSlashPendingBurnAccount
	cursor := ls.readSafetySlashFinalizeCursor()
	if cursor > blockHeight {
		// Cursor already past current height (e.g. after a long quiet period).
		// Nothing to do; new pending rows arrive at heights >= blockHeight and
		// will be picked up by future calls.
		return
	}
	// Fail-stop reads (GV-H1): skipping or mis-reading this round on one node
	// would finalize its burns at a different height than its peers.
	var pendingRecs, finalizedRecs *[]ledger_db.LedgerRecord
	blockingLedgerRead(fmt.Sprintf("GetLedgerRange(pending burns %d-%d)", cursor, blockHeight), func() error {
		var err error
		pendingRecs, err = ls.LedgerDb.GetLedgerRange(pendingAcct, cursor, blockHeight, "hive", ledger_db.LedgerOptions{
			OpType: []string{LedgerTypeSafetySlashHiveBurnPending},
		})
		return err
	})
	if pendingRecs == nil {
		return
	}
	blockingLedgerRead(fmt.Sprintf("GetLedgerRange(finalized burns %d-%d)", cursor, blockHeight), func() error {
		var err error
		finalizedRecs, err = ls.LedgerDb.GetLedgerRange(pendingAcct, cursor, blockHeight, "hive", ledger_db.LedgerOptions{
			OpType: []string{LedgerTypeSafetySlashHiveBurnPendingFinalized},
		})
		return err
	})
	done := make(map[string]struct{})
	if finalizedRecs != nil {
		for _, m := range *finalizedRecs {
			if strings.HasSuffix(m.Id, "#finalized_marker") {
				done[strings.TrimSuffix(m.Id, "#finalized_marker")] = struct{}{}
			}
		}
	}
	// minUnfinalized tracks the lowest emission BlockHeight of any row in
	// [cursor, blockHeight] that we observed but could not finalize yet. If
	// none, the cursor advances past blockHeight.
	var minUnfinalized uint64 = math.MaxUint64
	sawAny := false
	for _, rec := range *pendingRecs {
		sawAny = true
		if rec.Amount <= 0 {
			continue
		}
		if _, ok := done[rec.Id]; ok {
			continue
		}
		mat, err := strconv.ParseUint(strings.TrimSpace(rec.From), 10, 64)
		if err != nil {
			continue
		}
		if mat > blockHeight {
			if rec.BlockHeight < minUnfinalized {
				minUnfinalized = rec.BlockHeight
			}
			continue
		}
		// B4: this write MUST NOT be allowed to fail silently. minUnfinalized is
		// only updated in the not-yet-matured branch above, so a matured row
		// whose write failed would let newCursor advance past it and the next
		// scan would start above it — the row unreachable forever, its value
		// parked on the pending account and excluded from every spendable fold.
		// Combined with StoreLedger's per-record non-atomicity, a partial write
		// could also release from pending without crediting the reserve, which
		// is a straight supply leak. Fail-stop instead.
		ls.storeLedgerOrFail("FinalizeMaturedSafetySlashBurns("+rec.Id+")",
			ledger_db.LedgerRecord{
				Id:          rec.Id + "#pending_release",
				TxId:        rec.TxId,
				BlockHeight: blockHeight,
				Amount:      -rec.Amount,
				Asset:       "hive",
				Owner:       pendingAcct,
				From:        rec.From,
				Type:        LedgerTypeSafetySlashHiveBurnPendingRelease,
			},
			ledger_db.LedgerRecord{
				// Destination change: matured residual is promoted to the keyless
				// reserve instead of the burn sink. rec.Id (the pending row) keeps
				// the baseID prefix so the reverse cap's alreadyFinalizedToReserveAmt
				// prefix match still bounds reversals.
				Id:          rec.Id + "#promoted_to_reserve",
				TxId:        rec.TxId,
				BlockHeight: blockHeight,
				Amount:      rec.Amount,
				Asset:       "hive",
				Owner:       params.ProtocolSlashReserveAccount,
				Type:        LedgerTypeSafetySlashReserve,
			},
			ledger_db.LedgerRecord{
				Id:          rec.Id + "#finalized_marker",
				TxId:        rec.TxId,
				BlockHeight: blockHeight,
				Amount:      0,
				Asset:       "hive",
				Owner:       pendingAcct,
				From:        rec.From,
				Type:        LedgerTypeSafetySlashHiveBurnPendingFinalized,
			},
		)
	}
	// Compute new cursor. Only advance if it strictly grows.
	var newCursor uint64
	if !sawAny || minUnfinalized == math.MaxUint64 {
		// Either no pending rows existed in the window, or every row found
		// was finalizable. Either way, the next scan can start past
		// blockHeight; new rows enter at heights >= the next call's
		// blockHeight and are within the new window.
		newCursor = blockHeight + 1
	} else {
		newCursor = minUnfinalized
	}
	if newCursor > cursor {
		ls.writeSafetySlashFinalizeCursor(blockHeight, newCursor)
	}
}

// safetySlashBaseID reproduces the deterministic baseID format used by
// SafetySlashConsensusBond ("{txID}#safety_slash#{kind}"). Cancel and
// reverse callers reuse it so Mongo upserts keep the record set self-
// consistent and replays converge.
func safetySlashBaseID(txID, kind string) string {
	return strings.TrimSpace(txID) + "#safety_slash#" + strings.TrimSpace(kind)
}

// CancelPendingSafetySlashBurn writes a release record that nets the pending
// burn slice for (TxID, EvidenceKind) and a cancellation marker. After a
// successful cancel:
//   - the pending account's HIVE balance for this slash returns to 0
//   - FinalizeMaturedSafetySlashBurns will skip the cancelled row even when
//     its maturity height is reached (the cancellation marker matches the
//     finalized-marker key).
//
// Idempotent: repeated calls with the same (TxID, EvidenceKind) succeed
// silently after the first.
func (ls *ledgerSystem) CancelPendingSafetySlashBurn(p CancelPendingSafetySlashBurnParams) LedgerResult {
	tx := strings.TrimSpace(p.TxID)
	kind := strings.TrimSpace(p.EvidenceKind)
	if tx == "" || kind == "" {
		return LedgerResult{Ok: false, Msg: "invalid cancel params"}
	}
	if ls.LedgerDb == nil {
		return LedgerResult{Ok: false, Msg: "ledger not configured"}
	}
	pendingAcct := params.ProtocolSlashPendingBurnAccount
	// Reproduce the id SafetySlashConsensusBond writes; the slashed account
	// is the trailing component (see line ~242 of this file).
	slashedAcct := normalizeHiveConsensusAccount(p.SlashedAccount)
	if slashedAcct == "" {
		return LedgerResult{Ok: false, Msg: "invalid slashed account"}
	}
	pendingID := safetySlashBaseID(tx, kind) + "#hive_burn_pending#" + slashedAcct
	cancelID := pendingID + "#cancelled_marker"
	releaseID := pendingID + "#cancel_release"
	finalizedID := pendingID + "#finalized_marker"

	// Look up pending row to recover amount + maturity height. Fail-stop like
	// the reads below: a node that read "no rows" on a DB error would skip the
	// cancel records its peers write.
	var allPending *[]ledger_db.LedgerRecord
	blockingLedgerRead("GetLedgerRange(pending burns)", func() error {
		var err error
		allPending, err = ls.LedgerDb.GetLedgerRange(pendingAcct, 0, p.BlockHeight, "hive", ledger_db.LedgerOptions{
			OpType: []string{LedgerTypeSafetySlashHiveBurnPending},
		})
		return err
	})
	if allPending == nil {
		return LedgerResult{Ok: false, Msg: "no pending burn rows"}
	}
	var pendingRec *ledger_db.LedgerRecord
	for i, r := range *allPending {
		if r.Id == pendingID {
			pendingRec = &(*allPending)[i]
			break
		}
	}
	if pendingRec == nil {
		return LedgerResult{Ok: false, Msg: "pending burn row not found"}
	}

	// Order matters: cancel always writes BOTH a cancelled-marker and a
	// finalized-marker (the latter blocks future natural maturation). When a
	// follower-up call arrives, we must report "already cancelled" not
	// "already finalized" so callers can distinguish the two outcomes.
	var cancelled *[]ledger_db.LedgerRecord
	blockingLedgerRead("GetLedgerRange(cancelled burns)", func() error {
		var err error
		cancelled, err = ls.LedgerDb.GetLedgerRange(pendingAcct, 0, p.BlockHeight, "hive", ledger_db.LedgerOptions{
			OpType: []string{LedgerTypeSafetySlashHiveBurnPendingCancelled},
		})
		return err
	})
	if cancelled != nil {
		for _, m := range *cancelled {
			if m.Id == cancelID {
				return LedgerResult{Ok: true, Msg: "already cancelled"}
			}
		}
	}

	// Otherwise, if a finalized-marker already exists, the row matured
	// naturally before cancel arrived → reject (governance must use
	// ReverseSafetySlashConsensusDebit instead).
	var finalized *[]ledger_db.LedgerRecord
	blockingLedgerRead("GetLedgerRange(finalized burns)", func() error {
		var err error
		finalized, err = ls.LedgerDb.GetLedgerRange(pendingAcct, 0, p.BlockHeight, "hive", ledger_db.LedgerOptions{
			OpType: []string{LedgerTypeSafetySlashHiveBurnPendingFinalized},
		})
		return err
	})
	if finalized != nil {
		for _, m := range *finalized {
			if m.Id == finalizedID {
				return LedgerResult{Ok: false, Msg: "pending burn already finalized"}
			}
		}
	}

	// Reason is currently unused (LedgerRecord has no memo field).
	// Logged at the call site for explorers; idempotency lives in the ID.
	_ = strings.TrimSpace(p.Reason)
	ls.storeLedgerOrFail("CancelPendingSafetySlashBurn("+releaseID+")",
		ledger_db.LedgerRecord{
			Id:          releaseID,
			TxId:        pendingRec.TxId,
			BlockHeight: p.BlockHeight,
			Amount:      -pendingRec.Amount,
			Asset:       "hive",
			Owner:       pendingAcct,
			From:        pendingRec.From,
			Type:        LedgerTypeSafetySlashHiveBurnPendingRelease,
		},
		// finalized-marker matching id so FinalizeMaturedSafetySlashBurns
		// skips this row even when maturity is reached.
		ledger_db.LedgerRecord{
			Id:          finalizedID,
			TxId:        pendingRec.TxId,
			BlockHeight: p.BlockHeight,
			Amount:      0,
			Asset:       "hive",
			Owner:       pendingAcct,
			From:        pendingRec.From,
			Type:        LedgerTypeSafetySlashHiveBurnPendingFinalized,
		},
		// distinct cancellation marker so explorers (and idempotency checks)
		// can tell cancellations apart from natural maturations.
		ledger_db.LedgerRecord{
			Id:          cancelID,
			TxId:        pendingRec.TxId,
			BlockHeight: p.BlockHeight,
			Amount:      0,
			Asset:       "hive",
			Owner:       pendingAcct,
			From:        pendingRec.From,
			Type:        LedgerTypeSafetySlashHiveBurnPendingCancelled,
		},
	)
	return LedgerResult{Ok: true, Msg: "cancelled"}
}

// ReverseSafetySlashConsensusDebit re-credits HIVE_CONSENSUS bond previously
// debited by SafetySlashConsensusBond. The credit row's deterministic id is
// {txID}#{kind}#{account}#consensus_reverse so a replay/upsert lands on the
// same row instead of double-crediting.
//
// LedgerState.GetBalance(hive_consensus) sums Amount across consensus_stake,
// consensus_unstake, AND safety_slash_consensus_reverse types so the credit
// applies to spendable bond after this call returns.
func (ls *ledgerSystem) ReverseSafetySlashConsensusDebit(p ReverseSafetySlashConsensusDebitParams) LedgerResult {
	acct := normalizeHiveConsensusAccount(p.Account)
	tx := strings.TrimSpace(p.TxID)
	kind := strings.TrimSpace(p.EvidenceKind)
	if acct == "" || tx == "" || kind == "" {
		return LedgerResult{Ok: false, Msg: "invalid reverse params"}
	}
	if p.Amount <= 0 {
		return LedgerResult{Ok: false, Msg: "reverse amount must be positive"}
	}
	if ls.LedgerDb == nil {
		return LedgerResult{Ok: false, Msg: "ledger not configured"}
	}
	_ = strings.TrimSpace(p.Reason)
	// Include OpInstanceID in the row Id so two distinct chain-op
	// reverses on the same (tx, kind, acct) accumulate rather than
	// upserting onto a single shared row. Replays of the same chain op
	// pass the same OpInstanceID and converge via Mongo upsert.
	id := safetySlashBaseID(tx, kind) + "#consensus_reverse#" + acct
	if op := strings.TrimSpace(p.OpInstanceID); op != "" {
		id = id + "#" + op
	}
	ls.storeLedgerOrFail("ReverseSafetySlashConsensusDebit("+id+")", ledger_db.LedgerRecord{
		Id:          id,
		TxId:        tx,
		BlockHeight: p.BlockHeight,
		Amount:      p.Amount,
		Asset:       "hive_consensus",
		Owner:       acct,
		Type:        LedgerTypeSafetySlashConsensusReverse,
	})
	return LedgerResult{Ok: true, Msg: "reverse credit recorded"}
}

// maxReserveScanHeight bounds the reserve-balance scan. Like maxLedgerScanHeight
// in state-processing it MUST be math.MaxInt64, not math.MaxUint64 — a uint64
// above MaxInt64 BSON-wraps to -1 and matches zero rows on a real Mongo node.
const maxReserveScanHeight uint64 = math.MaxInt64

// reserveAvailable returns the keyless reserve's currently-available hive: the
// sum of every reserve credit (LedgerTypeSafetySlashReserve) plus every prior
// payout debit (LedgerTypeReservePayoutDebit, negative), EXCLUDING the debit row
// for excludeDebitID. Excluding this proposal's own debit is what makes
// ReservePayout idempotent: a re-apply recomputes the SAME available and the same
// capped amount, so the upsert reproduces identical rows instead of shrinking the
// payout. Block-on-error (fail-stop): a transient 0 would let a payout overdraw
// the reserve and could fork.
func (ls *ledgerSystem) reserveAvailable(excludeDebitID string) int64 {
	if ls.LedgerDb == nil {
		return 0
	}
	var recs *[]ledger_db.LedgerRecord
	blockingRetry("reserveAvailable", func() error {
		var err error
		recs, err = ls.LedgerDb.GetLedgerRange(
			params.ProtocolSlashReserveAccount, 0, maxReserveScanHeight, "hive",
			ledger_db.LedgerOptions{OpType: []string{LedgerTypeSafetySlashReserve, LedgerTypeReservePayoutDebit}},
		)
		return err
	})
	if recs == nil {
		return 0
	}
	total := int64(0)
	for _, r := range *recs {
		if r.Id == excludeDebitID {
			continue
		}
		total += r.Amount
	}
	return total
}

// ReserveAvailable returns the keyless reserve's currently-available hive (sum
// of every reserve credit minus every prior payout debit). It excludes no debit
// (the create-time over-ask gate wants the live headroom), so it is the
// public counterpart of reserveAvailable("").
func (ls *ledgerSystem) ReserveAvailable() int64 {
	return ls.reserveAvailable("")
}

// ReservePayout disburses governance-approved value out of the keyless insurance
// reserve. It writes a supply-conserving PAIR: a meta debit on the reserve
// account and a spendable credit on the recipient, both keyed by ProposalID so a
// replay/double-apply upserts the same rows (never double-pays). It is
// all-or-nothing: rejected when the requested amount exceeds the reserve's
// available balance (never a partial pay that would close the proposal having
// disbursed less than approved), so a payout can neither mint nor overdraw — the
// only authority that lets value leave the reserve is the 2/3 witness vote that
// drove this call. The caller leaves the proposal open on rejection so a later
// vote can retry once the reserve is refunded.
func (ls *ledgerSystem) ReservePayout(p ReservePayoutParams) LedgerResult {
	proposalID := strings.TrimSpace(p.ProposalID)
	recipient := normalizeHiveConsensusAccount(p.Recipient) // generic "hive:" normalizer
	if proposalID == "" || recipient == "" {
		return LedgerResult{Ok: false, Msg: "invalid reserve payout params"}
	}
	if p.Amount <= 0 {
		return LedgerResult{Ok: false, Msg: "reserve payout amount must be positive"}
	}
	if ls.LedgerDb == nil {
		return LedgerResult{Ok: false, Msg: "ledger not configured"}
	}

	debitID := proposalID + "#reserve_payout#debit"
	creditID := proposalID + "#reserve_payout#credit#" + recipient

	// Exclude this proposal's own debit so a re-apply recomputes the SAME
	// available and the same (full) amount — idempotent on replay.
	available := ls.reserveAvailable(debitID)
	if available <= 0 {
		return LedgerResult{Ok: false, Msg: "reserve has no available balance"}
	}
	if p.Amount > available {
		// All-or-nothing: do NOT partial-pay-and-close. The caller keeps the
		// proposal open so a later vote can retry once the reserve is funded.
		return LedgerResult{Ok: false, Msg: "reserve payout exceeds available balance"}
	}
	amount := p.Amount

	ls.storeLedgerOrFail("ReservePayout.StoreLedger("+proposalID+")",
		ledger_db.LedgerRecord{
			Id:          debitID,
			TxId:        proposalID,
			BlockHeight: p.BlockHeight,
			Amount:      -amount,
			Asset:       "hive",
			Owner:       params.ProtocolSlashReserveAccount,
			Type:        LedgerTypeReservePayoutDebit,
		},
		ledger_db.LedgerRecord{
			Id:          creditID,
			TxId:        proposalID,
			BlockHeight: p.BlockHeight,
			Amount:      amount,
			Asset:       "hive",
			Owner:       recipient,
			Type:        LedgerTypeReservePayoutCredit,
		},
	)
	return LedgerResult{Ok: true, Msg: "reserve payout recorded"}
}

// PendulumBucketBalance sums every ledger record whose Owner == bucket and
// Asset == hbd. The bucket is credited via paired LedgerSession.ExecuteTransfer
// records (type=transfer) at swap time and debited via PendulumDistribute
// records (type=pendulum_distribute) at settlement time.
func (ls *ledgerSystem) PendulumBucketBalance(bucket string, blockHeight uint64) int64 {
	if strings.TrimSpace(bucket) == "" {
		return 0
	}
	// BUCKET-BAL-NOFAILSTOP-1 (row 40): fail-stop. A read error used to read
	// as an empty bucket, so PendulumDistribute refused for "insufficient
	// balance" and the epoch never settled on this node (the H9 wedge).
	var records *[]ledger_db.LedgerRecord
	blockingRetry(fmt.Sprintf("PendulumBucketBalance(%s @%d)", bucket, blockHeight), func() error {
		var err error
		records, err = ls.LedgerDb.GetLedgerRange(bucket, 0, blockHeight, "hbd")
		return err
	})
	if records == nil {
		return 0
	}
	total := int64(0)
	for _, rec := range *records {
		total += rec.Amount
	}
	return total
}

// blockingRetry retries a consensus-critical DB read until it succeeds, halting
// the deterministic block-processing path on a transient infra error instead of
// swallowing it and diverging from peers. Mirrors the fail-stop helper in
// modules/state-processing (state_engine.go: blockingRetry).
func blockingRetry(what string, read func() error) {
	const (
		baseDelay = 100 * time.Millisecond
		maxDelay  = 30 * time.Second
	)
	delay := baseDelay
	for attempt := 1; ; attempt++ {
		if err := read(); err == nil {
			if attempt > 1 {
				log.Error("DB read recovered; resuming", "op", what, "attempts", attempt)
			}
			return
		} else {
			log.Error("DB read failed; halting until DB recovers (fail-stop)",
				"op", what, "attempt", attempt, "retryIn", delay.String(), "err", err)
		}
		time.Sleep(delay)
		if delay < maxDelay {
			if delay *= 2; delay > maxDelay {
				delay = maxDelay
			}
		}
	}
}

func (ls *ledgerSystem) ClaimHBDInterest(lastClaim uint64, blockHeight uint64, amount int64, txId string) {
	log.Verbose("ClaimHBDInterest", "lastClaim", lastClaim, "bh", blockHeight, "amount", amount)
	//Do distribution of HBD interest on an going forward basis
	//Save to ledger DB the difference.
	//
	// Fail-stop on a GetAll error rather than returning: this runs on the
	// deterministic block-processing path and a returned-early node would skip
	// the entire interest distribution (and SaveClaim) while healthy peers
	// distribute, diverging the ledger — a fork. The error is a transient infra
	// failure (Mongo), not a deterministic absence, so block until it recovers.
	// Mirrors state-processing's blockingRetry / getLedgerRangeOrBlock.
	var ledgerBalances []ledger_db.BalanceRecord
	blockingRetry(fmt.Sprintf("ClaimHBDInterest.GetAll(@%d)", blockHeight), func() error {
		var err error
		ledgerBalances, err = ls.BalanceDb.GetAll(blockHeight)
		return err
	})

	processedBalRecords := make([]ledger_db.BalanceRecord, 0)
	// GV-L2: totalAvg is the cross-account SUM of every account's endingAvg.
	// A single endingAvg fits int64 (computeEndingAvg guards it), but the SUM
	// across all accounts is not int64-bounded. As an int64 accumulator it
	// wrapped negative once the sum crossed math.MaxInt64, and a negative
	// denominator passed straight through computeDistributeAmount's old
	// `== 0` guard, producing negative per-account shares that the `> 0`
	// filter below then dropped — skipping the whole epoch's distribution
	// while SaveClaim still recorded the full amount. Keep the accumulator in
	// arbitrary precision so it can never wrap.
	totalAvgBig := new(big.Int)

	// Interest is credited to an OWNER, and system:fr_balance credits
	// DAO_WALLET, which is itself a real balance-bearing account. Legacy rows
	// carry only `owner`, never the account, so two accounts sharing an owner
	// cannot be told apart in the delete below. That is fine as long as the
	// delete and the writes stay symmetric PER OWNER: for any owner we credit,
	// drop all of its legacy rows and write all of its new rows, so the ledger
	// nets to exactly what this recomputation says that owner is owed. Removing
	// such an owner from the delete instead would leave the replaced account's
	// OWN legacy row in place next to its replacement — a double credit, which
	// is the same balance-divergence class the delete exists to prevent.
	//
	// An owner we credit nothing for is never touched: nothing replaces its
	// rows, so they stay (see the skipped-account regression test).
	//Ensure averages have been updated before distribution;
	for _, balance := range ledgerBalances {

		if blockHeight <= balance.HBD_CLAIM_HEIGHT {
			continue // Avoid underflow when claim height is at or beyond current block
		}
		B := blockHeight - balance.HBD_CLAIM_HEIGHT //Total blocks since last claim
		if B == 0 {
			continue //Avoid division by zero when claim height equals block height
		}
		if blockHeight <= balance.HBD_MODIFY_HEIGHT {
			continue // Avoid underflow when modify height is at or beyond current block
		}
		A := blockHeight - balance.HBD_MODIFY_HEIGHT //Blocks since last balance modification

		// HBD_AVG is an unnormalized cumulative sum (balance * blocks).
		// Add the current balance's contribution for the remaining period, then divide by B to get TWAB.
		// Overflow-safe — see review4 HIGH #15 / computeEndingAvg.
		endingAvg, okAvg := computeEndingAvg(balance.HBD_AVG, balance.HBD_SAVINGS, int64(A), int64(B))
		if !okAvg {
			log.Warn("ClaimHBD endingAvg overflows int64", "account", balance.Account)
			continue
		}

		if endingAvg < 1 {
			log.Verbose("ClaimHBD endingAvg sub-zero", "account", balance.Account, "avg", endingAvg)
			continue
		}

		balance.HBD_AVG = endingAvg

		processedBalRecords = append(processedBalRecords, balance)
		totalAvgBig.Add(totalAvgBig, big.NewInt(endingAvg))
	}

	log.Verbose("processed bal records", "count", len(processedBalRecords), "totalAvg", totalAvgBig.String())

	// GV-L1: computeDistributeAmount uses floor division, so the sum of all
	// per-account shares is amount-(remainder), where remainder can be up to
	// N-1 milli-HBD (N = recipients). The pre-fix code never credited that
	// remainder anywhere yet SaveClaim recorded the full `amount`, so the
	// claim record claimed more was paid out than the ledger actually
	// received — a permanent accounting lie (and the same overstatement
	// happened on the GV-L2 overflow path, where ZERO was credited but
	// `amount` was still recorded).
	//
	// USER DECISION (accounting-only): do NOT redistribute the dust and do
	// NOT write an extra ledger record. Leave the floor-division remainder
	// un-distributed wherever it currently is, and make SaveClaim record the
	// TRUTHFUL amount actually credited (`distributed` = sum of the floor-div
	// shares that were genuinely written to the ledger). This keeps balances
	// byte-for-byte IDENTICAL to pristine (no new credit anywhere) while the
	// claim RECEIPT stops overstating. Track the running total below.
	// Resolve every credit BEFORE touching the ledger. The legacy-row delete
	// below MUST be scoped to exactly the accounts that get a replacement row,
	// so this pass computes the full (owner, amount) set first.
	//
	// ★ Why scoping matters: an account can be dropped before it ever reaches
	// the write loop — endingAvg < 1, an overflow guard, a non-fr system:
	// account, or a floor-division share of 0. A blanket delete of every legacy
	// (no-'#') row at this height would erase such an account's historical
	// interest credit and write NOTHING back, silently lowering its
	// hbd_savings — the exact shape of the over-debits that left ten mainnet
	// accounts with negative balances. Deleting only what we rewrite keeps the
	// reprocess idempotent without ever destroying a credit.
	type interestCredit struct {
		// account is the ledger_balances key and the id suffix. owner is where
		// the credit lands (they differ only for system:fr_balance -> DAO
		// wallet). Keeping both is load-bearing: the id MUST stay keyed on
		// account, or the fr_balance row would upsert under a second id and
		// double-credit on reprocess.
		account string
		owner   string
		amount  int64
	}
	credits := make([]interestCredit, 0, len(processedBalRecords))
	for _, balance := range processedBalRecords {
		// Overflow-safe HBD_AVG * amount / totalAvg — see review4 HIGH #15.
		distributeAmt, okDist := computeDistributeAmount(balance.HBD_AVG, amount, totalAvgBig)
		if !okDist {
			log.Warn("ClaimHBD distributeAmt overflows int64", "account", balance.Account)
			continue
		}
		if distributeAmt <= 0 {
			continue
		}
		var owner string
		if strings.HasPrefix(balance.Account, "system:") {
			if balance.Account == "system:fr_balance" {
				owner = params.DAO_WALLET
			} else {
				//Filter: non-fr system accounts never receive interest.
				continue
			}
		} else {
			owner = balance.Account
		}
		credits = append(credits, interestCredit{account: balance.Account, owner: owner, amount: distributeAmt})
	}

	// Reprocess idempotency (2026-08-14): this claim's interest rows may already
	// exist under the OLD index-based id scheme (hbd_interest_<h>_<idx>, no '#')
	// from a prior run on a pre-#241 binary. Those rows are keyed differently
	// from the account-keyed rows written below, so a reprocess would otherwise
	// leave BOTH and DOUBLE-CREDIT hbd_savings — a balance divergence of exactly
	// the class that halted mainnet. Drop the legacy (no-'#') rows for this
	// block, but ONLY for the accounts rewritten below; account-keyed rows are
	// overwritten by the upserts (and multiple interest ops in one block keep
	// distinct '#'-ids, so they survive). Fail-stop like every other write on
	// this deterministic path.
	if len(credits) > 0 {
		seenOwner := map[string]bool{}
		owners := make([]string, 0, len(credits))
		for _, c := range credits {
			if seenOwner[c.owner] {
				continue
			}
			seenOwner[c.owner] = true
			owners = append(owners, c.owner)
		}
		if len(owners) > 0 {
			blockingRetry(
				fmt.Sprintf("ClaimHBDInterest.DeleteLegacyInterestRecords(@%d)", blockHeight+1),
				func() error {
					return ls.LedgerDb.DeleteLegacyInterestRecords(blockHeight+1, owners)
				},
			)
		}
	}

	distributed := int64(0)
	for _, c := range credits {
		{
			owner, distributeAmt := c.owner, c.amount

			// Key the record on the ACCOUNT, not on a loop index.
			// (c.account, NOT owner — see interestCredit above.)
			//
			// processedBalRecords is ordered by BalanceDb.GetAll, which walks
			// a Mongo Distinct("account") — Distinct defines NO order, so the
			// index a given account landed on differed between nodes and
			// between replays on the same node. Since StoreLedger upserts on
			// `id`, a non-deterministic id means (a) two nodes disagree on
			// which id holds which account's interest, and (b) a replay that
			// hands out different indices writes the SAME payment under a
			// second id instead of overwriting the first — the id is the
			// idempotency key, so it has to be a function of the payment, not
			// of iteration order.
			//
			// balance.Account is unique per record by construction (Distinct).
			// txId is the interest op's block-local INDEX (passed from
			// state_engine.go), NOT a Hive trx_id: interest_operation is a
			// VIRTUAL op whose trx_id is all-zero, so the index is what
			// actually disambiguates two such ops landing in one Hive block
			// (the height-only id also collided on that). Deterministic (Hive
			// fixes vop order) and replay-stable. Mirrors the convention in
			// state-processing/pendulum_settlement.go: <disambiguator> + "#" + acct.
			//
			// NOTE: this changes ledger record ids for interest payments.
			//
			// These records never enter the block oplog — they are written
			// straight to Mongo — so the id itself is not part of any block
			// CID. But they ARE summed into hbd_savings, and that balance
			// decides whether an unstake writes an oplog entry at all. On
			// 2026-08-13 mainnet halted for exactly that reason: five nodes
			// held a daveks balance 53 units below the other twelve, his
			// unstake of his exact full balance passed the `fromBal < amount`
			// check on one side and failed it on the other, and the two sides
			// built different blocks. So this path is squarely in the
			// consensus-critical set even though its ids are not committed.
			//
			// ★★★ FAIL-STOP, NOT `continue` (2026-08-14).
			//
			// This previously logged the error and moved on. A single
			// transient Mongo write error therefore dropped that account's
			// interest credit PERMANENTLY on that node and nowhere else —
			// no retry, no reconciliation, and nothing that ever notices.
			// The node then carries a silently wrong balance until some
			// zero-margin operation on that account forks the chain, which
			// is the shape of the halt above (herman was missing
			// `hbd_interest_107159902_37`, 51 units, from ~2026-06-10).
			//
			// blockingRetry is the same helper this file already uses for
			// consensus-critical reads, and its own doc comment describes
			// this exact failure: "halting the deterministic block-processing
			// path on a transient infra error instead of swallowing it and
			// diverging from peers." A stuck node is recoverable; a node that
			// silently disagrees about a balance is not.
			blockingRetry(
				fmt.Sprintf("ClaimHBDInterest.StoreLedger(%s @%d)", owner, blockHeight),
				func() error {
					return ls.LedgerDb.StoreLedger(ledger_db.LedgerRecord{
						Id: "hbd_interest_" + strconv.Itoa(int(blockHeight)) + "_" + txId + "#" + c.account,
						//next block
						BlockHeight: blockHeight + 1,
						Amount:      int64(distributeAmt),
						Asset:       "hbd_savings",
						Owner:       owner,
						Type:        "interest",
					})
				},
			)
			// GV-L1: only counted once the write actually succeeded. With the
			// fail-stop above that is now unconditional — blockingRetry does
			// not return until it does.
			distributed += distributeAmt
		}
	}
	// observedApr is a non-consensus statistic. Keep develop's accurate
	// annualization — the realized rate scaled by HIVE_BLOCKS_PER_YEAR over the
	// ACTUAL blocks in the claim period (not a fixed 12 intervals/year) — but
	// compute it in arbitrary precision (GV-L2): totalAvgBig is the cross-account
	// SUM of every endingAvg and can exceed int64, so a big.Float divide never
	// wraps where the old int64 `totalAvg > 0` compare could fail open on a
	// wrapped-negative accumulator. lastClaim==0 (no prior claim) leaves
	// observedApr at 0 — the first claim has no prior period to annualize over.
	var observedApr float64
	if totalAvgBig.Sign() > 0 && lastClaim > 0 && blockHeight > lastClaim {
		blocksInPeriod := blockHeight - lastClaim
		aprBig := new(big.Float).Quo(new(big.Float).SetInt64(amount), new(big.Float).SetInt(totalAvgBig))
		aprBig.Mul(aprBig, big.NewFloat(float64(HIVE_BLOCKS_PER_YEAR)/float64(blocksInPeriod)))
		observedApr, _ = aprBig.Float64()
	}

	// GV-L1: record what was ACTUALLY distributed (the sum of the floor-div
	// shares genuinely credited), NOT the nominal `amount`. The floor-division
	// dust remains un-distributed and `distributed` is therefore <= `amount`.
	// When no account qualified (or the GV-L2 overflow path skipped every
	// share pre-fix — now prevented), `distributed` is 0, matching the old
	// `totalAvg == 0 → savedAmount = 0` semantics while no longer overstating
	// the claim when distribution was partial or skipped.
	savedAmount := distributed
	ls.ClaimDb.SaveClaim(ledger_db.ClaimRecord{
		BlockHeight: blockHeight,
		Amount:      savedAmount,
		TxId:        txId,
		ReceivedN:   len(processedBalRecords),
		ObservedApr: observedApr,
	})
	//DONE
}

func (ls *ledgerSystem) IndexActions(actionUpdate ActionUpdate, extraInfo ExtraInfo) {
	log.Debug("IndexActions", "actionUpdate", actionUpdate)

	actionIds := actionUpdate.Ops

	//All stake related ops
	completeOps := actionUpdate.ClearedOps

	b64, _ := base64.RawURLEncoding.DecodeString(completeOps)

	bs := big.Int{}

	bs.SetBytes(b64)

	for idx, id := range actionIds {
		// ★ WRITE THE CREDIT, THEN COMPLETE — never the other way round.
		//
		// This loop is the SOLE writer of the stake/unstake credit leg. It
		// previously (a) discarded the Get error, (b) called ExecuteComplete
		// before writing the credit, and (c) only logged if that write failed.
		// Any one of the three silently drops a user's credit on this node and
		// nowhere else, which is the exact shape of divergence that halted
		// mainnet twice in 2026-08: a balance that is wrong on one node only,
		// latent until some zero-margin op on that account forks the chain.
		//
		// The codebase already states the rule, ~1000 lines away on the
		// consensus_unstake release path in state_engine.UpdateBalances:
		// "Only mark the unstake actions complete if their payout records
		// actually landed ... Completing them on a failed write would strand
		// the HIVE permanently."
		//
		// CORRECTION (review pass 4): an earlier version of this comment claimed
		// "there is no pending-action sweep to re-drive this one". That is
		// wrong — gateway/multisig.go executeActions calls
		// GetPendingActions(bh, "withdraw", "stake", "unstake") every tick.
		//
		// So the two orderings trade different failures, and neither is free
		// without a transaction (see the StoreLedger atomicity note):
		//
		//   complete-then-write (old): a crash in between leaves the action
		//     COMPLETE with no credit row. Silent, permanent, node-local, and
		//     consensus-affecting — the balance is simply wrong forever with
		//     nothing that ever notices. This is the halt shape.
		//   write-then-complete (now): a crash in between leaves the action
		//     PENDING with its credit already written, so the gateway sweep can
		//     re-select it and re-issue the L1 leg.
		//
		// This ordering is chosen because the ledger is the consensus-critical
		// side: a wrong balance forks the chain, whereas the duplicate is on the
		// L1 payout path, which is visible, externally auditable, and gated by
		// multisig review rather than being silently absorbed. The write is
		// fail-stopped with blockingRetry so it cannot fail-and-continue,
		// leaving only a genuine process crash between the two statements as the
		// window.
		//
		// Closing that window entirely needs the two operations to be atomic —
		// tracked with the StoreLedger non-atomicity item, not solvable here.
		record, err := ls.ActionsDb.Get(id)
		if err != nil {
			if err == mongo.ErrNoDocuments {
				// Genuinely absent: nothing to credit or complete.
				continue
			}
			// A DB fault is NOT "not found". Treating it as such is precisely
			// how the credit went missing. Block until the read succeeds.
			blockingRetry(fmt.Sprintf("IndexActions.Get(%s)", id), func() error {
				r, e := ls.ActionsDb.Get(id)
				if e != nil && e != mongo.ErrNoDocuments {
					return e
				}
				record = r
				return nil
			})
		}
		if record == nil {
			continue
		}

		// REPORT-REPLAY-DOUBLE-CREDIT-1 (row 7, 0.17.0): a report naming an
		// action that is already complete is ignored (THORChain: an observed
		// tx is marked done and every later observation of it is ignored), and
		// an existing credit row is never re-written (re-writing it re-dated a
		// row the incremental balance snapshot had already absorbed, counting
		// it twice). The second check keeps the designed crash-window re-drive
		// ("credit written, completion lost") safe: it completes the action
		// without touching the credit.
		creditExists := false
		if extraInfo.ReplayGuard {
			if record.Status == "complete" {
				log.Warn("vsc.actions: report names an action that is already complete; ignoring it",
					"action", id, "type", record.Type, "report", extraInfo.ActionId, "bh", extraInfo.BlockHeight)
				continue
			}
			if record.Type == "stake" || record.Type == "unstake" {
				want := record.Id + "#out"
				blockingRetry(fmt.Sprintf("IndexActions.GetLedgersByTxId(%s)", record.Id), func() error {
					rows, err := ls.LedgerDb.GetLedgersByTxId(record.Id)
					if err != nil {
						return err
					}
					for _, r := range rows {
						if r.Id == want {
							creditExists = true
						}
					}
					return nil
				})
			}
		}

		if record.Type == "stake" && creditExists {
			blockingRetry(fmt.Sprintf("IndexActions.ExecuteComplete(stake %s, credit already written)", id), func() error {
				return ls.ActionsDb.ExecuteComplete(&extraInfo.ActionId, id)
			})
		} else if record.Type == "stake" {
			log.Debug("Indexxing stake Ledger")
			rec := *record
			blockingRetry(fmt.Sprintf("IndexActions.StoreLedger(stake %s)", rec.Id), func() error {
				return ls.LedgerDb.StoreLedger(ledger_db.LedgerRecord{
					Id:     rec.Id + "#out",
					Amount: rec.Amount,
					Asset:  "hbd_savings",
					Owner:  rec.To,
					Type:   "stake",

					//Next block balance should be clear
					BlockHeight: extraInfo.BlockHeight + 1,
					//Before everything
					BIdx:  -1,
					OpIdx: -1,
				})
			})
			// Fail-stop, same as the credit write above. A dropped completion
			// leaves this action "pending" with its payout already mined, so
			// the gateway re-selects and re-pays it every action tick.
			blockingRetry(fmt.Sprintf("IndexActions.ExecuteComplete(stake %s)", id), func() error {
				return ls.ActionsDb.ExecuteComplete(&extraInfo.ActionId, id)
			})
		}
		if record.Type == "unstake" && creditExists {
			blockingRetry(fmt.Sprintf("IndexActions.ExecuteComplete(unstake %s, credit already written)", id), func() error {
				return ls.ActionsDb.ExecuteComplete(&extraInfo.ActionId, id)
			})
		} else if record.Type == "unstake" {
			var blockDelay uint64

			//If is a neutral stake op, then set only 1 block delay
			if bs.Bit(idx) == 1 {
				blockDelay = 1
			} else {
				blockDelay = common.HBD_UNSTAKE_BLOCKS
			}
			rec := *record
			blockingRetry(fmt.Sprintf("IndexActions.StoreLedger(unstake %s)", rec.Id), func() error {
				return ls.LedgerDb.StoreLedger(ledger_db.LedgerRecord{
					Id:     rec.Id + "#out",
					Amount: rec.Amount,
					Asset:  "hbd",
					Owner:  rec.To,
					Type:   "unstake",

					//It'll become available in 3 days of blocks
					BlockHeight: extraInfo.BlockHeight + blockDelay,
					BIdx:        -1,
					OpIdx:       -1,
				})
			})
			blockingRetry(fmt.Sprintf("IndexActions.ExecuteComplete(unstake %s)", id), func() error {
				return ls.ActionsDb.ExecuteComplete(&extraInfo.ActionId, id)
			})
		}
		if record.Type != "stake" && record.Type != "unstake" {
			// No credit leg is written here for other action types (withdraw
			// and consensus_unstake are settled elsewhere), so completing them
			// is unconditional — but keep it explicit rather than relying on
			// falling out of the branch, so adding a type without a credit
			// cannot silently skip completion.
			//
			// ★ THIS IS THE GATEWAY DOUBLE-PAY SITE. A withdraw reaches here
			// after its L1 payout has mined; this flip to "complete" is the
			// only thing that takes it out of GetPendingActions. Dropping the
			// write (the old code discarded the UpdateMany error) re-pays the
			// user every ~60 s until the DB recovers. Fail-stop: a node that
			// cannot record settlement stops processing blocks and therefore
			// stops signing payouts, which is the circuit breaker.
			blockingRetry(fmt.Sprintf("IndexActions.ExecuteComplete(%s %s)", record.Type, id), func() error {
				return ls.ActionsDb.ExecuteComplete(&extraInfo.ActionId, id)
			})
		}
	}

	if extraInfo.WithdrawRefund {
		ls.indexRefunds(actionUpdate, actionIds, extraInfo)
	}
}

// indexRefunds credits back every withdrawal the gateway's header lists under
// refunded_ops (WithdrawRefundActive, 0.17.0): the gateway did not pay it
// because Hive never could (no such account, not a Hive destination, an amount
// it cannot format), so its amount returns to the sender's Magi balance and the
// action leaves the queue as "refunded". Precedent: the EVM bridge's
// refundDroppedWithdrawal (an undeliverable withdrawal goes back to its
// sender's L2 balance) and THORChain's refund of an inbound it cannot act on.
//
// Only a PENDING WITHDRAW is refunded, never one the same header also lists as
// paid, so a header can never both pay and refund an action, and a report that
// names an action again (replay) changes nothing. The sender is the owner of
// the withdrawal's own debit row (<id>#in, written by IngestOplog when the
// withdrawal executed). Same write order as the stake credit above: the credit
// row first, then the status, both fail-stop; a crash between them re-drives
// from the existing <id>#refund row without crediting twice.
func (ls *ledgerSystem) indexRefunds(actionUpdate ActionUpdate, paid []string, extraInfo ExtraInfo) {
	for _, id := range actionUpdate.RefundedOps {
		if slices.Contains(paid, id) {
			log.Error("vsc.actions: header lists an action as both paid and refunded; not refunding it",
				"action", id, "report", extraInfo.ActionId, "bh", extraInfo.BlockHeight)
			continue
		}
		var record *ledger_db.ActionRecord
		blockingRetry(fmt.Sprintf("indexRefunds.Get(%s)", id), func() error {
			r, err := ls.ActionsDb.Get(id)
			if err != nil && err != mongo.ErrNoDocuments {
				return err
			}
			record = r
			return nil
		})
		if record == nil || record.Type != "withdraw" || record.Status != "pending" {
			log.Warn("vsc.actions: refund names an action that is not a pending withdrawal; ignoring it",
				"action", id, "report", extraInfo.ActionId, "bh", extraInfo.BlockHeight)
			continue
		}
		owner, refundRowExists := "", false
		blockingRetry(fmt.Sprintf("indexRefunds.GetLedgersByTxId(%s)", id), func() error {
			rows, err := ls.LedgerDb.GetLedgersByTxId(id)
			if err != nil {
				return err
			}
			owner, refundRowExists = "", false
			for _, r := range rows {
				switch r.Id {
				case id + "#in":
					owner = r.Owner
				case id + "#refund":
					refundRowExists = true
				}
			}
			return nil
		})
		if owner == "" {
			// Deterministic (the same rows on every node): leave it pending and
			// say so; reconcilePendingActions keeps reporting it.
			log.Error("vsc.actions: refund names a withdrawal with no debit row; left pending",
				"action", id, "report", extraInfo.ActionId, "bh", extraInfo.BlockHeight)
			continue
		}
		if !refundRowExists {
			rec := *record
			blockingRetry(fmt.Sprintf("indexRefunds.StoreLedger(%s#refund)", id), func() error {
				return ls.LedgerDb.StoreLedger(ledger_db.LedgerRecord{
					Id:          rec.Id + "#refund",
					Amount:      rec.Amount,
					Asset:       rec.Asset,
					Owner:       owner,
					Type:        LedgerTypeWithdrawRefund,
					BlockHeight: extraInfo.BlockHeight + 1,
					BIdx:        -1,
					OpIdx:       -1,
				})
			})
		}
		blockingRetry(fmt.Sprintf("indexRefunds.ExecuteRefunded(%s)", id), func() error {
			return ls.ActionsDb.ExecuteRefunded(&extraInfo.ActionId, id)
		})
		log.Warn("vsc.actions: withdrawal refunded to its sender (Hive could not pay it)",
			"action", id, "to", record.To, "owner", owner, "amount", record.Amount, "asset", record.Asset, "bh", extraInfo.BlockHeight)
	}
}

func (ls *ledgerSystem) IngestOplog(oplog []OpLogEvent, options OplogInjestOptions) {
	executeResults := ExecuteOplog(oplog, options.StartHeight, options.EndHeight)

	ledgerRecords := executeResults.ledgerRecords
	actionRecords := executeResults.actionRecords

	// B5: these two loops were uncorrelated. The first only LOGGED a failed
	// ledger write and continued; the second then unconditionally created the
	// action — the pending withdraw/stake/unstake obligation the gateway later
	// pays out on L1. A transient failure on the debit therefore minted a real
	// payable with no debit recorded against it.
	//
	// Fail-stop the debit instead, so the obligation below can only be created
	// once the debit is durably on this node. Same trade as everywhere else on
	// this deterministic path: a stuck node is recoverable, a node that has
	// paid out value it never debited is not.
	for _, v := range ledgerRecords {
		rec := v
		ls.storeLedgerOrFail("IngestOplog.StoreLedger("+rec.Id+")", ledger_db.LedgerRecord{
			Id: rec.Id,
			//plz passthrough original block height
			BlockHeight: options.EndHeight,
			Amount:      rec.Amount,
			Asset:       rec.Asset,
			Owner:       rec.Owner,
			Type:        rec.Type,
			// TxId:        v.,
		})
	}

	// Reached only once every debit above landed.
	// STOREACTION-NOFAILSTOP-1 (row 21): fail-stop, an upsert by id.
	for _, v := range actionRecords {
		rec := v
		blockingRetry("ActionsDb.StoreAction("+rec.Id+")", func() error {
			return ls.ActionsDb.StoreAction(rec)
		})
	}

}

func (ls *ledgerSystem) GetBalance(account string, blockHeight uint64, asset string) int64 {
	lsz := ls.NewEmptyState()

	return lsz.GetBalance(account, blockHeight, asset)
}

// Used during live execution of transfers such as those from contracts or user transaction

// Empties the virtual state, such as when a block is executed

// ethDIDPrefix is the did:pkh prefix for an EVM (eip155 mainnet) account.
const ethDIDPrefix = "did:pkh:eip155:1:"

// normalizeEthDID rewrites a did:pkh:eip155 account to its canonical EIP-55
// checksummed form. Non-eip155 accounts (hive:, did:key:, etc.) and
// malformed addresses are returned unchanged, so it is safe to apply to the
// already-resolved owner regardless of which branch produced it. The address
// portion is regex-validated before HexToAddress so go-ethereum's lenient
// parser can't silently truncate or pad a bad input.
func normalizeEthDID(account string) string {
	addr, ok := strings.CutPrefix(account, ethDIDPrefix)
	if !ok {
		return account
	}
	if matched := ethRegex.MatchString(addr); !matched {
		return account
	}
	return ethDIDPrefix + ethcommon.HexToAddress(addr).Hex()
}

func (ls *ledgerSystem) Deposit(deposit Deposit) string {
	decodedParams := DepositParams{}
	values, err := url.ParseQuery(deposit.Memo)
	if err == nil {
		decodedParams.To = values.Get("to")
		// fmt.Println("decodedParams.To", decodedParams.To)
	} else {
		err = json.Unmarshal([]byte(deposit.Memo), &decodedParams)
		if err != nil {
			decodedParams.To = deposit.From
		}
	}

	matchedHive := hiveRegex.MatchString(decodedParams.To)
	matchedEth := ethRegex.MatchString(decodedParams.To)

	if matchedHive && len(decodedParams.To) >= 3 && len(decodedParams.To) < 17 {
		decodedParams.To = `hive:` + decodedParams.To
	} else if matchedEth {
		decodedParams.To = `did:pkh:eip155:1:` + decodedParams.To
	} else if strings.HasPrefix(decodedParams.To, "hive:") && deposit.HivePrefixRecipientFix {
		name := strings.TrimPrefix(decodedParams.To, "hive:")
		if !(hiveRegex.MatchString(name) && len(name) >= 3 && len(name) < 17) {
			decodedParams.To = deposit.From
		}
	} else if strings.HasPrefix(decodedParams.To, "hive:") {
		//No nothing. It's parsed correctly
		matchedEth := hiveRegex.MatchString(strings.Split(decodedParams.To, ":")[1])
		if !(matchedEth && len(decodedParams.To) >= 3 && len(decodedParams.To) < 17) {
			decodedParams.To = "hive:" + deposit.From
		}
	} else if strings.HasPrefix(decodedParams.To, "did:") {
		//No nothing. It's parsed correctly
	} else {
		//Default to the original sender to prevent fund loss
		// addr, _ := NormalizeAddress(deposit.From, "hive")
		decodedParams.To = deposit.From
	}

	// Consensus-gated EIP-55 normalization. Once active, canonicalize any
	// did:pkh:eip155 owner to its checksummed form so the same Ethereum
	// address cannot fragment a balance across case variants. Gated by the
	// EvmAddressChecksumActive predicate (see ConsensusParams) so historical
	// deposits keep their as-credited casing and a reindex stays byte-
	// identical to live state.
	if ls.sconf != nil && ls.sconf.ConsensusParams().EvmAddressChecksumActive(deposit.BlockHeight) {
		decodedParams.To = normalizeEthDID(decodedParams.To)
	}
	// if le.VirtualLedger == nil {
	// 	le.VirtualLedger = make(map[string][]LedgerUpdate)
	// }

	// if le.VirtualLedger[decodedParams.To] != nil {
	// 	le.Ls.log.Debug("ledgerExecutor", le.VirtualLedger[decodedParams.To])
	// }

	// DEPOSIT-NOFAILSTOP-1 (H14, devnet-proven: one failed write = a real L1
	// deposit credited on every peer but never on this node, for good):
	// fail-stop. StoreLedger upserts by the deposit's id, safe to repeat.
	rec := ledger_db.LedgerRecord{
		Id:          deposit.Id,
		BlockHeight: deposit.BlockHeight,
		Amount:      deposit.Amount,
		Asset:       deposit.Asset,
		From:        deposit.From,
		Owner:       decodedParams.To,
		Type:        "deposit",
		TxId:        deposit.Id,
	}
	blockingRetry(fmt.Sprintf("Deposit.StoreLedger(%s)", deposit.Id), func() error {
		return ls.LedgerDb.StoreLedger(rec)
	})

	return decodedParams.To
}

func (ls *ledgerSystem) CalculationFractStats(accountList []string, blockHeight uint64) struct {
	//Total staked balance of hbd_savings accounts
	StakedBalance int64

	//Total fractional balance; must be staked
	FractionalBalance int64

	//Both numbers should add together to be equivalent to the total hbd savings of the vsc gateway wallet
} {

	//TODO: Make this work without needing to supply list of accounts.
	//Instead pull all accounts above >0 balance

	state := ls.NewEmptyState()

	hbdMap := make(map[string]int64)
	hbdSavingsMap := make(map[string]int64)

	for _, account := range accountList {
		hbdBal := state.SnapshotForAccount(account, blockHeight, "hbd")
		hbdSavingsBal := state.SnapshotForAccount(account, blockHeight, "hbd_savings")
		hbdMap[account] = hbdBal
		hbdSavingsMap[account] = hbdSavingsBal
	}

	topBalances := make([]int64, 0)

	for _, v := range hbdMap {
		topBalances = append(topBalances, v)
	}
	sort.Slice(topBalances, func(i, j int) bool {
		return topBalances[i] > topBalances[j]
	})

	cutOff := 3
	topBals := topBalances[:cutOff]
	belowBals := topBalances[cutOff:]

	topBal := int64(0)
	belowBal := int64(0)

	for _, v := range topBals {
		topBal = topBal + v
	}

	for _, v := range belowBals {
		belowBal = belowBal + v
	}

	log.Verbose("balance distribution", "topCount", len(topBalances), "top5", topBal, "below5", belowBal)
	stakedAmt := belowBal / 3
	log.Verbose("staked amount computed", "stakedAmt", stakedAmt)

	StakedBalance := int64(0)

	for _, v := range hbdSavingsMap {
		StakedBalance = StakedBalance + v
	}

	return struct {
		StakedBalance     int64
		FractionalBalance int64
	}{
		StakedBalance:     StakedBalance,
		FractionalBalance: stakedAmt,
	}
}

func (ls *ledgerSystem) NewEmptySession(state *LedgerState, startHeight uint64) LedgerSession {
	ledgerSession := ledgerSession{
		state: state,

		oplog:     make([]OpLogEvent, 0),
		ledgerOps: make([]LedgerUpdate, 0),
		balances:  make(map[string]*int64),
		idCache:   make(map[string]int),

		StartHeight: startHeight,
	}
	return &ledgerSession
}

func (ls *ledgerSystem) NewEmptyState() *LedgerState {
	return &LedgerState{
		Oplog:           make([]OpLogEvent, 0),
		VirtualLedger:   make(map[string][]LedgerUpdate),
		GatewayBalances: make(map[string]uint64),
		LedgerDb:        ls.LedgerDb,
		ActionDb:        ls.ActionsDb,
		BalanceDb:       ls.BalanceDb,
	}
}

// HBD instant stake/unstake fee

// Reserved for the future.
// Stake would trigger an indent to stake funds (immediately removing balance)
// Then trigger a delayed (actual stake) even when the onchain operation is executed through the gateway
// A two part Virtual Ledger operation operating out of sync

// New constructs a LedgerSystem. The system config is read at the relevant
// call sites (e.g. EvmAddressChecksumActive) rather than snapshotted, so
// per-network activation heights stay live (including sysconfig overrides on
// devnet/mocknet). Tests may pass nil sconf to keep the legacy verbatim
// behavior; the call sites are nil-safe.
func New(
	balanceDb ledger_db.Balances,
	ledgerDb ledger_db.Ledger,
	claimDb ledger_db.InterestClaims,
	actionDb ledger_db.BridgeActions,
	sconf systemconfig.SystemConfig,
) LedgerSystem {
	return &ledgerSystem{
		BalanceDb: balanceDb,
		LedgerDb:  ledgerDb,
		ClaimDb:   claimDb,
		ActionsDb: actionDb,
		sconf:     sconf,
	}
}
