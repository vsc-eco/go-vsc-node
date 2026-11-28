package streamer_test

// H4 HIVE-L1-TRUST-1 (master row 10) on the REAL hivego client, against small
// JSON-RPC servers standing in for Hive APIs. The earlier A/B
// (h4_alternating_providers_test.go) mocked a client that rotates providers on
// every GetBlockRange. hivego does not: GetBlockRange (rpcExecBatchFast)
// starts at the provider the last successful call used and only moves on a
// failure; only rpcExec calls (the head poll) advance it. So through the
// node's shared client the confirming copy of a batch normally came from the
// SAME provider as the first copy, and a lying provider confirmed its own
// forgery. With SetProviders the streamer picks a different provider itself.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"vsc-node/lib/test_utils"
	"vsc-node/modules/aggregate"
	"vsc-node/modules/hive/streamer"

	"github.com/vsc-eco/hivego"
)

type fakeHiveAPI struct {
	liar       bool // adds a forged 1,000,000 HBD deposit to vsc.gateway in block 995
	rangeCalls atomic.Int32
	forgedSent atomic.Int32
	failRange  bool // block_api.get_block_range fails (a dead provider)
	lib        int
}

func fakeBlockId(n int) string { return fmt.Sprintf("%08x%032x", n, 0xabc) }

func (f *fakeHiveAPI) block(n int) map[string]interface{} {
	b := map[string]interface{}{
		"block_id": fakeBlockId(n), "previous": fakeBlockId(n - 1),
		"timestamp": time.Now().UTC().Format("2006-01-02T15:04:05"), "witness": "w",
		"transactions": []interface{}{}, "transaction_ids": []string{},
	}
	if f.liar && n == 995 {
		b["transactions"] = []interface{}{map[string]interface{}{"operations": []interface{}{map[string]interface{}{
			"type": "transfer_operation", "value": map[string]interface{}{
				"from": "mallory", "to": "vsc.gateway", "amount": map[string]interface{}{"amount": "1000000000", "precision": 3, "nai": "@@000000013"}, "memo": ""}}}}}
		b["transaction_ids"] = []string{"forged"}
		f.forgedSent.Add(1)
	}
	return b
}

