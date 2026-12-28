//go:build evm_realwasm

package main

import (
	"context"
	"math/big"
	"strings"
	"testing"

	ledgerDb "vsc-node/modules/db/vsc/ledger"

	"github.com/ethereum/go-ethereum/core/types"
	ethCrypto "github.com/ethereum/go-ethereum/crypto"
)

// rwSetProofFee proposes and executes setProofFee on the bridge wasm.
func rwSetProofFee(t *testing.T, c rwChain, asset, amount string) (string, bool) {
	t.Helper()
	return rwOwnerAction(t, c, "setProofFee", `{"asset":"`+asset+`","amount":"`+amount+`"}`)
}

// rwLiftCustodyHalt is the owner's way out of a custody halt: the check off and
// on again (setCustodyCheck). A proof alone never lifts it.
func rwLiftCustodyHalt(t *testing.T, c rwChain) {
	t.Helper()
	for _, on := range []string{"false", "true"} {
		if msg, ok := rwOwnerAction(t, c, "setCustodyCheck", `{"on":`+on+`}`); !ok {
			t.Fatalf("setCustodyCheck %s: %s", on, msg)
		}
	}
}

// The proving fee on the bridge wasm, with the bot's own payloads: set through
// propose/execute, an ETH deposit and an ERC-20 deposit pay it out of their
// credit (DEPOSIT-PROOFFEE-1), an ETH and a USDC withdrawal each pay it on top,
// all to hive:altera.app; a fee above half the minimum deposit is refused.
func TestRealWasm_PROOFFEE_DepositsAndWithdrawalsPayAltera(t *testing.T) {
	c, holder := rwUSDCBridge(t) // holder has 25 USDC, mapped before any fee
	if msg, ok := rwSetProofFee(t, c, "eth", "100000000000000"); !ok {
		t.Fatalf("setProofFee eth: %s", msg)
	}
	// usdc is registered here with a 1 USDC minimum withdrawal: its floor is
	// 0.1 USDC, so at most 0.05 USDC.
	if msg, ok := rwSetProofFee(t, c, "usdc", "100000"); ok || !strings.Contains(msg, "above half") {
		t.Fatalf("a usdc fee above half its floor: ok=%v %q, want refused", ok, msg)
	}
	if msg, ok := rwSetProofFee(t, c, "usdc", "40000"); !ok {
		t.Fatalf("setProofFee usdc: %s", msg)
	}
	if msg, ok := rwSetProofFee(t, c, "eth", "500000000000001"); ok || !strings.Contains(msg, "above half") {
		t.Fatalf("a fee above half the 0.001 ETH floor: ok=%v %q, want refused", ok, msg)
	}
	// Nor can lowering usdc's min_withdrawal leave its fee above the cap: at
	// 0.5 USDC the floor is 0.05 USDC and the 0.04 USDC fee is over half of it.
	reRegister := func(minWithdrawal string) (string, bool) {
		return rwRegisterTokenJSON(t, c, `{"address":"`+rwUSDC+`","symbol":"usdc","decimals":6,"min_withdrawal":`+minWithdrawal+`}`)
	}
	if msg, ok := reRegister("500000"); ok || !strings.Contains(msg, "lower the fee first") {
		t.Fatalf("lowering usdc's min_withdrawal under its fee: ok=%v %q, want refused", ok, msg)
	}
	if msg, ok := reRegister("1000000"); !ok {
		t.Fatalf("re-registering usdc at the minimum its fee fits: %s", msg)
	}
	altera := func(asset string) string { return c.ct.StateGet(rwBridge, "a-hive:altera.app-"+asset) }
	ctx := context.Background()

	// A plain ETH deposit of 6 ETH: credited less the fee (DEPOSIT-PROOFFEE-1).
	userKey, _ := ethCrypto.GenerateKey()
	chain := &fakeChain{}
	six := new(big.Int).Mul(big.NewInt(6), big.NewInt(1e18))
	tx := chain.addTx(t, userKey, &types.DynamicFeeTx{GasTipCap: big.NewInt(1e9), GasFeeCap: big.NewInt(30e9), Gas: 60000, To: &c.vault, Value: six,
		Data: []byte("deposit_to=" + rwDID(ethCrypto.PubkeyToAddress(userKey.PublicKey)))}) // EXPLICIT-1
	rwHeaderAt(c.ct, 103, chain, rwBlockTime)
	dep := detectedDeposit{BlockHeight: 103, TxIndex: 0, LogIndex: -1, TxHash: tx.Hash().Hex(), DepositType: "eth"}
	if r := rwCall(c.ct, "hive:anyone", "map", buildMapPayloadFromRPC(ctx, chain.rpc(t), dep, 103)); !r.Success {
		t.Fatalf("ETH map: %s: %s", r.Err, r.ErrMsg)
	}
	ethUser := rwDID(ethCrypto.PubkeyToAddress(userKey.PublicKey))
	if got := c.ct.StateGet(rwBridge, "a-"+ethUser+"-eth"); got != "5999900000000000000" || altera("eth") != "100000000000000" {
		t.Fatalf("ETH deposit: user %q, altera %q; want 6 ETH less 1e14, and 1e14", got, altera("eth"))
	}

	// An ERC-20 deposit of 5 USDC.
	// EXPLICIT-1: an explicit (MagiDeposit) token deposit is the one credited.
	tokenUser := rwFundUSDCExplicit(t, c.ct, c.vault, big.NewInt(5_000_000), 106)
	if got := c.ct.StateGet(rwBridge, "a-"+tokenUser+"-usdc"); got != "4960000" || altera("usdc") != "40000" {
		t.Fatalf("USDC deposit: user %q, altera %q; want 4960000 and 40000", got, altera("usdc"))
	}

	// Withdrawals, priced from a fresh header.
	rwHeaderAt(c.ct, 106, &fakeChain{}, rwBlockTime)
	c.ct.Deposit(ethUser, 1_000_000, ledgerDb.AssetHbd)
	before, _ := new(big.Int).SetString(c.ct.StateGet(rwBridge, "a-"+ethUser+"-eth"), 10)
	r := rwCallLimit(c.ct, ethUser, "unmapETH", []byte(`{"to":"0x00000000000000000000000000000000000000e2","amount":"1000000000000000000","asset":"eth"}`), 50_000)
	if !r.Success {
		t.Fatalf("unmapETH: %s: %s", r.Err, r.ErrMsg)
	}
	t.Logf("unmapETH with the proving fee: %d RC", r.RcUsed)
	after, _ := new(big.Int).SetString(c.ct.StateGet(rwBridge, "a-"+ethUser+"-eth"), 10)
	if paid := new(big.Int).Sub(before, after); paid.Cmp(big.NewInt(1e18+1e14)) <= 0 || altera("eth") != "200000000000000" {
		t.Fatalf("unmapETH: user paid %s (want 1 ETH + its L1 fee + 1e14), altera %q (want 2e14 with the deposit's)", paid, altera("eth"))
	}
	r = rwCallLimit(c.ct, holder, "unmapERC20", []byte(`{"to":"0x00000000000000000000000000000000000000e3","amount":"2000000","token_address":"`+rwUSDC+`"}`), 20_000)
	if !r.Success {
		t.Fatalf("unmapERC20: %s: %s", r.Err, r.ErrMsg)
	}
	if got := c.ct.StateGet(rwBridge, "a-"+holder+"-usdc"); got != "22960000" || altera("usdc") != "80000" {
		t.Fatalf("unmapERC20: holder %q, altera %q; want 22960000 and 80000 with the deposit's", got, altera("usdc"))
	}
	t.Logf("unmapERC20 with the proving fee: %d RC", r.RcUsed)
}

