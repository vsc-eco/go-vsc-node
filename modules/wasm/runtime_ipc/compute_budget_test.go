package wasm_runtime

import (
	"context"
	"encoding/hex"
	"testing"

	"vsc-node/modules/db/vsc/contracts"
	wasm_context "vsc-node/modules/wasm/context"
	wasm_runtime "vsc-node/modules/wasm/runtime"
)

// budgetCtx is a call tree's compute budget (consensus 0.19.0, row 4) as the
// runtime sees it. The contract below makes no host calls, so no other context
// method is reached.
type budgetCtx struct {
	wasm_context.ExecContextValue
	active bool
	limit  uint
	used   uint
}

func (c *budgetCtx) WasmAdmissionGuardActive() bool { return false }
func (c *budgetCtx) TxComputeBudgetActive() bool    { return c.active }
func (c *budgetCtx) InstrLimit() uint               { return c.limit }
func (c *budgetCtx) SetInstrUsage(n uint)           { c.used = n }

// spinModule exports memory, alloc (returns 16) and main, which loops forever:
// only a cost limit stops it.
var spinModule = []byte("\x00asm\x01\x00\x00\x00" +
	"\x01\x06\x01\x60\x01\x7f\x01\x7f" + // type 0: (i32) -> (i32)
	"\x03\x03\x02\x00\x00" + // alloc, main: type 0
	"\x05\x03\x01\x00\x01" + // memory: 1 page
	"\x07\x19\x03" + // exports
	"\x06memory\x02\x00" +
	"\x05alloc\x00\x00" +
	"\x04main\x00\x01" +
	"\x0a\x10\x02" + // code: 2 bodies, 16 bytes
	"\x04\x00\x41\x10\x0b" + // alloc: i32.const 16
	"\x09\x00\x03\x40\x0c\x00\x0b\x41\x00\x0b") // main: loop { br 0 }; i32.const 0

func spin(t *testing.T, gas uint, c *budgetCtx) uint {
	t.Helper()
	w := New()
	w.Init()
	ctx := context.WithValue(
		context.WithValue(context.Background(), wasm_context.WasmExecCtxKey, wasm_context.ExecContextValue(c)),
		wasm_context.WasmExecCodeCtxKey, hex.EncodeToString(spinModule))
	res := w.Execute(ctx, gas, "main", "", wasm_runtime.Go)
	if res.ErrorCode != contracts.GAS_LIMIT_HIT {
		t.Fatalf("want GAS_LIMIT_HIT, got %q (%v)", res.ErrorCode, deref(res.Error))
	}
	return res.Gas
}

func within(got, want uint) bool { return got >= want && got <= want+want/100+1000 }

// Below 0.19.0 only gas stops the loop; from 0.19.0 the call tree's remaining
// instruction budget stops it when that is lower, and the VM's final cost is
// reported back for the caller of a nested call to deduct.
func TestComputeBudgetBoundsTheVM(t *testing.T) {
	const gas, budget = 40_000_000, 10_000_000
	off := spin(t, gas, &budgetCtx{active: false, limit: budget})
	if !within(off, gas) {
		t.Fatalf("below 0.19.0: stopped at %d, want about the gas %d", off, gas)
	}
	on := &budgetCtx{active: true, limit: budget}
	got := spin(t, gas, on)
	if !within(got, budget) {
		t.Fatalf("from 0.19.0: stopped at %d, want about the budget %d", got, budget)
	}
	if !within(on.used, budget) {
		t.Fatalf("final instruction cost reported %d, want about %d", on.used, budget)
	}
	// Gas lower than the budget: gas still wins.
	if g := spin(t, 5_000_000, &budgetCtx{active: true, limit: budget}); !within(g, 5_000_000) {
		t.Fatalf("gas below the budget: stopped at %d, want about 5000000", g)
	}
	t.Logf("below 0.19.0 stopped at %d (gas %d); from 0.19.0 at %d (budget %d)", off, gas, got, budget)
}

func (c *budgetCtx) EphemCallPricedActive() bool { return false }
func (c *budgetCtx) ContractInfoActive() bool    { return false }
