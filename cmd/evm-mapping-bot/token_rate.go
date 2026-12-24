package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/big"
	"strconv"
	"strings"
	"sync"
	"time"
)

// TOKEN-RATE-1: a USDC withdrawal pays its Ethereum gas in USDC, so the bridge
// keeps the price of ETH in USDC. The owner used to set it by hand and it aged
// (12-24: 1,800 with ETH at 1,528, every USDC payout 18% too dear). The bridge
// now takes it from the pair's Uniswap pool, proven against a stored header
// (account-mapping updateTokenRate); this step sends the proof.
//
// It runs first in a tick, once per new stored header, so a payout that waited
// for that header is priced at the price of the same block. It sends nothing
// while the price in force is within tokenRateMinMovePct of the pool's.
//
// The pool's price is compared with Chainlink's at the same block before it is
// sent: a pool pushed for a block would otherwise be reported as the price (the
// bridge holds one update to 20%). A reference that cannot be read does not
// stop an update; the proof is what the bridge trusts.
//
// A bridge without a feed ("trf-{symbol}", setTokenRateFeed) costs one state
// read a minute and nothing else.

const (
	// tokenRateMinMovePct: a smaller move is not worth two calls' RC (a payout's
	// gas is cents).
	tokenRateMinMovePct = 2
	// tokenRateMaxOffPct: the pool and the reference further apart than this is
	// an alarm, not a price.
	tokenRateMaxOffPct = 3
	// tokenRateRetry: the pause before the same header is tried again.
	tokenRateRetry = time.Minute
	// tokenRateLand: how long a sent update may take to show in the state.
	tokenRateLand = 3 * time.Minute
	// tokenRateBudget: this step's own deadline.
	tokenRateBudget = 25 * time.Second
)

// tokenRateFeed is the bridge's "trf-{symbol}" ("{pool}|{slot}|{ethIsToken0}|
// {block}|{rootBlock}|{root}") with the rate in force ("tgr-{symbol}").
type tokenRateFeed struct {
	Symbol      string
	Pool        string // "0x..."
	Slot        uint64
	EthIsToken0 bool
	Block       uint64   // the L1 block of the rate in force, 0: never updated
	Rate        *big.Int // token units per ETH
}

func parseTokenRateFeed(symbol, trf, tgr string) (tokenRateFeed, bool) {
	f := strings.Split(trf, "|")
	rate, ok := new(big.Int).SetString(tgr, 10)
	if len(f) != 6 || len(f[0]) != 40 || !ok || rate.Sign() <= 0 {
		return tokenRateFeed{}, false
	}
	slot, err1 := strconv.ParseUint(f[1], 10, 64)
	block, err2 := strconv.ParseUint(f[3], 10, 64)
	if err1 != nil || err2 != nil {
		return tokenRateFeed{}, false
	}
	return tokenRateFeed{Symbol: symbol, Pool: "0x" + strings.ToLower(f[0]), Slot: slot, EthIsToken0: f[2] == "1", Block: block, Rate: rate}, true
}

// tokenRateReference is where a token's price is checked: Chainlink's ETH/USD
// and token/USD feeds (both 8 decimals).
type tokenRateReference struct {
	EthUSD, TokenUSD string
	Decimals         int64 // the token's
}

// tokenRateReferences are Ethereum mainnet's, by bridge symbol.
var tokenRateReferences = map[string]tokenRateReference{
	"usdc": {EthUSD: "0x5f4eC3Df9cbd43714FE2740f5E3616155c5b8419", TokenUSD: "0x8fFfFfd4AfB6115b954Bd326cbe7B4BA576818f6", Decimals: 6},
}

// tokenRateDeps are the step's reads and writes, injectable for tests.
type tokenRateDeps struct {
	feeds func() ([]tokenRateFeed, error)
	// header: the newest stored header and its L1 time.
	header func() (uint64, time.Time, error)
	// proof: the pool's account proof, its price word's proof, and the word.
	proof func(pool string, slot, height uint64) (accountProof, string, *big.Int, error)
	// reference: the price at height from another source; nil, nil: none known.
	reference func(symbol string, height uint64, at time.Time) (*big.Int, error)
	simulate  func(calls []l2Call) ([]simulatedCall, error)
	submit    func(c l2Call, rcUsed int64) error
	now       func() time.Time
}

