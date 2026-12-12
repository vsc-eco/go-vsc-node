package state_engine

import (
	"testing"

	"vsc-node/modules/common/params"
	"vsc-node/modules/db/vsc/contracts"
)

// COMPUTE-PER-BLOCK-UNBOUNDED-1 (0.20.0): the pieces of the slot call budget.
// The block path is covered end to end in modules/wasm/e2e
// (slot_call_budget_test.go).

func TestSlotCallBudget_FullAtTheBudgetNotBefore(t *testing.T) {
	if slotCallBudgetFull(params.MAX_SLOT_CALL_RC - 1) {
		t.Fatalf("one RC under the budget refused the next call")
	}
	if !slotCallBudgetFull(params.MAX_SLOT_CALL_RC) {
		t.Fatalf("a slot at the budget ran another call")
	}
	if slotCallBudgetFull(0) {
		t.Fatalf("an empty slot refused a call")
	}
}

func TestSlotCallBudget_OnlyOracleCallsAreLeftOut(t *testing.T) {
	for payer, want := range map[string]bool{
		"did:vsc:oracle:btc":  false,
		"did:vsc:oracle:eth":  false,
		"hive:alice":          true,
		"did:pkh:eip155:1:0x": true,
		"did:key:z6Mk":        true,
		"did:vsc:oracle":      true, // no chain suffix: not an oracle DID the RC system exempts
	} {
		if got := slotCallBudgetCounts(payer); got != want {
			t.Errorf("slotCallBudgetCounts(%q) = %v, want %v", payer, got, want)
		}
	}
}

func TestSlotCallBudget_CountsPerSlotAndStartsAgainInTheNext(t *testing.T) {
	se := &StateEngine{}
	se.addSlotCallRc(100, 9_000)
	se.addSlotCallRc(100, 7_000)
	if got := se.slotCallRcUsed(100); got != 16_000 {
		t.Fatalf("slot 100 used %d, want 16000", got)
	}
	if got := se.slotCallRcUsed(110); got != 0 {
		t.Fatalf("the next slot starts with %d used, want 0", got)
	}
	se.addSlotCallRc(110, 500)
	if got := se.slotCallRcUsed(110); got != 500 {
		t.Fatalf("slot 110 used %d, want 500", got)
	}
}

// A refused call pays what any call that fails before it runs pays, 100 RC:
// free refusals would let a payer whose calls filled a slot add calls to every
// block at no cost.
func TestSlotCallBudget_ARefusedCallPaysTheCallMinimum(t *testing.T) {
	r := slotCallBudgetUsedResult()
	if r.Success || r.RcUsed != 100 {
		t.Fatalf("refused call: success=%v rc=%d, want failed and 100 RC", r.Success, r.RcUsed)
	}
	if r.Err == nil || *r.Err != contracts.SLOT_CALL_BUDGET_USED || r.Ret == "" {
		t.Fatalf("refused call carries err=%v ret=%q, want %q and a reason", r.Err, r.Ret, contracts.SLOT_CALL_BUDGET_USED)
	}
}
