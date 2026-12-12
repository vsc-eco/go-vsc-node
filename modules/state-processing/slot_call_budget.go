package state_engine

import (
	"fmt"
	"strings"

	"vsc-node/modules/common/params"
	"vsc-node/modules/db/vsc/contracts"
)

// Slot call budget (consensus 0.20.0, COMPUTE-PER-BLOCK-UNBOUNDED-1).
//
// MAX_TX_COMPUTE_RC bounds one call, but nothing bounded how many calls a slot
// runs: every node runs the slot's calls one after another, so a payer with
// enough RC kept every node busy past the slot (90 capped calls held a devnet
// ~10 min with no blocks). From 0.20.0 the RC that user calls use in a slot is
// summed, and once it reaches params.MAX_SLOT_CALL_RC the slot's later calls
// fail before they run. The next slot starts from zero.
//
// A refused call is charged 100 RC, what every call that fails before it runs
// is charged (TxVscCallContract.ExecuteTx: wrong net, payload too large,
// contract not found, under the RC minimum), and from 0.18.0 only if the payer
// has it (ChargeRc, RC-TREADMILL-1). Free refusals would let a payer whose
// calls filled a slot add up to MAX_BLOCK_L2_TXS more calls to each block at
// no cost; before 0.20.0 each of them cost at least 100 RC. The 100 RC is not
// counted toward the budget: a refused call runs nothing.
//
// Precedent: Chainflip gives user extrinsics half of 2 s of compute per 6 s
// block, and its validators' witness extrinsics run in a separate class
// (state-chain/runtime/src/configs.rs:563-576, cf-witnesser lib.rs:442);
// THORChain processes at most MaxSwapsPerBlock swaps a block
// (constants_v1.go:58-59).
//
// Which calls count: every call op whose RC payer is not an oracle DID. Oracle
// calls are signed by 2/3 of the elected nodes (BLS) and already bypass RC
// (rc-system.go GetAvailableRCs / CanConsume); refusing them would hold up the
// chain relays behind user calls.
//
// What counts: result.RcUsed, the RC the call is charged, which every node
// computes the same. A call runs while the slot's total is below the budget,
// so the last call that runs can take the total past it by at most one call.
//
// The total lives in memory, keyed by the slot height ExecuteBatch runs under.
// A node restarted in the middle of a slot starts it from zero, so in a slot
// that reached the budget it may run a call its peers refused. If the slot's
// block landed before the restart, the node never sees that slot done, so it
// runs the slot's later calls at the next slot change, under the next slot's
// total, and there it may refuse a call its peers run. That only changes the
// outputs it computes itself, for one or two slots: signers rebuild each block
// and compare CIDs (blockProducer.go HandleBlockMsg), and every node takes
// contract state and the ledger from the block (ContractOutput.Ingest,
// Oplog.ExecuteTx), so the restarted node does not sign those blocks and
// follows the chain after them. The same node already loses the slot's RC map
// and queued calls on a restart (RC-SLOT-RESTART-1); a call it runs that its
// peers refused adds that call's RcUsed, not 100 RC, to that drift.

// slotCallBudgetCounts reports whether a call paid by payer counts toward,
// and can be refused by, the slot call budget.
func slotCallBudgetCounts(payer string) bool {
	return !strings.HasPrefix(payer, "did:vsc:oracle:")
}

// slotCallBudgetFull reports whether a slot whose user calls have used `used`
// RC refuses its next call.
func slotCallBudgetFull(used int64) bool {
	return used >= params.MAX_SLOT_CALL_RC
}

// slotCallRcUsed returns the RC user calls have used in the slot at
// slotHeight, starting from zero when the slot changes.
func (se *StateEngine) slotCallRcUsed(slotHeight uint64) int64 {
	if se.slotCallRcSlot != slotHeight {
		se.slotCallRcSlot = slotHeight
		se.slotCallRc = 0
	}
	return se.slotCallRc
}

// addSlotCallRc adds a call's RC to the slot at slotHeight.
func (se *StateEngine) addSlotCallRc(slotHeight uint64, rc int64) {
	se.slotCallRc = se.slotCallRcUsed(slotHeight) + rc
}

// slotCallRefusedRc is what a refused call is charged: the 100 RC of a call
// that fails before it runs (errorToTxResult(..., 100) in ExecuteTx).
const slotCallRefusedRc = 100

// slotCallBudgetUsedResult is the result of a call the full budget refused:
// failed, charged slotCallRefusedRc, with the reason in its output.
func slotCallBudgetUsedResult() TxResult {
	code := contracts.SLOT_CALL_BUDGET_USED
	return TxResult{
		Success: false,
		Err:     &code,
		Ret: fmt.Sprintf("this slot's contract calls have used their %d RC; send the call again in a later slot",
			params.MAX_SLOT_CALL_RC),
		RcUsed: slotCallRefusedRc,
	}
}