// tokenRateMemory is what the step did last, per token.
type tokenRateMemory struct {
	mu     sync.Mutex
	done   map[string]uint64    // the header that needs nothing more
	sent   map[string]uint64    // the header whose update was sent
	next   map[string]time.Time // no work before this
	nextRd time.Time            // no feed: no state read before this
}

var tokenRates tokenRateMemory

// runTokenRates brings each fed token's rate to its pool's price at the newest
// stored header. It returns one line per token it acted on.
func runTokenRates(d tokenRateDeps, m *tokenRateMemory) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.done == nil {
		m.done, m.sent, m.next = map[string]uint64{}, map[string]uint64{}, map[string]time.Time{}
	}
	now := d.now()
	if now.Before(m.nextRd) {
		return nil, nil
	}
	feeds, err := d.feeds()
	if err != nil {
		m.nextRd = now.Add(tokenRateRetry)
		return nil, fmt.Errorf("price feeds: %w", err)
	}
	if len(feeds) == 0 {
		m.nextRd = now.Add(tokenRateRetry)
		return nil, nil
	}
	h, at, err := d.header()
	if err != nil {
		return nil, fmt.Errorf("newest stored header: %w", err)
	}
	if h == 0 || now.Sub(at) > drainPricingMaxAge {
		return nil, nil // too old to price anything; the next proof brings a new one
	}
	var out []string
	for _, f := range feeds {
		if f.Block >= h {
			if m.sent[f.Symbol] == h && m.done[f.Symbol] != h {
				out = append(out, fmt.Sprintf("%s rate %s in force from block %d", f.Symbol, f.Rate, f.Block))
			}
			m.done[f.Symbol] = h
			continue
		}
		if m.done[f.Symbol] == h || now.Before(m.next[f.Symbol]) {
			continue
		}
		o, sent, err := updateTokenRate(d, f, h, at)
		switch {
		case err != nil:
			m.next[f.Symbol] = now.Add(tokenRateRetry)
			o = fmt.Sprintf("%s rate not updated, trying again: %v", f.Symbol, err)
		case sent:
			m.sent[f.Symbol], m.next[f.Symbol] = h, now.Add(tokenRateLand)
		default:
			m.done[f.Symbol] = h
		}
		out = append(out, o)
	}
	return out, nil
}

// updateTokenRate proves f's pool price at h and sends it when it moved. An
// error is worth another try at the same header; sent false without one is not.
func updateTokenRate(d tokenRateDeps, f tokenRateFeed, h uint64, at time.Time) (string, bool, error) {
	acct, sp, word, err := d.proof(f.Pool, f.Slot, h)
	if err != nil {
		return "", false, err
	}
	price := poolRate(word, f.EthIsToken0)
	if price == nil {
		return fmt.Sprintf("ALARM: %s's price feed %s holds no price in slot %d at block %d", f.Symbol, f.Pool, f.Slot, h), false, nil
	}
	if offPct(price, f.Rate) < tokenRateMinMovePct {
		return fmt.Sprintf("%s rate %s stays (pool %s at block %d)", f.Symbol, f.Rate, price, h), false, nil
	}
	ref, err := d.reference(f.Symbol, h, at)
	note := ""
	switch {
	case err != nil:
		note = " (reference price unreadable: " + err.Error() + ")"
	case ref != nil && offPct(price, ref) > tokenRateMaxOffPct:
		return fmt.Sprintf("ALARM: %s not updated at block %d: the pool says %s and the reference %s; the rate in force stays %s", f.Symbol, h, price, ref, f.Rate), false, nil
	}
	calls := tokenRateCalls(f.Symbol, h, acct, sp)
	sims, err := d.simulate(calls)
	if err != nil {
		return "", false, err
	}
	if len(sims) != len(calls) {
		return "", false, fmt.Errorf("dry run: %d results for %d calls", len(sims), len(calls))
	}
	for i, s := range sims {
		if !s.Success {
			return "", false, fmt.Errorf("dry run of call %d: %s %s", i+1, s.Err, s.ErrMsg)
		}
	}
	for i, c := range calls {
		if err := d.submit(c, sims[i].RcUsed); err != nil {
			return "", false, err
		}
	}
	return fmt.Sprintf("%s rate %s -> pool %s at block %d sent%s", f.Symbol, f.Rate, price, h, note), true, nil
}

