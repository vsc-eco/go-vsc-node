package wasm_e2e

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"vsc-node/lib/test_utils"
	"vsc-node/modules/common/params"
	systemconfig "vsc-node/modules/common/system-config"
	"vsc-node/modules/db/vsc/contracts"
	"vsc-node/modules/db/vsc/elections"
	"vsc-node/modules/db/vsc/hive_blocks"
	ledgerDb "vsc-node/modules/db/vsc/ledger"
	rcDb "vsc-node/modules/db/vsc/rcs"
	"vsc-node/modules/db/vsc/transactions"
	vscBlocks "vsc-node/modules/db/vsc/vsc_blocks"
	"vsc-node/modules/db/vsc/witnesses"
	stateEngine "vsc-node/modules/state-processing"

	"github.com/vsc-eco/hivego"
)

// COMPUTE-PER-BLOCK-UNBOUNDED-1 (0.20.0): MAX_TX_COMPUTE_RC bounds one call,
// but nothing bounded how many calls one slot runs, so calls a payer could
// afford kept every node busy past the slot. From 0.20.0 a slot's user calls
// share params.MAX_SLOT_CALL_RC.
//
// The same blocks run on two chains, one at 0.19 and one at 0.20, through the
// node's block path (ProcessBlock queues the Hive transactions, the next slot's
// first block runs the batch):
//
//	block 101: ten Hive transactions, each one capped-size call from its own
//	           payer, about 2,000 RC each (20,000 in all, over the budget);
//	           plus two oracle calls put in the batch, one first and one last
//	block 110: the batch runs
//	block 111: one more user call
//	block 120: it runs, in a new slot
//
// At 0.19 every call runs. At 0.20 the user calls run, in order, while the
// slot's total is under the budget, and each later one fails with
// slot_call_budget_used, charged the 100 RC minimum of a call that fails before
// it runs (not counted toward the budget); the calls that run are charged what
// they are at 0.19. The oracle calls run either way and do not count. The call
// in the next slot runs.

const slotBudgetContract = "vscslotbudget"

type slotBudgetRun struct {
	ok      map[string]bool   // tx id -> ran ok
	rc      map[string]int64  // tx id -> RC charged to its payer in the slot
	errCode map[string]string // tx id -> output error code, if it failed
	nextOk  bool              // the call in the next slot ran ok
}

func slotBudgetChain(t *testing.T, consensus uint64) (*stateEngine.StateEngine, *test_utils.ContractTest) {
	t.Helper()
	ct := newPriceChain(t)
	ct.RegisterContract(slotBudgetContract, "hive:owner", compiledContract(t))
	sconf := systemconfig.MocknetConfig()
	electionDb := &test_utils.MockElectionDb{
		Elections:         make(map[uint64]*elections.ElectionResult),
		ElectionsByHeight: map[uint64]elections.ElectionResult{1: electionAt(consensus)},
	}
	se := stateEngine.New(
		sconf, ct.DataLayer,
		&test_utils.MockWitnessDb{ByAccount: make(map[string]*witnesses.Witness), ByPeerId: make(map[string][]witnesses.Witness)},
		electionDb, ct.ContractDb, ct.ContractStateDb,
		&test_utils.MockTxDb{Records: make(map[string]transactions.TransactionRecord)},
		&test_utils.MockLedgerDb{LedgerRecords: make(map[string][]ledgerDb.LedgerRecord)},
		&test_utils.MockBalanceDb{BalanceRecords: make(map[string][]ledgerDb.BalanceRecord)},
		nil,
		&test_utils.MockInterestClaimsDb{},
		&test_utils.MockVscBlocksDb{Blocks: make([]vscBlocks.VscHeaderRecord, 0)},
		&test_utils.MockActionsDb{Actions: make(map[string]ledgerDb.ActionRecord)},
		&test_utils.MockRcDb{Records: make(map[string][]rcDb.RcRecord)},
		&test_utils.MockNonceDb{Nonces: make(map[string]uint64)},
		ct.Tss.Keys, ct.Tss.Commitments, ct.Tss.Requests,
		nil, test_utils.NewMockPoaSeatsDb(), nil, nil, nil, nil,
	)
	return se, ct
}

func slotBudgetTxId(i int) string { return fmt.Sprintf("slotbudget%030d", i) }

