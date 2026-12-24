//go:build evm_realwasm

package main

import (
	"strings"
	"testing"

	ledgerDb "vsc-node/modules/db/vsc/ledger"
)

// A swap's fee limit (max_fee) on the real bridge, router and pool: a payout on
// Ethereum that costs exactly the limit goes out, one that costs a wei more is
// refused and the whole swap goes back to Hive.
func TestRealWasm_MAXFEE_PayoutAboveTheLimitGoesBack(t *testing.T) {
	for _, tc := range []struct {
		name, asset, in, extra string
		limit                  string // the payout's gas in wei: gas x (1.5 x 1 gwei + 0.5 gwei)
		under                  string
		world                  func(*testing.T) rwChain
	}{
		{"eth", "eth", "50000", `,"payout_gas_limit":25200`, "50400000000000", "50399999999999", func(t *testing.T) rwChain { c, _ := poETHWorld(t); return c }},
		{"usdc", "usdc", "5000", "", "130000000000000", "129999999999999", poWorld},
	} {
		for _, max := range []string{tc.limit, tc.under} {
			t.Run(tc.name+" "+max, func(t *testing.T) {
				c := tc.world(t)
				before := c.ct.GetBalance(poTrader, ledgerDb.AssetHbd)
				swap := `{"type":"swap","version":"1.0.0","asset_in":"hbd","asset_out":"` + tc.asset + `","amount_in":"` + tc.in + `","min_amount_out":"1","recipient":"` + poTo +
					`","destination_chain":"ETH"` + tc.extra + `,"max_fee":` + max + `,"return_address":{"chain":"HIVE","address":"` + poTrader + `"}}`
				allow := tc.in[:len(tc.in)-3] + ".000"
				r := poCall(c.ct, poTrader, poRouter, "execute", swap, 60_000, poAllow("hbd", allow))
				if !r.Success {
					t.Fatalf("execute: %s: %s", r.Err, r.ErrMsg)
				}
				t.Logf("%d RC; router %v; bridge %v; HBD %d -> %d", r.RcUsed, poLogs(r, poRouter), poLogs(r, rwBridge), before, c.ct.GetBalance(poTrader, ledgerDb.AssetHbd))
				if max == tc.limit {
					if ps := rwPending(t, c, 0); ps.Amount == nil || !strings.EqualFold(ps.To, poTo) {
						t.Fatalf("a payout at its limit was not sent: %+v", ps)
					}
					return
				}
				if c.ct.StateGet(rwBridge, "d-0") != "" {
					t.Fatal("a payout above its limit was sent")
				}
				if !poHasLog(r, poRouter, "swaprefund|t="+poTrader+"|a=hbd|d="+tc.in+"|") {
					t.Fatalf("the swap did not go back to Hive: %v", poLogs(r, poRouter))
				}
				if b := c.ct.StateGet(rwBridge, "a-contract:"+poRouter+"-"+tc.asset); b != "" && b != "0" {
					t.Fatalf("the router kept %s", b)
				}
			})
		}
	}
}

// The same limit in an Ethereum deposit's instruction (max_fee, short f): read,
// a swap runs with it; not a whole positive number, the deposit goes home whole.
func TestRealWasm_MAXFEE_InADepositInstruction(t *testing.T) {
	const swap = "s=hive:po-dest&a=hbd&m=1&c=MAGI"
	for _, tc := range []struct {
		keys string
		runs bool
	}{{"&f=50400000000000", true}, {"&max_fee=50400000000000", true}, {"&f=0", false}, {"&f=abc", false}} {
		t.Run(tc.keys, func(t *testing.T) {
			c, _ := poETHWorld(t)
			afDepositSwap(t, c, swap+tc.keys)
			got, home := c.ct.GetBalance("hive:po-dest", ledgerDb.AssetHbd), c.ct.StateGet(rwBridge, "a-system:owed-home-eth")
			if tc.runs != (got > 0) || tc.runs == (home == "50000000000000000") {
				t.Fatalf("recipient %d HBD, owed home %q; want the swap to run: %v", got, home, tc.runs)
			}
		})
	}
}