// tokenRateCalls: the pool's storage root, then its price word (both proofs do
// not fit one call on mainnet: 8,232 bytes of the 8,192 a call may carry).
func tokenRateCalls(symbol string, h uint64, acct accountProof, sp string) []l2Call {
	root, _ := json.Marshal(map[string]any{"symbol": symbol, "account": acct})
	price, _ := json.Marshal(map[string]any{"symbol": symbol, "block_height": h, "storage_proof": sp})
	return []l2Call{{Action: "updateTokenRate", Payload: root}, {Action: "updateTokenRate", Payload: price}}
}

// poolRate is the bridge's own reading of a Uniswap v3 slot0 word (token_rate.go
// poolTokenRate): token units per ETH, nil when the word holds no price.
func poolRate(word *big.Int, ethIsToken0 bool) *big.Int {
	if word == nil {
		return nil
	}
	mask := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 160), big.NewInt(1))
	s := new(big.Int).And(word, mask)
	if s.Sign() == 0 {
		return nil
	}
	sq := new(big.Int).Mul(s, s)
	rate := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
	if ethIsToken0 {
		rate.Rsh(rate.Mul(rate, sq), 192)
	} else {
		rate.Div(rate.Lsh(rate, 192), sq)
	}
	if rate.Sign() == 0 {
		return nil
	}
	return rate
}

// offPct is how far a is from b, in percent of b.
func offPct(a, b *big.Int) float64 {
	d, _ := new(big.Rat).SetFrac(new(big.Int).Mul(new(big.Int).Abs(new(big.Int).Sub(a, b)), big.NewInt(100)), b).Float64()
	return d
}

// fetchStorageWord is fetchStorageProofs for one key, with the word itself.
func fetchStorageWord(ctx context.Context, rpc *ethRPC, address string, slot, height uint64) (accountProof, string, *big.Int, error) {
	key := fmt.Sprintf("0x%064x", slot)
	acct, sps, err := fetchStorageProofs(ctx, rpc, address, []string{key}, height)
	if err != nil {
		return accountProof{}, "", nil, err
	}
	res, err := callRetryNoAnswer(ctx, rpc, "eth_getStorageAt", fmt.Sprintf(`"%s", "%s", "0x%x"`, address, key, height))
	if err != nil {
		return accountProof{}, "", nil, fmt.Errorf("eth_getStorageAt %s at %d: %w", address, height, err)
	}
	var hexWord string
	if err := json.Unmarshal(res, &hexWord); err != nil {
		return accountProof{}, "", nil, fmt.Errorf("parse eth_getStorageAt: %w", err)
	}
	return acct, sps[0], new(big.Int).SetBytes(hexToBytes(padHex(hexWord))), nil
}

// chainlinkPrice is a Chainlink feed's answer at height, refused when it was
// last updated more than maxAge before that block's time.
func chainlinkPrice(ctx context.Context, rpc *ethRPC, feed string, height uint64, at time.Time, maxAge time.Duration) (*big.Int, error) {
	res, err := rpc.callCtx(ctx, "eth_call", fmt.Sprintf(`{"to":"%s","data":"0xfeaf968c"}, "0x%x"`, feed, height)) // latestRoundData()
	if err != nil {
		return nil, err
	}
	var s string
	if err := json.Unmarshal(res, &s); err != nil {
		return nil, err
	}
	b := hexToBytes(s)
	if len(b) != 5*32 {
		return nil, fmt.Errorf("chainlink %s: %d bytes", feed, len(b))
	}
	answer, updated := new(big.Int).SetBytes(b[32:64]), new(big.Int).SetBytes(b[96:128])
	if answer.Sign() == 0 || answer.BitLen() > 128 || !updated.IsInt64() {
		return nil, fmt.Errorf("chainlink %s: answer %s", feed, answer)
	}
	if age := at.Sub(time.Unix(updated.Int64(), 0)); age > maxAge {
		return nil, fmt.Errorf("chainlink %s: last updated %s before the block", feed, age.Round(time.Minute))
	}
	return answer, nil
}

