package sdk

import (
	"context"
	"math/big"
	"math/rand"
	"strings"
	"testing"
	"time"

	wasm_context "vsc-node/modules/wasm/context"
)

// isDecimal must accept exactly what big.Int.SetString accepts, or a node with
// this change answers a contract differently from one without it.
func TestIsDecimal_ExactlyWhatSetStringAccepts(t *testing.T) {
	same := func(s string) {
		t.Helper()
		if _, ok := new(big.Int).SetString(s, 10); ok != isDecimal(s) {
			t.Fatalf("%q: SetString %v, isDecimal %v", s, ok, isDecimal(s))
		}
	}
	for _, s := range []string{"", "+", "-", "0", "-0", "+0", "007", "+-1", "--1", "1-", "1+", " 1", "1 ", "1\n", "1_000", "_1", "1_",
		"0x10", "0b1", "0o7", "1e5", "1.0", ".5", "1.", "\x00", "1\x00", "\u0663", "\uff11", "Inf", "NaN", "-007", strings.Repeat("9", 5000)} {
		same(s)
	}
	rng := rand.New(rand.NewSource(24))
	const alphabet = "0123456789012345678901234567890123456789+-_. xeabop\x00\u0663"
	letters := []rune(alphabet)
	for i := 0; i < 400_000; i++ {
		b := make([]rune, rng.Intn(9))
		for j := range b {
			b[j] = letters[rng.Intn(len(letters))]
		}
		same(string(b))
	}
}

// Long input is refused or passed on without decoding it.
func TestHostCalls_LongInputIsNotDecoded(t *testing.T) {
	n := 3_000_000
	fees := SdkNamespaces["system"]["pendulum_apply_swap_fees"].(func(context.Context, any) SdkResult)
	verify := SdkNamespaces["system"]["verify_address"].(func(context.Context, any) SdkResult)
	nines := strings.Repeat("9", n)
	c := &bigSwapCtx{big: true}
	ctx := context.WithValue(context.Background(), wasm_context.WasmExecCtxKey, wasm_context.ExecContextValue(c))

	start := time.Now()
	fees(ctx, `{"asset_in":"hbd","asset_out":"eth","x":"`+nines+`","x_reserve":"`+nines+`","y_reserve":"`+nines+`"}`)
	if c.got == nil || c.got.XBig != nil || len(c.got.XDec) != n {
		t.Fatalf("the numbers must reach the applier unparsed")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("the fee call took %v before the applier", d)
	}

	start = time.Now()
	for _, a := range []string{
		"did:pkh:bip122:000000000019d6689c085ae165831e93:" + strings.Repeat("z", n),
		"did:pkh:bip122:000000000933ea01ad0ee984209779ba:" + strings.Repeat("z", n),
		"hive:" + strings.Repeat("a", n), "contract:vsc1" + strings.Repeat("z", n), "did:pkh:eip155:1:0x" + strings.Repeat("a", n),
	} {
		if r := verify(context.Background(), a); r.IsErr() || r.Unwrap().Result != "unknown" {
			t.Fatalf("%.40s...: %v", a, r)
		}
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("five long addresses took %v", d)
	}
}
