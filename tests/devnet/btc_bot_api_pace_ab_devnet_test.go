//go:build evm_devnet

package devnet

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// BOT-API-PACE-1 A/B: the old bot (BTC_BOT_BIN_A) against the fixed one
// (BTC_BOT_BIN_B), the REAL binary each time, on five real nodes, the BTC
// contract and a regtest bitcoind. The bot's Bitcoin API is the harness's
// Esplora with a counter and a 429 switch in front. Each arm runs:
//
//	N  a normal round (deposit + withdrawal), the flow must not change;
//	S  three payouts posted to Bitcoin and left unmined for 3 minutes: count
//	   how often the bot asks for their status;
//	L  the API answers 429 to everything for 4 minutes: count what the bot
//	   still sends;
//	R  the limit lifts: a normal round, and the three stuck payouts must all
//	   confirm and settle.
//
//	BTC_BOT_PACE_RUN=1 BTC_BOT_BIN_A=<before> BTC_BOT_BIN_B=<fixed> BTC_MAPPING_WASM_PATH=... \
//	  DEVNET_FLOOR_CONSENSUS=20 go test -tags evm_devnet -v -run TestBTCBotAPIPaceAB -timeout 170m ./tests/devnet/
func TestBTCBotAPIPaceAB(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	bins := map[string]string{"A": os.Getenv("BTC_BOT_BIN_A"), "B": os.Getenv("BTC_BOT_BIN_B")}
	if os.Getenv("BTC_BOT_PACE_RUN") == "" || bins["A"] == "" || bins["B"] == "" {
		t.Skip("set BTC_BOT_PACE_RUN=1, BTC_BOT_BIN_A and BTC_BOT_BIN_B")
	}
	requireDocker(t)
	wasm := os.Getenv("BTC_MAPPING_WASM_PATH")
	if _, err := os.Stat(wasm); wasm == "" || err != nil {
		t.Fatalf("BTC_MAPPING_WASM_PATH must point at the btc-mapping-contract regtest wasm: %q %v", wasm, err)
	}
	budget := 155 * time.Minute
	ctx, cancel := devnetWithTimeout(context.Background(), vfTestBudget(budget))
	t.Cleanup(cancel)
	cfg := vfSlowReshareConfig()
	cfg.SkipFunding = false
	cfg.EnableBitcoind = true
	cfg.SysConfigOverrides.ConsensusParams.VaultRotationV2ActivationHeight = custodyHpin
	d, _ := startDevnetNoKey(t, cfg, budget)
	env := vfSetup(t, d, ctx, wasm, custodyHpin, 50_000_000, "chain API pace A/B")
	vfWaitV2On(t, d, ctx, custodyHpin)

	x := &bbEnv{t: t, d: d, ctx: ctx, cid: env.cid, c: &vfCase{t: t}, bin: bins["B"]}
	d.AddExternalHold("btc mapping bots", func() bool { return true })
	bot := x.newBot("main", 0, 2)
	g := x.gate("main")
	x.hold = 6 * time.Minute

	const stuckN = 3
	const stuckWin, limitWin = 3 * time.Minute, 4 * time.Minute
	type result struct {
		normalOK, recoverOK, stuckSettled bool
		stuck                             int // payouts left unmined
		stuckStatus, stuckAll             int // requests in the stuck window
		limitAll                          int // requests in the 429 window
		limitHealth                       bool
		resume                            time.Duration // lift -> first answered request
		normalSettle, recoverSettle       string
	}
	res := map[string][]result{}
	for i, arm := range strings.Split("ABBA", "") {
		name := map[string]string{"A": "old", "B": "fixed"}[arm]
		bot.stop()
		x.bin = bins[arm]
		bot.start()
		x.bin = bins["B"]
		devnetSleep(20 * time.Second)
		var r result

		// N: a normal round.
		fail := x.c.fail
		x.round(fmt.Sprintf("N%d%s %s bot, normal round", i+1, arm, name), []*bbBot{bot}, nil, map[string]int{"main": 1}, false)
		r.normalOK = x.c.fail == fail
		r.normalSettle = x.settle.Round(time.Second).String()

		// S: stuck payouts, no block for stuckWin.
		stuck, dests := x.stuckPayouts(bot, stuckN)
		r.stuck = len(stuck)
		c0 := g.snapshot()
		devnetSleep(stuckWin)
		c1 := g.snapshot()
		r.stuckStatus, r.stuckAll = c1["status"]-c0["status"], c1["all"]-c0["all"]
		t.Logf("PACE S%d%s %s bot: %d stuck payouts, %d status requests, %d requests in all in %v (%v)",
			i+1, arm, name, r.stuck, r.stuckStatus, r.stuckAll, stuckWin, bbDiff(c0, c1))

		// L: everything answers 429 for limitWin.
		g.limit(true)
		devnetSleep(limitWin - 30*time.Second)
		r.limitHealth = strings.Contains(bbHealth(bot), "rate-limited")
		devnetSleep(30 * time.Second)
		c2 := g.snapshot()
		g.limit(false)
		r.limitAll = c2["all"] - c1["all"]
		t.Logf("PACE L%d%s %s bot: %d requests in the %v of 429 (%v), health shows it=%v",
			i+1, arm, name, r.limitAll, limitWin, bbDiff(c1, c2), r.limitHealth)

		// R: the limit lifts; a normal round, and the stuck payouts confirm.
		fail = x.c.fail
		// want nil: the stuck payouts' confirmSpends land in this round too.
		x.round(fmt.Sprintf("R%d%s %s bot, after the limit lifts", i+1, arm, name), []*bbBot{bot}, nil, nil, false)
		r.resume = g.resumedAfterLift()
		r.recoverOK = x.c.fail == fail
		r.recoverSettle = x.settle.Round(time.Second).String()
		r.stuckSettled = x.stuckSettled(stuck, dests)
		x.c.rec(fmt.Sprintf("PACE-R%d%s", i+1, arm), name+" bot: the stuck payouts confirm and settle after the limit", r.stuckSettled,
			fmt.Sprintf("stuck %v", stuck))
		res[arm] = append(res[arm], r)
		t.Logf("PACE %d%s %s bot: %+v", i+1, arm, name, r)
	}

	all := func(arm string, f func(result) bool) bool {
		for _, r := range res[arm] {
			if !f(r) {
				return false
			}
		}
		return len(res[arm]) > 0
	}
	line := func(arm string) string {
		var s []string
		for _, r := range res[arm] {
			s = append(s, fmt.Sprintf("stuck=%d status=%d/%v all=%d/%v | 429-window=%d health=%v resume=%v | settle normal=%s after=%s",
				r.stuck, r.stuckStatus, stuckWin, r.stuckAll, stuckWin, r.limitAll, r.limitHealth, r.resume.Round(time.Second), r.normalSettle, r.recoverSettle))
		}
		return strings.Join(s, " || ")
	}
	secs := int(stuckWin / time.Second)
	x.c.rec("PACE-OLD-STUCK", "the old bot asks for each stuck payout's status every pass",
		all("A", func(r result) bool { return r.stuck > 0 && r.stuckStatus >= r.stuck*secs/4 }), line("A"))
	x.c.rec("PACE-NEW-STUCK", "the fixed bot asks for each stuck payout's status once while no block comes",
		all("B", func(r result) bool { return r.stuck > 0 && r.stuckStatus <= 2*r.stuck }), line("B"))
	x.c.rec("PACE-OLD-429", "the old bot keeps its pace through the 429s",
		all("A", func(r result) bool { return r.limitAll >= 60 }), line("A"))
	x.c.rec("PACE-NEW-429", "the fixed bot sends at most 6 requests in 4 minutes of 429 and shows it on /health",
		all("B", func(r result) bool { return r.limitAll <= 6 && r.limitHealth }), line("B"))
	x.c.rec("PACE-NEW-RESUME", "the fixed bot resumes within its last pause (at most 4 minutes after the lift)",
		all("B", func(r result) bool { return r.resume > 0 && r.resume <= 4*time.Minute+30*time.Second }), line("B"))
	x.c.rec("PACE-FLOW", "both bots: every round's money right, every stuck payout settled",
		all("A", func(r result) bool { return r.normalOK && r.recoverOK && r.stuckSettled }) &&
			all("B", func(r result) bool { return r.normalOK && r.recoverOK && r.stuckSettled }), "old "+line("A")+" ### fixed "+line("B"))
	vfAssertContractIdentical(x.c, d, ctx, env.cid, vfAllNodes(5), 4*time.Minute, "PACE-IDENT")
	x.c.summary("TestBTCBotAPIPaceAB")
}

