package gateway

// Row 11 (NEW-GW-2) funds policy + #329 C, owner 11-28 ("never lost, never
// stuck"): from consensus 0.17.0 a withdrawal Hive can never pay is REFUNDED to
// its sender (listed under refunded_ops, never in ops) instead of being settled
// as paid with no transfer (its amount kept by the gateway wallet) or left
// pending for ever (#329 C under GatewaySettlementParityHeight). Below 0.17 the
// batch is byte-identical to before.

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"vsc-node/lib/test_utils"
	systemconfig "vsc-node/modules/common/system-config"
	"vsc-node/modules/db/vsc/elections"
	ledgerDb "vsc-node/modules/db/vsc/ledger"
	stateEngine "vsc-node/modules/state-processing"
)

func electionAt(consensus uint64) *test_utils.MockElectionDb {
	e := elections.ElectionResult{}
	e.Epoch = 1
	e.ProtocolVersion = consensus
	return &test_utils.MockElectionDb{ElectionsByHeight: map[uint64]elections.ElectionResult{1: e}}
}

type refundHeader struct {
	Ops         []string `json:"ops"`
	RefundedOps []string `json:"refunded_ops"`
}

func runRefundBatch(t *testing.T, consensus uint64, parity bool, actions ...ledgerDb.ActionRecord) (*payoutCreator, refundHeader) {
	t.Helper()
	m := make(map[string]ledgerDb.ActionRecord, len(actions))
	for _, a := range actions {
		m[a.Id] = a
	}
	creator := &payoutCreator{}
	var conf systemconfig.SystemConfig = systemconfig.MocknetConfig()
	if parity {
		conf = parityConf{SystemConfig: systemconfig.MocknetConfig(), height: 20}
	}
	ms := &MultiSig{sconf: conf, ledgerActions: &test_utils.MockActionsDb{Actions: m}, hiveCreator: creator,
		accountClient: namedAcctClient{missing: map[string]bool{"nonexistzz123": true}}, electionDb: electionAt(consensus)}
	if _, err := ms.executeActions(20); err != nil {
		t.Fatalf("executeActions: %v", err)
	}
	var h refundHeader
	if err := json.Unmarshal([]byte(creator.headerJSON), &h); err != nil {
		t.Fatalf("header %q: %v", creator.headerJSON, err)
	}
	return creator, h
}

func unpayableBatch() []ledgerDb.ActionRecord {
	return []ledgerDb.ActionRecord{
		gwWithdraw("ok", "alice", "fine"),
		gwWithdraw("noacct", "nonexistzz123", "x"),
		gwWithdraw("badname", "ab.cde", "x"),
		gwWithdraw("bigmemo", "bob", strings.Repeat("m", hiveMaxMemoSize)),
		{Id: "eth", Status: "pending", Amount: 1000, Asset: "hbd", To: "eth:0x000000000000000000000000000000000000dEaD", Type: "withdraw", BlockHeight: 1},
	}
}

func TestWithdrawRefund_UnpayableIsRefundedFrom017(t *testing.T) {
	for _, parity := range []bool{false, true} {
		// A (0.16): settled as paid with no transfer (pre-parity) -- the user's
		// funds stay in the gateway wallet -- or, under parity, the eth one is
		// left out entirely (pending for ever).
		creatorA, hA := runRefundBatch(t, 16, parity, unpayableBatch()...)
		if len(hA.RefundedOps) != 0 || strings.Contains(creatorA.headerJSON, "refunded_ops") {
			t.Fatalf("parity=%v 0.16: header %s carries refunded_ops; the pre-0.17 header must be unchanged", parity, creatorA.headerJSON)
		}
		if !parity && !slices.Contains(hA.Ops, "noacct") {
			t.Fatalf("0.16 pre-parity: the unpayable withdrawal is no longer settled (%v): below 0.17 nothing may change", hA.Ops)
		}
		// B (0.17): only the payable one is paid and listed as paid; every
		// unpayable one is refunded, none is left pending.
		creatorB, hB := runRefundBatch(t, 17, parity, unpayableBatch()...)
		if got := strings.Join(creatorB.paid, ","); got != "alice" {
			t.Fatalf("parity=%v 0.17: transfers built for %q, want only alice", parity, got)
		}
		if !slices.Equal(hB.Ops, []string{"ok"}) {
			t.Fatalf("parity=%v 0.17: ops %v, want [ok]: an unpaid withdrawal must never be settled as paid", parity, hB.Ops)
		}
		want := []string{"bigmemo", "badname", "eth", "noacct"}
		got := append([]string(nil), hB.RefundedOps...)
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("parity=%v 0.17: refunded_ops %v, want %v", parity, hB.RefundedOps, want)
		}
		// The ingest decoder reads the refund list back intact.
		upd, settle, err := stateEngine.SettleActionHeader([]byte(creatorB.headerJSON), false)
		if err != nil || !settle || len(upd.RefundedOps) != len(want) {
			t.Fatalf("parity=%v 0.17: the ingest reads %v (settle=%v err=%v)", parity, upd.RefundedOps, settle, err)
		}
	}
}

// A batch with nothing unpayable is byte-identical at 0.16 and 0.17.
func TestWithdrawRefund_HeaderUnchangedWithoutUnpayable(t *testing.T) {
	batch := []ledgerDb.ActionRecord{gwWithdraw("w1", "alice", "a"), gwWithdraw("w2", "bob", "b")}
	a, _ := runRefundBatch(t, 16, false, batch...)
	b, _ := runRefundBatch(t, 17, false, batch...)
	if a.headerJSON != b.headerJSON || strings.Join(a.paid, ",") != strings.Join(b.paid, ",") {
		t.Fatalf("0.16 header %s vs 0.17 header %s: a batch with nothing to refund must not change", a.headerJSON, b.headerJSON)
	}
}

// The existence lookup failing (nil map) refunds nothing: an account that may
// well exist is never refunded on a guess; the batch is what it was before.
func TestWithdrawRefund_LookupFailureRefundsNothing(t *testing.T) {
	m := map[string]ledgerDb.ActionRecord{"w": gwWithdraw("w", "nonexistzz123", "x")}
	creator := &payoutCreator{}
	ms := &MultiSig{sconf: systemconfig.MocknetConfig(), ledgerActions: &test_utils.MockActionsDb{Actions: m}, hiveCreator: creator,
		accountClient: namedAcctClient{err: errors.New("rpc down")}, electionDb: electionAt(17)}
	if _, err := ms.executeActions(20); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(creator.headerJSON, "refunded_ops") {
		t.Fatalf("a failed existence lookup refunded a withdrawal: %s", creator.headerJSON)
	}
}
