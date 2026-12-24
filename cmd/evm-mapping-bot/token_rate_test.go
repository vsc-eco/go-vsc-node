package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// trFixture is mainnet's USDC/WETH pool at block 26,697,073 (eth_getProof).
type trFixture struct {
	Pool         string `json:"pool"`
	Block        uint64 `json:"block"`
	StateRoot    string `json:"state_root"`
	Chainlink    int64  `json:"chainlink_usd_1e8"`
	AccountProof string `json:"account_proof"`
	StorageProof string `json:"storage_proof"`
	Slot0        string `json:"slot0"`
}

func loadTRFixture(t *testing.T) trFixture {
	t.Helper()
	raw, err := os.ReadFile("testdata/usdc_eth_pool_mainnet.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx trFixture
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatal(err)
	}
	return fx
}

func (fx trFixture) word() *big.Int {
	return new(big.Int).SetBytes(hexToBytes(padHex(fx.Slot0)))
}

// The bot reads the pool word as the bridge does: $1,528.59 per ETH in the
// recorded block, 0.04% from Chainlink's $1,528.07.
func TestTokenRate_PoolPriceOfTheRecordedBlock(t *testing.T) {
	fx := loadTRFixture(t)
	got := poolRate(fx.word(), false)
	if got == nil || got.Int64() < 1_528_000_000 || got.Int64() > 1_529_000_000 {
		t.Fatalf("pool rate %v", got)
	}
	if off := offPct(got, big.NewInt(fx.Chainlink/100)); off > 0.1 {
		t.Fatalf("%.3f%% from Chainlink", off)
	}
	// The other side of a pair: 1 / price, in the other token's units.
	inv := poolRate(fx.word(), true)
	if inv == nil || inv.Sign() <= 0 {
		t.Fatalf("inverse rate %v", inv)
	}
	if poolRate(new(big.Int).Lsh(big.NewInt(7), 160), false) != nil || poolRate(nil, false) != nil {
		t.Fatal("a word without a price gave one")
	}
}

func TestTokenRate_ParseFeed(t *testing.T) {
	pool := strings.Repeat("ab", 20)
	f, ok := parseTokenRateFeed("usdc", pool+"|0|0|77|0|"+strings.Repeat("00", 32), "1800000000")
	if !ok || f.Pool != "0x"+pool || f.Block != 77 || f.EthIsToken0 || f.Rate.Int64() != 1_800_000_000 {
		t.Fatalf("%+v %v", f, ok)
	}
	for _, bad := range [][2]string{{"", "1800000000"}, {pool + "|0|0|77|0", "1"}, {pool + "|0|0|77|0|00", ""}, {"ab|0|0|77|0|00", "1"}, {pool + "|x|0|77|0|00", "1"}} {
		if _, ok := parseTokenRateFeed("usdc", bad[0], bad[1]); ok {
			t.Fatalf("parsed %q / %q", bad[0], bad[1])
		}
	}
}

// trWorld is a bridge as the step sees it.
type trWorld struct {
	feed      tokenRateFeed
	noFeed    bool
	tip       uint64
	headerAge time.Duration
	pool      *big.Int // the pool's price
	ref       *big.Int
	refErr    error
	proofErr  error
	simErr    string
	submitErr error
	land      bool // a sent update shows in the state at once
	now       time.Time
	reads     int
	proofs    int
	sent      []l2Call
	rcs       []int64
}

func newTRWorld() *trWorld {
	return &trWorld{feed: tokenRateFeed{Symbol: "usdc", Pool: "0xpool", Rate: big.NewInt(1_800_000_000)}, tip: 100,
		headerAge: time.Minute, pool: big.NewInt(1_528_000_000), ref: big.NewInt(1_530_000_000), land: true, now: time.Unix(1_000_000, 0)}
}

// slot0For is a word whose price is near rate (units per ETH, WETH token1).
func slot0For(rate *big.Int) *big.Int {
	q := new(big.Int).Lsh(new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil), 192)
	return new(big.Int).Sqrt(q.Div(q, rate))
}

