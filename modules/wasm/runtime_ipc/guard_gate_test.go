package wasm_runtime

import (
	"context"
	"encoding/hex"
	"strings"
	"testing"

	"vsc-node/modules/db/vsc/contracts"
	wasm_context "vsc-node/modules/wasm/context"
	wasm_runtime "vsc-node/modules/wasm/runtime"
	wasm_types "vsc-node/modules/wasm/types"
)

// guardCtx turns the 0.19.0 admission guard on or off. Only
// WasmAdmissionGuardActive is implemented: every case below ends before the
// module runs, so no other context method is reached.
type guardCtx struct {
	wasm_context.ExecContextValue
	on bool
}

func (c guardCtx) WasmAdmissionGuardActive() bool { return c.on }
func (c guardCtx) TxComputeBudgetActive() bool    { return false }

func execWithGuard(code []byte, on bool) wasm_types.WasmResultStruct {
	w := New()
	w.Init()
	ctx := context.WithValue(
		context.WithValue(context.Background(), wasm_context.WasmExecCtxKey, wasm_context.ExecContextValue(guardCtx{on: on})),
		wasm_context.WasmExecCodeCtxKey, hex.EncodeToString(code))
	return w.Execute(ctx, 1_000_000, "main", "", wasm_runtime.Go)
}

// A module with one SIMD function and no exports: valid wasm 2.0, which
// WasmEdge 0.13.4 loads (SIMD is on by default there), so below 0.19.0 the
// call reaches the C++ loader and fails only on the missing "main" export.
var simdModule = []byte("\x00asm\x01\x00\x00\x00" +
	"\x01\x04\x01\x60\x00\x00" + // type: () -> ()
	"\x03\x02\x01\x00" + // function 0: type 0
	"\x0a\x17\x01\x15\x00" + // code: 1 body of 21 bytes, no locals
	"\xfd\x0c" + strings.Repeat("\x00", 16) + // v128.const 0
	"\x1a\x0b") // drop, end

func TestAdmissionGuardGatesTheLoader(t *testing.T) {
	cases := []struct {
		name   string
		code   []byte
		reason string
	}{
		{"not wasm", []byte("hello, not a module"), "not a wasm module"},
		{"SIMD", simdModule, "instruction not admitted"},
	}
	for _, c := range cases {
		off := execWithGuard(c.code, false)
		if off.ErrorCode == contracts.WASM_GUARD_REFUSED {
			t.Errorf("%s, below 0.19.0: refused by the guard, want the pre-0.19 path", c.name)
		}
		if off.Error == nil {
			t.Errorf("%s, below 0.19.0: no error (want WasmEdge's own failure)", c.name)
		}
		on := execWithGuard(c.code, true)
		if on.ErrorCode != contracts.WASM_GUARD_REFUSED || on.Error == nil || *on.Error != "wasm admission refused: "+c.reason {
			t.Errorf("%s, from 0.19.0: code %q error %v, want %q / %q", c.name, on.ErrorCode, deref(on.Error), contracts.WASM_GUARD_REFUSED, c.reason)
		}
		t.Logf("%s: below 0.19.0 %s (%s); from 0.19.0 %s (%s)", c.name, off.ErrorCode, deref(off.Error), on.ErrorCode, deref(on.Error))
	}
}

func deref(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

func (c guardCtx) EphemCallPricedActive() bool { return false }
func (c guardCtx) ContractInfoActive() bool    { return false }
