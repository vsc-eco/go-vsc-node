package dids_test

import (
	"encoding/json"
	"math/big"
	"testing"

	"vsc-node/lib/dids"
	"vsc-node/modules/common"
)

func eip712Convert(t *testing.T, v map[string]interface{}) (string, error, interface{}) {
	t.Helper()
	data, err := common.EncodeDagCbor(v)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var out string
	var panicked interface{}
	func() {
		defer func() { panicked = recover() }()
		td, cerr := dids.ConvertCBORToEIP712TypedData("vsc.network", data, "tx_container_v0", func(f float64) (*big.Int, error) { return big.NewInt(int64(f)), nil })
		err = cerr
		b, _ := json.Marshal(td.Data.Message)
		out = string(b)
	}()
	return out, err, panicked
}

// EIP712-ARRAYKEY-1 (H43, row 62): attacker-shaped payloads give an error, not
// a panic, and the same answer every run.
func TestEIP712ArrayKeyShapes(t *testing.T) {
	// A top-level single array-index key used to panic on the type assertion.
	if _, err, p := eip712Convert(t, map[string]interface{}{"_0_": "x"}); p != nil || err == nil {
		t.Fatalf("top-level list: panic %v, err %v (want an error, no panic)", p, err)
	}
	// Mixed index and named keys: one deterministic shape (an object).
	mixed := map[string]interface{}{"a": map[string]interface{}{"_0_": "x", "b": "y", "_1_": "z"}}
	first, err, p := eip712Convert(t, mixed)
	if p != nil {
		t.Fatalf("mixed keys panicked: %v", p)
	}
	for i := 0; i < 200; i++ {
		got, err2, p2 := eip712Convert(t, mixed)
		if p2 != nil || got != first || (err2 == nil) != (err == nil) {
			t.Fatalf("run %d differs: %q vs %q (panic %v)", i, got, first, p2)
		}
	}
}
