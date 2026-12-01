package wasm_e2e

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestHostCallPricingProbe (opt-in, MAGI_PRICING_PROBE=1, timing-based so not
// in CI) checks that no host call buys more node time per RC than plain
// instructions do (techcoderx 12-01: a call that runs long on few RC is
// underpriced and gets a higher price). Each op loops one host call at 0.19.0
// until the RC limit or the compute budget stops it (MAGI_PRICING_N=count runs
// a fixed number instead); the best of 3 runs is compared with spin, a loop of
// instructions only. It found EPHEM-CALL-UNDERPRICED-1. Run it after any host
// call is added or repriced, on an otherwise idle machine.
//
// MAGI_PRICING_RC sets the RC limit (default 2,000); MAGI_PRICING_OPS limits the
// ops; MAGI_PRICING_ONCE=1 runs each once.
func TestHostCallPricingProbe(t *testing.T) {
	if os.Getenv("MAGI_PRICING_PROBE") == "" {
		t.Skip("set MAGI_PRICING_PROBE=1")
	}
	rcLimit := uint64(2_000)
	if v, err := strconv.ParseUint(os.Getenv("MAGI_PRICING_RC"), 10, 64); err == nil && v > 0 {
		rcLimit = v
	}
	ops := []string{"spin", "get", "getmiss", "set", "setnew", "del", "log", "env", "bal", "ephem", "ephemset", "ephemrm", "xget", "tssget"}
	if v := os.Getenv("MAGI_PRICING_OPS"); v != "" {
		ops = append([]string{"spin"}, strings.Split(v, ",")...)
	}
	runs := 3
	if os.Getenv("MAGI_PRICING_ONCE") != "" {
		runs = 1
	}
	count := os.Getenv("MAGI_PRICING_N")
	if count == "" {
		count = "0"
	}
	perRc := map[string]float64{}
	for _, op := range ops {
		if _, done := perRc[op]; done {
			continue
		}
		action, payload := "hostLoop", fmt.Sprintf("%q", op+","+count)
		if op == "spin" {
			action, payload = "spin", fmt.Sprintf("%q", count)
		}
		var best time.Duration
		var rc int64
		outcome := ""
		for r := 0; r < runs; r++ {
			res, d := budgetCall(t, 19, action, payload, rcLimit)
			if r == 0 || d < best {
				best = d
			}
			rc = res.RcUsed
			outcome = fmt.Sprint(res.Success)
			if res.Err != nil {
				outcome += " " + string(*res.Err)
			}
		}
		perRc[op] = float64(best.Microseconds()) / float64(rc)
		t.Logf("PRICING %-8s rc=%8d  time=%8.1f ms  %7.1f us/RC  %s", op, rc, float64(best.Microseconds())/1000, perRc[op], outcome)
	}
	for op, v := range perRc {
		if op != "spin" && v > 1.25*perRc["spin"] {
			t.Errorf("%s: %.1f us of node time per RC, over 1.25x plain instructions (%.1f): underpriced", op, v, perRc["spin"])
		}
	}
}