// referenceRate is a token's units per ETH from Chainlink at height. The feeds
// update at least hourly (ETH/USD) and daily (USDC/USD).
func referenceRate(ctx context.Context, rpc *ethRPC, r tokenRateReference, height uint64, at time.Time) (*big.Int, error) {
	eth, err := chainlinkPrice(ctx, rpc, r.EthUSD, height, at, 3*time.Hour)
	if err != nil {
		return nil, err
	}
	tok, err := chainlinkPrice(ctx, rpc, r.TokenUSD, height, at, 49*time.Hour)
	if err != nil {
		return nil, err
	}
	rate := new(big.Int).Mul(eth, new(big.Int).Exp(big.NewInt(10), big.NewInt(r.Decimals), nil))
	return rate.Div(rate, tok), nil
}

// driveTokenRatesSafe runs the step with the bot's own reads and submitter.
func driveTokenRatesSafe(ctx context.Context, rpc *ethRPC, gql *vscGraphQL, sub *l2Submitter, cfg EVMBotConfig) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("TOKEN-RATE-1: panicked", "panic", r)
		}
	}()
	if sub == nil || rpc == nil {
		return
	}
	d := tokenRateDeps{
		now: time.Now,
		feeds: func() ([]tokenRateFeed, error) {
			st, err := gql.fetchContractState(ctx, cfg.ContractID, []string{"tsyms"})
			if err != nil {
				return nil, err
			}
			var syms, keys []string
			for _, s := range strings.Split(st["tsyms"], "|") {
				if s != "" {
					syms, keys = append(syms, s), append(keys, "trf-"+s, "tgr-"+s)
				}
			}
			if len(syms) == 0 {
				return nil, nil
			}
			if st, err = gql.fetchContractState(ctx, cfg.ContractID, keys); err != nil {
				return nil, err
			}
			var out []tokenRateFeed
			for _, s := range syms {
				if f, ok := parseTokenRateFeed(s, st["trf-"+s], st["tgr-"+s]); ok {
					out = append(out, f)
				}
			}
			return out, nil
		},
		header: func() (uint64, time.Time, error) {
			_, st, err := verifierState(ctx, gql, cfg.ContractID, []string{"h"})
			if err != nil {
				return 0, time.Time{}, err
			}
			tip, _ := strconv.ParseUint(st["h"], 10, 64)
			age := tipHeaderAge(ctx, gql, cfg, tip)
			if tip == 0 || age == 0 {
				return 0, time.Time{}, fmt.Errorf("header %d unreadable", tip)
			}
			return tip, time.Now().Add(-age), nil
		},
		proof: func(pool string, slot, h uint64) (accountProof, string, *big.Int, error) {
			return fetchStorageWord(ctx, rpc, pool, slot, h)
		},
		reference: func(symbol string, h uint64, at time.Time) (*big.Int, error) {
			r, ok := tokenRateReferences[symbol]
			if !ok || cfg.Network != "mainnet" {
				return nil, nil
			}
			return referenceRate(ctx, rpc, r, h, at)
		},
		simulate: func(calls []l2Call) ([]simulatedCall, error) {
			return gql.simulateContractCalls(ctx, sub.did.String(), cfg.ContractID, calls)
		},
		submit: func(c l2Call, rcUsed int64) error {
			_, err := sub.callContractL2(ctx, cfg.ContractID, c.Action, c.Payload, rcFromDryRun(rcUsed, vaultOpRcLimit))
			return err
		},
	}
	lines, err := runTokenRates(d, &tokenRates)
	if err != nil {
		slog.Warn("TOKEN-RATE-1: skipped", "err", err)
	}
	for _, l := range lines {
		switch {
		case strings.HasPrefix(l, "ALARM"):
			slog.Error("TOKEN-RATE-1: "+l, "contract", cfg.ContractID)
		case strings.Contains(l, "not updated") || strings.Contains(l, "unreadable"):
			slog.Warn("TOKEN-RATE-1: "+l, "contract", cfg.ContractID)
		default:
			slog.Info("TOKEN-RATE-1: "+l, "contract", cfg.ContractID)
		}
	}
}
