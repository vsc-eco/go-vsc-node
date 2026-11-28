package wasm_e2e

import (
	"encoding/json"
	"testing"

	"vsc-node/modules/db/vsc/elections"
	ledgerDb "vsc-node/modules/db/vsc/ledger"
	stateEngine "vsc-node/modules/state-processing"
)

// EPHEM-SNAPSHOT-AMPLIFY-1 / H36 (master row 31, the multiplier of
// COMPUTE-SLOT-OVERRUN-1, row 4): a contracts.call costs a fresh VM (~3.3 ms
// measured) but was charged only the callee's own gas. From 0.17.0 each one
// adds params.NESTED_CALL_OVERHEAD_GAS (250,000 gas = 2.5 RC). Same call,
// real chain path (TxVscCallContract.ExecuteTx), consensus 16 vs 17.
func TestNestedCallOverhead_ChainPath(t *testing.T) {
	rcAt := func(consensus uint64, action, payload string) (int64, bool, string) {
		ct := newPriceChain(t)
		ct.Deposit(writePricePayer, 100_000_000, ledgerDb.AssetHbd)
		ct.RegisterContract("vscpricea", writePricePayer, compiledContract(t))
		ct.RegisterContract("vscpriceb", writePricePayer, compiledContract(t))
		ct.ElectionDb.ElectionsByHeight = map[uint64]elections.ElectionResult{100: electionAt(consensus)}
		tx := stateEngine.TxVscCallContract{
			Self: stateEngine.TxSelf{TxId: "overhead-relay", BlockId: "abcdef", BlockHeight: 150,
				Timestamp: "2026-11-18T00:00:00", RequiredAuths: []string{writePricePayer}},
			NetId:      ct.StateEngine.SystemConfig().NetId(),
			ContractId: "vscpricea",
			Action:     action,
			Payload:    json.RawMessage(payload),
			RcLimit:    2_000_000,
		}
		res := tx.ExecuteTx(ct.ChainEngine(), ct.LedgerSession, ct.RcSession, ct.CallSession, writePricePayer)
		return res.RcUsed, res.Success, res.Ret
	}
	rc16, ok16, ret16 := rcAt(16, "relayCall", "vscpriceb,noop,x")
	rc17, ok17, ret17 := rcAt(17, "relayCall", "vscpriceb,noop,x")
	t.Logf("relayCall (one nested call): rc@0.16=%d (ok %v %q)  rc@0.17=%d (ok %v %q)", rc16, ok16, ret16, rc17, ok17, ret17)
	if !ok16 || !ok17 {
		t.Fatal("the relay call itself failed")
	}
	// The 100 RC minimum floors tiny calls; the overhead shows as soon as the
	// call is above it. Require the 0.17 charge to be at least the 0.16 one and,
	// when above the floor, exactly 2.5 RC (rounded up: +2 or +3) more.
	if rc17 < rc16 {
		t.Fatalf("0.17 charged less (%d) than 0.16 (%d)", rc17, rc16)
	}
	if rc16 > 100 && (rc17-rc16 < 2 || rc17-rc16 > 3) {
		t.Fatalf("overhead = %d RC, want 2-3 RC (250,000 gas)", rc17-rc16)
	}

	// A callee that does enough work to lift the call above the 100 RC floor
	// (writes 200 keys of 100 bytes), so the overhead shows: +2.5 RC.
	h16, okh16, reth16 := rcAt(16, "relayCall", "vscpriceb,manyKeys,k:200:100")
	h17, okh17, reth17 := rcAt(17, "relayCall", "vscpriceb,manyKeys,k:200:100")
	t.Logf("relayCall -> manyKeys: rc@0.16=%d (ok %v %q) rc@0.17=%d (ok %v %q)", h16, okh16, reth16, h17, okh17, reth17)
	if !okh16 || !okh17 || h16 <= 100 {
		t.Fatalf("setup: the relayed call must succeed above the 100 RC floor (got %d)", h16)
	}
	if d := h17 - h16; d < 2 || d > 3 {
		t.Fatalf("one nested call costs %d RC more at 0.17, want 2-3 (250,000 gas)", d)
	}
}