// A free-tier user can withdraw: a hive: account holding no HBD (its only RC
// is the network's 10,000 free RC) makes the bridge's first ETH withdrawal,
// with the proving fee on, the costliest unmapETH there is (every counter and
// the fee recipient's ETH balance are created by it). The suite's other
// withdrawals are by did:pkh accounts, which have no free tier and longer keys.
func TestRealWasm_P2_FreeTierUserMakesTheFirstWithdrawal(t *testing.T) {
	c, _ := rwUSDCBridge(t)
	if msg, ok := rwSetProofFee(t, c, "eth", "100000000000000"); !ok {
		t.Fatalf("setProofFee eth: %s", msg)
	}
	ctx := context.Background()
	userKey, _ := ethCrypto.GenerateKey()
	chain := &fakeChain{}
	six := new(big.Int).Mul(big.NewInt(6), big.NewInt(1e18))
	tx := chain.addTx(t, userKey, &types.DynamicFeeTx{GasTipCap: big.NewInt(1e9), GasFeeCap: big.NewInt(30e9), Gas: 60000, To: &c.vault, Value: six,
		Data: []byte("deposit_to=" + rwDID(ethCrypto.PubkeyToAddress(userKey.PublicKey)))}) // EXPLICIT-1
	rwHeaderAt(c.ct, 103, chain, rwBlockTime)
	dep := detectedDeposit{BlockHeight: 103, TxIndex: 0, LogIndex: -1, TxHash: tx.Hash().Hex(), DepositType: "eth"}
	if r := rwCall(c.ct, "hive:anyone", "map", buildMapPayloadFromRPC(ctx, chain.rpc(t), dep, 103)); !r.Success {
		t.Fatalf("ETH map: %s: %s", r.Err, r.ErrMsg)
	}
	ethUser := rwDID(ethCrypto.PubkeyToAddress(userKey.PublicKey))
	c.ct.Deposit(ethUser, 1_000_000, ledgerDb.AssetHbd)
	const free = "hive:freetier"
	if r := rwCall(c.ct, ethUser, "transfer", []byte(`{"to":"`+free+`","amount":"2000000000000000000","asset":"eth"}`)); !r.Success {
		t.Fatalf("transfer to %s: %s: %s", free, r.Err, r.ErrMsg)
	}
	if hbd := c.ct.LedgerSession.GetBalance(free, c.ct.BlockHeight, "hbd"); hbd != 0 {
		t.Fatalf("%s holds %d HBD; the test needs a free-tier-only account", free, hbd)
	}
	rwHeaderAt(c.ct, 106, &fakeChain{}, rwBlockTime)
	r := rwCallLimit(c.ct, free, "unmapETH", []byte(`{"to":"0x00000000000000000000000000000000000000e2","amount":"1000000000000000000","asset":"eth"}`), 50_000)
	if !r.Success {
		t.Fatalf("a free-tier user's first withdrawal: %s: %s (%d RC)", r.Err, r.ErrMsg, r.RcUsed)
	}
	t.Logf("free-tier user's first unmapETH with the proving fee: %d RC of the 10,000 free", r.RcUsed)
	if r.RcUsed > 10_000 {
		t.Fatalf("used %d RC, more than the free tier", r.RcUsed)
	}
}
