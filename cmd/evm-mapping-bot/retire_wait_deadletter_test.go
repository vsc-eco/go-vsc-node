package main

import (
	"context"
	"strings"
	"testing"

	"vsc-node/lib/btcvault"
)

// NEW-BOT-6 DEADLETTER-PURGE-STRAND (row 113): a live dead letter holds the
// purge of an Inactive generation (it may be that generation's deposit); with
// nothing to purge it holds nothing.
func TestRetireWaitHoldsForDeadLetters(t *testing.T) {
	view := vaultView{Registry: true, Gens: []vaultGen{
		{Gen: 0, Status: btcvault.VaultStatusInactive, Address: "0x00000000000000000000000000000000000000a0"},
		{Gen: 1, Status: btcvault.VaultStatusActive, Address: "0x00000000000000000000000000000000000000a1"},
	}}
	cp := &Checkpoint{DeadLetters: []DeadLetter{{Block: 42, DepositTx: "0xdead", Reason: "proof failed"}}}
	why := retireWait(context.Background(), nil, cp, EVMBotConfig{}, view)
	if !strings.Contains(why, "dead-lettered") || !strings.Contains(why, "0xdead") {
		t.Fatalf("an Inactive generation purged past a dead-lettered deposit: why=%q", why)
	}
	// No Inactive generation: nothing to purge, nothing held.
	active := vaultView{Registry: true, Gens: []vaultGen{{Gen: 1, Status: btcvault.VaultStatusActive, Address: "0xa1"}}}
	if why := retireWait(context.Background(), nil, cp, EVMBotConfig{}, active); why != "" {
		t.Fatalf("no Inactive generation, yet held: %q", why)
	}
}
