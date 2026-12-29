package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"vsc-node/lib/buildinfo"
)

// B11 / B12 / C4 / D7: the bot had no alarm for running out of RC (every map
// and confirm stops), for a drained gas reserve (ERC-20 withdrawals and sweeps wait), for
// a vault holding less ETH, or less of a watched ERC-20 (TOKENS), than the
// bridge has credited, or for the vault key nearing expiry (it retires ~14
// days after expiring and then can never sign again; renewKey), and nothing
// to poll for its health. botHealth checks those every HEALTH_CHECK_EVERY, logs
// each problem as a warning, and, with HEALTH_ADDR set, serves them on GET /health
// (200 ok, 503 unhealthy), as the BTC mapping bot's /health does.
//
//	HEALTH_ADDR            listen address, e.g. 127.0.0.1:8091 (unset: no endpoint)
//	RC_ALARM               warn below this many RC on the bot's L2 identity (default 20000)
//	HEALTH_CHECK_EVERY     how often the alarms are checked (Go duration, default 5m)
//	GAS_RESERVE_ALARM_WEI  warn below this gas reserve "gr" (default 0.1 ETH; under the
//	                       contract's MinGasReserve floor ERC-20 withdrawals wait: 0.05 ETH
//	                       before account-mapping FLOOR-1, 0.01 ETH after)
//	SCAN_STALE_AFTER       warn when the deposit scan has not advanced for this long
//	                       (Go duration, default 20m)

const defaultHealthCheckEvery = 5 * time.Minute

// defaultScanStaleAfter (B9, the BTC bot's "block processing stale"): a tick
// runs even when the deposit scan cannot advance (a block the RPC will not
// serve stops it there and the next tick retries), so a stuck scan never shows
// as a missed tick. Finalized blocks advance every epoch (~6.4 min), so 20
// minutes is about three epochs with no deposit scanned: an RPC that cannot
// serve the bot's next block (a pruned endpoint after downtime: testnet 11-02),
// or a finality stall. Either way deposits are not being credited.
const defaultScanStaleAfter = 20 * time.Minute

// keyExpiryWarnEpochs is how early the bot warns that the vault key expires:
// 28 epochs, 7 days at 6 hours an epoch.
const keyExpiryWarnEpochs = 28

type botHealth struct {
	mu          sync.Mutex
	rcAlarm     int64
	reserveWarn *big.Int
	staleAfter  time.Duration
	every       time.Duration

	lastTickAt  time.Time
	lastTickErr string
	scanned     uint64
	scannedAt   time.Time     // when scanned last advanced (or was first recorded)
	scanStale   time.Duration // no advance for longer is an alarm (B9)
	withdrawals int
	pendingMaps int
	// unresolvedMaps: pending maps older than mapResultTimeout (CG-A3: their
	// result could not be read), and the oldest one's submit time.
	unresolvedMaps   int
	unresolvedOldest int64
	deadLetters      int
	// retrying: dead letters the bot maps again itself (AutoRetry);
	// purgeAlarms: those near or past their generation's purge
	// (BOT-DEADLETTER-PURGE-STUCK-1), which make /health unhealthy.
	retrying    int
	purgeAlarms []string
	checkedAt   time.Time
	alarms      []string
}

func newBotHealth(poll time.Duration) *botHealth {
	h := &botHealth{rcAlarm: 20_000, reserveWarn: big.NewInt(1e17), staleAfter: 5 * poll, every: defaultHealthCheckEvery, scanStale: defaultScanStaleAfter}
	if v, err := time.ParseDuration(os.Getenv("HEALTH_CHECK_EVERY")); err == nil && v > 0 {
		h.every = v
	}
	if v, err := time.ParseDuration(os.Getenv("SCAN_STALE_AFTER")); err == nil && v > 0 {
		h.scanStale = v
	}
	if v, err := strconv.ParseInt(os.Getenv("RC_ALARM"), 10, 64); err == nil {
		h.rcAlarm = v
	}
	if v, ok := new(big.Int).SetString(os.Getenv("GAS_RESERVE_ALARM_WEI"), 10); ok {
		h.reserveWarn = v
	}
	if h.staleAfter < time.Minute {
		h.staleAfter = time.Minute
	}
	return h
}

