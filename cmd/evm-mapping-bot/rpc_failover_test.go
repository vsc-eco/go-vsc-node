package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// B14: ETH_RPC may list several endpoints; a call moves on only when an
// endpoint does not answer, not when the chain answers with an error.
func TestB14_EthRPCFailsOverOnlyWhenAnEndpointDoesNotAnswer(t *testing.T) {
	serve := func(status int, body string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	down := serve(200, "")
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close() // connection refused
	good := serve(200, `{"jsonrpc":"2.0","id":1,"result":{"number":"0x2a"}}`)
	for name, tc := range map[string]struct {
		urls    []string
		want    uint64
		wantErr string
	}{
		"first refuses connections": {urls: []string{closed.URL, good}, want: 42},
		"first answers HTTP 503":    {urls: []string{serve(503, "busy"), good}, want: 42},
		"first sends garbage":       {urls: []string{serve(200, "<html>"), good}, want: 42},
		"first sends nothing":       {urls: []string{down, good}, want: 42},
		"a JSON-RPC error is final": {urls: []string{serve(200, `{"jsonrpc":"2.0","id":1,"error":{"message":"nope"}}`), good}, wantErr: "rpc error: nope"},
		"a null result is final":    {urls: []string{serve(200, `{"jsonrpc":"2.0","id":1,"result":null}`), good}, wantErr: "null result"},
		"none answers":              {urls: []string{closed.URL, serve(502, "")}, wantErr: "rpc HTTP 502"},
	} {
		rpc := newEthRPC(strings.Join(tc.urls, " , "))
		got, err := rpc.getFinalizedBlock()
		if tc.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s: block %d err %v, want %q", name, got, err, tc.wantErr)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%s: block %d err %v, want %d", name, got, err, tc.want)
		}
	}
	if _, err := newEthRPC("").getFinalizedBlock(); err == nil {
		t.Error("no endpoint configured: no error")
	}
}

// The startup log names RPC endpoints by host: their URLs carry API keys.
func TestB14_RPCHostsHidesKeys(t *testing.T) {
	got := rpcHosts("https://eth-sepolia.g.alchemy.com/v2/SECRETKEY, https://sepolia.infura.io/v3/KEY2?x=1,not a url")
	if strings.Contains(got, "SECRET") || strings.Contains(got, "KEY2") || got != "eth-sepolia.g.alchemy.com,sepolia.infura.io,(unparsed)" {
		t.Fatalf("rpcHosts = %q", got)
	}
}

