package state_engine_test

import (
	"strings"
	"testing"

	"vsc-node/lib/test_utils"
	"vsc-node/modules/common/common_types"
	"vsc-node/modules/common/consensusversion"
	systemconfig "vsc-node/modules/common/system-config"
	ledger_db "vsc-node/modules/db/vsc/ledger"
	ledgerSystem "vsc-node/modules/ledger-system"
	stateEngine "vsc-node/modules/state-processing"
)

// NEW-GW-2 at admission (master row 11, 0.17.0): a withdrawal Hive could never
// pay is refused before the user is debited. Below the line it is accepted
// (and the gateway then settles it unpaid, the F04 gateway half).
type versionEngine struct {
	common_types.StateEngine
	v uint64
}

func (e versionEngine) ActiveConsensusVersion(uint64) consensusversion.Version {
	return consensusversion.Version{Consensus: e.v}
}
func (e versionEngine) SystemConfig() systemconfig.SystemConfig { return systemconfig.MocknetConfig() }

func TestWithdrawRefusesWhatHiveCannotPay(t *testing.T) {
	cases := []struct {
		name, to, memo string
		ok16, ok17     bool
	}{
		{"valid name", "alice", "x", true, true},
		{"valid name with prefix", "hive:abc.def-1", "x", true, true},
		{"2-char segment (Magi's regex admits it, Hive does not)", "ab.cde", "x", true, false},
		{"hyphen ends a segment (already refused by the regex)", "abc-.def", "x", false, false},
		{"memo at Hive's limit", "alice", strings.Repeat("m", 2047), true, true},
		{"memo over Hive's limit", "alice", strings.Repeat("m", 2048), true, false},
		{"memo not UTF-8", "alice", "\xff\xfe", true, false},
	}
	for _, v := range []uint64{16, 17} {
		for _, c := range cases {
			bal := &test_utils.MockBalanceDb{BalanceRecords: map[string][]ledger_db.BalanceRecord{}}
			ldb := &test_utils.MockLedgerDb{LedgerRecords: map[string][]ledger_db.LedgerRecord{
				"hive:alice": {{Id: "d1", Owner: "hive:alice", Amount: 100000, Asset: "hbd", Type: "deposit", BlockHeight: 1}},
			}}
			adb := &test_utils.MockActionsDb{Actions: map[string]ledger_db.ActionRecord{}}
			ls := ledgerSystem.New(bal, ldb, nil, adb, nil)
			sess := ls.NewEmptySession(&ledgerSystem.LedgerState{BalanceDb: bal, LedgerDb: ldb, ActionDb: adb}, 10)
			tx := stateEngine.TxVSCWithdraw{
				Self:   stateEngine.TxSelf{TxId: "w-" + c.name, BlockHeight: 10, RequiredAuths: []string{"hive:alice"}},
				NetId:  systemconfig.MocknetConfig().NetId(),
				From:   "hive:alice",
				To:     c.to,
				Amount: "1.000",
				Asset:  "hbd",
				Memo:   c.memo,
			}
			res := tx.ExecuteTx(versionEngine{v: v}, sess, nil, nil, "hive:alice")
			want := c.ok17
			if v == 16 {
				want = c.ok16
			}
			if res.Success != want {
				t.Errorf("consensus %d, %s (to=%q): success=%v want %v (%s)", v, c.name, c.to, res.Success, want, res.Ret)
			}
		}
	}
}