func (w *trWorld) deps() tokenRateDeps {
	return tokenRateDeps{
		now: func() time.Time { return w.now },
		feeds: func() ([]tokenRateFeed, error) {
			w.reads++
			if w.noFeed {
				return nil, nil
			}
			return []tokenRateFeed{w.feed}, nil
		},
		header: func() (uint64, time.Time, error) { return w.tip, w.now.Add(-w.headerAge), nil },
		proof: func(pool string, slot, h uint64) (accountProof, string, *big.Int, error) {
			w.proofs++
			return accountProof{BlockHeight: h, Proof: "QQ=="}, "Qg==", slot0For(w.pool), w.proofErr
		},
		reference: func(string, uint64, time.Time) (*big.Int, error) { return w.ref, w.refErr },
		simulate: func(calls []l2Call) ([]simulatedCall, error) {
			if w.simErr != "" {
				return []simulatedCall{{Success: true, RcUsed: 900}, {ErrMsg: w.simErr}}, nil
			}
			return []simulatedCall{{Success: true, RcUsed: 900}, {Success: true, RcUsed: 700}}, nil
		},
		submit: func(c l2Call, rc int64) error {
			if w.submitErr != nil {
				return w.submitErr
			}
			w.sent, w.rcs = append(w.sent, c), append(w.rcs, rc)
			if w.land && len(w.sent)%2 == 0 {
				w.feed.Block, w.feed.Rate = w.tip, w.pool
			}
			return nil
		},
	}
}

func (w *trWorld) run(t *testing.T, m *tokenRateMemory) string {
	t.Helper()
	out, err := runTokenRates(w.deps(), m)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(out, "\n")
}

// A price that moved is sent once per header: the root call, then the price
// call, each with its own dry-run cost; nothing more until a newer header.
func TestTokenRate_SentOncePerHeader(t *testing.T) {
	w, m := newTRWorld(), &tokenRateMemory{}
	if out := w.run(t, m); !strings.Contains(out, "at block 100 sent") || len(w.sent) != 2 {
		t.Fatalf("%q, %d calls", out, len(w.sent))
	}
	if !strings.Contains(string(w.sent[0].Payload), `"account":{`) || !strings.Contains(string(w.sent[1].Payload), `"storage_proof":"Qg=="`) ||
		!strings.Contains(string(w.sent[1].Payload), `"block_height":100`) || w.sent[0].Action != "updateTokenRate" || w.rcs[0] != 900 || w.rcs[1] != 700 {
		t.Fatalf("calls %s / %s, rc %v", w.sent[0].Payload, w.sent[1].Payload, w.rcs)
	}
	w.now = w.now.Add(15 * time.Second)
	if out := w.run(t, m); !strings.Contains(out, "in force from block 100") {
		t.Fatalf("the landed update is not reported: %q", out)
	}
	for i := 0; i < 20; i++ {
		w.now = w.now.Add(15 * time.Second)
		if out := w.run(t, m); out != "" {
			t.Fatalf("tick %d: %q", i, out)
		}
	}
	if len(w.sent) != 2 || w.proofs != 1 {
		t.Fatalf("%d calls, %d proofs for one header", len(w.sent), w.proofs)
	}
	w.tip, w.pool, w.ref = 140, big.NewInt(1_600_000_000), big.NewInt(1_600_000_000)
	if w.run(t, m); len(w.sent) != 4 {
		t.Fatalf("a newer header's price was not sent: %d calls", len(w.sent))
	}
}

