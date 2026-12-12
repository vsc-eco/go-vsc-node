package wasm_e2e

import (
	"fmt"
	"testing"

	"vsc-node/modules/common/params"
)

// EPHEM-CALL-UNDERPRICED-1: an ephem_db call with a short key cost about 0.007
// RC, while it took as long as a db.get_object charged 2 RC, so a loop of them
// bought more node time per RC than plain instructions (techcoderx 12-01: a
// call that runs long on few RC is underpriced). From 0.20.0 every ephem_db
// call pays params.EPHEM_CALL_BASE_GAS on top of its per-byte cost; below 0.20.0
// the price is unchanged. Checked directly and through a nested call.
func TestEphemCallPricedFrom020(t *testing.T) {
	const calls = 20_000
	wantExtra := int64(calls * params.EPHEM_CALL_BASE_GAS / params.CYCLE_GAS_PER_RC)
	for _, op := range []string{"ephem", "ephemset", "ephemrm"} {
		for _, via := range []string{"direct", "nested"} {
			action, payload := "hostLoop", fmt.Sprintf("%q", fmt.Sprintf("%s,%d", op, calls))
			if via == "nested" {
				action, payload = "relayCall", fmt.Sprintf("%q", fmt.Sprintf("vscbudgetb,hostLoop,%s,%d", op, calls))
			}
			r19, _ := budgetCall(t, 19, action, payload, 1_000_000)
			r20, _ := budgetCall(t, 20, action, payload, 1_000_000)
			if !r19.Success || !r20.Success {
				t.Fatalf("%s %s: 0.19 success=%v err=%v, 0.20 success=%v err=%v", op, via, r19.Success, r19.Err, r20.Success, r20.Err)
			}
			if got := r20.RcUsed - r19.RcUsed; got != wantExtra {
				t.Errorf("%s %s: 0.20 charged %d RC more than 0.19 (%d vs %d), want %d (%d calls at the base price)",
					op, via, got, r20.RcUsed, r19.RcUsed, wantExtra, calls)
			}
			t.Logf("%s %s: 0.19 %d RC, 0.20 %d RC", op, via, r19.RcUsed, r20.RcUsed)
		}
	}
}
