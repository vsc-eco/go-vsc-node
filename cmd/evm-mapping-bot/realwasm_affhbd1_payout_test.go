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

// AFFILIATE-HBD-1 on the real bridge, router and pool: an Ethereum deposit
// swap carrying the interface fee (beneficiary / ref_bps, or b / r) pays it
// once, in HBD; a swap that fails, or a fee the router would refuse, takes
// nothing and owes the whole deposit home; a Hive-paid swap's fee comes off
// its HBD input. Needs a bridge and a router with the fee (EVM_MAPPING_WASM,
// DEX_ROUTER_WASM, DEX_POOL_WASM).
const afFeeTo = "hive:af-fee"

func afDepositSwap(t *testing.T, c rwChain, data string) (string, string, int64) {
	t.Helper()
	ethKey, _ := ethCrypto.GenerateKey()
	did := rwDID(ethCrypto.PubkeyToAddress(ethKey.PublicKey))
	chain := &fakeChain{}
	tx := chain.addTx(t, ethKey, &types.DynamicFeeTx{
		GasTipCap: big.NewInt(1e9), GasFeeCap: big.NewInt(30e9), Gas: 80000, To: &c.vault, Value: big.NewInt(5e16), Data: []byte(data),
	})
	rwHeaderAt(c.ct, 102, chain, rwBlockTime)
	dep := detectedDeposit{BlockHeight: 102, TxIndex: 0, LogIndex: -1, TxHash: tx.Hash().Hex(), DepositType: "eth"}
	r := rwCallLimit(c.ct, "hive:anyone", "map", buildMapPayloadFromRPC(context.Background(), chain.rpc(t), dep, dep.BlockHeight), 60_000)
	if !r.Success {
		t.Fatalf("map %q: %s: %s", data, r.Err, r.ErrMsg)
	}
	t.Logf("map %q: %d RC; bridge logs %v; router logs %v", data, r.RcUsed, poLogs(r, rwBridge), poLogs(r, poRouter))
	return did, strings.Join(poLogs(r, rwBridge), " "), r.RcUsed
}

func TestRealWasm_AFFHBD1_EthereumDepositSwapPaysTheFeeOnce(t *testing.T) {
	for _, keys := range []string{"&beneficiary=" + afFeeTo + "&ref_bps=25", "&b=" + afFeeTo + "&r=25"} {
		c, _ := poETHWorld(t)
		ct := c.ct
		_, _, rc := afDepositSwap(t, c, "swap_to=hive:po-dest&asset_out=hbd&min_amount_out=1&destination_chain=MAGI"+keys)
		dest, fee := ct.GetBalance("hive:po-dest", ledgerDb.AssetHbd), ct.GetBalance(afFeeTo, ledgerDb.AssetHbd)
		// ETH -> HBD: the HBD point is the output; the pool's referral takes
		// floor(gross * 25 / 10000) of it before the recipient's share.
		if fee <= 0 || fee != (dest+fee)*25/10000 {
			t.Fatalf("%s: fee %d HBD on a %d HBD output, want floor(%d * 25 / 10000) = %d", keys, fee, dest+fee, dest+fee, (dest+fee)*25/10000)
		}
		if h := ct.GetBalance("contract:"+poRouter, ledgerDb.AssetHbd); h != 0 {
			t.Fatalf("the router kept %d HBD", h)
		}
		t.Logf("%s: recipient %d HBD, fee %d HBD (once), %d RC", keys, dest, fee, rc)
	}
}

func TestRealWasm_AFFHBD1_NoFeeWhenTheDepositGoesHome(t *testing.T) {
	for _, tc := range []struct{ name, data, why string }{
		{"swap fails (min out)", "swap_to=hive:po-dest&asset_out=hbd&min_amount_out=999999999&destination_chain=MAGI&b=" + afFeeTo + "&r=25", "swapfail|"},
		{"ref_bps not a number", "swap_to=hive:po-dest&asset_out=hbd&min_amount_out=1&destination_chain=MAGI&b=" + afFeeTo + "&r=abc", "owedhome|"},
		{"ref_bps above the router's cap", "swap_to=hive:po-dest&asset_out=hbd&min_amount_out=1&destination_chain=MAGI&b=" + afFeeTo + "&r=1001", "swapfail|"},
		{"beneficiary not an address", "swap_to=hive:po-dest&asset_out=hbd&min_amount_out=1&destination_chain=MAGI&b=nobody&r=25", "owedhome|"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := poETHWorld(t)
			ct := c.ct
			did, logs, _ := afDepositSwap(t, c, tc.data)
			if !strings.Contains(logs, tc.why) || !strings.Contains(logs, "owedhome|t="+did+"|a=eth|d=50000000000000000") {
				t.Fatalf("want %s and the whole 0.05 ETH owed home, logs %s", tc.why, logs)
			}
			if f, d := ct.GetBalance(afFeeTo, ledgerDb.AssetHbd), ct.GetBalance("hive:po-dest", ledgerDb.AssetHbd); f != 0 || d != 0 {
				t.Fatalf("fee %d HBD, recipient %d HBD: want nothing paid", f, d)
			}
			if h := ct.StateGet(rwBridge, "a-system:owed-home-eth"); h != "50000000000000000" {
				t.Fatalf("owed-home hold %q, want the whole 0.05 ETH", h)
			}
		})
	}
}

// A Hive-paid HBD -> USDC swap paid out on Ethereum: the HBD point is the
// input, so the router takes the fee before the pool; the payout is queued.
func TestRealWasm_AFFHBD1_HivePaidSwapPaysTheFeeFromItsHBD(t *testing.T) {
	c := poWorld(t)
	ct := c.ct
	swap := `{"type":"swap","version":"1.0.0","asset_in":"hbd","asset_out":"usdc","amount_in":"5000","min_amount_out":"1","recipient":"` + poTo +
		`","destination_chain":"ETH","beneficiary":"` + afFeeTo + `","ref_bps":25}`
	r := poCall(ct, poTrader, poRouter, "execute", swap, 60_000, poAllow("hbd", "5.000"))
	if !r.Success {
		t.Fatalf("execute: %s: %s", r.Err, r.ErrMsg)
	}
	if fee := ct.GetBalance(afFeeTo, ledgerDb.AssetHbd); fee != 12 { // floor(5000 * 25 / 10000)
		t.Fatalf("fee %d HBD, want 12 off the 5,000 HBD input", fee)
	}
	if !poHasLog(r, poRouter, "afee|t="+afFeeTo+"|a=hbd|f=12") {
		t.Fatalf("router logs %v", poLogs(r, poRouter))
	}
	ps := rwPending(t, c, 0)
	if ps.Amount == nil || ps.Amount.Sign() <= 0 {
		t.Fatalf("no USDC payout queued: %+v", ps)
	}
	t.Logf("fee 12 HBD off the input; payout %s USDC units to %s; %d RC", ps.Amount, ps.To, r.RcUsed)
}
