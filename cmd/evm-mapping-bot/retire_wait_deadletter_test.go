package main

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	"vsc-node/lib/btcvault"
)

// BOT-DEADLETTER-PURGE-STUCK-1: a dead letter no longer holds the purge of an
// Inactive generation (NEW-BOT-6 row 113 made every live one hold it until the
// operator acted). The bot retries it on a backoff and alerts near the purge.
func TestS5_RetireDoesNotWaitForDeadLetters(t *testing.T) {
	l1 := newFakeL1()
	_, gql, _, _, cfg, _ := bridgeWorld(t, l1, 101)
	view := vaultView{Registry: true, Gens: []vaultGen{
		{Gen: 0, Status: btcvault.VaultStatusInactive, Address: "0x00000000000000000000000000000000000000a0"},
		{Gen: 1, Status: btcvault.VaultStatusActive, Address: "0x00000000000000000000000000000000000000a1"},
	}}
	for _, dl := range []DeadLetter{
		{Block: 42, DepositTx: "0xdead", Reason: "proof failed"},                                                             // from before the Vault field
		{Block: 43, DepositTx: "0xbeef", Reason: "map failed on chain", Vault: "0x00000000000000000000000000000000000000a0"}, // to the Inactive generation
	} {
		cp := &Checkpoint{LastScannedBlock: 101, DeadLetters: []DeadLetter{dl}}
		if why := retireWait(context.Background(), gql, cp, cfg, view); why != "" {
			t.Fatalf("dead letter %s held the purge: why=%q", dl.DepositTx, why)
		}
	}
	// The holds for deposits in flight stay.
	cp := &Checkpoint{LastScannedBlock: 101, PendingMaps: map[string]PendingMap{"m1": {Block: 44, DepositTx: "0xf00d", Vault: "0x00000000000000000000000000000000000000a0"}}}
	if why := retireWait(context.Background(), gql, cp, cfg, view); !strings.Contains(why, "0xf00d") {
		t.Fatalf("a pending map to the Inactive generation did not hold the purge: why=%q", why)
	}
}

func TestS5_BackoffIsOneHourDoublingToADay(t *testing.T) {
	want := []time.Duration{time.Hour, 2 * time.Hour, 4 * time.Hour, 8 * time.Hour, 16 * time.Hour, 24 * time.Hour, 24 * time.Hour, 24 * time.Hour}
	for i, w := range want {
		if got := mapRetryBackoff(i + 1); got != w {
			t.Fatalf("try %d: backoff %s, want %s", i+1, got, w)
		}
	}
	// ~31 days of mainnet purge window at most ~35 tries.
	total, n := time.Duration(0), 0
	for total < 31*24*time.Hour {
		n++
		total += mapRetryBackoff(n)
	}
	if n > 36 {
		t.Fatalf("%d tries in 31 days, want at most ~35", n)
	}
}

