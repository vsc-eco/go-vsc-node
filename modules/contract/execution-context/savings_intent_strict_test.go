package contract_execution_context_test

import (
	"testing"

	"vsc-node/lib/test_utils"
	contract_execution_context "vsc-node/modules/contract/execution-context"
	contracts "vsc-node/modules/db/vsc/contracts"
	ledger_db "vsc-node/modules/db/vsc/ledger"
	ledgerSystem "vsc-node/modules/ledger-system"
)

// SAVINGS-INTENT-LIMIT-SCALE-1 (R1b H21, consensus 0.20.0): 0.17.0 gave
// transfer.allow limits a strict parse for hive and hbd only. hbd_savings is
// pullable too, and kept the old parse: "10.0000" allowed 100, decimals=6
// allowed 1000x, an overflowing limit allowed everything. From 0.20.0 (the A
// arm is 0.18: strict for hive/hbd only) hbd_savings is read the same way.
func TestSavingsIntentLimitIsStrictFrom020(t *testing.T) {
	type row struct {
		name, token, limit, decimals string
		draw                         int64
		pulledAt018                  bool // the old parse lets the draw through
	}
	rows := []row{
		{"hbd 10.0000 refuses 50", "hbd", "10.0000", "", 50000, false},
		{"hbd decimals=6 refuses 50", "hbd", "10", "6", 50000, false},
		{"hbd_savings 10.000 refuses 50", "hbd_savings", "10.000", "", 50000, false},
		{"hbd_savings 10.0000 (read as 100)", "hbd_savings", "10.0000", "", 50000, true},
		{"hbd_savings decimals=6 (1000x)", "hbd_savings", "10", "6", 50000, true},
		{"hbd_savings overflowing limit (unlimited)", "hbd_savings", "99999999999999999999.000", "", 90000, true},
	}
	for _, at019 := range []bool{false, true} {
		for _, r := range rows {
			bal := &test_utils.MockBalanceDb{BalanceRecords: map[string][]ledger_db.BalanceRecord{}}
			ldb := &test_utils.MockLedgerDb{LedgerRecords: map[string][]ledger_db.LedgerRecord{
				"hive:alice": {
					{Id: "d1", Owner: "hive:alice", Amount: 100000, Asset: "hbd", Type: "deposit", BlockHeight: 1},
					{Id: "d2", Owner: "hive:alice", Amount: 100000, Asset: "hbd_savings", Type: "stake", BlockHeight: 1},
				},
			}}
			adb := &test_utils.MockActionsDb{Actions: map[string]ledger_db.ActionRecord{}}
			ls := ledgerSystem.New(bal, ldb, nil, adb, nil)
			sess := ls.NewEmptySession(&ledgerSystem.LedgerState{BalanceDb: bal, LedgerDb: ldb, ActionDb: adb}, 10)
			args := map[string]string{"token": r.token, "limit": r.limit}
			if r.decimals != "" {
				args["decimals"] = r.decimals
			}
			ctx := contract_execution_context.New(contract_execution_context.Environment{
				ContractId:    "vscdapp",
				BlockHeight:   10,
				TxId:          "tx-" + r.name,
				RequiredAuths: []string{"hive:alice"},
				Caller:        "hive:alice",
				Sender:        "hive:alice",
				Intents:       []contracts.Intent{{Type: "transfer.allow", Args: args}},
			}, 20000, 0, 1_000_000, sess, nil, 0,
				contract_execution_context.WithStrictIntentLimits(true),
				contract_execution_context.WithPullRequiresCallerActive(true),
				contract_execution_context.WithStrictSavingsIntentLimits(at019))
			pulled := !ctx.PullBalance("", r.draw, r.token).IsErr()
			want := r.pulledAt018 && !at019
			if pulled != want {
				t.Errorf("0.%d, %s: pulled = %v, want %v", map[bool]int{false: 18, true: 19}[at019], r.name, pulled, want)
			}
		}
	}
}
