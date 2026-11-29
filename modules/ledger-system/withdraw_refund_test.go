package ledgerSystem_test

import (
	"errors"
	"testing"

	"vsc-node/lib/test_utils"
	ledger_db "vsc-node/modules/db/vsc/ledger"
	ledgerSystem "vsc-node/modules/ledger-system"
)

// Row 11 / #329 C (0.17.0, WithdrawRefundActive): a withdrawal the gateway's
// header lists under refunded_ops is credited back to its sender and leaves the
// queue as "refunded". Below the line the list is ignored.

func refundFixture() (*test_utils.MockLedgerDb, *test_utils.MockActionsDb, ledgerSystem.LedgerSystem) {
	ledger := &test_utils.MockLedgerDb{LedgerRecords: map[string][]ledger_db.LedgerRecord{
		// The withdrawal's own debit, as IngestOplog writes it.
		"hive:alice": {{Id: "wd-1#in", Owner: "hive:alice", Amount: -1500, Asset: "hbd", Type: "withdraw", BlockHeight: 40}},
	}}
	actions := &test_utils.MockActionsDb{Actions: map[string]ledger_db.ActionRecord{
		"wd-1":  {Id: "wd-1", Type: "withdraw", Status: "pending", Amount: 1500, Asset: "hbd", To: "hive:nonexistzz123", BlockHeight: 40},
		"wd-ok": {Id: "wd-ok", Type: "withdraw", Status: "pending", Amount: 700, Asset: "hbd", To: "hive:bob", BlockHeight: 40},
	}}
	ls := ledgerSystem.New(&test_utils.MockBalanceDb{BalanceRecords: map[string][]ledger_db.BalanceRecord{}}, ledger, nil, actions, nil)
	return ledger, actions, ls
}

func refundRows(ledger *test_utils.MockLedgerDb, owner string) []ledger_db.LedgerRecord {
	out := []ledger_db.LedgerRecord{}
	for _, r := range ledger.LedgerRecords[owner] {
		if r.Type == ledgerSystem.LedgerTypeWithdrawRefund {
			out = append(out, r)
		}
	}
	return out
}

func TestWithdrawRefund_CreditsTheSenderBack(t *testing.T) {
	// A: before 0.17 the refund list is ignored (the action stays pending, no credit).
	ledger, actions, ls := refundFixture()
	ls.IndexActions(ledgerSystem.ActionUpdate{Ops: []string{"wd-ok"}, RefundedOps: []string{"wd-1"}},
		ledgerSystem.ExtraInfo{BlockHeight: 100, ActionId: "rep-1", ReplayGuard: true, WithdrawRefund: false})
	if n := len(refundRows(ledger, "hive:alice")); n != 0 || actions.Actions["wd-1"].Status != "pending" {
		t.Fatalf("0.16: %d refund rows, status %q; below 0.17 nothing may change", n, actions.Actions["wd-1"].Status)
	}

	// B: at 0.17 the sender gets the full amount back, the action is refunded,
	// the paid one in the same header is completed as before.
	ledger, actions, ls = refundFixture()
	ls.IndexActions(ledgerSystem.ActionUpdate{Ops: []string{"wd-ok"}, RefundedOps: []string{"wd-1"}},
		ledgerSystem.ExtraInfo{BlockHeight: 100, ActionId: "rep-1", ReplayGuard: true, WithdrawRefund: true})
	rows := refundRows(ledger, "hive:alice")
	if len(rows) != 1 || rows[0].Amount != 1500 || rows[0].Asset != "hbd" || rows[0].Id != "wd-1#refund" || rows[0].BlockHeight != 101 {
		t.Fatalf("refund rows %+v, want one wd-1#refund +1500 hbd at 101", rows)
	}
	if st := actions.Actions["wd-1"].Status; st != "refunded" {
		t.Fatalf("refunded withdrawal status %q, want refunded", st)
	}
	if st := actions.Actions["wd-ok"].Status; st != "complete" {
		t.Fatalf("paid withdrawal status %q, want complete", st)
	}
	// The sender's balance nets to zero: -1500 debit, +1500 refund.
	net := int64(0)
	for _, r := range ledger.LedgerRecords["hive:alice"] {
		net += r.Amount
	}
	if net != 0 {
		t.Fatalf("alice nets %d after the refund, want 0", net)
	}

	// Replay of the same header: nothing changes (no second credit).
	ls.IndexActions(ledgerSystem.ActionUpdate{Ops: []string{"wd-ok"}, RefundedOps: []string{"wd-1"}},
		ledgerSystem.ExtraInfo{BlockHeight: 160, ActionId: "rep-2", ReplayGuard: true, WithdrawRefund: true})
	if n := len(refundRows(ledger, "hive:alice")); n != 1 {
		t.Fatalf("a replayed header credited again: %d refund rows", n)
	}
}