// The purge alarm: a dead letter to an Inactive generation within 7 days of
// its mainnet purge (InactiveHeight + 216,000 + 7,200), one to a Purged
// generation, and one with no recorded vault while a purge is that close.
func TestS5_PurgeAlarms(t *testing.T) {
	a, b, c := "0x00000000000000000000000000000000000000a0", "0x00000000000000000000000000000000000000b0", "0x00000000000000000000000000000000000000c0"
	gens := []vaultGen{
		{Gen: 0, Status: btcvault.VaultStatusInactive, Address: a, InactiveHeight: 1000},
		{Gen: 1, Status: btcvault.VaultStatusPurged, Address: b},
		{Gen: 2, Status: btcvault.VaultStatusActive, Address: c},
	}
	purgeAt := uint64(1000 + 216_000 + 7_200)
	edge := purgeAt - 7*7_200
	toA := DeadLetter{Block: 1, DepositTx: "0xaa", Vault: a, Reason: "r"}
	if got := deadLetterPurgeAlarms([]DeadLetter{toA, toA}, gens, 1, edge-1); len(got) != 0 {
		t.Fatalf("8 days before the purge: %v, want no alarm", got)
	}
	got := deadLetterPurgeAlarms([]DeadLetter{toA, toA}, gens, 1, edge)
	if len(got) != 1 || !strings.Contains(got[0], "0xaa") || !strings.Contains(got[0], "224200") {
		t.Fatalf("7 days before the purge: %v, want one alarm with the purge height", got)
	}
	if got := deadLetterPurgeAlarms([]DeadLetter{{Block: 2, DepositTx: "0xbb", Vault: b}}, gens, 1, 0); len(got) != 1 || !strings.Contains(got[0], "recover it by hand") {
		t.Fatalf("to a Purged generation: %v, want the hand-recovery alarm", got)
	}
	if got := deadLetterPurgeAlarms([]DeadLetter{{Block: 3, DepositTx: "0xcc", Vault: c}}, gens, 1, edge); len(got) != 0 {
		t.Fatalf("to the Active generation: %v, want none", got)
	}
	unknown := DeadLetter{Block: 4, DepositTx: "0xdd"}
	if got := deadLetterPurgeAlarms([]DeadLetter{unknown}, gens, 1, edge-1); len(got) != 0 {
		t.Fatalf("no vault, no purge close: %v, want none", got)
	}
	if got := deadLetterPurgeAlarms([]DeadLetter{unknown}, gens, 1, edge); len(got) != 1 || !strings.Contains(got[0], "no recorded vault") {
		t.Fatalf("no vault, a purge close: %v, want the unknown-generation alarm", got)
	}
	// Off mainnet the whole purge wait is the window: alarmed from the Inactive height.
	if got := deadLetterPurgeAlarms([]DeadLetter{toA}, gens, 11155111, 1000); len(got) != 1 {
		t.Fatalf("testnet, at the Inactive height: %v, want the alarm", got)
	}
	// The alarm makes /health unhealthy.
	h := &botHealth{lastTickAt: time.Now(), scannedAt: time.Now(), staleAfter: time.Hour, scanStale: time.Hour}
	cp := &Checkpoint{DeadLetters: []DeadLetter{toA}, purgeAlarms: got}
	h.recordTick(time.Now(), nil, cp)
	if r := h.report(time.Now()); r.Status != "unhealthy" || r.RetryingMaps != 0 || r.DeadLetters != 1 {
		t.Fatalf("report %+v, want unhealthy with the alarm", r)
	}
}

// The requeue: a dead letter waits out its backoff (an operator's /retry does
// not), stops at its generation's purge, and waits while the bot is short of RC.
func TestS5_RequeueWaitsItsBackoffAndStopsAtThePurge(t *testing.T) {
	l1 := newFakeL1()
	_, _, rpc, _, cfg, vault := bridgeWorld(t, l1, 101)
	dep := ethDeposit(t, l1.block(101), vault, big.NewInt(1e18), nil)
	v := strings.ToLower(vault.Hex())
	cfg.VaultGens = []vaultGen{{Gen: 0, Status: btcvault.VaultStatusActive, Address: v}}
	later := time.Now().Add(time.Hour).Unix()
	mk := func(retryAt int64) *Checkpoint {
		return &Checkpoint{DeadLetters: []DeadLetter{{Block: 101, DepositTx: dep.Hash().Hex(), Reason: "map failed on chain", AutoRetry: true, Vault: v, RetryAt: retryAt}}}
	}

	cp := mk(later)
	requeueDeadLetters(rpc, cp, cfg, nil)
	if len(cp.DeadLetters) != 1 || len(cp.WaitingDeposits[101]) != 0 {
		t.Fatalf("on its backoff: dead %+v waiting %v, want it kept waiting", cp.DeadLetters, cp.WaitingDeposits[101])
	}
	r := &deadLetterRetries{queued: map[string]bool{dep.Hash().Hex(): true}}
	requeueDeadLetters(rpc, cp, cfg, r)
	if len(cp.DeadLetters) != 0 || len(cp.WaitingDeposits[101]) != 1 {
		t.Fatalf("operator /retry during the backoff: dead %+v waiting %v, want it re-queued", cp.DeadLetters, cp.WaitingDeposits[101])
	}

	cp = mk(time.Now().Add(-time.Second).Unix())
	cp.rcShort = true
	requeueDeadLetters(rpc, cp, cfg, nil)
	if len(cp.DeadLetters) != 1 {
		t.Fatalf("bot short of RC: dead %+v, want it kept", cp.DeadLetters)
	}
	cp.rcShort = false
	requeueDeadLetters(rpc, cp, cfg, nil)
	if len(cp.DeadLetters) != 0 || len(cp.WaitingDeposits[101]) != 1 {
		t.Fatalf("backoff over: dead %+v waiting %v, want it re-queued", cp.DeadLetters, cp.WaitingDeposits[101])
	}

	cfg.VaultGens[0].Status = btcvault.VaultStatusPurged
	cp = mk(0)
	requeueDeadLetters(rpc, cp, cfg, nil)
	if len(cp.DeadLetters) != 1 || cp.DeadLetters[0].AutoRetry || len(cp.WaitingDeposits[101]) != 0 {
		t.Fatalf("generation purged: dead %+v waiting %v, want it kept for hand recovery, no retry", cp.DeadLetters, cp.WaitingDeposits[101])
	}
}