// recordTick notes a finished tick.
func (h *botHealth) recordTick(now time.Time, err error, cp *Checkpoint) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lastTickAt = now
	h.lastTickErr = ""
	if err != nil {
		h.lastTickErr = err.Error()
	}
	if h.scannedAt.IsZero() || cp.LastScannedBlock != h.scanned {
		h.scannedAt = now
	}
	h.scanned = cp.LastScannedBlock
	h.withdrawals = len(cp.SentWithdrawals)
	h.pendingMaps = len(cp.PendingMaps)
	h.unresolvedMaps, h.unresolvedOldest = 0, 0
	cp.mu.Lock()
	for _, pm := range cp.PendingMaps {
		if now.Sub(time.Unix(pm.SubmittedAt, 0)) > mapResultTimeout {
			h.unresolvedMaps++
			if h.unresolvedOldest == 0 || pm.SubmittedAt < h.unresolvedOldest {
				h.unresolvedOldest = pm.SubmittedAt
			}
		}
	}
	cp.mu.Unlock()
	h.deadLetters, h.retrying = 0, 0 // for the operator: an AutoRetry one is mapped again by the bot (I-46)
	cp.mu.Lock()
	for _, d := range cp.DeadLetters {
		if !d.AutoRetry {
			h.deadLetters++
		} else {
			h.retrying++
		}
	}
	h.purgeAlarms = append([]string(nil), cp.purgeAlarms...)
	cp.mu.Unlock()
}

// due reports whether the alarms are due a check.
func (h *botHealth) due(now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return now.Sub(h.checkedAt) >= h.every
}