func slotBudgetHiveTx(net string, i int, payer string, spin uint64) hive_blocks.Tx {
	js := fmt.Sprintf(`{"net_id":%q,"contract_id":%q,"action":"spin","payload":"%d","rc_limit":5000,"intents":[]}`,
		net, slotBudgetContract, spin)
	return hive_blocks.Tx{
		Index:         i,
		TransactionID: slotBudgetTxId(i),
		Operations: []hivego.Operation{{Type: "custom_json", Value: map[string]interface{}{
			"id":                     "vsc.call",
			"json":                   js,
			"required_auths":         []interface{}{payer},
			"required_posting_auths": []interface{}{},
		}}},
	}
}

func slotBudgetOracleCall(net, id string, spin uint64) stateEngine.TxPacket {
	return stateEngine.TxPacket{TxId: id, Ops: []stateEngine.VSCTransaction{stateEngine.TxVscCallContract{
		Self: stateEngine.TxSelf{TxId: id, BlockId: "0000006500000000000000000000000000000000", BlockHeight: 101,
			Timestamp: "2026-12-09T00:00:00", RequiredAuths: []string{"did:vsc:oracle:btc"}},
		NetId:      net,
		ContractId: slotBudgetContract,
		Action:     "spin",
		Payload:    json.RawMessage(fmt.Sprintf("%q", fmt.Sprint(spin))),
		RcLimit:    100_000,
	}}}
}

const (
	slotBudgetUsers     = 10
	slotBudgetOracleIn  = "slotbudgetoraclefirst000000000000000000"
	slotBudgetOracleOut = "slotbudgetoraclelast0000000000000000000"
	slotBudgetNext      = "slotbudgetnextslot000000000000000000000"
)

func runSlotBudget(t *testing.T, consensus uint64, spin, oracleSpin uint64) slotBudgetRun {
	t.Helper()
	se, _ := slotBudgetChain(t, consensus)
	net := systemconfig.MocknetConfig().NetId()

	txs := make([]hive_blocks.Tx, 0, slotBudgetUsers)
	for i := 0; i < slotBudgetUsers; i++ {
		txs = append(txs, slotBudgetHiveTx(net, i, fmt.Sprintf("payer%d", i), spin))
	}
	se.ProcessBlock(hive_blocks.HiveBlock{BlockNumber: 101, BlockID: "0000006500000000000000000000000000000000",
		Timestamp: "2026-12-09T00:00:00", Transactions: txs})
	if len(se.TxBatch) != slotBudgetUsers {
		t.Fatalf("queued %d transactions, want %d", len(se.TxBatch), slotBudgetUsers)
	}
	// Oracle calls reach the batch from L2 blocks, signed by 2/3 of the nodes.
	// One goes first (if it counted, the user calls would be cut earlier) and
	// one last (it must run even when the slot's budget is used).
	se.TxBatch = append([]stateEngine.TxPacket{slotBudgetOracleCall(net, slotBudgetOracleIn, oracleSpin)}, se.TxBatch...)
	se.TxBatch = append(se.TxBatch, slotBudgetOracleCall(net, slotBudgetOracleOut, oracleSpin))

	se.ProcessBlock(hive_blocks.HiveBlock{BlockNumber: 110, BlockID: "0000006e00000000000000000000000000000000",
		Timestamp: "2026-12-09T00:00:27"})

	run := slotBudgetRun{ok: map[string]bool{}, rc: map[string]int64{}, errCode: map[string]string{}}
	for i := 0; i < slotBudgetUsers; i++ {
		id := slotBudgetTxId(i)
		out, ran := se.TxOutput[id]
		if !ran {
			t.Fatalf("user call %d never ran or failed (no output)", i)
		}
		run.ok[id] = out.Ok
		run.rc[id] = se.RcMap[fmt.Sprintf("hive:payer%d", i)]
	}
	for _, id := range []string{slotBudgetOracleIn, slotBudgetOracleOut} {
		out, ran := se.TxOutput[id]
		if !ran {
			t.Fatalf("oracle call %s has no output", id)
		}
		run.ok[id] = out.Ok
	}
	for _, r := range se.ContractResults[slotBudgetContract] {
		if !r.Success && r.Err != nil {
			run.errCode[strings.SplitN(r.TxId, "-", 2)[0]] = *r.Err
		}
	}

	// The next slot starts from zero.
	se.ProcessBlock(hive_blocks.HiveBlock{BlockNumber: 111, BlockID: "0000006f00000000000000000000000000000000",
		Timestamp: "2026-12-09T00:00:30", Transactions: []hive_blocks.Tx{func() hive_blocks.Tx {
			tx := slotBudgetHiveTx(net, 0, "payernext", spin)
			tx.TransactionID = slotBudgetNext
			return tx
		}()}})
	se.ProcessBlock(hive_blocks.HiveBlock{BlockNumber: 120, BlockID: "0000007800000000000000000000000000000000",
		Timestamp: "2026-12-09T00:00:57"})
	out, ran := se.TxOutput[slotBudgetNext]
	run.nextOk = ran && out.Ok
	return run
}

