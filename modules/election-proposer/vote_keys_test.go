package election_proposer

import (
	"testing"

	"vsc-node/lib/test_utils"
	"vsc-node/modules/common/consensusversion"
	"vsc-node/modules/db/vsc/witnesses"
)

// An election lists the members' secp256k1 keys once the committee that signs it
// was elected under 0.22.0. Before that every node must build today's election,
// byte for byte, or the two versions could not sign the same one.
func TestElectionListsVoteKeysFrom0_22(t *testing.T) {
	var today string
	for _, c := range []struct {
		electing consensusversion.Version
		listed   bool
	}{{consensusversion.V0_20_0, false}, {consensusversion.V0_21_0, false}, {consensusversion.V0_22_0, true}} {
		seats := test_utils.NewMockPoaSeatsDb()
		var list []witnesses.Witness
		stakes := map[string]int64{}
		for i, a := range []string{"alice", "bob", "carol", "dave"} {
			seats.Seed(a, "ubo-"+a, 10)
			w := poaWitness(t, a, byte(0x11*(i+1)))
			w.ProtocolVersion = 22
			list, stakes[a] = append(list, w), 100
		}
		ep, _ := poaHarness(t, seats, stakes)
		header, data, err := ep.GenerateFullElection(list, 0, c.electing, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(data.Members) != 4 {
			t.Fatalf("%d members", len(data.Members))
		}
		for _, m := range data.Members {
			want := ""
			for _, w := range list {
				if w.Account == m.Account && c.listed {
					want = w.GatewayKey
				}
			}
			if m.GatewayKey != want {
				t.Errorf("elected by %s: %s lists %q, want %q", c.electing.Format(), m.Account, m.GatewayKey, want)
			}
		}
		t.Logf("RESULT elected by %s: keys listed=%v, data %s", c.electing.Format(), data.Members[0].GatewayKey != "", header.Data)
		if c.electing == consensusversion.V0_21_0 {
			today = header.Data
		}
		if c.listed && header.Data == today {
			t.Error("the keys are not covered by the election's CID")
		}
	}
}