// check reads the bot's RC, the bridge's gas reserve and ETH custody, and the
// vault's L1 balance, and keeps (and logs) every alarm. A read that fails is
// itself reported, never taken as healthy.
// A01: vaults and keyIDs are every vault generation that holds or may
// receive funds (and a pending one's key): during a rotation the custody is
// split across them, and a retiring generation's key must not expire before
// it is swept. wantSince is when the bot started asking for a header proof (0:
// it is not asking).
func (h *botHealth) check(ctx context.Context, now time.Time, gql *vscGraphQL, rpc *ethRPC, contractID string, keyIDs []string, did string, vaults []string, tokens map[string]string, wantSince int64, depositVaults []string) {
	var alarms []string
	warn := func(msg string, args ...any) {
		alarms = append(alarms, msg)
		slog.Warn(msg, args...)
	}

	if a := rotationRCAlarm(vaultOpNow()); a != "" {
		warn(a)
	}
	for _, a := range stuckSweepAlarms() {
		warn(a)
	}
	if n := reporterFailed.Load(); n >= 6 { // an hour
		warn(fmt.Sprintf("B6: the theft watch could not check every vault %d times in a row: is there an endpoint in ETH_RPC with old state (archive)?", n))
	}
	if a := headWithdrawalAlarm(ctx, gql, contractID); a != "" {
		warn(a)
	}

	if rc, known, err := gql.fetchAccountRC(ctx, did); err != nil {
		warn("B11: cannot read the bot's RC", "err", err)
	} else if known && rc < h.rcAlarm {
		warn(fmt.Sprintf("B11: bot RC %d is below %d: maps and confirms will stop", rc, h.rcAlarm), "did", did)
	}

	for _, tssKeyID := range keyIDs {
		if status, expiry, epoch, err := gql.fetchKeyExpiry(ctx, tssKeyID); err != nil {
			warn("D7: cannot read the vault key's expiry", "key", tssKeyID, "err", err)
		} else if status == "deprecated" {
			warn("D7: the vault key has expired: run renewKey now; it retires ~14 days after expiring and then can never sign", "key", tssKeyID)
		} else if status == "active" && expiry > 0 && expiry <= epoch+keyExpiryWarnEpochs {
			warn(fmt.Sprintf("D7: the vault key expires in %d epochs (~%dh): run renewKey", expiry-min(expiry, epoch), 6*(expiry-min(expiry, epoch))), "key", tssKeyID)
		}
	}

	// A10 (BI7): a header proof wanted for hours means the operator is not
	// proving (PROVE spent, or down) while deposits and withdrawals wait.
	if wantSince > 0 && now.Sub(time.Unix(wantSince, 0)) > wantProofAlarmAfter {
		warn(fmt.Sprintf("A10: a header proof has been wanted for %s: check the operator and its PROVE balance", now.Sub(time.Unix(wantSince, 0)).Round(time.Minute)))
	}

	st, err := gql.fetchContractState(ctx, contractID, []string{"gr", "s-eth", "chainid", "th", "si"})
	if err != nil {
		warn("B12: cannot read the bridge's gas reserve and custody", "err", err)
	} else {
		// B6: the bridge's own halts, which stop its vault keysigns on the nodes.
		if st["th"] != "" {
			warn("P1: the bridge's theft halt is set (a vault address sent a transaction the bridge never authorized): vault keysigns are stopped until the owner's clearTheftHalt")
		}
		if st["si"] != "" {
			warn("C2: the bridge's custody halt is set at block " + st["si"] + " (" + shortAssets(ctx, gql, contractID, st["chainid"], tokens) + "): vault keysigns are stopped until a full custody proof or the owner's setCustodyCheck")
		}
		reserve, _ := new(big.Int).SetString(st["gr"], 10)
		if reserve == nil {
			reserve = new(big.Int)
		}
		if reserve.Cmp(h.reserveWarn) < 0 {
			warn(fmt.Sprintf("B12: gas reserve %s wei is below the %s wei alarm level: ERC-20 withdrawals wait below the bridge's MinGasReserve floor, and migration sweeps when it cannot cover their gas (seed it with a to_reserve=1 deposit)", reserve, h.reserveWarn))
		}
		// The bridge lowers custody when it queues a withdrawal, before the L1
		// transfer, and credits a reverted one back only after it mined, so
		// the vault never rightly holds less than custody. (A pending
		// withdrawal is not added to the vault's side: it is already out of
		// custody, and adding it could only hide a shortfall.)
		custody, ok := supplyActive(st["s-eth"])
		if !ok {
			warn("C4: cannot parse the bridge's ETH custody", "s-eth", st["s-eth"])
		} else if bal, berr := sumBalances(vaults, rpc.getBalance); berr != nil {
			warn("C4: cannot read the vault's L1 balance", "err", berr)
		} else if short := new(big.Int).Sub(custody, bal); short.Sign() > 0 {
			warn(fmt.Sprintf("C4: vault %s holds %s wei, %s short of the %s wei of ETH the bridge has credited", strings.Join(vaults, "+"), bal, short, custody))
		}
		checkTokenCustody(ctx, warn, gql, rpc, contractID, st["chainid"], vaults, tokens)
		checkUnwatchedTokens(ctx, warn, gql, contractID, tokens)
	}
	checkDepositContracts(warn, rpc, depositVaults)

	h.mu.Lock()
	h.alarms = alarms
	h.checkedAt = now
	h.mu.Unlock()
}

