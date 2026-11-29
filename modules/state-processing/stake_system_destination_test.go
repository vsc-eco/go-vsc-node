package state_engine_test

import (
	"testing"

	"vsc-node/lib/test_utils"
	systemconfig "vsc-node/modules/common/system-config"
	ledger_db "vsc-node/modules/db/vsc/ledger"
	ledgerSystem "vsc-node/modules/ledger-system"
	stateEngine "vsc-node/modules/state-processing"
)

// FR-SYNC-SKEW-1 (master row 20, 0.17.0): vsc.stake_hbd / vsc.unstake_hbd
// refuse a system: destination (a 0.001 HBD stake to system:fr_balance kept
// the gateway's reserve rebalance suppressed). Below the line, unchanged.
func TestStakeRefusesSystemDestination(t *testing.T) {
	cases := []struct {
		name, kind, to string
		ok16, ok17     bool
	}{
		{"stake to self", "stake", "hive:alice", true, true},
		{"stake to another user", "stake", "hive:bob", true, true},
		{"stake to system:fr_balance", "stake", "system:fr_balance", true, false},
		{"unstake to self", "unstake", "hive:alice", true, true},
		{"unstake to system:fr_balance", "unstake", "system:fr_balance", true, false},
	}
	for _, v := range []uint64{16, 17} {
		for _, c := range cases {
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
			self := stateEngine.TxSelf{TxId: "s-" + c.name, BlockHeight: 10, RequiredAuths: []string{"hive:alice"}}
			var res stateEngine.TxResult
			if c.kind == "stake" {
				tx := stateEngine.TxStakeHbd{Self: self, NetId: systemconfig.MocknetConfig().NetId(), From: "hive:alice", To: c.to, Amount: "1.000", Asset: "hbd"}
				res = tx.ExecuteTx(versionEngine{v: v}, sess, nil, nil, "hive:alice")
			} else {
				tx := stateEngine.TxUnstakeHbd{Self: self, NetId: systemconfig.MocknetConfig().NetId(), From: "hive:alice", To: c.to, Amount: "1.000", Asset: "hbd"}
				res = tx.ExecuteTx(versionEngine{v: v}, sess, nil, nil, "hive:alice")
			}
			want := c.ok17
			if v == 16 {
				want = c.ok16
			}
			if res.Success != want {
				t.Errorf("consensus %d, %s: success=%v want %v (%s)", v, c.name, res.Success, want, res.Ret)
			}
		}
	}
}