// stuckPayouts makes n withdrawals and waits until the bot has posted every
// payout to Bitcoin. No block is mined, so they stay unconfirmed.
func (x *bbEnv) stuckPayouts(b *bbBot, n int) (spends, dests []string) {
	t := x.t
	t.Helper()
	had := txSpendIds(t, x.d, x.ctx, x.cid)
	for i := 0; i < n; i++ {
		dest, err := x.d.bitcoinCli(x.ctx, "getnewaddress")
		if err != nil {
			t.Fatalf("getnewaddress: %v", err)
		}
		dests = append(dests, dest)
		if s, tx := vstatusTx(t, x.d, x.ctx, 1, x.cid, "unmap", fmt.Sprintf(`{"amount":"%d","to":"%s"}`, 500_000, dest)); !isOK(s) {
			t.Fatalf("stuck payout %d: unmap %s %s", i, s, vfCallResult(x.d, x.ctx, 1, tx))
		}
	}
	posted := func() bool {
		spends = spends[:0]
		for _, id := range txSpendIds(t, x.d, x.ctx, x.cid) {
			if !contains(had, id) {
				spends = append(spends, id)
			}
		}
		if len(spends) == 0 {
			return false
		}
		for _, id := range spends {
			if _, err := x.d.bitcoinCli(x.ctx, "getmempoolentry", id); err != nil {
				return false
			}
			if _, ok := x.posts.Load(b.name + "/" + id); !ok {
				return false
			}
		}
		return len(dests) == n
	}
	if err := pollUntil(x.ctx, 12*time.Minute, posted); err != nil {
		t.Fatalf("the %d stuck payouts were never all posted to Bitcoin (%v)", n, spends)
	}
	devnetSleep(20 * time.Second) // let the bot record them as sent
	_ = posted()
	t.Logf("PACE %d payouts posted and left unmined: %v", len(spends), spends)
	return append([]string(nil), spends...), dests
}

