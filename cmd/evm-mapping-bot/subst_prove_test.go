package main

import (
	"context"
	"encoding/hex"
	"math/big"
	"strings"
	"testing"

	"vsc-node/lib/dids"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	ethCrypto "github.com/ethereum/go-ethereum/crypto"
)

// substWorld: nonce 0's withdrawal (1 ETH to wdTo at a 40 gwei cap) is queued
// and signed; the verifier holds block 101's header.
func substWorld(t *testing.T) (*fakeL1, *fakeL2, *ethRPC, *vscGraphQL, *Checkpoint, EVMBotConfig, *l2Submitter) {
	t.Helper()
	l1, l2, rpc, gql, cp, cfg := wdWorld(t, queuedTx(t, 40e9))
	cfg.VaultAddress = wdVault.Hex()
	l2.set("vsc1bridge", "zkverifier", "vsc1verifier")
	l2.set("vsc1verifier", "h", "101")
	l2.status = func(string) string { return "UNCONFIRMED" }
	botKey, _ := ethCrypto.GenerateKey()
	sub := &l2Submitter{ethKey: botKey, did: dids.NewEthDID(ethCrypto.PubkeyToAddress(botKey.PublicKey).Hex()), gql: gql, cfg: cfg}
	return l1, l2, rpc, gql, cp, cfg, sub
}

// thiefCopy mines, in block 101, the vault key holder's copy of nonce 0's
// withdrawal: same nonce, recipient and value, a 1,000 gwei tip.
func thiefCopy(t *testing.T, l1 *fakeL1) *types.Transaction {
	t.Helper()
	return l1.block(101).addTx(t, wdVaultKey, &types.DynamicFeeTx{Nonce: 0, GasTipCap: big.NewInt(1000e9), GasFeeCap: big.NewInt(1100e9), Gas: 21000, To: &wdTo, Value: big.NewInt(1e18)})
}