// slotBudgetSpinPerRc calibrates the spin action: iterations per RC of
// instructions (direct call, same contract; at 0.18, before the 0.19 per-call
// cap would stop the calibration spin).
func slotBudgetSpinPerRc(t *testing.T) float64 {
	t.Helper()
	const calN = 20_000_000
	cal, _ := budgetCall(t, 18, "spin", fmt.Sprintf("%q", fmt.Sprint(calN)), 1_000_000)
	if !cal.Success || cal.RcUsed <= 100 {
		t.Fatalf("calibration spin failed or under the RC floor: %+v", cal)
	}
	perIter := float64(cal.RcUsed) * params.CYCLE_GAS_PER_RC / calN
	return params.CYCLE_GAS_PER_RC / perIter
}

func TestSlotCallBudget_ASlotsUserCallsStopAtTheBudgetFrom020(t *testing.T) {
	perRc := slotBudgetSpinPerRc(t)
	spin := uint64(2_000 * perRc)
	oracleSpin := uint64(2_500 * perRc)

	old := runSlotBudget(t, 19, spin, oracleSpin)
	nu := runSlotBudget(t, 20, spin, oracleSpin)

	// 0.19: everything runs, and the slot's user calls are well over the budget
	// (else 0.20 proves nothing).
	var total int64
	for i := 0; i < slotBudgetUsers; i++ {
		id := slotBudgetTxId(i)
		if !old.ok[id] || old.rc[id] < 1_000 {
			t.Fatalf("0.19: user call %d ok=%v rc=%d, want it run at ~2,000 RC", i, old.ok[id], old.rc[id])
		}
		total += old.rc[id]
	}
	if total < params.MAX_SLOT_CALL_RC+3_000 {
		t.Fatalf("setup: the slot's user calls used %d RC at 0.19, want well over the %d budget", total, params.MAX_SLOT_CALL_RC)
	}
	if !old.ok[slotBudgetOracleIn] || !old.ok[slotBudgetOracleOut] || !old.nextOk {
		t.Fatalf("0.19: oracle first=%v last=%v next slot=%v, want all run", old.ok[slotBudgetOracleIn], old.ok[slotBudgetOracleOut], old.nextOk)
	}
	if len(old.errCode) != 0 {
		t.Fatalf("0.19: failed outputs %v, want none", old.errCode)
	}

	// 0.20: the same calls, in the same order, run while the user total (the
	// 0.19 charges; oracle calls left out) is under the budget.
	var used int64
	refused := 0
	for i := 0; i < slotBudgetUsers; i++ {
		id := slotBudgetTxId(i)
		if used >= params.MAX_SLOT_CALL_RC {
			refused++
			if nu.ok[id] || nu.rc[id] != 100 || nu.errCode[id] != contracts.SLOT_CALL_BUDGET_USED {
				t.Errorf("0.20: user call %d after %d RC: ok=%v rc=%d err=%q, want refused, 100 RC, %q",
					i, used, nu.ok[id], nu.rc[id], nu.errCode[id], contracts.SLOT_CALL_BUDGET_USED)
			}
			continue
		}
		if !nu.ok[id] || nu.rc[id] != old.rc[id] {
			t.Errorf("0.20: user call %d after %d RC: ok=%v rc=%d, want it run at the 0.19 charge %d",
				i, used, nu.ok[id], nu.rc[id], old.rc[id])
		}
		used += old.rc[id]
	}
	if refused == 0 || refused == slotBudgetUsers {
		t.Fatalf("setup: %d of %d calls refused, want some run and some refused", refused, slotBudgetUsers)
	}
	if !nu.ok[slotBudgetOracleIn] || !nu.ok[slotBudgetOracleOut] {
		t.Fatalf("0.20: oracle first=%v last=%v, want both run (not counted, never refused)",
			nu.ok[slotBudgetOracleIn], nu.ok[slotBudgetOracleOut])
	}
	if !nu.nextOk {
		t.Fatalf("0.20: the call in the next slot did not run; the budget must start from zero each slot")
	}
	t.Logf("user calls ~%d RC each, %d RC in all at 0.19; at 0.20 %d ran (%d RC) and %d were refused",
		old.rc[slotBudgetTxId(0)], total, slotBudgetUsers-refused, used, refused)
}

