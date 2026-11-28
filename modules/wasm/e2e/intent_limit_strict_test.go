package wasm_e2e

import "testing"

// INTENT-LIMIT-SCALE-1 (row 19) / INTENT-LIMIT-OVERFLOW-UNLIMITED-1 (row 63):
// real chain path (ProcessBlock -> ExecuteBatch -> drawHbd -> PullBalance).
func TestIntentLimitsStrictFrom017(t *testing.T) {
	type row struct {
		name, limit, draw string
		ok16, ok17        bool
	}
	rows := []row{
		{"control: 10.000 HBD allows 5 HBD", "10.000", "5000", true, true},
		{"control: 10.000 HBD refuses 50 HBD", "10.000", "50000", false, false},
		{"scale: user reads 10.0000 as 10 HBD, contract draws 50 HBD", "10.0000", "50000", true, false},
		{"overflow: an int64-overflowing limit was UNLIMITED", "99999999999999999999.000", "1000", true, false},
	}
	for _, c := range []uint64{16, 17} {
		for _, r := range rows {
			o := runIntentAuth(t, c, r.limit, r.draw, []interface{}{"alice"}, []interface{}{}, "")
			want := r.ok16
			if c >= 17 {
				want = r.ok17
			}
			t.Logf("INTENT | consensus=%d | %s | ok=%v", c, r.name, o.ok)
			if !o.ran {
				t.Fatalf("%s: tx did not run", r.name)
			}
			if o.ok != want {
				t.Errorf("consensus %d, %s: ok=%v want %v", c, r.name, o.ok, want)
			}
		}
	}
}