// scanInto runs the block scan over block h for the test vault and records
// what it saw, as the scan loop does.
func scanInto(t *testing.T, rpc *ethRPC, cp *Checkpoint, h uint64) {
	t.Helper()
	res, err := scanBlock(rpc, h, []string{wdVault.Hex()}, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	cp.mu.Lock()
	cp.noteVaultTxsLocked(res.VaultTxs)
	cp.mu.Unlock()
}

// The scan notes every transaction a vault sends, with its nonce, and none
// other.
func TestSUBSTPROVE1_TheScanNotesEveryVaultTransaction(t *testing.T) {
	c := &fakeChain{}
	userKey, _ := ethCrypto.GenerateKey()
	c.addTx(t, userKey, &types.DynamicFeeTx{Nonce: 4, GasTipCap: big.NewInt(1e9), GasFeeCap: big.NewInt(30e9), Gas: 21000, To: &wdVault, Value: big.NewInt(1e18)})
	mine := c.addTx(t, wdVaultKey, &types.DynamicFeeTx{Nonce: 7, GasTipCap: big.NewInt(1e9), GasFeeCap: big.NewInt(30e9), Gas: 21000, To: &wdTo, Value: big.NewInt(1)})
	res, err := scanBlock(c.rpc(t), 101, []string{wdVault.Hex()}, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.VaultTxs) != 1 || res.VaultTxs[0].Nonce != 7 || res.VaultTxs[0].Hash != strings.ToLower(mine.Hash().Hex()) ||
		res.VaultTxs[0].Vault != strings.ToLower(wdVault.Hex()) {
		t.Fatalf("vault txs %+v, want only the vault's nonce 7 transfer", res.VaultTxs)
	}
}

// Rows 4 / 54 end to end in the bot: the bot broadcast its copy, the key
// holder's re-signed copy mined instead. The bot used to wait on its own hash
// forever (no confirmSpend, so the bridge never judged the copy, the head
// withdrawal stayed open, no halt). Now it proves the copy that mined, once.
func TestSUBSTPROVE1_ACopyTheBotDidNotSendIsProvenOnce(t *testing.T) {
	l1, l2, rpc, gql, cp, cfg, sub := substWorld(t)
	handleWithdrawals(context.Background(), rpc, gql, cp, cfg, "vsc1bridge-primary")
	own := cp.SentWithdrawals["0"]
	if len(l1.sent) != 1 || own.TxHash == "" {
		t.Fatalf("the bot's own copy was not broadcast: %+v", own)
	}
	thief := thiefCopy(t, l1)
	handleConfirmations(context.Background(), rpc, gql, sub, cp, cfg)
	if calls := submittedCalls(t, l2); len(calls) != 0 {
		t.Fatalf("confirmed %+v before the scan saw the copy (control)", calls)
	}

	scanInto(t, rpc, cp, 101)
	handleWithdrawals(context.Background(), rpc, gql, cp, cfg, "vsc1bridge-primary")
	got := cp.SentWithdrawals["0"]
	if !got.Foreign || !strings.EqualFold(got.TxHash, thief.Hash().Hex()) || !sentHash(got, own.TxHash) {
		t.Fatalf("entry %+v: want the mined copy tracked (own hash kept)", got)
	}
	handleConfirmations(context.Background(), rpc, gql, sub, cp, cfg)
	calls := submittedCalls(t, l2)
	if len(calls) != 1 || calls[0].Action != "confirmSpend" || !strings.Contains(calls[0].Payload, `"block_height":101`) {
		t.Fatalf("calls %+v, want one confirmSpend proving block 101", calls)
	}

	// The bridge set the halt; the nonce stays open. Not proven again.
	l2.status = func(string) string { return "CONFIRMED" }
	for i := 0; i < 3; i++ {
		handleConfirmations(context.Background(), rpc, gql, sub, cp, cfg)
		handleWithdrawals(context.Background(), rpc, gql, cp, cfg, "vsc1bridge-primary")
		handleConfirmations(context.Background(), rpc, gql, sub, cp, cfg)
	}
	if n := len(submittedCalls(t, l2)); n != 1 {
		t.Fatalf("%d confirmSpend submissions, want the substituted copy proven once", n)
	}
	if r := cp.VaultTxs[vaultTxKey(wdVault.Hex(), 0)]; !r.Proved {
		t.Fatalf("record %+v: want it marked proven", r)
	}
}

// The copy mined before the bot's broadcast (or before the bridge's own
// signature was out): the bot never had an entry. It tracks the copy without
// broadcasting anything.
func TestSUBSTPROVE1_ACopyMinedBeforeTheBotsBroadcastIsProven(t *testing.T) {
	l1, l2, rpc, gql, cp, cfg, sub := substWorld(t)
	thief := thiefCopy(t, l1)
	scanInto(t, rpc, cp, 101)
	handleWithdrawals(context.Background(), rpc, gql, cp, cfg, "vsc1bridge-primary")
	got := cp.SentWithdrawals["0"]
	if len(l1.sent) != 0 || !got.Foreign || !strings.EqualFold(got.TxHash, thief.Hash().Hex()) {
		t.Fatalf("broadcasts %d, entry %+v: want the mined copy tracked, nothing broadcast", len(l1.sent), got)
	}
	handleConfirmations(context.Background(), rpc, gql, sub, cp, cfg)
	if calls := submittedCalls(t, l2); len(calls) != 1 || calls[0].Action != "confirmSpend" {
		t.Fatalf("calls %+v, want one confirmSpend", calls)
	}
}

// The bot's own broadcast, seen by the scan, changes nothing.
func TestSUBSTPROVE1_TheBotsOwnTransactionIsNotAdopted(t *testing.T) {
	l1, _, rpc, gql, cp, cfg, _ := substWorld(t)
	l1.refuseMined = true
	handleWithdrawals(context.Background(), rpc, gql, cp, cfg, "vsc1bridge-primary")
	own := cp.SentWithdrawals["0"]
	b, _ := ethCryptoHexTx(t, l1.sent[0])
	c := l1.block(101)
	c.txs, c.receipts = append(c.txs, b), append(c.receipts, &types.Receipt{Type: types.DynamicFeeTxType, Status: 1, CumulativeGasUsed: 21000, TxHash: b.Hash()})
	scanInto(t, rpc, cp, 101)
	handleWithdrawals(context.Background(), rpc, gql, cp, cfg, "vsc1bridge-primary")
	if got := cp.SentWithdrawals["0"]; got.Foreign || got.TxHash != own.TxHash || len(got.PrevTxHashes) != 0 {
		t.Fatalf("entry %+v, want the bot's own entry unchanged", got)
	}
}

// Records below the closed nonces, and of a vault no longer scanned, go.
func TestSUBSTPROVE1_RecordsArePruned(t *testing.T) {
	_, l2, rpc, gql, cp, cfg, _ := substWorld(t)
	l2.set("vsc1bridge", "n", "3")
	l2.set("vsc1bridge", "np", "3")
	cp.VaultTxs = map[string]minedVaultTx{}
	other := "0x00000000000000000000000000000000000000ab"
	for _, r := range []minedVaultTx{{Vault: strings.ToLower(wdVault.Hex()), Nonce: 2, Hash: "0x2"}, {Vault: strings.ToLower(wdVault.Hex()), Nonce: 3, Hash: "0x3"}, {Vault: other, Nonce: 9, Hash: "0x9"}} {
		cp.VaultTxs[vaultTxKey(r.Vault, r.Nonce)] = r
	}
	handleWithdrawals(context.Background(), rpc, gql, cp, cfg, "vsc1bridge-primary")
	if len(cp.VaultTxs) != 1 || cp.VaultTxs[vaultTxKey(wdVault.Hex(), 3)].Hash != "0x3" {
		t.Fatalf("records %+v, want only nonce 3 of the scanned vault", cp.VaultTxs)
	}
}

func ethCryptoHexTx(t *testing.T, raw string) (*types.Transaction, error) {
	t.Helper()
	b, err := hex.DecodeString(strings.TrimPrefix(raw, "0x"))
	if err != nil {
		t.Fatal(err)
	}
	var tx types.Transaction
	if err := tx.UnmarshalBinary(b); err != nil {
		t.Fatal(err)
	}
	return &tx, nil
}

// The sweep site (row 54 / C6): the retiring generation's key holder sends
// another transaction at the sweep's nonce. The bot used to wait on its own
// versions forever (sweep open for good, rotation stuck, no halt). Now it
// proves the transaction that mined, once.
func TestSUBSTPROVE1_ASubstitutedSweepIsProvenOnce(t *testing.T) {
	w := newSweepRestartWorld(t)
	w.l1.refuseMined = true
	retiring := ethCrypto.PubkeyToAddress(rotKey(1).PublicKey)
	elsewhere := common.HexToAddress("0x00000000000000000000000000000000000000ee")
	thief := w.l1.block(50).addTx(t, rotKey(1), &types.DynamicFeeTx{Nonce: 7, GasTipCap: big.NewInt(1e9), GasFeeCap: big.NewInt(30e9), Gas: 21000, To: &elsewhere, Value: big.NewInt(5)})
	cp := &Checkpoint{SentSweeps: map[string]SentSweep{}}
	w.drive(cp)
	if n := confirmSweeps(t, w.l2); n != 0 {
		t.Fatalf("%d confirmSweep before the scan saw the substitute (control), want 0", n)
	}
	res, err := scanBlock(w.l1.rpc(t), 50, []string{retiring.Hex()}, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	cp.mu.Lock()
	cp.noteVaultTxsLocked(res.VaultTxs)
	cp.mu.Unlock()
	w.drive(cp)
	got := cp.SentSweeps["0-7"]
	if !containsStr(got.TxHashes, strings.ToLower(thief.Hash().Hex())) || got.ConfirmTxId == "" || confirmSweeps(t, w.l2) != 1 {
		t.Fatalf("entry %+v, %d confirmSweeps; want the substitute proven once", got, confirmSweeps(t, w.l2))
	}
	w.l2.status = func(string) string { return "CONFIRMED" }
	for i := 0; i < 3; i++ {
		w.drive(cp)
	}
	if n := confirmSweeps(t, w.l2); n != 1 {
		t.Fatalf("%d confirmSweeps, want 1", n)
	}
}
