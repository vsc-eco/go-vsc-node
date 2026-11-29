package wasm_e2e

// NEW-GW-3 POSTING-AUTH-DRAW regression (master row 3, CRITICAL). A Hive tx
// with required_auths [mallory] + required_posting_auths [alice] and caller
// hive:alice must not move ALICE's balance: from consensus 0.17.0 PullBalance
// requires the debited account itself in required_auths. Real path:
// ProcessBlock (L1 vsc.call) -> next slot ExecuteBatch -> TxVscCallContract ->
// contract drawHbd -> PullBalance. Below 0.17.0 the old outcome is kept (a
// reindex of settled history must re-execute identically), so the 0.16 rows
// pin today's behaviour and the 0.17 rows pin the fix.

import (
	"fmt"
	"testing"

	"vsc-node/lib/test_utils"
	systemconfig "vsc-node/modules/common/system-config"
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

const pullTestContract = "vsccomboa"

type intentScaleObs struct {
	ran, ok          bool
	aliceBefore      int64
	aliceAfter       int64
	contractAfter    int64
	ret              string
	moved            []string
	ledgerIds        int
}


// runIntentAuth: same chain, but the unit vsc.call carries the given required_auths /
// required_posting_auths and an explicit caller (empty = default derivation).
func runIntentAuth(t *testing.T, consensus uint64, limit string, drawBase string, active []interface{}, posting []interface{}, caller string) intentScaleObs {
	t.Helper()
	ct := newPriceChain(t)
	code := compiledContract(t)
	ct.RegisterContract(pullTestContract, "hive:owner", code)
	sconf := systemconfig.MocknetConfig()
	txDb := &test_utils.MockTxDb{Records: make(map[string]transactions.TransactionRecord)}
	electionDb := &test_utils.MockElectionDb{
		Elections:         make(map[uint64]*elections.ElectionResult),
		ElectionsByHeight: map[uint64]elections.ElectionResult{1: electionAt(consensus)},
	}
	se := stateEngine.New(
		sconf, ct.DataLayer,
		&test_utils.MockWitnessDb{ByAccount: make(map[string]*witnesses.Witness), ByPeerId: make(map[string][]witnesses.Witness)},
		electionDb, ct.ContractDb, ct.ContractStateDb,
		txDb,
		&test_utils.MockLedgerDb{LedgerRecords: make(map[string][]ledgerDb.LedgerRecord)},
		&test_utils.MockBalanceDb{BalanceRecords: map[string][]ledgerDb.BalanceRecord{}},
		nil,
		&test_utils.MockInterestClaimsDb{},
		&test_utils.MockVscBlocksDb{Blocks: make([]vscBlocks.VscHeaderRecord, 0)},
		&test_utils.MockActionsDb{Actions: make(map[string]ledgerDb.ActionRecord)},
		&test_utils.MockRcDb{Records: make(map[string][]rcDb.RcRecord)},
		&test_utils.MockNonceDb{Nonces: make(map[string]uint64)},
		ct.Tss.Keys, ct.Tss.Commitments, ct.Tss.Requests,
		nil, test_utils.NewMockPoaSeatsDb(), nil, nil, nil, nil,
	)
	net := sconf.NetId()
	cj := func(id, js string) hivego.Operation {
		return hivego.Operation{Type: "custom_json", Value: map[string]interface{}{
			"id": id, "json": js,
			"required_auths": []interface{}{"alice"}, "required_posting_auths": []interface{}{},
		}}
	}
	dep := func(nai, amt string) hivego.Operation {
		return hivego.Operation{Type: "transfer", Value: map[string]interface{}{
			"from": "alice", "to": "vsc.gateway", "memo": "",
			"amount": map[string]interface{}{"amount": amt, "precision": 3, "nai": nai},
		}}
	}
	unitOp := func(net, drawBase, limit string, active, posting []interface{}, caller string) hivego.Operation {
		callerField := ""
		if caller != "" {
			callerField = fmt.Sprintf(`,"caller":%q`, caller)
		}
		return hivego.Operation{Type: "custom_json", Value: map[string]interface{}{
			"id":                     "vsc.call",
			"json":                   fmt.Sprintf(`{"net_id":%q,"contract_id":%q,"action":"drawHbd","payload":%q,"rc_limit":20000,"intents":[{"type":"transfer.allow","args":{"token":"hbd","limit":%q}}]%s}`, net, pullTestContract, drawBase, limit, callerField),
			"required_auths":         active,
			"required_posting_auths": posting,
		}}
	}
	_ = cj
	// slot 1: alice deposits 1,000 HBD
	se.ProcessBlock(hive_blocks.HiveBlock{
		BlockNumber: 101, BlockID: "0000006500000000000000000000000000000000", Timestamp: "2026-11-18T00:00:00",
		Transactions: []hive_blocks.Tx{
			{Index: 0, TransactionID: "intentscale0deposit", Operations: []hivego.Operation{dep("@@000000013", "1000000")}},
		},
	})
	se.ProcessBlock(hive_blocks.HiveBlock{BlockNumber: 110, BlockID: "0000006e00000000000000000000000000000000", Timestamp: "2026-11-18T00:00:27"})
	var o intentScaleObs
	o.aliceBefore = se.LedgerState.GetBalance("hive:alice", 110, "hbd")
	// slot 2: alice calls the contract with the intent under test; the contract draws drawBase base units
	txId := "intentscale1"
	se.ProcessBlock(hive_blocks.HiveBlock{
		BlockNumber: 111, BlockID: "0000006f00000000000000000000000000000000", Timestamp: "2026-11-18T00:00:30",
		Transactions: []hive_blocks.Tx{{Index: 0, TransactionID: txId, Operations: []hivego.Operation{
			unitOp(net, drawBase, limit, active, posting, caller),
		}}},
	})
	se.ProcessBlock(hive_blocks.HiveBlock{BlockNumber: 120, BlockID: "0000007800000000000000000000000000000000", Timestamp: "2026-11-18T00:00:57"})
	out, ran := se.TxOutput[txId]
	o.ran, o.ok = ran, out.Ok
	o.ledgerIds = len(out.LedgerIds)
	for _, e := range se.LedgerState.Oplog {
		if len(e.Id) >= len(txId) && e.Id[:len(txId)] == txId {
			o.moved = append(o.moved, fmt.Sprintf("%s %s->%s %d %s", e.Type, e.From, e.To, e.Amount, e.Asset))
		}
	}
	o.aliceAfter = se.LedgerState.GetBalance("hive:alice", 120, "hbd")
	o.contractAfter = se.LedgerState.GetBalance("contract:"+pullTestContract, 120, "hbd")
	for _, rs := range se.ContractResults {
		for _, r := range rs {
			if r.TxId == txId || len(r.TxId) > len(txId) && r.TxId[:len(txId)] == txId {
				o.ret = r.Ret
			}
		}
	}
	return o
}


func TestPostingAuthCannotPullFunds(t *testing.T) {
	type row struct {
		name            string
		active, posting []interface{}
		caller          string
		wantOk16        bool // 0.16.0: today's outcome, kept for history
		wantOk17        bool // 0.17.0: the fix
	}
	rows := []row{
		{"control: alice active, caller default", []interface{}{"alice"}, []interface{}{}, "", true, true},
		{"control: alice posting only, caller hive:alice", []interface{}{}, []interface{}{"alice"}, "hive:alice", false, false},
		{"attack: mallory active + alice posting, caller hive:alice", []interface{}{"mallory"}, []interface{}{"alice"}, "hive:alice", true, false},
		{"co-sign: alice active + mallory active, caller hive:alice", []interface{}{"mallory", "alice"}, []interface{}{}, "hive:alice", true, true},
		{"payer: mallory active + alice active, caller default (mallory pays RC, mallory pulled)", []interface{}{"mallory", "alice"}, []interface{}{}, "", false, false},
	}
	for _, consensus := range []uint64{16, 17} {
		for _, r := range rows {
			o := runIntentAuth(t, consensus, "100.000", "100000", r.active, r.posting, r.caller)
			want := r.wantOk16
			if consensus >= 17 {
				want = r.wantOk17
			}
			t.Logf("POSTINGPULL | consensus=%d | %s | ran=%v ok=%v | oplog=%v", consensus, r.name, o.ran, o.ok, o.moved)
			if !o.ran {
				t.Fatalf("%s: tx did not run (harness problem)", r.name)
			}
			if o.ok != want {
				t.Errorf("consensus %d, %s: ok=%v, want %v (oplog %v)", consensus, r.name, o.ok, want, o.moved)
			}
		}
	}
}