// The bug's own shape: calls that run into the per-call compute cap
// (MAX_TX_COMPUTE_RC) and fail with gas_limit_hit. They used the node's time
// all the same, so they count toward the slot's budget like calls that
// succeed (cross-review R2-N1: counting only successful calls would let
// failing capped calls bypass the budget entirely).
func TestSlotCallBudget_CallsThatHitTheComputeCapCountToo(t *testing.T) {
	perRc := slotBudgetSpinPerRc(t)
	spin := uint64(2 * params.MAX_TX_COMPUTE_RC * perRc) // twice what one call may run
	oracleSpin := uint64(2_500 * perRc)

	old := runSlotBudget(t, 19, spin, oracleSpin)
	nu := runSlotBudget(t, 20, spin, oracleSpin)

	// 0.19: every user call runs into the cap and fails, charged about the cap.
	var total int64
	for i := 0; i < slotBudgetUsers; i++ {
		id := slotBudgetTxId(i)
		if old.ok[id] || old.errCode[id] != contracts.GAS_LIMIT_HIT || old.rc[id] < params.MAX_TX_COMPUTE_RC*9/10 {
			t.Fatalf("0.19: user call %d ok=%v err=%q rc=%d, want it stopped by the compute cap (%q) at about %d RC",
				i, old.ok[id], old.errCode[id], old.rc[id], contracts.GAS_LIMIT_HIT, params.MAX_TX_COMPUTE_RC)
		}
		total += old.rc[id]
	}
	if total < params.MAX_SLOT_CALL_RC+3_000 {
		t.Fatalf("setup: the slot's capped calls used %d RC at 0.19, want well over the %d budget", total, params.MAX_SLOT_CALL_RC)
	}

	// 0.20: they run (and fail at the cap) while the slot is under the budget;
	// the rest are refused before they run.
	var used int64
	refused := 0
	for i := 0; i < slotBudgetUsers; i++ {
		id := slotBudgetTxId(i)
		if used >= params.MAX_SLOT_CALL_RC {
			refused++
			if nu.ok[id] || nu.rc[id] != 100 || nu.errCode[id] != contracts.SLOT_CALL_BUDGET_USED {
				t.Errorf("0.20: capped call %d after %d RC: ok=%v rc=%d err=%q, want refused, 100 RC, %q",
					i, used, nu.ok[id], nu.rc[id], nu.errCode[id], contracts.SLOT_CALL_BUDGET_USED)
			}
			continue
		}
		if nu.ok[id] || nu.errCode[id] != contracts.GAS_LIMIT_HIT || nu.rc[id] != old.rc[id] {
			t.Errorf("0.20: capped call %d after %d RC: ok=%v err=%q rc=%d, want it run into the cap as at 0.19 (%d RC)",
				i, used, nu.ok[id], nu.errCode[id], nu.rc[id], old.rc[id])
		}
		used += old.rc[id]
	}
	if refused == 0 || refused == slotBudgetUsers {
		t.Fatalf("setup: %d of %d capped calls refused, want some run and some refused", refused, slotBudgetUsers)
	}
	if !nu.ok[slotBudgetOracleIn] || !nu.ok[slotBudgetOracleOut] {
		t.Fatalf("0.20: oracle first=%v last=%v, want both run", nu.ok[slotBudgetOracleIn], nu.ok[slotBudgetOracleOut])
	}
	t.Logf("capped calls ~%d RC each, %d RC in all at 0.19; at 0.20 %d ran into the cap (%d RC) and %d were refused",
		old.rc[slotBudgetTxId(0)], total, slotBudgetUsers-refused, used, refused)
}