func (f *fakeHiveAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	type req struct {
		Id     int             `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	answer := func(q req) map[string]interface{} {
		switch q.Method {
		case "condenser_api.get_dynamic_global_properties":
			return map[string]interface{}{"id": q.Id, "jsonrpc": "2.0", "result": map[string]interface{}{
				"head_block_number": f.lib + 5, "last_irreversible_block_num": f.lib, "head_block_id": fakeBlockId(f.lib + 5), "time": "2026-11-28T00:00:00"}}
		case "block_api.get_block_range":
			f.rangeCalls.Add(1)
			if f.failRange {
				return map[string]interface{}{"id": q.Id, "jsonrpc": "2.0", "error": map[string]interface{}{"code": -32000, "message": "down"}}
			}
			var p struct {
				Start int `json:"starting_block_num"`
				Count int `json:"count"`
			}
			_ = json.Unmarshal(q.Params, &p)
			blocks := []interface{}{}
			for n := p.Start; n < p.Start+p.Count && n <= f.lib; n++ {
				blocks = append(blocks, f.block(n))
			}
			return map[string]interface{}{"id": q.Id, "jsonrpc": "2.0", "result": map[string]interface{}{"blocks": blocks}}
		}
		return map[string]interface{}{"id": q.Id, "jsonrpc": "2.0", "error": map[string]interface{}{"code": -32601, "message": "no such method"}}
	}
	var batch []req
	if json.Unmarshal(body, &batch) == nil {
		out := []interface{}{}
		for _, q := range batch {
			out = append(out, answer(q))
		}
		_ = json.NewEncoder(w).Encode(out)
		return
	}
	var one req
	_ = json.Unmarshal(body, &one)
	_ = json.NewEncoder(w).Encode(answer(one))
}

func runStreamer(t *testing.T, apis []*fakeHiveAPI, withProviders bool) (stored int, forged bool) {
	t.Helper()
	urls := []string{}
	for _, a := range apis {
		srv := httptest.NewServer(a)
		t.Cleanup(srv.Close)
		urls = append(urls, srv.URL)
	}
	shared := hivego.NewHiveRpc(urls)
	db := &test_utils.MockHiveBlockDb{}
	start := uint64(990)
	gw := func(op hivego.Operation, _ *streamer.BlockParams) bool {
		to, _ := op.Value["to"].(string)
		return op.Type == "transfer" && to == "vsc.gateway"
	}
	s := streamer.NewStreamer(shared, db, []streamer.FilterFunc{gw}, nil, &start)
	if withProviders {
		per := []streamer.BlockClient{}
		for _, u := range urls {
			per = append(per, hivego.NewHiveRpc([]string{u}))
		}
		s.SetProviders(per)
	}
	test_utils.RunPlugin(t, aggregate.New([]aggregate.Plugin{db, s}))
	time.Sleep(8 * time.Second)
	for _, b := range db.Blocks {
		stored++
		for _, tx := range b.Transactions {
			if tx.TransactionID == "forged" {
				forged = true
			}
		}
	}
	return stored, forged
}

// A: the node's shared hivego client, two providers, the liar at the index
// the first block fetch uses (the head poll moves hivego from 0 to 1 before
// it). Both copies of the batch come from the liar: the forgery is stored.
func TestH4RealHivego_SharedClientConfirmsItsOwnForgery(t *testing.T) {
	apis := []*fakeHiveAPI{{lib: 1000}, {lib: 1000, liar: true}}
	stored, forged := runStreamer(t, apis, false)
	t.Logf("A (shared client): stored=%d forged=%v liar range calls=%d honest range calls=%d", stored, forged, apis[1].rangeCalls.Load(), apis[0].rangeCalls.Load())
	if !forged {
		t.Skip("the shared client did not route both copies to the liar this run (it depends on head-poll timing); the B test below is the guard")
	}
}

// B: per-provider clients (SetProviders), one liar among three, liar first:
// the confirming copy always comes from another provider, so the forgery is
// never stored and the honest blocks still are.
func TestH4RealHivego_ProvidersNeverConfirmAForgery(t *testing.T) {
	liarServed := int32(0)
	for _, liarAt := range []int{0, 1, 2} {
		apis := []*fakeHiveAPI{{lib: 1000}, {lib: 1000}, {lib: 1000}}
		apis[liarAt].liar = true
		stored, forged := runStreamer(t, apis, true)
		t.Logf("B liar at %d: stored=%d forged=%v forged copies served=%d", liarAt, stored, forged, apis[liarAt].forgedSent.Load())
		if forged {
			t.Fatalf("liar at %d: a forged deposit served by ONE of three providers was stored", liarAt)
		}
		if stored < 10 {
			t.Fatalf("liar at %d: only %d of blocks 990..999 stored; the honest providers' blocks must get through", liarAt, stored)
		}
		liarServed += apis[liarAt].forgedSent.Load()
	}
	if liarServed == 0 {
		t.Fatal("setup: the liar never served its forged block in any placement, so nothing was tested")
	}
}

// B, two providers, one liar: nobody can tell who is honest, so nothing from
// that batch is stored (a stall), and never the forgery.
func TestH4RealHivego_TwoProvidersOneLiarStallsNeverForges(t *testing.T) {
	apis := []*fakeHiveAPI{{lib: 1000}, {lib: 1000, liar: true}}
	_, forged := runStreamer(t, apis, true)
	if forged {
		t.Fatal("two providers, one liar: the forgery was stored")
	}
}

// B, a dead provider among four (mainnet 11-28: one of five down): honest
// blocks still get through and the liar still cannot confirm itself.
func TestH4RealHivego_DeadProviderAndLiar(t *testing.T) {
	apis := []*fakeHiveAPI{{lib: 1000}, {lib: 1000, failRange: true}, {lib: 1000, liar: true}, {lib: 1000}}
	stored, forged := runStreamer(t, apis, true)
	t.Logf("dead+liar: stored=%d forged=%v", stored, forged)
	if forged || stored < 10 {
		t.Fatalf("stored=%d forged=%v; want all 10 honest blocks (990..999) and no forgery", stored, forged)
	}
}