// shortAssets names the assets whose custody proof found the vault short
// ("sis-<asset>", set with the halt), for the C2 alarm (I-11, testnet 11-04
// 04:37: a USDC shortfall was reported as "less ETH than the bridge booked").
func shortAssets(ctx context.Context, gql *vscGraphQL, contractID, chainID string, tokens map[string]string) string {
	assets := []string{"eth"}
	if len(tokens) > 0 {
		if chainID == "" {
			chainID = "1"
		}
		addrs := make([]string, 0, len(tokens))
		for a := range tokens {
			addrs = append(addrs, a)
		}
		sort.Strings(addrs)
		keys := make([]string, len(addrs))
		for i, a := range addrs {
			keys[i] = "t-" + chainID + "-" + strings.TrimPrefix(a, "0x")
		}
		if reg, err := gql.fetchContractState(ctx, contractID, keys); err == nil {
			for _, k := range keys {
				if sym := strings.Split(reg[k], "|")[0]; sym != "" {
					assets = append(assets, sym)
				}
			}
		}
	}
	keys := make([]string, len(assets))
	for i, a := range assets {
		keys[i] = "sis-" + a
	}
	st, err := gql.fetchContractState(ctx, contractID, keys)
	if err != nil {
		return "the short asset is unreadable: " + err.Error()
	}
	var short []string
	for i, a := range assets {
		if st[keys[i]] != "" {
			short = append(short, strings.ToUpper(a)+" at block "+st[keys[i]])
		}
	}
	if len(short) == 0 {
		return "an asset the bot does not watch is short: check the bridge's sis-* keys"
	}
	return "the vault holds less than the bridge booked of: " + strings.Join(short, ", ")
}

// checkTokenCustody is C4 for each watched ERC-20: the vault's balanceOf must
// cover the token's custody, as for ETH (custody drops at unmap, a reverted
// transfer is credited back after it mined). The token's symbol, which names
// its custody record s-<symbol>, is read from the bridge's own registry entry
// t-<chainid>-<address hex>, so no symbol is configured on the bot.
func checkTokenCustody(ctx context.Context, warn func(string, ...any), gql *vscGraphQL, rpc *ethRPC, contractID, chainID string, vaults []string, tokens map[string]string) {
	vault := strings.Join(vaults, "+")
	if len(tokens) == 0 {
		return
	}
	if chainID == "" {
		chainID = "1" // the bridge's chainId() when none is set
	}
	addrs := make([]string, 0, len(tokens))
	for a := range tokens {
		addrs = append(addrs, a)
	}
	sort.Strings(addrs)
	keys := make([]string, len(addrs))
	for i, a := range addrs {
		keys[i] = "t-" + chainID + "-" + strings.TrimPrefix(a, "0x")
	}
	reg, err := gql.fetchContractState(ctx, contractID, keys)
	if err != nil {
		warn("C4: cannot read the bridge's token registry", "err", err)
		return
	}
	for i, a := range addrs {
		sym := strings.Split(reg[keys[i]], "|")[0]
		if sym == "" {
			warn(fmt.Sprintf("C4: token %s is not registered on the bridge: its deposits are refused", a))
			continue
		}
		st, err := gql.fetchContractState(ctx, contractID, []string{"s-" + sym})
		if err != nil {
			warn(fmt.Sprintf("C4: cannot read the bridge's %s custody", sym), "err", err)
			continue
		}
		custody, ok := supplyActive(st["s-"+sym])
		if !ok {
			warn(fmt.Sprintf("C4: cannot parse the bridge's %s custody", sym), "s-"+sym, st["s-"+sym])
			continue
		}
		bal, err := sumBalances(vaults, func(v string) (*big.Int, error) { return rpc.erc20BalanceOf(a, v) })
		if err != nil {
			warn(fmt.Sprintf("C4: cannot read the vault's %s balance", sym), "token", a, "err", err)
			continue
		}
		if short := new(big.Int).Sub(custody, bal); short.Sign() > 0 {
			warn(fmt.Sprintf("C4: vault %s holds %s %s, %s short of the %s %s the bridge has credited", vault, bal, sym, short, custody, sym))
		}
		for _, v := range vaults {
			if frozen, view := rpc.erc20Frozen(a, v); frozen {
				warn(fmt.Sprintf("C4: vault %s is frozen by the %s token (%s): its %s cannot move, so %s withdrawals revert on L1 and are refunded; the custody proof still counts it as held", v, sym, view, sym, sym), "token", a)
			}
		}
	}
}

