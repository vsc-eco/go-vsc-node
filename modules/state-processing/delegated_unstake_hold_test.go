package state_engine_test

import (
	"testing"

	"vsc-node/modules/db/vsc/elections"
	ledgerDb "vsc-node/modules/db/vsc/ledger"
	"vsc-node/modules/db/vsc/poaseats"
)

// SC-09 / DELEG-HOLD-1 A/B: a delegator's matured consensus_unstake from a node
// under the POA exit-halt. Delegated-era records carry Params {epoch, node} and
// no "from", and the release-time holds read only "from", so the payout was
// released however the node stood. From 0.17.0 the holds read the node.
func TestDelegatedUnstakeIsHeldOnItsNodeFrom017(t *testing.T) {
	for _, tc := range []struct {
		consensus uint64
		wantHeld  bool
	}{{16, false}, {17, true}} {
		env := newTestEnv()
		var el elections.ElectionResult
		el.Epoch = 1
		el.ProtocolVersion = tc.consensus
		env.ElectionDb.ElectionsByHeight = map[uint64]elections.ElectionResult{1: el}
		// The node holds a POA seat, seated, no exit recorded: exit-halted.
		env.PoaSeats.Seats["node1"] = poaseats.Seat{Account: "node1", AdmittedHeight: 1, LastSeatedHeight: 10}
		env.ActionsDb.Actions["cu-deleg"] = ledgerDb.ActionRecord{Id: "cu-deleg", Amount: 1000, Asset: "-", To: "hive:delegator",
			Type: "consensus_unstake", Status: "pending", BlockHeight: 50,
			Params: map[string]interface{}{"epoch": uint64(1), "node": "hive:node1"}}
		// A legacy record (has "from") is held either way: today's behaviour.
		env.ActionsDb.Actions["cu-legacy"] = ledgerDb.ActionRecord{Id: "cu-legacy", Amount: 1000, Asset: "hive", To: "hive:node1",
			Type: "consensus_unstake", Status: "pending", BlockHeight: 50,
			Params: map[string]interface{}{"epoch": uint64(1), "from": "hive:node1"}}
		// A delegator of a node with no seat is released either way.
		env.ActionsDb.Actions["cu-free"] = ledgerDb.ActionRecord{Id: "cu-free", Amount: 700, Asset: "-", To: "hive:other",
			Type: "consensus_unstake", Status: "pending", BlockHeight: 50,
			Params: map[string]interface{}{"epoch": uint64(1), "node": "hive:node2"}}

		env.SE.UpdateBalances(1, 1000)

		held := env.ActionsDb.Actions["cu-deleg"].Status == "pending"
		paid := env.SE.LedgerState.GetBalance("hive:delegator", 1000, "hive")
		if held != tc.wantHeld {
			t.Fatalf("0.%d: delegated unstake from an exit-halted node held=%v (status %q, delegator hive %d), want held=%v",
				tc.consensus, held, env.ActionsDb.Actions["cu-deleg"].Status, paid, tc.wantHeld)
		}
		if tc.wantHeld && paid != 0 {
			t.Fatalf("0.%d: held, but the delegator was credited %d", tc.consensus, paid)
		}
		if st := env.ActionsDb.Actions["cu-legacy"].Status; st != "pending" {
			t.Fatalf("0.%d: the legacy self-unstake of an exit-halted node was released (%q)", tc.consensus, st)
		}
		if st := env.ActionsDb.Actions["cu-free"].Status; st != "complete" {
			t.Fatalf("0.%d: a delegated unstake from an unseated node was not released (%q)", tc.consensus, st)
		}
	}
}