// B-R4: every call started at the first endpoint, so a primary that does not
// answer cost each call its timeout. Calls now start at the endpoint that last
// answered.
func TestBR4_FailoverSticksToTheEndpointThatAnswered(t *testing.T) {
	var primaryHits, backupHits atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		w.WriteHeader(503)
	}))
	t.Cleanup(primary.Close)
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backupHits.Add(1)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"number":"0x2a"}}`))
	}))
	t.Cleanup(backup.Close)
	rpc := newEthRPC(primary.URL + "," + backup.URL)
	for i := 0; i < 3; i++ {
		if got, err := rpc.getFinalizedBlock(); err != nil || got != 42 {
			t.Fatalf("call %d: %d %v", i, got, err)
		}
	}
	if p, b := primaryHits.Load(), backupHits.Load(); p != 1 || b != 3 {
		t.Fatalf("primary asked %d times, backup %d; want the primary once", p, b)
	}
}

// S-1: a transport error carried the endpoint's full URL, API key included,
// into the logs and the /health report. Only the host is kept.
func TestS1_RPCErrorsDoNotCarryTheAPIKey(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close() // connection refused
	_, err := newEthRPC(closed.URL + "/v2/SECRETKEY?key=KEY2").getFinalizedBlock()
	if err == nil {
		t.Fatal("no error from a closed endpoint")
	}
	if strings.Contains(err.Error(), "SECRETKEY") || strings.Contains(err.Error(), "KEY2") || !strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("error %q: want the host only", err)
	}
}

// A19 (BI1): an empty eth_getLogs answer is taken only from an endpoint whose
// head has reached the block. The probe: the primary drops one eth_getLogs
// (HTTP 502), the call fails over to a secondary below the block, which answers
// [], and the deposit's block was marked scanned with nothing found.
func TestA19_EmptyLogsOnlyFromAnEndpointAtTheBlock(t *testing.T) {
	endpoint := func(logs string, logsStatus int, head *atomic.Uint64) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct{ Method string }
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch req.Method {
			case "eth_getLogs":
				w.WriteHeader(logsStatus)
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":` + logs + `}`))
			case "eth_blockNumber":
				_, _ = w.Write([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":"0x%x"}`, head.Load())))
			default:
				t.Errorf("unexpected %s", req.Method)
			}
		}))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	var primaryHead, lagHead atomic.Uint64
	primaryHead.Store(200)
	lagHead.Store(80)
	const params = `{"fromBlock":"0x65","toBlock":"0x65"}`
	dropping := endpoint(`[]`, 502, &primaryHead)
	lagging := endpoint(`[]`, 200, &lagHead)
	rpc := newEthRPC(dropping + "," + lagging)
	if _, err := rpc.logsAt(context.Background(), params, 101); err == nil || !strings.Contains(err.Error(), "has not reached block 101") {
		t.Fatalf("empty logs from an endpoint at 80 for block 101: %v, want refused", err)
	}
	lagHead.Store(150) // it catches up
	if res, err := rpc.logsAt(context.Background(), params, 101); err != nil || string(res) != "[]" {
		t.Fatalf("empty logs from an endpoint at 150: %s %v", res, err)
	}
	// A non-empty answer stands whatever the head (no logs past it exist).
	lagHead.Store(80)
	withLog := endpoint(`[{"logIndex":"0x0"}]`, 200, &lagHead)
	if res, err := newEthRPC(dropping+","+withLog).logsAt(context.Background(), params, 101); err != nil || !strings.Contains(string(res), "logIndex") {
		t.Fatalf("a log from a lagging endpoint: %s %v", res, err)
	}
	// A single endpoint is not checked: the block itself came from it.
	if _, err := newEthRPC(endpoint(`[]`, 200, &lagHead)).logsAt(context.Background(), params, 101); err != nil {
		t.Fatalf("single endpoint: %v", err)
	}
}

// A19 end to end: the block comes from the primary, which then drops its
// eth_getLogs calls; the secondary is below the block and answers []. While the
// primary keeps dropping them the scan must fail (the block is retried), never
// report no deposits from the lagging secondary, for a token's logs and for
// MagiDeposit's. P5: a primary that drops only its first call is retried, and
// the scan then succeeds on the primary's own answer.
func TestA19_ScanFailsRatherThanMissDeposits(t *testing.T) {
	var logsCalls, dropFirst atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Method string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "eth_getBlockByNumber":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"number":"0x65","transactions":[],"transactionsRoot":"0x56e81f171bcc55a6ff8345e692c0f86e5b48e01b996cadc001622fb5e363b421"}}`))
		case "eth_blockNumber":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0xc8"}`))
		case "eth_getLogs":
			if logsCalls.Add(1) <= dropFirst.Load() {
				w.WriteHeader(502)
				return
			}
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
		default:
			w.WriteHeader(502)
		}
	}))
	t.Cleanup(primary.Close)
	lagging := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Method string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "eth_blockNumber":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x50"}`))
		case "eth_getLogs":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
		default:
			w.WriteHeader(502)
		}
	}))
	t.Cleanup(lagging.Close)
	vault := "0x00000000000000000000000000000000000000fa"
	for name, tokens := range map[string]map[string]string{
		"token logs":       {"0x1c7d4b196cb0c7b01d743fbc6116a902379c7238": "USDC"},
		"MagiDeposit logs": {},
	} {
		// persistent: every eth_getLogs to the primary is dropped
		logsCalls.Store(0)
		dropFirst.Store(1 << 20)
		res, err := scanBlock(newEthRPC(primary.URL+","+lagging.URL), 101, []string{vault}, tokens)
		if err == nil {
			t.Errorf("%s: scan returned %d deposits and no error from a lagging endpoint's empty logs", name, len(res.Deposits))
		}
		// transient: only the first is dropped; the retry is answered by the primary
		logsCalls.Store(0)
		dropFirst.Store(1)
		if _, err := scanBlock(newEthRPC(primary.URL+","+lagging.URL), 101, []string{vault}, tokens); err != nil {
			t.Errorf("%s: one dropped eth_getLogs failed the scan (P5 retry): %v", name, err)
		}
		if n := logsCalls.Load(); n < 2 {
			t.Errorf("%s: the primary answered %d eth_getLogs calls; the accepted answer must be its retry, not the lagging endpoint's", name, n)
		}
	}
}