// Under 2% nothing is sent; 2% is.
func TestTokenRate_SmallMovesStay(t *testing.T) {
	for _, c := range []struct {
		pool int64
		sent int
	}{{1_800_000_000, 0}, {1_770_000_000, 0}, {1_830_000_000, 0}, {1_763_000_000, 2}, {1_837_000_000, 2}} {
		w, m := newTRWorld(), &tokenRateMemory{}
		w.pool, w.ref = big.NewInt(c.pool), big.NewInt(c.pool)
		if w.run(t, m); len(w.sent) != c.sent {
			t.Fatalf("pool %d: %d calls, want %d", c.pool, len(w.sent), c.sent)
		}
		w.now = w.now.Add(time.Hour)
		w.headerAge = time.Minute
		if w.run(t, m); w.proofs != 1 {
			t.Fatalf("pool %d: %d proofs for one header", c.pool, w.proofs)
		}
	}
}

// A pool more than 3% from Chainlink is an alarm and not a price; the next
// header is looked at afresh. An unreadable reference does not stop the update.
func TestTokenRate_ReferenceCheck(t *testing.T) {
	w, m := newTRWorld(), &tokenRateMemory{}
	w.pool, w.ref = big.NewInt(1_300_000_000), big.NewInt(1_530_000_000)
	if out := w.run(t, m); !strings.HasPrefix(out, "ALARM") || len(w.sent) != 0 {
		t.Fatalf("a pushed pool: %q, %d calls", out, len(w.sent))
	}
	w.now = w.now.Add(5 * time.Minute)
	if out := w.run(t, m); out != "" {
		t.Fatalf("the alarm repeats for one header: %q", out)
	}
	w.tip, w.pool = 101, big.NewInt(1_529_000_000)
	if w.run(t, m); len(w.sent) != 2 {
		t.Fatal("the next header's good price was not sent")
	}

	w, m = newTRWorld(), &tokenRateMemory{}
	w.ref, w.refErr = nil, errors.New("eth_call failed")
	if out := w.run(t, m); len(w.sent) != 2 || !strings.Contains(out, "reference price unreadable") {
		t.Fatalf("an unreadable reference: %q, %d calls", out, len(w.sent))
	}
	w, m = newTRWorld(), &tokenRateMemory{}
	w.ref = nil
	if w.run(t, m); len(w.sent) != 2 {
		t.Fatal("a token without a reference was not updated")
	}
}

// Every failure is tried again at the same header after a pause, never each
// tick, and a refused dry run sends nothing.
func TestTokenRate_FailuresAreRetriedPaced(t *testing.T) {
	for name, brk := range map[string]func(*trWorld, bool){
		"proof":   func(w *trWorld, on bool) { w.proofErr = map[bool]error{true: errors.New("no proof")}[on] },
		"dry run": func(w *trWorld, on bool) { w.simErr = map[bool]string{true: "refused"}[on] },
		"submit":  func(w *trWorld, on bool) { w.submitErr = map[bool]error{true: errors.New("no RC")}[on] },
	} {
		w, m := newTRWorld(), &tokenRateMemory{}
		brk(w, true)
		if out := w.run(t, m); !strings.Contains(out, "not updated") || len(w.sent) != 0 {
			t.Fatalf("%s: %q, %d calls", name, out, len(w.sent))
		}
		w.now = w.now.Add(20 * time.Second)
		if out := w.run(t, m); out != "" || w.proofs != 1 {
			t.Fatalf("%s: retried at once (%q, %d proofs)", name, out, w.proofs)
		}
		brk(w, false)
		w.now = w.now.Add(time.Minute)
		if w.run(t, m); len(w.sent) != 2 {
			t.Fatalf("%s: not sent once it works again", name)
		}
	}
	// Sent and never landed: again after tokenRateLand.
	w, m := newTRWorld(), &tokenRateMemory{}
	w.land = false
	w.run(t, m)
	w.now = w.now.Add(time.Minute)
	if w.run(t, m); len(w.sent) != 2 {
		t.Fatalf("sent again while the first may still land: %d calls", len(w.sent))
	}
	w.now = w.now.Add(tokenRateLand)
	if w.run(t, m); len(w.sent) != 4 {
		t.Fatalf("a lost update was not sent again: %d calls", len(w.sent))
	}
}

