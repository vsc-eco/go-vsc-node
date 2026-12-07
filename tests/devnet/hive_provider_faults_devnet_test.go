package devnet

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestHiveProviderFaultsDevnet (HIVE-CROSSCHECK-STUCK-FAILOPEN-1, the Kelp DAO
// 2026-04 shape) on a live node. magi-1 takes Hive blocks from three APIs: a
// proxy run by this test, drone, and the plain hived. The proxy can pass drone
// through, lie (every gateway deposit x1000), or be down. The other nodes use
// drone alone and are the reference.
//
//  1. Liar + two honest APIs: magi-1 credits the honest deposit and keeps up.
//  2. Liar + one honest API (hived cut off for magi-1): magi-1 holds the batch,
//     never credits the forged amount, and falls behind; nothing is lost.
//  3. The proxy turns honest: magi-1 catches up and credits the deposit.
//  4. Proxy down, hived still cut off (one API reachable): magi-1 holds again;
//     hived back: it catches up.
//
// At the end magi-1 and magi-2 hold the same balances and heights: the 0.19
// cross-check holds a node back instead of letting one API write its state.
//
//	DEVNET_PREPARAMS_DIR=$HOME/.cache/magi-devnet-preparams DEVNET_FASTBLOCKS=1 \
//	  go test -v -run '^TestHiveProviderFaultsDevnet$' -timeout 90m ./tests/devnet/
func TestHiveProviderFaultsDevnet(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping devnet integration test in short mode")
	}
	cfg := DefaultConfig()
	cfg.Nodes = 4
	cfg.GenesisNode = 4 // genesis = last node (DefaultConfig invariant)
	cfg.SkipFunding = false
	cfg.LogLevel = "info"
	d, ctx := startDevnetNoKey(t, cfg, 80*time.Minute)
	t.Cleanup(func() {
		if t.Failed() {
			tssDumpLogs(t, d, 1, "H4|cross-check|confirm|streamer")
		}
	})

	px := newHiveProxy(t, d.DroneEndpoint())
	gw, err := exec.CommandContext(ctx, "docker", "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.Gateway}}{{end}}", d.containerName(1)).Output()
	if err != nil || strings.TrimSpace(string(gw)) == "" {
		t.Fatalf("magi-1 network gateway: %v", err)
	}
	proxyURL := fmt.Sprintf("http://%s:%d", strings.TrimSpace(string(gw)), px.port)
	hiveConf, _ := json.Marshal(map[string][]string{"HiveURIs": {proxyURL, "http://drone:9000", "http://haf:8091"}})
	head, _, _ := d.LocalNodeInfo(ctx, 2)
	if err := d.StopNode(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := d.writeNodeConfigFile(ctx, 1, "hiveConfig.json", hiveConf); err != nil {
		t.Fatal(err)
	}
	if err := d.StartNode(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := pollNode(1, 5*time.Minute, func() bool { return px.requests.Load() > 0 }); err != nil {
		logs, _ := d.Logs(ctx, "magi-1")
		for _, l := range strings.Split(logs, "\n") {
			if strings.Contains(l, "hive_nodes") || strings.Contains(l, "H4") {
				t.Log(l)
			}
		}
		t.Fatalf("magi-1 never asked the proxy at %s: %v", proxyURL, err)
	}
	head, _, _ = d.LocalNodeInfo(ctx, 2)
	if err := d.WaitForBlockProcessing(ctx, 1, head+5, 10*time.Minute); err != nil {
		t.Fatalf("magi-1 on three APIs never caught up: %v", err)
	}
	t.Logf("[h4] magi-1 on proxy %s + drone + hived", proxyURL)

	hafIP, err := d.containerIP(ctx, d.projectName+"-haf-1")
	if err != nil {
		t.Fatalf("hived container ip: %v", err)
	}
	cutHived := func(on bool) {
		op := "-A"
		if !on {
			op = "-D"
		}
		if err := d.iptables(ctx, d.containerName(1), op, "OUTPUT", "-d", hafIP, "-j", "DROP"); err != nil {
			t.Fatalf("iptables %s: %v", op, err)
		}
	}
	acct := "hive:" + d.witnessAccount(2)
	hbd := func(node int) int64 {
		b, err := d.GetAccountBalance(ctx, node, acct)
		if err != nil || b == nil {
			return -1
		}
		return b.Hbd
	}
	deposit := func(amount string) {
		if _, err := d.Deposit(ctx, 2, amount, "hbd"); err != nil {
			t.Fatalf("deposit %s: %v", amount, err)
		}
	}
	reach := func(node int, want int64, within time.Duration) error {
		return pollNode(node, within, func() bool { return hbd(node) == want })
	}
	neverForged := func(base int64, real int64) {
		if got := hbd(1); got != base && got != base+real {
			t.Fatalf("magi-1 credited %d (base %d, real deposit %d): a forged amount reached its state", got-base, base, real)
		}
	}
	// held checks that magi-1 holds the deposit back while magi-2 moves on.
	held := func(base, amt int64) {
		for i := 0; i < 8; i++ {
			devnetSleep(15 * time.Second)
			neverForged(base, amt)
			if hbd(1) == base+amt {
				t.Fatalf("magi-1 credited the deposit with a single honest API reachable")
			}
		}
		h1, _, _ := d.LocalNodeInfo(ctx, 1)
		h2, _, _ := d.LocalNodeInfo(ctx, 2)
		if h2 <= h1 {
			t.Fatalf("magi-1 at %d is not behind magi-2 at %d while holding", h1, h2)
		}
		t.Logf("[h4] magi-1 holds at %d while magi-2 is at %d", h1, h2)
	}

	// 1. Liar + two honest APIs.
	px.mode.Store(proxyLie)
	base := hbd(2)
	deposit("5.000")
	if err := reach(2, base+5000, 5*time.Minute); err != nil {
		t.Fatalf("reference magi-2 never credited the deposit: %v", err)
	}
	if err := reach(1, base+5000, 5*time.Minute); err != nil {
		neverForged(base, 5000)
		t.Fatalf("1: with two honest APIs magi-1 did not credit the deposit: %v (has %d)", err, hbd(1)-base)
	}
	t.Logf("[h4] 1: liar + two honest: honest deposit credited (liar rewrote %d responses)", px.rewrites.Load())

	// 2. Liar + one honest API.
	cutHived(true)
	base = hbd(2)
	lies := px.rewrites.Load()
	deposit("7.000")
	if err := reach(2, base+7000, 5*time.Minute); err != nil {
		t.Fatalf("reference magi-2 never credited the deposit: %v", err)
	}
	held(base, 7000)
	if px.rewrites.Load() == lies {
		t.Fatal("2: the liar never served the deposit block: this phase proved nothing")
	}

	// 3. The proxy turns honest: two APIs agree again.
	px.mode.Store(proxyPass)
	if err := reach(1, base+7000, 5*time.Minute); err != nil {
		t.Fatalf("3: magi-1 did not catch up once two APIs agreed: %v (has %d)", err, hbd(1)-base)
	}
	t.Log("[h4] 3: caught up, deposit credited")

	// 4. Proxy down, hived still cut off: one API reachable.
	px.mode.Store(proxyDown)
	base = hbd(2)
	deposit("9.000")
	if err := reach(2, base+9000, 5*time.Minute); err != nil {
		t.Fatalf("reference magi-2 never credited the deposit: %v", err)
	}
	held(base, 9000)
	cutHived(false)
	if err := reach(1, base+9000, 5*time.Minute); err != nil {
		t.Fatalf("4: magi-1 did not catch up once hived was back: %v", err)
	}
	px.mode.Store(proxyPass)

	h2, _, _ := d.LocalNodeInfo(ctx, 2)
	if err := d.WaitForBlockProcessing(ctx, 1, h2, 5*time.Minute); err != nil {
		t.Fatalf("magi-1 never reached magi-2's height %d: %v", h2, err)
	}
	if a, b := hbd(1), hbd(2); a != b {
		t.Fatalf("magi-1 hbd %d, magi-2 hbd %d: the nodes disagree", a, b)
	}
	t.Logf("[h4] magi-1 and magi-2 agree; the liar rewrote %d responses, none reached magi-1's state", px.rewrites.Load())
}

const (
	proxyPass int32 = iota
	proxyLie
	proxyDown
)

type hiveProxy struct {
	port     int
	mode     atomic.Int32
	requests atomic.Int64
	rewrites atomic.Int64
}

// newHiveProxy serves Hive JSON-RPC on all interfaces (the node containers reach
// it through their network gateway) and forwards to upstream.
func newHiveProxy(t *testing.T, upstream string) *hiveProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	px := &hiveProxy{port: ln.Addr().(*net.TCPAddr).Port}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		px.requests.Add(1)
		if px.mode.Load() == proxyDown {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		body, _ := io.ReadAll(r.Body)
		resp, err := http.Post(upstream, "application/json", bytes.NewReader(body))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		out, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if px.mode.Load() == proxyLie {
			var v any
			if json.Unmarshal(out, &v) == nil && inflateGatewayDeposits(v) {
				if b, err := json.Marshal(v); err == nil {
					out = b
					px.rewrites.Add(1)
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(out)
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return px
}

// inflateGatewayDeposits multiplies every transfer to vsc.gateway by 1000.
func inflateGatewayDeposits(v any) bool {
	changed := false
	switch x := v.(type) {
	case map[string]any:
		if to, _ := x["to"].(string); to == "vsc.gateway" {
			if amt, ok := x["amount"].(map[string]any); ok {
				if s, ok := amt["amount"].(string); ok {
					if n, err := strconv.ParseInt(s, 10, 64); err == nil {
						amt["amount"] = strconv.FormatInt(n*1000, 10)
						changed = true
					}
				}
			}
		}
		for _, e := range x {
			changed = inflateGatewayDeposits(e) || changed
		}
	case []any:
		for _, e := range x {
			changed = inflateGatewayDeposits(e) || changed
		}
	}
	return changed
}