// stuckSettled: every stuck spend has left the contract's pending list and every
// destination got its 0.005 BTC.
func (x *bbEnv) stuckSettled(spends, dests []string) bool {
	pending := txSpendIds(x.t, x.d, x.ctx, x.cid)
	ok := len(spends) > 0
	for _, id := range spends {
		if contains(pending, id) {
			x.t.Logf("PACE stuck spend %s still pending", id)
			ok = false
		}
	}
	for _, dest := range dests {
		if got, _ := x.d.bitcoinCli(x.ctx, "getreceivedbyaddress", dest, "1"); got != "0.00500000" {
			x.t.Logf("PACE %s received %q, want 0.00500000", dest, got)
			ok = false
		}
	}
	return ok
}

func bbHealth(b *bbBot) string {
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/health", b.port))
	if err != nil {
		return err.Error()
	}
	defer resp.Body.Close()
	var h map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&h)
	raw, _ := json.Marshal(h)
	return string(raw)
}

// ---------------------------------------------------------------------------
// A counter and a 429 switch in front of a bot's Bitcoin API
// ---------------------------------------------------------------------------

type bbGate struct {
	mu       sync.Mutex
	limited  bool
	counts   map[string]int
	liftedAt time.Time
	resumed  time.Time
}

func (x *bbEnv) gate(bot string) *bbGate {
	x.gatesMu.Lock()
	defer x.gatesMu.Unlock()
	if x.gates == nil {
		x.gates = map[string]*bbGate{}
	}
	g := x.gates[bot]
	if g == nil {
		g = &bbGate{counts: map[string]int{}}
		x.gates[bot] = g
	}
	return g
}

func (g *bbGate) wrap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kind := bbKind(r)
		g.mu.Lock()
		g.counts[kind]++
		g.counts["all"]++
		limited := g.limited
		if !limited && !g.liftedAt.IsZero() && g.resumed.IsZero() {
			g.resumed = time.Now()
		}
		g.mu.Unlock()
		if limited {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func (g *bbGate) limit(on bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.limited = on
	if !on {
		g.liftedAt, g.resumed = time.Now(), time.Time{}
	}
}

// resumedAfterLift: from the last lift to the first request after it.
func (g *bbGate) resumedAfterLift() time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.resumed.IsZero() {
		return 0
	}
	return g.resumed.Sub(g.liftedAt)
}

func (g *bbGate) snapshot() map[string]int {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[string]int, len(g.counts))
	for k, v := range g.counts {
		out[k] = v
	}
	return out
}

func bbKind(r *http.Request) string {
	p := r.URL.Path
	switch {
	case r.Method == http.MethodPost:
		return "post"
	case p == "/blocks/tip/height":
		return "tip"
	case strings.HasPrefix(p, "/block-height/"):
		return "height"
	case strings.HasSuffix(p, "/raw"):
		return "raw"
	case strings.HasSuffix(p, "/txids"):
		return "txids"
	case strings.HasSuffix(p, "/status"):
		return "status"
	case strings.HasPrefix(p, "/address/"):
		return "address"
	}
	return "other"
}

func bbDiff(a, b map[string]int) string {
	var s []string
	for k, v := range b {
		if d := v - a[k]; d != 0 && k != "all" {
			s = append(s, fmt.Sprintf("%s=%d", k, d))
		}
	}
	return strings.Join(s, " ")
}