// P5 (BTC bot parity: callWithRetry on every chain call): a single endpoint
// that refuses the first call of each method (HTTP 429) must not fail the
// scan, the finalized-head read, or the receipt check.
func TestP5_OneRefusedCallIsRetried(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Method string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		seen[req.Method]++
		first := seen[req.Method] == 1
		mu.Unlock()
		if first {
			w.WriteHeader(429)
			return
		}
		switch req.Method {
		case "eth_getBlockByNumber":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"number":"0x65","transactions":[{"hash":"0xaa","from":"0x00000000000000000000000000000000000000b0","to":"0x00000000000000000000000000000000000000fa","value":"0xde0b6b3a7640000","transactionIndex":"0x0"}]}}`))
		case "eth_getTransactionReceipt":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"status":"0x1"}}`))
		case "eth_getLogs":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":[]}`))
		default:
			w.WriteHeader(502)
		}
	}))
	t.Cleanup(srv.Close)
	rpc := newEthRPC(srv.URL)
	res, err := scanBlock(rpc, 101, []string{"0x00000000000000000000000000000000000000fa"}, map[string]string{})
	if err != nil {
		t.Fatalf("scan failed on one refused call per method: %v", err)
	}
	if len(res.Deposits) != 1 {
		t.Fatalf("%d deposits, want the 1 ETH transfer to the vault", len(res.Deposits))
	}
	if _, err := rpc.getFinalizedBlock(); err != nil {
		t.Fatalf("finalized head read failed on one refused call: %v", err)
	}
	if _, err := rpc.getReceipt("0xbb"); err != nil {
		t.Fatalf("receipt read failed on one refused call: %v", err)
	}
}

// SCAN-PROVE-1: the receipts come from any endpoint that serves them. The first
// one often does not (a free provider), or answers for another block.
func TestSCANPROVE1_ReceiptsFromAnyEndpoint(t *testing.T) {
	serve := func(body string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	const emptyRoot = "0x56e81f171bcc55a6ff8345e692c0f86e5b48e01b996cadc001622fb5e363b421" // a block without transactions
	good := serve(`{"jsonrpc":"2.0","id":1,"result":[]}`)
	none := serve(`{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"the method eth_getBlockReceipts does not exist"}}`)
	stop := make(chan struct{})
	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-stop })) // takes the call, never answers
	t.Cleanup(func() { close(stop); silent.Close() })
	defer func(d time.Duration) { receiptsWait = d }(receiptsWait)
	receiptsWait = 100 * time.Millisecond
	other := serve(`{"jsonrpc":"2.0","id":1,"result":[{"status":"0x1","cumulativeGasUsed":"0x5208","logsBloom":"0x","type":"0x2","logs":[]}]}`)
	for name, tc := range map[string]struct {
		urls []string
		want bool
	}{
		"the first does not serve them": {[]string{none, good}, true},
		"the first has another block's": {[]string{other, none, good}, true},
		"the only one serves them":      {[]string{good}, true},
		"none serves them":              {[]string{none, none}, false},
		"only another block's":          {[]string{other}, false},
		"the first never answers":       {[]string{silent.URL, good}, true},
		"silent, and none serves them":  {[]string{none, silent.URL}, false},
	} {
		start := time.Now()
		if got := provenReceipts(newEthRPC(strings.Join(tc.urls, ",")), 101, emptyRoot) != nil; got != tc.want {
			t.Errorf("%s: receipts found %v, want %v", name, got, tc.want)
		}
		if d := time.Since(start); d > 5*time.Second { // the client's own timeout is 30 s
			t.Errorf("%s: took %s", name, d)
		}
	}
}
