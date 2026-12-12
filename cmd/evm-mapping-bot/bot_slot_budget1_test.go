package main

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"
)

// BOT-SLOT-BUDGET-1 (12-10, pre-mainnet): from consensus 0.20 a contract call is
// refused while the slot's user calls already used 15,000 RC; it is FAILED with
// "this slot's contract calls have used their 15000 RC; send the call again in a
// later slot" (go-vsc-node slot_call_budget.go). Anyone with ~15k RC can fill a
// slot ahead of a bot's map. Nothing is wrong with the deposit: the bot maps it
// again on a later tick instead of leaving it to the operator, as often as it
// takes (the griefer pays 15,000 per slot, the bot 100 per refusal).
func TestBOTSLOTBUDGET1_AMapRefusedForAFullSlotIsMappedAgain(t *testing.T) {
	l1 := newFakeL1()
	l2, gql, rpc, sub, cfg, vault := bridgeWorld(t, l1, 101)
	refusals := 0
	const full = 4 // more than mapVanishRetries and mapCostLimitRetries
	l2.status = func(string) string {
		if refusals < full {
			refusals++
			return "FAILED"
		}
		return "CONFIRMED"
	}
	l2.errMsg = func(string) string {
		return "this slot's contract calls have used their 15000 RC; send the call again in a later slot"
	}
	dep := ethDeposit(t, l1.block(101), vault, big.NewInt(1e18), nil)
	cp := &Checkpoint{LastScannedBlock: 100, SentWithdrawals: map[string]SentTx{}, BlockRetries: map[uint64]int{}, PendingMaps: map[string]PendingMap{}}
	tick := func() {
		t.Helper()
		if err := runOnce(context.Background(), rpc, gql, sub, cp, cfg, "vsc1bridge-primary"); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3*full+4 && !(refusals == full && len(cp.PendingMaps) == 0 && len(cp.DeadLetters) == 0 && len(l2.submitted) > full); i++ {
		tick()
		for _, dl := range cp.DeadLetters {
			if !dl.AutoRetry {
				t.Fatalf("tick %d: the deposit was left to the operator after a full-slot refusal: %+v", i, dl)
			}
		}
		if rep := newBotHealthReport(cp); strings.Contains(rep, "dead-lettered") {
			t.Fatalf("tick %d: health reports a deposit for the operator: %s", i, rep)
		}
	}
	if refusals != full || len(l2.submitted) != full+1 {
		t.Fatalf("refusals %d, submissions %d; want %d refusals then one more map that lands", refusals, len(l2.submitted), full)
	}
	if len(cp.DeadLetters) != 0 || len(cp.PendingMaps) != 0 {
		t.Fatalf("after the map landed: dead letters %+v, pending %d; want none (deposit %s)", cp.DeadLetters, len(cp.PendingMaps), dep.Hash().Hex())
	}
}

// BOT-SLOT-BUDGET-1: a confirmSpend refused because its slot was full never
// ran. It is sent again next slot and not counted in ConfirmFailures, so a
// griefer filling slots cannot push the confirm out to the hour-long backoff.
// Any other on-chain failure still counts and backs off (B16).
func TestBOTSLOTBUDGET1_AConfirmRefusedForAFullSlotIsNotCounted(t *testing.T) {
	old := slotBudgetRetryDelay
	slotBudgetRetryDelay = 0
	defer func() { slotBudgetRetryDelay = old }()
	l2, rpc, gql, cp, cfg, sub := confirmWorld(t)
	status := "UNCONFIRMED"
	l2.status = func(string) string { return status }
	l2.errMsg = func(string) string {
		return "this slot's contract calls have used their 15000 RC; send the call again in a later slot"
	}
	tick := func() { handleConfirmations(context.Background(), rpc, gql, sub, cp, cfg) }

	tick()
	if len(l2.submitted) != 1 {
		t.Fatalf("first tick: %d submissions, want 1", len(l2.submitted))
	}
	for i := 0; i < 4; i++ {
		status = "FAILED"
		tick() // refused for a full slot: not counted, re-sent next slot
		e := cp.SentWithdrawals["0"]
		if e.ConfirmFailures != 0 || e.ConfirmTxId != "" {
			t.Fatalf("refusal %d: entry %+v; a full-slot refusal must not count", i+1, e)
		}
		status = "UNCONFIRMED"
		tick()
		if len(l2.submitted) != i+2 {
			t.Fatalf("refusal %d: %d submissions, want %d (sent again next slot)", i+1, len(l2.submitted), i+2)
		}
	}

	// Control: another failure counts and backs off as before.
	l2.errMsg = func(string) string { return "some other contract error" }
	status = "FAILED"
	tick()
	if e := cp.SentWithdrawals["0"]; e.ConfirmFailures != 1 || e.NextConfirmAt <= time.Now().Unix() {
		t.Fatalf("another failure: entry %+v; want it counted with a backoff", e)
	}
}
