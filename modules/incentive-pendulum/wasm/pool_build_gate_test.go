package pendulumwasm

import (
	"strings"
	"testing"

	wasm_context "vsc-node/modules/wasm/context"
)

// The swap gate: a pool is let in by its id, or by the build it runs.
func TestPoolBuildGate(t *testing.T) {
	good := wasm_context.ContractBuild{Runtime: "go", Code: "bafkPool"}
	cfg := DefaultConfig()
	cfg.PoolBuildsAt = func(h uint64) []wasm_context.ContractBuild {
		if h < 100 {
			return nil
		}
		return []wasm_context.ContractBuild{good}
	}
	a := New(&stubGeometry{out: balancedGeometry()}, func(uint64) []string { return []string{"vsc1Listed"} }, nil, cfg)

	for _, tc := range []struct {
		name    string
		id      string
		running wasm_context.ContractBuild
		height  uint64
		want    bool
	}{
		{"listed by id, build unknown", "vsc1Listed", wasm_context.ContractBuild{}, 100, true},
		{"unlisted, approved build", "vsc1New", good, 100, true},
		{"unlisted, approved build before its height", "vsc1New", good, 99, false},
		{"unlisted, no build handed over (below 0.21.0)", "vsc1New", wasm_context.ContractBuild{}, 100, false},
		{"unlisted, other code", "vsc1New", wasm_context.ContractBuild{Runtime: "go", Code: "bafkOther"}, 100, false},
		{"unlisted, approved code under another runtime", "vsc1New", wasm_context.ContractBuild{Runtime: "assembly-script", Code: "bafkPool"}, 100, false},
		{"unlisted, code only", "vsc1New", wasm_context.ContractBuild{Code: "bafkPool"}, 100, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := a.MayApplySwapFees(tc.id, tc.running, tc.height); got != tc.want {
				t.Fatalf("MayApplySwapFees = %v, want %v", got, tc.want)
			}
			// The call itself obeys the same answer, and a refused one moves no HBD.
			args, rec := defaultArgs("hive", "hbd"), &recordingAccrual{}
			args.Running = tc.running
			res := a.ApplySwapFees(tc.id, "tx", tc.height, args, rec.fn)
			if res.IsOk() != tc.want {
				t.Fatalf("ApplySwapFees ok = %v, want %v", res.IsOk(), tc.want)
			}
			if !tc.want && (!strings.Contains(res.UnwrapErr().Error(), "contract not whitelisted") || len(rec.calls) != 0) {
				t.Fatalf("refused with %v after %d accruals, want \"contract not whitelisted\" and none", res.UnwrapErr(), len(rec.calls))
			}
		})
	}

	// An approved build pays exactly what a listed pool pays.
	args := defaultArgs("hive", "hbd")
	listed := a.ApplySwapFees("vsc1Listed", "tx", 100, args, (&recordingAccrual{}).fn).Unwrap()
	args.Running = good
	if byBuild := a.ApplySwapFees("vsc1New", "tx", 100, args, (&recordingAccrual{}).fn).Unwrap(); byBuild != listed {
		t.Fatalf("by build %+v, listed %+v: the gate changed the fee", byBuild, listed)
	}

	// No build list configured: only ids open the gate.
	if New(&stubGeometry{}, func(uint64) []string { return nil }, nil, DefaultConfig()).MayApplySwapFees("vsc1New", good, 100) {
		t.Fatal("an applier without a build list let a build in")
	}
}
