package ledgerSystem_test

import (
	"errors"
	"testing"

	"vsc-node/lib/test_utils"
	ledger_db "vsc-node/modules/db/vsc/ledger"
	ledgerSystem "vsc-node/modules/ledger-system"
)

// DEPOSIT-NOFAILSTOP-1 (row 22, devnet-proven) A/B: the deposit's ledger write
// fails ONCE on node B. Fixed: B retries and holds the same balance as A.
// Unfixed: B reports the deposit credited but its ledger never holds it.
func TestFailStop_DepositTransientWrite(t *testing.T) {
	const user = "hive:alice"
	dep := ledgerSystem.Deposit{Id: "dep-ab-1", BlockHeight: 50, Amount: 100000, Asset: "hbd", From: "alice", Memo: "to=alice"}
	bal := func() *test_utils.MockBalanceDb {
		return &test_utils.MockBalanceDb{BalanceRecords: map[string][]ledger_db.BalanceRecord{user: {{Account: user, BlockHeight: 0}}}}
	}
	okDb := &test_utils.MockLedgerDb{LedgerRecords: map[string][]ledger_db.LedgerRecord{}}
	flaky := &test_utils.MockLedgerDb{LedgerRecords: map[string][]ledger_db.LedgerRecord{}, StoreErrs: []error{errors.New("transient mongo write error")}}
	balA, balB := bal(), bal()
	ledgerSystem.New(balA, okDb, nil, nil, nil).Deposit(dep)
	ledgerSystem.New(balB, flaky, nil, nil, nil).Deposit(dep)
	a := (&ledgerSystem.LedgerState{BalanceDb: balA, LedgerDb: okDb}).GetBalance(user, 100, "hbd")
	b := (&ledgerSystem.LedgerState{BalanceDb: balB, LedgerDb: flaky}).GetBalance(user, 100, "hbd")
	if a != 100000 || b != a {
		t.Fatalf("after one failed write: node A=%d, node B=%d (want both 100000)", a, b)
	}
}