// freezeViews are the token views that report a holder frozen: Circle's
// FiatToken isBlacklisted(address) (USDC) and Tether's isBlackListed(address).
// A frozen vault still holds its balance (the custody proof counts it, USDC
// keeps the flag in bit 255 of the same word), so the bridge does not halt on
// it (owner 11-03: alarm only); the bot says so.
var freezeViews = []struct{ name, selector string }{
	{"isBlacklisted", "0xfe575a87"},
	{"isBlackListed", "0xe47d6060"},
}

// erc20Frozen asks the token whether it froze holder, through the first freeze
// view that answers with a boolean. A token with none answers nothing: not
// frozen (no answer is not an alarm).
func (e *ethRPC) erc20Frozen(token, holder string) (frozen bool, view string) {
	for _, v := range freezeViews {
		data := v.selector + strings.Repeat("0", 24) + strings.TrimPrefix(strings.ToLower(holder), "0x")
		raw, err := e.call("eth_call", fmt.Sprintf(`{"to":"%s","data":"%s"}, "latest"`, token, data))
		if err != nil {
			continue
		}
		var word string
		if json.Unmarshal(raw, &word) != nil {
			continue
		}
		word = strings.TrimPrefix(word, "0x")
		if len(word) != 64 {
			continue
		}
		switch strings.TrimLeft(word, "0") {
		case "":
			return false, v.name
		case "1":
			return true, v.name
		}
	}
	return false, ""
}

// wantProofAlarmAfter is how long a header proof may be wanted before /health
// alarms (A10). A need starts once its block is final; the operator batches
// for 10 minutes and proves in 1-2, so on testnet 11-04 every need cleared 15-25
// minutes after it appeared. I-30 (11-04): the operator's daily budget ran out
// at 18:01 and this alarm, then at 6 h, would have stayed quiet through most of
// a 9 h 20 m stall; at 45 minutes it fires about twice a normal cycle in.
var wantProofAlarmAfter = 45 * time.Minute

// sumBalances is the total of balance over vaults.
func sumBalances(vaults []string, balance func(string) (*big.Int, error)) (*big.Int, error) {
	total := new(big.Int)
	for _, v := range vaults {
		b, err := balance(v)
		if err != nil {
			return nil, err
		}
		total.Add(total, b)
	}
	return total, nil
}

// supplyActive is the custody field (Active, the first) of a bridge supply
// record "active|user|fee|basefee": 0 when there is no record (nothing
// bridged yet), false when the record does not parse.
func supplyActive(rec string) (*big.Int, bool) {
	if rec == "" {
		return new(big.Int), true
	}
	v, ok := new(big.Int).SetString(strings.Split(rec, "|")[0], 10)
	return v, ok
}

type healthReport struct {
	Status           string   `json:"status"`    // starting, ok, unhealthy
	GitCommit        string   `json:"gitCommit"` // source commit of this binary
	LastTickAt       string   `json:"lastTickAt,omitempty"`
	LastScannedBlock uint64   `json:"lastScannedBlock"`
	Withdrawals      int      `json:"pendingWithdrawals"`
	PendingMaps      int      `json:"pendingMaps"`
	DeadLetters      int      `json:"deadLetters"`
	RetryingMaps     int      `json:"retryingDeadLetters"`
	CheckedAt        string   `json:"checkedAt,omitempty"`
	Issues           []string `json:"issues,omitempty"`
}