// End to end: a map that fails on chain for a reason that may pass is mapped
// again by the bot after its backoff and, once it lands, the count clears; a
// never-creditable one (token not registered) is the operator's.
func TestS5_AFailedMapIsMappedAgainAfterItsBackoff(t *testing.T) {
	l1 := newFakeL1()
	l2, gql, rpc, sub, cfg, vault := bridgeWorld(t, l1, 101)
	status, msg := "FAILED", "proof_failed: merkle proof verification failed"
	l2.status = func(string) string { return status }
	l2.errMsg = func(string) string { return msg }
	l2.rc = map[string]int64{sub.did.String(): 1_000_000} // retries wait while the bot is short of RC
	ethDeposit(t, l1.block(101), vault, big.NewInt(1e18), nil)
	cp := &Checkpoint{LastScannedBlock: 100, SentWithdrawals: map[string]SentTx{}, BlockRetries: map[uint64]int{}, PendingMaps: map[string]PendingMap{}}
	tick := func() {
		t.Helper()
		if err := runOnce(context.Background(), rpc, gql, sub, cp, cfg, "vsc1bridge-primary"); err != nil {
			t.Fatal(err)
		}
	}
	tick()
	tick()
	if n := mapCalls(t, l2); n != 1 || len(cp.DeadLetters) != 1 || cp.DeadLetters[0].Vault != strings.ToLower(vault.Hex()) || cp.MapRetries[strings.ToLower(cp.DeadLetters[0].DepositTx)] != 1 {
		t.Fatalf("%d map calls, dead %+v retries %v; want one map, one dead letter with its vault, try 1", n, cp.DeadLetters, cp.MapRetries)
	}
	cp.DeadLetters[0].RetryAt = time.Now().Add(-time.Second).Unix() // the hour passes
	status = "CONFIRMED"
	tick()
	tick()
	if n := mapCalls(t, l2); n != 2 || len(cp.DeadLetters) != 0 || len(cp.MapRetries) != 0 {
		t.Fatalf("after the backoff: %d map calls, dead %+v retries %v; want it mapped again and cleared", n, cp.DeadLetters, cp.MapRetries)
	}

	l1 = newFakeL1()
	l2, gql, rpc, sub, cfg, vault = bridgeWorld(t, l1, 101)
	l2.status = func(string) string { return "FAILED" }
	l2.errMsg = func(string) string { return "input_error: token not registered" }
	ethDeposit(t, l1.block(101), vault, big.NewInt(1e18), nil)
	cp = &Checkpoint{LastScannedBlock: 100, SentWithdrawals: map[string]SentTx{}, BlockRetries: map[uint64]int{}, PendingMaps: map[string]PendingMap{}}
	tick()
	tick()
	if len(cp.DeadLetters) != 1 || cp.DeadLetters[0].AutoRetry {
		t.Fatalf("token not registered: dead %+v, want it for the operator", cp.DeadLetters)
	}
}
