package wasm_e2e

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"vsc-node/modules/common/params"
	"vsc-node/modules/db/vsc/elections"
	ledgerDb "vsc-node/modules/db/vsc/ledger"
	stateEngine "vsc-node/modules/state-processing"
)

// budgetCall runs one contract call on a fresh chain at the given consensus
// line and reports its result, the RC it was charged and its wall time.
func budgetCall(t *testing.T, consensus uint64, action, payload string, rcLimit uint64) (stateEngine.TxResult, time.Duration) {
	t.Helper()
	code := compiledContract(t)
	ct := newPriceChain(t)
	ct.Deposit(writePricePayer, 500_000_000, ledgerDb.AssetHbd)
	ct.RegisterContract("vscbudgeta", writePricePayer, code)
	ct.RegisterContract("vscbudgetb", writePricePayer, code)
	ct.ElectionDb.ElectionsByHeight = map[uint64]elections.ElectionResult{100: electionAt(consensus)}
	tx := stateEngine.TxVscCallContract{
		Self: stateEngine.TxSelf{TxId: "budget-" + action, BlockId: "abcdef", BlockHeight: 150,
			Timestamp: "2026-11-30T00:00:00", RequiredAuths: []string{writePricePayer}},
		NetId:      ct.StateEngine.SystemConfig().NetId(),
		ContractId: "vscbudgeta",
		Action:     action,
		Payload:    json.RawMessage(payload),
		RcLimit:    rcLimit,
	}
	start := time.Now()
	res := tx.ExecuteTx(ct.ChainEngine(), ct.LedgerSession, ct.RcSession, ct.CallSession, writePricePayer)
	return res, time.Since(start)
}

// Row 4 COMPUTE-SLOT-OVERRUN-1: a contract that calls another contract in a
// loop gave every nested call a fresh VM, so one transaction's node time was
// bounded only by the payer's RC. From 0.19.0 the call tree shares one
// instruction budget, params.MAX_TX_INSTR_COST.
func TestComputeBudget_NestedLoopIsBoundedFrom019(t *testing.T) {
	// Calibrate: instruction cost of one spin iteration, from the RC of a
	// direct spin (1 RC = params.CYCLE_GAS_PER_RC gas).
	const calN = 20_000_000
	cal, _ := budgetCall(t, 18, "spin", fmt.Sprintf("%q", fmt.Sprint(calN)), 1_000_000)
	if !cal.Success || cal.RcUsed <= 100 {
		t.Fatalf("calibration spin failed or under the RC floor: %+v", cal)
	}
	perIter := float64(cal.RcUsed) * params.CYCLE_GAS_PER_RC / calN
	// Each nested spin about a third of the budget, eight of them: 2.7x the
	// budget in one transaction.
	n := uint64(float64(params.MAX_TX_INSTR_COST) / 3 / perIter)
	loop := fmt.Sprintf("%q", fmt.Sprintf("vscbudgetb,spin,%d,8", n))
	const rcLimit = 100_000 // RC for ~10x the budget: only the budget can stop it
	old, oldT := budgetCall(t, 18, "relayLoop", loop, rcLimit)
	nu, nuT := budgetCall(t, 19, "relayLoop", loop, rcLimit)
	t.Logf("per spin iteration ~%.1f cost; 8 nested spins of %d: 0.18 ok=%v rc=%d in %v | 0.19 ok=%v rc=%d in %v (%q)",
		perIter, n, old.Success, old.RcUsed, oldT, nu.Success, nu.RcUsed, nuT, nu.Ret)
	if !old.Success {
		t.Fatalf("0.18: the nested loop should run to the end (only RC bounds it): %+v", old)
	}
	if nu.Success {
		t.Fatalf("0.19: the nested loop ran past the call tree's budget: %+v", nu)
	}
	budgetRc := int64(params.MAX_TX_INSTR_COST / params.CYCLE_GAS_PER_RC)
	if nu.RcUsed > budgetRc+budgetRc/10 {
		t.Fatalf("0.19: charged %d RC, want at most about the budget's %d RC", nu.RcUsed, budgetRc)
	}
	if old.RcUsed < 2*budgetRc {
		t.Fatalf("setup: 0.18 used only %d RC, the loop must exceed the budget (%d RC) well", old.RcUsed, budgetRc)
	}

	// A legitimate nested call well under the budget is unchanged.
	small := fmt.Sprintf("%q", fmt.Sprintf("vscbudgetb,spin,%d,2", n/10))
	o, _ := budgetCall(t, 18, "relayLoop", small, rcLimit)
	u, _ := budgetCall(t, 19, "relayLoop", small, rcLimit)
	if !o.Success || !u.Success || o.RcUsed != u.RcUsed {
		t.Fatalf("a call under the budget changed: 0.18 %+v vs 0.19 %+v", o, u)
	}
}