func (h *botHealth) report(now time.Time) healthReport {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := healthReport{GitCommit: buildinfo.Commit(), LastScannedBlock: h.scanned, Withdrawals: h.withdrawals, PendingMaps: h.pendingMaps, DeadLetters: h.deadLetters, RetryingMaps: h.retrying}
	if h.lastTickAt.IsZero() {
		r.Status = "starting"
		return r
	}
	r.LastTickAt = h.lastTickAt.UTC().Format(time.RFC3339)
	if !h.checkedAt.IsZero() {
		r.CheckedAt = h.checkedAt.UTC().Format(time.RFC3339)
	}
	if age := now.Sub(h.lastTickAt); age > h.staleAfter {
		r.Issues = append(r.Issues, fmt.Sprintf("no tick for %ds", int64(age.Seconds())))
	}
	if h.lastTickErr != "" {
		r.Issues = append(r.Issues, "last tick failed: "+h.lastTickErr)
	}
	if age := now.Sub(h.scannedAt); age > h.scanStale {
		r.Issues = append(r.Issues, fmt.Sprintf("deposit scan stale for %ds at block %d", int64(age.Seconds()), h.scanned))
	}
	if h.deadLetters > 0 {
		r.Issues = append(r.Issues, fmt.Sprintf("%d deposit(s) dead-lettered: map them by hand", h.deadLetters))
	}
	if h.unresolvedMaps > 0 {
		r.Issues = append(r.Issues, fmt.Sprintf("CG-A3: %d map(s) with no readable result for over %s (oldest sent %ds ago): the node's GraphQL cannot answer for them", h.unresolvedMaps, mapResultTimeout, int64(now.Sub(time.Unix(h.unresolvedOldest, 0)).Seconds())))
	}
	r.Issues = append(r.Issues, h.purgeAlarms...)
	r.Issues = append(r.Issues, h.alarms...)
	r.Status = "ok"
	if len(r.Issues) > 0 {
		r.Status = "unhealthy"
	}
	return r
}

func (h *botHealth) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		r := h.report(time.Now())
		w.Header().Set("Content-Type", "application/json")
		if r.Status == "unhealthy" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(r)
	}
}

// serveHealth serves GET /health on addr until the process exits.
func serveHealth(addr string, h *botHealth, retries *deadLetterRetries) {
	mux := http.NewServeMux()
	mux.Handle("GET /health", h.handler())
	if retries != nil {
		mux.Handle("POST /retry", retries.handler()) // P7
	}
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second}
	slog.Info("health endpoint listening", "addr", addr)
	if err := srv.ListenAndServe(); err != nil {
		slog.Error("health endpoint stopped", "err", err)
	}
}

