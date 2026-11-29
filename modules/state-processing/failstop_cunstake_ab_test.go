package state_engine_test

import (
	"errors"
	"testing"

	"vsc-node/modules/db/vsc/elections"
	ledgerDb "vsc-node/modules/db/vsc/ledger"
)

// CONSENSUS-UNSTAKE-RETRY-REDATE-1 (row 26) A/B: the release write lands one
// row and fails on the second. Fixed: retried in place, both rows dated end1,
// both actions complete, each account holds exactly 1000 at every later
// height. Unfixed: the retry on the next pass re-dates the rows to end2.
func TestFailStop_ConsensusUnstakePartialWriteNoRedate(t *testing.T) {
	env := newTestEnv()
	var el elections.ElectionResult
	el.Epoch = 1
	env.ElectionDb.ElectionsByHeight = map[uint64]elections.ElectionResult{1: el}
	for _, u := range []string{"u1", "u2"} {
		env.ActionsDb.Actions["cu-"+u] = ledgerDb.ActionRecord{Id: "cu-" + u, Amount: 1000, Asset: "hive", To: "hive:" + u,
			Type: "consensus_unstake", Status: "pending", BlockHeight: 50, Params: map[string]interface{}{"epoch": uint64(1)}}
	}
	end1 := uint64(1000)
	end2 := end1 + 10
	env.LedgerDb.StoreErrs = []error{nil, errors.New("transient mongo error")}
	env.SE.UpdateBalances(1, end1)
	for _, u := range []string{"hive:u1", "hive:u2"} {
		rows := env.LedgerDb.LedgerRecords[u]
		if len(rows) != 1 || rows[0].BlockHeight != end1 {
			t.Fatalf("%s after the partial write: rows %+v, want one row dated %d", u, rows, end1)
		}
	}
	for _, id := range []string{"cu-u1", "cu-u2"} {
		if st := env.ActionsDb.Actions[id].Status; st != "complete" {
			t.Fatalf("%s status %q after the release, want complete", id, st)
		}
	}
	env.SE.UpdateBalances(1, end2)
	for _, u := range []string{"hive:u1", "hive:u2"} {
		for _, h := range []uint64{end1, end2, end2 + 50} {
			if got := env.SE.LedgerState.GetBalance(u, h, "hive"); got != 1000 {
				t.Fatalf("%s balance @%d = %d, want 1000 (owed exactly once)", u, h, got)
			}
		}
	}
}
