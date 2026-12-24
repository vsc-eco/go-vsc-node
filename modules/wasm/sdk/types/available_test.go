package sdk_types

import (
	"slices"
	"testing"
)

// Below 0.21.0 exactly one host function is missing from the VM.
func TestAvailableLeavesOutOnlyContractInfo(t *testing.T) {
	names := func(ts []SdkType) []string {
		out := make([]string, 0, len(ts))
		for _, x := range ts {
			out = append(out, x.Name)
		}
		slices.Sort(out)
		return out
	}
	all, below := names(Available(true)), names(Available(false))
	if !slices.Contains(all, ContractInfoFunc) || slices.Contains(below, ContractInfoFunc) {
		t.Fatalf("%s: present from 0.21.0 %v, present below %v", ContractInfoFunc,
			slices.Contains(all, ContractInfoFunc), slices.Contains(below, ContractInfoFunc))
	}
	if want := slices.DeleteFunc(slices.Clone(all), func(n string) bool { return n == ContractInfoFunc }); !slices.Equal(want, below) {
		t.Fatalf("below 0.21.0 %v, want everything else %v", below, want)
	}
}