// fetchAccountRC returns account's available RC; known is false when the
// node has no RC record for it (reported as unknown, not as zero).
func (g *vscGraphQL) fetchAccountRC(ctx context.Context, account string) (int64, bool, error) {
	data, err := g.query(ctx, `query($a: String!){ getAccountRC(account: $a){ amount } }`, map[string]interface{}{"a": account})
	if err != nil {
		return 0, false, err
	}
	var parsed struct {
		GetAccountRC *struct {
			Amount int64 `json:"amount"`
		} `json:"getAccountRC"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return 0, false, err
	}
	if parsed.GetAccountRC == nil {
		return 0, false, nil
	}
	return parsed.GetAccountRC.Amount, true, nil
}

// getCode returns the runtime code at addr at the latest block ("0x": none).
func (e *ethRPC) getCode(addr string) (string, error) {
	data, err := e.call("eth_getCode", fmt.Sprintf(`"%s", "latest"`, addr))
	if err != nil {
		return "", err
	}
	var code string
	if err := json.Unmarshal(data, &code); err != nil {
		return "", err
	}
	return code, nil
}

// checkDepositContracts is I-28 (testnet 11-04): depositAddress() names the
// active vault's MagiDeposit (RP-7, CREATE2-derived) whether or not it is
// deployed, and nothing in a rotation deploys the new generation's. A
// deposit(recipient) call to an address with no code succeeds on L1, emits no
// Deposit log and is never credited (0.001 ETH lost to gen 1's on 11-04). So
// every generation with a key that the bridge can name, the pending one
// included, is checked, and an undeployed one is an alarm until someone
// deploys it (the deterministic CREATE2 proxy, salt 0; permissionless).
func checkDepositContracts(warn func(string, ...any), rpc *ethRPC, vaults []string) {
	for _, v := range vaults {
		for i, dc := range depositContracts(v) {
			name := "MagiDeposit"
			if i == 1 {
				name = "MagiDepositV2" // AFFILIATE-HBD-1: depositAddressV2()
			}
			code, err := rpc.getCode(dc)
			if err != nil {
				warn("I-28: cannot read the "+name+"'s code", "magideposit", dc, "vault", v, "err", err)
				continue
			}
			if code == "" || code == "0x" {
				warn(fmt.Sprintf("I-28: %s %s of vault %s is not deployed: deposit(recipient) calls to it succeed on L1 and are never credited; deploy it (CREATE2 proxy, salt 0) before the bridge names it", name, dc, v))
			}
		}
	}
}

// getBalance returns addr's L1 balance in wei at the latest block.
func (e *ethRPC) getBalance(addr string) (*big.Int, error) {
	data, err := e.call("eth_getBalance", fmt.Sprintf(`"%s", "latest"`, addr))
	if err != nil {
		return nil, err
	}
	var hexBal string
	if err := json.Unmarshal(data, &hexBal); err != nil {
		return nil, err
	}
	bal, ok := new(big.Int).SetString(strings.TrimPrefix(hexBal, "0x"), 16)
	if !ok {
		return nil, fmt.Errorf("eth_getBalance: %q is not a hex quantity", hexBal)
	}
	return bal, nil
}

// erc20BalanceOf returns holder's balance of token at the latest block. A
// reply that is not one 32-byte word (no contract at the address, say) is an
// error.
func (e *ethRPC) erc20BalanceOf(token, holder string) (*big.Int, error) {
	data := "0x70a08231" + strings.Repeat("0", 24) + strings.TrimPrefix(strings.ToLower(holder), "0x")
	raw, err := e.call("eth_call", fmt.Sprintf(`{"to":"%s","data":"%s"}, "latest"`, token, data))
	if err != nil {
		return nil, err
	}
	var word string
	if err := json.Unmarshal(raw, &word); err != nil {
		return nil, err
	}
	word = strings.TrimPrefix(word, "0x")
	bal, ok := new(big.Int).SetString(word, 16)
	if len(word) != 64 || !ok {
		return nil, fmt.Errorf("balanceOf: %q is not a uint256", word)
	}
	return bal, nil
}

// fetchKeyExpiry returns the TSS key's status and expiry epoch, and the
// network's current epoch.
func (g *vscGraphQL) fetchKeyExpiry(ctx context.Context, keyID string) (status string, expiry, epoch uint64, err error) {
	data, err := g.query(ctx, `query($id: String!){ getTssKey(keyId: $id){ status expiry_epoch } localNodeInfo { epoch } }`, map[string]interface{}{"id": keyID})
	if err != nil {
		return "", 0, 0, err
	}
	var parsed struct {
		GetTssKey *struct {
			Status      string `json:"status"`
			ExpiryEpoch uint64 `json:"expiry_epoch"`
		} `json:"getTssKey"`
		LocalNodeInfo *struct {
			Epoch uint64 `json:"epoch"`
		} `json:"localNodeInfo"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return "", 0, 0, err
	}
	if parsed.GetTssKey == nil || parsed.LocalNodeInfo == nil {
		return "", 0, 0, fmt.Errorf("no key %s or node info", keyID)
	}
	return parsed.GetTssKey.Status, parsed.GetTssKey.ExpiryEpoch, parsed.LocalNodeInfo.Epoch, nil
}
