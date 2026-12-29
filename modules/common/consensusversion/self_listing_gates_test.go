package consensusversion

import "testing"

// The 0.21.0 rules start at 0.21.0 and nowhere earlier: mainnet runs 0.20.0, so
// a rule that answered true there would split upgraded nodes from the rest.
func TestSelfListingRulesStartAt021(t *testing.T) {
	for _, tc := range []struct {
		consensus uint64
		want      bool
	}{{0, false}, {19, false}, {20, false}, {21, true}, {22, true}} {
		v := Version{Consensus: tc.consensus}
		if got := ContractInfoActive(v); got != tc.want {
			t.Errorf("ContractInfoActive(0.%d.0) = %v, want %v", tc.consensus, got, tc.want)
		}
		if got := PoolBuildGateActive(v); got != tc.want {
			t.Errorf("PoolBuildGateActive(0.%d.0) = %v, want %v", tc.consensus, got, tc.want)
		}
		if got := ContractFeeToMagiDaoActive(v); got != tc.want {
			t.Errorf("ContractFeeToMagiDaoActive(0.%d.0) = %v, want %v", tc.consensus, got, tc.want)
		}
	}
}