// A bridge without a feed (the live one before the update) costs one read a
// minute; a header too old to price from is left alone.
func TestTokenRate_QuietWithoutAFeedOrAFreshHeader(t *testing.T) {
	w, m := newTRWorld(), &tokenRateMemory{}
	w.noFeed = true
	for i := 0; i < 8; i++ { // two minutes of 15 s ticks
		if out := w.run(t, m); out != "" {
			t.Fatal(out)
		}
		w.now = w.now.Add(15 * time.Second)
	}
	if w.reads != 2 || w.proofs != 0 {
		t.Fatalf("%d reads, %d proofs", w.reads, w.proofs)
	}
	w, m = newTRWorld(), &tokenRateMemory{}
	w.headerAge = drainPricingMaxAge + time.Minute
	if out := w.run(t, m); out != "" || w.proofs != 0 {
		t.Fatalf("an old header: %q, %d proofs", out, w.proofs)
	}
}

// The Ethereum reads: the proof and the word at one block, and Chainlink's
// answers at that block, refused when stale.
func TestTokenRate_EthereumReads(t *testing.T) {
	fx := loadTRFixture(t)
	at := time.Unix(1_798_077_143, 0)
	ethUpdated, blocks := at.Add(-20*time.Minute).Unix(), map[string]int{}
	round := func(answer, updated int64) string {
		return "0x" + fmt.Sprintf("%064x%064x%064x%064x%064x", 1, answer, updated, updated, 1)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var blk string
		_ = json.Unmarshal(req.Params[len(req.Params)-1], &blk)
		blocks[blk]++
		var res any
		switch req.Method {
		case "eth_getProof":
			node := "0x" + fmt.Sprintf("%x", mustB64(fx.StorageProof))
			acct := "0x" + fmt.Sprintf("%x", mustB64(fx.AccountProof))
			res = map[string]any{"accountProof": []string{acct}, "storageProof": []map[string]any{{"key": "0x0", "value": fx.Slot0, "proof": []string{node}}}}
		case "eth_getStorageAt":
			res = "0x" + fmt.Sprintf("%064x", fx.word())
		case "eth_call":
			var c struct{ To, Data string }
			_ = json.Unmarshal(req.Params[0], &c)
			if c.Data != "0xfeaf968c" {
				t.Errorf("eth_call data %s", c.Data)
			}
			if strings.EqualFold(c.To, tokenRateReferences["usdc"].EthUSD) {
				res = round(152_807_000_000, ethUpdated)
			} else {
				res = round(99_975_335, at.Add(-20*time.Hour).Unix())
			}
		}
		_ = json.NewEncoder(rw).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": res})
	}))
	defer srv.Close()
	rpc := newEthRPC(srv.URL)
	acct, sp, word, err := fetchStorageWord(context.Background(), rpc, fx.Pool, 0, fx.Block)
	if err != nil || acct.Proof != fx.AccountProof || acct.BlockHeight != fx.Block || sp != fx.StorageProof || word.Cmp(fx.word()) != 0 {
		t.Fatalf("proof read: %v, block %d, word %x", err, acct.BlockHeight, word)
	}
	ref, err := referenceRate(context.Background(), rpc, tokenRateReferences["usdc"], fx.Block, at)
	if err != nil || ref.Int64() != 1_528_446_991 { // 1,528.07 / 0.99975335
		t.Fatalf("reference %v, %v", ref, err)
	}
	if len(blocks) != 1 || blocks[fmt.Sprintf("0x%x", fx.Block)] != 4 {
		t.Fatalf("reads at blocks %v, want all four at %d", blocks, fx.Block)
	}
	ethUpdated = at.Add(-4 * time.Hour).Unix()
	if _, err := referenceRate(context.Background(), rpc, tokenRateReferences["usdc"], fx.Block, at); err == nil {
		t.Fatal("a stale Chainlink answer was used")
	}
}

func mustB64(s string) []byte {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}
