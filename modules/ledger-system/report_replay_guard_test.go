package ledgerSystem_test

import (
	"testing"

	"vsc-node/lib/test_utils"
	ledger_db "vsc-node/modules/db/vsc/ledger"
	ledgerSystem "vsc-node/modules/ledger-system"
)

// REPORT-REPLAY-DOUBLE-CREDIT-1 (master row 7, HIGH): a second vsc.actions
// report naming an already-complete stake re-wrote its `#out` credit with the
// NEW report's height. With the 0.17.0 guard the replay is ignored; without
// it (history before the line) the old behaviour is kept.
func TestReportReplayGuard(t *testing.T) {
	for _, guard := range []bool{false, true} {
		ledger := &test_utils.MockLedgerDb{LedgerRecords: map[string][]ledger_db.LedgerRecord{}}
		actions := &test_utils.MockActionsDb{Actions: map[string]ledger_db.ActionRecord{
			"stk-1": {Id: "stk-1", Type: "stake", Status: "pending", Amount: 25000, Asset: "hbd", To: "hive:carol", BlockHeight: 10},
		}}
		ls := ledgerSystem.New(&test_utils.MockBalanceDb{BalanceRecords: map[string][]ledger_db.BalanceRecord{}}, ledger, nil, actions, nil)
		report := ledgerSystem.ActionUpdate{Ops: []string{"stk-1"}}
		ls.IndexActions(report, ledgerSystem.ExtraInfo{BlockHeight: 100, ActionId: "rep-1", ReplayGuard: guard})
		ls.IndexActions(report, ledgerSystem.ExtraInfo{BlockHeight: 160, ActionId: "rep-2", ReplayGuard: guard})
		rows := ledger.LedgerRecords["hive:carol"]
		if len(rows) != 1 {
			t.Fatalf("guard=%v: %d credit rows, want 1 (upsert by id)", guard, len(rows))
		}
		want := uint64(101) // first report + 1
		if !guard {
			want = 161 // re-dated by the replay: the pre-0.17 behaviour history keeps
		}
		if rows[0].BlockHeight != want {
			t.Fatalf("guard=%v: credit row dated %d, want %d", guard, rows[0].BlockHeight, want)
		}
	}
}

// The crash-window re-drive (credit written, completion lost, the gateway
// reports the still-pending action again) completes it without touching the
// credit.
func TestReportReplayGuard_CrashWindowReDrive(t *testing.T) {
	ledger := &test_utils.MockLedgerDb{LedgerRecords: map[string][]ledger_db.LedgerRecord{
		"hive:carol": {{Id: "stk-2#out", Owner: "hive:carol", Amount: 25000, Asset: "hbd_savings", Type: "stake", BlockHeight: 101}},
	}}
	actions := &test_utils.MockActionsDb{Actions: map[string]ledger_db.ActionRecord{
		"stk-2": {Id: "stk-2", Type: "stake", Status: "pending", Amount: 25000, Asset: "hbd", To: "hive:carol", BlockHeight: 10},
	}}
	ls := ledgerSystem.New(&test_utils.MockBalanceDb{BalanceRecords: map[string][]ledger_db.BalanceRecord{}}, ledger, nil, actions, nil)
	ls.IndexActions(ledgerSystem.ActionUpdate{Ops: []string{"stk-2"}}, ledgerSystem.ExtraInfo{BlockHeight: 160, ActionId: "rep-3", ReplayGuard: true})
	if got := ledger.LedgerRecords["hive:carol"][0].BlockHeight; got != 101 {
		t.Fatalf("existing credit re-dated to %d, want it kept at 101", got)
	}
	if st := actions.Actions["stk-2"].Status; st != "complete" {
		t.Fatalf("status %q, want complete", st)
	}
}