// A header that lists one id both as paid and as refunded never refunds it;
// a non-withdraw or a non-pending action is never refunded.
func TestWithdrawRefund_NeverBothPaidAndRefunded(t *testing.T) {
	ledger, actions, ls := refundFixture()
	actions.Actions["stk"] = ledger_db.ActionRecord{Id: "stk", Type: "stake", Status: "pending", Amount: 10, Asset: "hbd", To: "hive:alice"}
	actions.Actions["done"] = ledger_db.ActionRecord{Id: "done", Type: "withdraw", Status: "complete", Amount: 10, Asset: "hbd", To: "hive:alice"}
	ledger.LedgerRecords["hive:alice"] = append(ledger.LedgerRecords["hive:alice"], ledger_db.LedgerRecord{Id: "done#in", Owner: "hive:alice", Amount: -10, Asset: "hbd", Type: "withdraw"})
	ls.IndexActions(ledgerSystem.ActionUpdate{Ops: []string{"wd-1"}, RefundedOps: []string{"wd-1", "stk", "done"}},
		ledgerSystem.ExtraInfo{BlockHeight: 100, ActionId: "rep-1", ReplayGuard: true, WithdrawRefund: true})
	if n := len(refundRows(ledger, "hive:alice")); n != 0 {
		t.Fatalf("%d refund rows; paid-and-refunded, stake and completed actions must not be refunded", n)
	}
	if actions.Actions["wd-1"].Status != "complete" || actions.Actions["done"].Status != "complete" || actions.Actions["stk"].Status == "refunded" {
		t.Fatalf("statuses %q %q %q", actions.Actions["wd-1"].Status, actions.Actions["done"].Status, actions.Actions["stk"].Status)
	}
}

// Crash between the credit and the status: the re-drive sets the status and
// does not credit twice. A failed status write is retried (fail-stop), not dropped.
func TestWithdrawRefund_CrashWindowAndFailStop(t *testing.T) {
	ledger, actions, ls := refundFixture()
	ledger.LedgerRecords["hive:alice"] = append(ledger.LedgerRecords["hive:alice"],
		ledger_db.LedgerRecord{Id: "wd-1#refund", Owner: "hive:alice", Amount: 1500, Asset: "hbd", Type: ledgerSystem.LedgerTypeWithdrawRefund, BlockHeight: 101})
	actions.RefundErrs = []error{errors.New("transient update failure")}
	ls.IndexActions(ledgerSystem.ActionUpdate{RefundedOps: []string{"wd-1"}},
		ledgerSystem.ExtraInfo{BlockHeight: 160, ActionId: "rep-3", ReplayGuard: true, WithdrawRefund: true})
	if n := len(refundRows(ledger, "hive:alice")); n != 1 {
		t.Fatalf("re-drive credited again: %d refund rows", n)
	}
	if st := actions.Actions["wd-1"].Status; st != "refunded" {
		t.Fatalf("status %q after a failed-then-retried write, want refunded", st)
	}
}
