package wasm_runtime

import (
	"context"
	"encoding/hex"
	"strings"
	"testing"

	"vsc-node/modules/db/vsc/contracts"
	wasm_context "vsc-node/modules/wasm/context"
	"vsc-node/modules/wasm/guard"
	wasm_runtime "vsc-node/modules/wasm/runtime"
	wasm_types "vsc-node/modules/wasm/types"
)

type infoCtx struct {
	wasm_context.ExecContextValue
	info, guard bool
}

func (c infoCtx) WasmAdmissionGuardActive() bool { return c.guard }
func (c infoCtx) TxComputeBudgetActive() bool    { return false }
func (c infoCtx) EphemCallPricedActive() bool    { return false }
func (c infoCtx) ContractInfoActive() bool       { return c.info }

// importModule imports one (i32) -> i32 function from "sdk" and exports memory,
// alloc and main; main returns without calling the import.
func importModule(name string) []byte {
	section := func(id byte, body string) string { return string([]byte{id, byte(len(body))}) + body }
	str := func(s string) string { return string([]byte{byte(len(s))}) + s }
	return []byte("\x00asm\x01\x00\x00\x00" +
		section(1, "\x01\x60\x01\x7f\x01\x7f") +
		section(2, "\x01"+str("sdk")+str(name)+"\x00\x00") +
		section(3, "\x02\x00\x00") +
		section(5, "\x01\x00\x01") +
		section(7, "\x03"+str("memory")+"\x02\x00"+str("alloc")+"\x00\x01"+str("main")+"\x00\x02") +
		section(10, "\x02\x04\x00\x41\x10\x0b\x04\x00\x41\x00\x0b"))
}

func execImport(name string, c infoCtx) wasm_types.WasmResultStruct {
	w := New()
	w.Init()
	ctx := context.WithValue(
		context.WithValue(context.Background(), wasm_context.WasmExecCtxKey, wasm_context.ExecContextValue(c)),
		wasm_context.WasmExecCodeCtxKey, hex.EncodeToString(importModule(name)))
	return w.Execute(ctx, 1_000_000, "main", "", wasm_runtime.Go)
}

// Anyone can deploy a contract that imports contracts.info the day the release
// is out. Until 0.21.0 is chain-active half the fleet has never heard of the
// function, so an upgraded node must fail that contract exactly as they do:
// same code, same text, same gas. The reference is a name no binary knows.
func TestContractInfoIsAbsentBelow021(t *testing.T) {
	const real, unknown = "contracts.info", "contracts.infq"
	if err := guard.Check(importModule(real)); err != nil {
		t.Fatalf("setup: the admission guard refuses the module: %v", err)
	}
	for _, guardOn := range []bool{false, true} {
		below, ref := execImport(real, infoCtx{guard: guardOn}), execImport(unknown, infoCtx{guard: guardOn})
		if ref.Error == nil || ref.ErrorCode != contracts.WASM_INIT_ERROR {
			t.Fatalf("setup: an unknown import gives %q (%v), want %q", ref.ErrorCode, deref(ref.Error), contracts.WASM_INIT_ERROR)
		}
		if below.ErrorCode != ref.ErrorCode || below.Gas != ref.Gas ||
			deref(below.Error) != strings.ReplaceAll(deref(ref.Error), unknown, real) {
			t.Errorf("guard %v: below 0.21.0 contracts.info gives %q %q gas %d, an unknown name %q %q gas %d",
				guardOn, below.ErrorCode, deref(below.Error), below.Gas, ref.ErrorCode, deref(ref.Error), ref.Gas)
		}
		if on := execImport(real, infoCtx{info: true, guard: guardOn}); on.ErrorCode == contracts.WASM_INIT_ERROR {
			t.Errorf("guard %v: from 0.21.0 the module still does not instantiate: %s", guardOn, deref(on.Error))
		}
		t.Logf("guard %v: below 0.21.0 %s (%s), gas %d", guardOn, below.ErrorCode, deref(below.Error), below.Gas)
	}
}
