package gateway

// GATEWAY-DUST-STARVE-1 (R1b row 26): the batch is the oldest 100 pending
// actions, and a Hive withdrawal had no minimum, so 0.001 withdrawals (RC only;
// the HBD comes back to their sender) queued ahead of everyone: on devnet 3,000
// of them made an honest payout 16x slower. From 0.20.0 dust (under 1.000) fills
// only what is left of a batch; nothing is refused.

import (
	"fmt"
	"slices"
	"testing"

	"vsc-node/lib/test_utils"
	systemconfig "vsc-node/modules/common/system-config"
	ledgerDb "vsc-node/modules/db/vsc/ledger"
)

func dustFlood(n int) []ledgerDb.ActionRecord {
	out := make([]ledgerDb.ActionRecord, 0, n+2)
	for i := 0; i < n; i++ {
		out = append(out, ledgerDb.ActionRecord{Id: fmt.Sprintf("dust%04d", i), Status: "pending", Amount: 1, Asset: "hbd",
			To: "hive:flooder", Type: "withdraw", BlockHeight: uint64(1 + i/10)})
	}
	// Two honest payouts that came after the flood: 5 HBD and exactly 1.000 HIVE.
	out = append(out,
		ledgerDb.ActionRecord{Id: "honest-hbd", Status: "pending", Amount: 5_000, Asset: "hbd", To: "hive:alice", Type: "withdraw", BlockHeight: 500},
		ledgerDb.ActionRecord{Id: "honest-hive", Status: "pending", Amount: 1_000, Asset: "hive", To: "hive:bob", Type: "withdraw", BlockHeight: 501})
	return out
}

func runDustBatch(t *testing.T, consensus uint64, actions []ledgerDb.ActionRecord) (paid []string, ops []string) {
	t.Helper()
	m := make(map[string]ledgerDb.ActionRecord, len(actions))
	for _, a := range actions {
		m[a.Id] = a
	}
	creator := &payoutCreator{}
	ms := &MultiSig{sconf: systemconfig.MocknetConfig(), ledgerActions: &test_utils.MockActionsDb{Actions: m}, hiveCreator: creator,
		accountClient: namedAcctClient{}, electionDb: electionAt(consensus)}
	if _, err := ms.executeActions(600); err != nil {
		t.Fatalf("executeActions: %v", err)
	}
	return creator.paid, creator.settled(t)
}

func TestDustLast_RealPayoutsGoFirst(t *testing.T) {
	flood := dustFlood(300)
	// 0.19: the batch is the oldest 100, all dust; the honest payouts wait.
	paid19, ops19 := runDustBatch(t, 19, flood)
	if len(ops19) != 100 || slices.Contains(ops19, "honest-hbd") || slices.Contains(ops19, "honest-hive") {
		t.Fatalf("0.19: %d ops, honest included=%v: want the oldest 100 (all dust)", len(ops19), slices.Contains(ops19, "honest-hbd"))
	}
	_ = paid19
	// 0.20: the two honest payouts lead the batch; dust fills the other 98.
	paid20, ops20 := runDustBatch(t, 20, flood)
	if len(ops20) != 100 || ops20[0] != "honest-hbd" || ops20[1] != "honest-hive" {
		t.Fatalf("0.20: ops %v...: want honest-hbd, honest-hive first", ops20[:3])
	}
	if paid20[0] != "alice" || paid20[1] != "bob" || paid20[2] != "flooder" {
		t.Fatalf("0.20: transfers %v...: want alice, bob, then dust", paid20[:3])
	}
	// Dust is still paid when there is room (nothing is refused).
	_, small := runDustBatch(t, 20, dustFlood(5))
	if len(small) != 7 {
		t.Fatalf("0.20 with room: %d ops, want all 7", len(small))
	}
}
