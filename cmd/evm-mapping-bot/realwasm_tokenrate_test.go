//go:build evm_realwasm

package main

import (
	"math/big"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
)

// TOKEN-RATE-1 on the bridge wasm, with the bot's own step and mainnet's real
// pool proof (block 26,697,073): the rate set by hand (1,800) becomes the
// pool's 1,528.59 and the proving fee follows it; the next USDC withdrawal pays
// its gas at that price; the owner cannot set either by hand while the feed is
// on; the same block does not count twice.
func TestRealWasm_TOKENRATE1_TheBotBringsThePoolsPrice(t *testing.T) {
	fx := loadTRFixture(t)
	c := poWorld(t)
	ct := c.ct
	ct.StateSet(rwBridge, "tgr-usdc", "1800000000")
	ct.StateSet(rwBridge, "pf-eth", "50000000000000")
	ct.StateSet(rwBridge, "pf-usdc", "150000")
	// Mainnet's token record: withdrawals from 3 USDC, so a proving fee up to 0.15.
	tkey := "t-" + strconv.Itoa(wireChainID) + "-" + strings.ToLower(strings.TrimPrefix(rwUSDC, "0x"))
	if ct.StateGet(rwBridge, tkey) == "" {
		t.Fatalf("no token record at %s", tkey)
	}
	ct.StateSet(rwBridge, tkey, "usdc|6|3000000|0|100000")
	if msg, ok := rwOwnerAction(t, c, "setTokenRateFeed", `{"symbol":"usdc","pool":"`+fx.Pool+`","slot":0,"eth_is_token0":false}`); !ok {
		t.Fatalf("setTokenRateFeed: %s", msg)
	}
	const bot = "hive:anyone"
	now := time.Unix(int64(rwBlockTime), 0)
	d := tokenRateDeps{
		now: func() time.Time { return now },
		feeds: func() ([]tokenRateFeed, error) {
			f, ok := parseTokenRateFeed("usdc", ct.StateGet(rwBridge, "trf-usdc"), ct.StateGet(rwBridge, "tgr-usdc"))
			if !ok {
				t.Fatalf("the bot cannot read the feed %q", ct.StateGet(rwBridge, "trf-usdc"))
			}
			return []tokenRateFeed{f}, nil
		},
		header: func() (uint64, time.Time, error) { return fx.Block, now, nil },
		proof: func(pool string, slot, h uint64) (accountProof, string, *big.Int, error) {
			if !strings.EqualFold(pool, fx.Pool) || slot != 0 || h != fx.Block {
				t.Fatalf("asked %s slot %d at %d", pool, slot, h)
			}
			return accountProof{BlockHeight: h, Proof: fx.AccountProof}, fx.StorageProof, fx.word(), nil
		},
		reference: func(string, uint64, time.Time) (*big.Int, error) { return big.NewInt(fx.Chainlink / 100), nil },
		simulate: func(calls []l2Call) ([]simulatedCall, error) {
			return []simulatedCall{{Success: true, RcUsed: 1}, {Success: true, RcUsed: 1}}, nil
		},
		submit: func(call l2Call, _ int64) error {
			r := rwCallLimit(ct, bot, call.Action, call.Payload, 50_000)
			if !r.Success {
				t.Fatalf("%s: %s: %s", call.Action, r.Err, r.ErrMsg)
			}
			if n := nodePayloadSize(call.Payload); n > 8192 {
				t.Fatalf("payload %d bytes, the node takes 8,192", n)
			}
			t.Logf("updateTokenRate: %d RC, payload %d bytes: %s %v", r.RcUsed, nodePayloadSize(call.Payload), r.Ret, poLogs(r, rwBridge))
			return nil
		},
	}
	rwHeaderState(ct, fx.Block, common.HexToHash(fx.StateRoot), &fakeChain{}, rwBlockTime)
	m := &tokenRateMemory{}
	out, err := runTokenRates(d, m)
	if err != nil || len(out) != 1 || !strings.Contains(out[0], "sent") {
		t.Fatalf("%v, %v", out, err)
	}
	rate := poolRate(fx.word(), false).String()
	rwExpect(t, ct, "tgr-usdc", rate)
	// 0.00005 ETH at 1,528.59, rounded up; the 0.15 by hand was its cap.
	rwExpect(t, ct, "pf-usdc", "76430")
	if out, _ := runTokenRates(d, m); len(out) != 1 || !strings.Contains(out[0], "in force") {
		t.Fatalf("after it landed: %v", out)
	}
	if out, _ := runTokenRates(d, m); len(out) != 0 {
		t.Fatalf("the same header again: %v", out)
	}

	// The same proofs again, from anyone: refused, nothing moves.
	acct := accountProof{BlockHeight: fx.Block, Proof: fx.AccountProof}
	for i, call := range tokenRateCalls("usdc", fx.Block, acct, fx.StorageProof) {
		if r := rwCallLimit(ct, bot, call.Action, call.Payload, 50_000); r.Success {
			t.Fatalf("call %d of an already used block was taken: %s", i+1, r.Ret)
		}
	}
	rwExpect(t, ct, "tgr-usdc", rate)

	// By hand: refused while the feed is on.
	if msg, ok := rwOwnerAction(t, c, "setTokenGasRate", `{"symbol":"usdc","rate":"1800000000"}`); ok || !strings.Contains(msg, "feed") {
		t.Fatalf("setTokenGasRate with a feed: ok=%v %s", ok, msg)
	}

	// The next payout (65,000 gas at 1.5 x 1 gwei + 0.5 gwei) at the new price.
	r := poCall(ct, poTrader, poRouter, "execute", poSwap(true), 60_000, poAllow("hbd", "5.000"))
	if !r.Success {
		t.Fatalf("swap: %s: %s", r.Err, r.ErrMsg)
	}
	want := new(big.Int).Mul(big.NewInt(65_000*2_000_000_000), poolRate(fx.word(), false))
	want.Add(want, big.NewInt(1e18-1)).Div(want, big.NewInt(1e18))
	if !poHasLog(r, rwBridge, "tokengasfee|a=usdc|v="+want.String()+"|") || !poHasLog(r, rwBridge, "prooffee|withdrawal|f=contract:"+poRouter+"|a=usdc|s=76430") {
		t.Fatalf("want gas %s and proving 76430: %v", want, poLogs(r, rwBridge))
	}
}
