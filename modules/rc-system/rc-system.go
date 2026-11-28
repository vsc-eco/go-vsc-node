package rc_system

import (
	"math"
	"strings"
	"vsc-node/lib/failstop"
	rcDb "vsc-node/modules/db/vsc/rcs"
	ledgerSystem "vsc-node/modules/ledger-system"

	"github.com/chebyrash/promise"
)

type RcSystem struct {
	RcDb         rcDb.RcDb
	LedgerSystem ledgerSystem.LedgerSystem
	// HiveFreeAmount is the network's free-RC allowance for Hive accounts,
	// resolved once from SystemConfig at construction. VR2-17: it must NEVER be
	// read from the params package global on a consensus path — that global was
	// mutated at process start per -network, so two nodes running different
	// binaries on the same network computed different gas budgets, different
	// block CIDs, and stalled the fleet.
	HiveFreeAmount int64
}

// Returns the amount of RCs that are frozen for the given account at the given block height
func (rcs *RcSystem) GetFrozenAmt(account string, blockHeight uint64) int64 {
	// RC-GETRECORD-ERR-1 / RC-FROZEN-READERR-1 (row 34, devnet-proven: one
	// read fault on one node froze its RC at 100 while peers had 600):
	// fail-stop on a transient read; "no record" (ErrNoDocuments) is still
	// zero frozen, as before.
	var rcRecord rcDb.RcRecord
	failstop.Retry("rcs.GetRecord("+account+")", func() error {
		r, err := rcs.RcDb.GetRecord(account, blockHeight)
		if err != nil && !failstop.IsDeterministicMiss(err) {
			return err
		}
		rcRecord = r
		if err != nil {
			rcRecord = rcDb.RcRecord{}
		}
		return nil
	})

	// review2 MEDIUM #107: route through the overflow/negative/underflow-safe
	// shared helper instead of an inline int64(diff*uint64(amount)/period).
	return CalculateFrozenBal(rcRecord.BlockHeight, blockHeight, rcRecord.Amount)
}

func (rcs *RcSystem) GetAvailableRCs(account string, blockHeight uint64) int64 {
	// Oracle DIDs bypass RC limits entirely.
	if strings.HasPrefix(account, "did:vsc:oracle:") {
		return math.MaxInt64
	}

	balAmt := rcs.LedgerSystem.GetBalance(account, blockHeight, "hbd")

	if strings.HasPrefix(account, "hive:") {
		balAmt = balAmt + rcs.HiveFreeAmount
	}

	frozeAmt := rcs.GetFrozenAmt(account, blockHeight)

	if frozeAmt > balAmt {
		frozeAmt = balAmt
	}

	return balAmt - frozeAmt
}

func (rcs *RcSystem) NewSession(ledgerSession ledgerSystem.LedgerSession) RcSession {
	return &rcSession{
		ledgerSession: ledgerSession,
		rcSystem:      rcs,

		rcMap: make(map[string]int64),
	}
}

func (rc *RcSystem) Init() error {
	return nil
}

func (rc *RcSystem) Start() *promise.Promise[any] {
	return promise.New(func(resolve func(interface{}), reject func(error)) {
		resolve(nil)
	})
}

func (rc *RcSystem) Stop() error {
	return nil
}

// New builds an RcSystem. hiveFreeAmount is the network's free-RC allowance,
// resolved by the caller from SystemConfig.RcHiveFreeAmount() so every node on a
// network uses the identical value (VR2-17).
func New(rcDb rcDb.RcDb, ledgerSystem ledgerSystem.LedgerSystem, hiveFreeAmount int64) *RcSystem {
	return &RcSystem{
		RcDb:           rcDb,
		LedgerSystem:   ledgerSystem,
		HiveFreeAmount: hiveFreeAmount,
	}
}

type rcSession struct {
	ledgerSession ledgerSystem.LedgerSession
	rcSystem      *RcSystem

	rcMap map[string]int64
}

func (rss *rcSession) Consume(account string, blockHeight uint64, rcAmt int64) (bool, int64) {
	canConsume, _, _ := rss.CanConsume(account, blockHeight, rcAmt)

	if canConsume {
		rss.rcMap[account] = rss.rcMap[account] + rcAmt
		return true, rcAmt
	} else {
		return false, 0
	}
}

func (rss *rcSession) CanConsume(account string, blockHeight uint64, rcAmt int64) (bool, int64, int64) {
	// Oracle DIDs are consensus-validated system accounts (2/3 BLS threshold).
	// They have no HBD balance and should never be rate-limited by RCs.
	// This matches IngestTx which also skips RC checks for VscDID accounts.
	if strings.HasPrefix(account, "did:vsc:oracle:") {
		return true, math.MaxInt64, rcAmt
	}

	balAmt := rss.ledgerSession.GetBalance(account, blockHeight, "hbd")

	if strings.HasPrefix(account, "hive:") {
		//Give the user the network's free RC allowance by default
		//If user is Hive account
		balAmt = balAmt + rss.rcSystem.HiveFreeAmount
	}

	frozeAmt := rss.rcSystem.GetFrozenAmt(account, blockHeight)

	totalAmt := balAmt - frozeAmt - rss.rcMap[account]
	if totalAmt < rcAmt {
		return false, 0, rcAmt
	} else {
		return true, totalAmt - rcAmt, rcAmt
	}
}

// HiveFreeAmount exposes the network's free-RC allowance through the RcSession
// interface so package-level helpers (FreeRcRemaining) can reach it without
// reading the params global (VR2-17).
func (rss *rcSession) HiveFreeAmount() int64 {
	return rss.rcSystem.HiveFreeAmount
}

// GetFrozenAmt on a session includes the session's pending (uncommitted)
// consumption in rcMap, so callers see a view consistent with CanConsume.
func (rss *rcSession) GetFrozenAmt(account string, blockHeight uint64) int64 {
	return rss.rcSystem.GetFrozenAmt(account, blockHeight) + rss.rcMap[account]
}

// FreeRcRemaining returns the portion of RC_HIVE_FREE_AMOUNT still available
// to account at blockHeight (0 for non-Hive accounts, and for Hive accounts
// whose frozen RCs already consumed the free tier).
func FreeRcRemaining(rs RcSession, account string, blockHeight uint64) int64 {
	if !strings.HasPrefix(account, "hive:") {
		return 0
	}
	remaining := rs.HiveFreeAmount() - rs.GetFrozenAmt(account, blockHeight)
	if remaining < 0 {
		return 0
	}
	return remaining
}

func (rss *rcSession) Revert() {
	rss.rcMap = make(map[string]int64)
}

func (rss *rcSession) Done() RcMapResult {
	return RcMapResult{
		RcMap: rss.rcMap,
	}
}
