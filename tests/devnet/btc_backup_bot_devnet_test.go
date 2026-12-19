//go:build evm_devnet

package devnet

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"vsc-node/cmd/mapping-bot/mapper"
	"vsc-node/modules/db"

	ethCrypto "github.com/ethereum/go-ethereum/crypto"
)

// BOT-TWO-RC-1: several BTC mapping bots on one contract. The REAL mapping-bot
// binary runs three times (own key, own database) against five real nodes, the
// BTC contract and a regtest bitcoind. Each round makes one deposit and one
// withdrawal, then relays Bitcoin headers one at a time (the contract acts at
// depth 2 on regtest), and counts what each bot's key actually called on Magi.
//
//	BTC_BACKUP_BOT_RUN=1 BTC_MAPPING_WASM_PATH=... DEVNET_FLOOR_CONSENSUS=20 \
//	  go test -tags evm_devnet -v -run TestBTCBackupBots -timeout 150m ./tests/devnet/
func TestBTCBackupBots(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	if os.Getenv("BTC_BACKUP_BOT_RUN") == "" {
		t.Skip("set BTC_BACKUP_BOT_RUN=1")
	}
	requireDocker(t)
	wasm := os.Getenv("BTC_MAPPING_WASM_PATH")
	if _, err := os.Stat(wasm); wasm == "" || err != nil {
		t.Fatalf("BTC_MAPPING_WASM_PATH must point at the btc-mapping-contract regtest wasm: %q %v", wasm, err)
	}
	budget := 140 * time.Minute
	ctx, cancel := devnetWithTimeout(context.Background(), vfTestBudget(budget))
	t.Cleanup(cancel)
	cfg := vfSlowReshareConfig()
	cfg.SkipFunding = false
	cfg.EnableBitcoind = true
	cfg.SysConfigOverrides.ConsensusParams.VaultRotationV2ActivationHeight = custodyHpin
	d, _ := startDevnetNoKey(t, cfg, budget)
	env := vfSetup(t, d, ctx, wasm, custodyHpin, 50_000_000, "several mapping bots")
	vfWaitV2On(t, d, ctx, custodyHpin)

	x := &bbEnv{t: t, d: d, ctx: ctx, cid: env.cid, c: &vfCase{t: t}, bin: bbBuild(t)}
	// The bots run on wall clock: no fast blocks from here on.
	d.AddExternalHold("btc mapping bots", func() bool { return true })
	main, b1, b2 := x.newBot("main", 0, 2), x.newBot("backup1", 1, 3), x.newBot("backup2", 2, 4)
	bots := []*bbBot{main, b1, b2}
	for _, b := range bots {
		b.start()
	}

	// A: everyone up. The main bot does all the work, the backups pay nothing.
	for i := 1; i <= 3; i++ {
		x.round(fmt.Sprintf("A%d all three up (0/1/2)", i), bots, nil, map[string]int{"main": 1}, false)
	}
	// B: the main bot is down. Backup 1 takes over, backup 2 pays nothing.
	main.stop()
	for i := 1; i <= 2; i++ {
		x.round(fmt.Sprintf("B%d main down (1/2)", i), bots, nil, map[string]int{"backup1": 1}, false)
	}
	// C: main and backup 1 die after the Bitcoin payout is posted, before it is
	// confirmed on Magi. Backup 2 finishes both.
	main.start()
	x.round("C main and backup1 die mid-way (2)", bots, func() { main.stop(); b1.stop() }, map[string]int{"backup2": 1}, false)
	// D: both come back on their old databases and catch up. Nothing is sent twice.
	before := x.counts(bots)
	main.start()
	b1.start()
	devnetSleep(90 * time.Second)
	after := x.counts(bots)
	x.c.rec("BB-D", "main and backup1 come back, catch up and send nothing twice", bbSame(before, after), fmt.Sprintf("calls before %v after %v", before, after))
	x.round("D2 all three up again", bots, nil, map[string]int{"main": 1}, false)
	// E: Bitcoin headers arrive in one burst, so every bot is due at once. Calls may
	// double; money must not.
	x.round("E burst of headers (0/1/2)", bots, nil, nil, true)
	// F (the case this setting warns about): two backups with the SAME number and
	// the main bot down. Both step in, both pay.
	main.stop()
	b2.restartWith(1)
	x.round("F main down, two backups both at 1", bots, nil, map[string]int{"backup1": 1, "backup2": 1}, false)
	// G (the loss before this setting): two bots at 0.
	b2.stop()
	b1.restartWith(0)
	main.start()
	devnetSleep(30 * time.Second)
	x.round("G two main bots (0/0)", bots, nil, map[string]int{"main": 1, "backup1": 1}, false)

	vfAssertContractIdentical(x.c, d, ctx, env.cid, vfAllNodes(5), 4*time.Minute, "BB-IDENT")
	x.c.summary("TestBTCBackupBots")
}

type bbEnv struct {
	t     *testing.T
	d     *Devnet
	ctx   context.Context
	cid   string
	c     *vfCase
	bin   string
	n     int
	posts sync.Map // "<bot>/<txid>" -> posted

	// hold: how long a round waits at depth 2 for the bots to finish before the
	// next header (0: 75 s). settle: how long the last round took from there.
	hold, settle time.Duration

	// A counter and a 429 switch in front of each bot's Bitcoin API
	// (btc_bot_api_pace_ab_devnet_test.go); open unless a test closes it.
	gatesMu sync.Mutex
	gates   map[string]*bbGate
}

type bbBot struct {
	x    *bbEnv
	name string
	wait uint64
	node int
	dir  string
	key  string
	did  string
	port int
	api  *httptest.Server
	cmd  *exec.Cmd
	log  *os.File
}

func bbBuild(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("BTC_BOT_BIN"); p != "" {
		return p
	}
	bin := filepath.Join(t.TempDir(), "mapping-bot")
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", bin, "vsc-node/cmd/mapping-bot").CombinedOutput(); err != nil {
		t.Fatalf("building the mapping bot: %v\n%s", err, out)
	}
	return bin
}

// newBot writes the config files of a bot with its own throwaway key and
// database, and gives its account 100 HBD (100,000 RC).
func (x *bbEnv) newBot(name string, wait uint64, node int) *bbBot {
	x.t.Helper()
	priv, err := ethCrypto.GenerateKey()
	if err != nil {
		x.t.Fatalf("key: %v", err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		x.t.Fatalf("port: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	b := &bbBot{x: x, name: name, wait: wait, node: node, dir: x.t.TempDir(), port: port,
		key: hex.EncodeToString(ethCrypto.FromECDSA(priv)),
		did: "did:pkh:eip155:1:" + ethCrypto.PubkeyToAddress(priv.PublicKey).Hex()}
	b.api = httptest.NewServer(x.gate(name).wrap(x.esplora(name)))
	x.t.Cleanup(func() { b.stop(); b.api.Close() })
	b.writeConfig()
	raw, _ := json.Marshal(map[string]any{"DbURI": x.d.MongoURI(), "DbName": "bb-" + name})
	path := db.NewDbConfig(b.dir).FilePath()
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		x.t.Fatalf("db config: %v", err)
	}
	dir := os.Getenv("DEVNET_LOG_DIR")
	if dir == "" {
		dir = b.dir
	}
	if b.log, err = os.Create(filepath.Join(dir, "bot-"+name+".log")); err != nil {
		x.t.Fatalf("bot log: %v", err)
	}
	if err := fundL2FromInitminer(x.d, b.did, "100.000"); err != nil {
		x.t.Fatalf("funding %s: %v", name, err)
	}
	if err := pollUntil(x.ctx, 3*time.Minute, func() bool { return x.rc(b.did) >= 100_000 }); err != nil {
		x.t.Fatalf("%s has %d RC after the funding, want 100000", name, x.rc(b.did))
	}
	x.t.Logf("BOT %s wait=%d node=magi-%d %s rc=%d", name, wait, node, b.did, x.rc(b.did))
	return b
}

func (b *bbBot) writeConfig() {
	raw, _ := json.Marshal(map[string]any{
		"ContractId": b.x.cid, "ConnectedGraphQLAddrs": []string{b.x.d.GQLEndpoint(b.node)},
		"HttpPort": b.port, "RcLimit": 10000, "BackupWaitBlocks": b.wait, "BotEthPrivKey": b.key,
	})
	path := mapper.NewMappingBotConfig(b.dir).FilePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		b.x.t.Fatalf("config dir: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		b.x.t.Fatalf("bot config: %v", err)
	}
}

func (b *bbBot) start() {
	b.x.t.Helper()
	if b.cmd != nil {
		return
	}
	cmd := exec.Command(b.x.bin, "-network", "devnet", "-chain", "btc", "-chain-network", "regtest",
		"-data-dir", b.dir, "-chain-api", b.api.URL)
	cmd.SysProcAttr = dieWithTest()
	cmd.Stdout, cmd.Stderr = b.log, b.log
	if err := cmd.Start(); err != nil {
		b.x.t.Fatalf("starting %s: %v", b.name, err)
	}
	b.cmd = cmd
	if err := pollUntil(b.x.ctx, time.Minute, func() bool {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/health", b.port))
		if err != nil {
			return false
		}
		resp.Body.Close()
		return true
	}); err != nil {
		b.x.t.Fatalf("%s did not come up; see %s", b.name, b.log.Name())
	}
	b.x.t.Logf("BOT %s started (wait %d)", b.name, b.wait)
}

func (b *bbBot) stop() {
	if b.cmd == nil {
		return
	}
	_ = b.cmd.Process.Signal(syscall.SIGTERM)
	done := make(chan struct{})
	go func() { _ = b.cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(60 * time.Second): // wall: the bot runs on wall time
		_ = b.cmd.Process.Kill()
		<-done
	}
	b.cmd = nil
	b.x.t.Logf("BOT %s stopped", b.name)
}

func (b *bbBot) restartWith(wait uint64) {
	b.stop()
	b.wait = wait
	b.writeConfig()
	b.start()
}

// register asks the bot for instruction's deposit address, as Altera does.
func (b *bbBot) register(instruction string) string {
	b.x.t.Helper()
	body, _ := json.Marshal(map[string]string{"instruction": instruction})
	resp, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d/", b.port), "application/json", bytes.NewReader(body))
	if err != nil {
		b.x.t.Fatalf("registering with %s: %v", b.name, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	_, rest, ok := strings.Cut(string(raw), ": ")
	if resp.StatusCode >= 300 || !ok {
		b.x.t.Fatalf("registering with %s: %d %s", b.name, resp.StatusCode, raw)
	}
	return strings.Fields(rest)[0]
}

type bbCalls struct{ Map, Confirm, Other, Failed int }

// calls counts the contract calls b's key has landed on Magi, read from a node.
func (x *bbEnv) calls(b *bbBot) bbCalls {
	x.t.Helper()
	var out struct {
		Txs []struct {
			Status string `json:"status"`
			Ops    []struct {
				Data map[string]any `json:"data"`
			} `json:"ops"`
		} `json:"findTransaction"`
	}
	if err := x.d.gqlQuery(x.ctx, 5, `query($a:String!){findTransaction(filterOptions:{byAccount:$a,limit:100}){status ops{data}}}`,
		map[string]any{"a": b.did}, &out); err != nil {
		x.t.Fatalf("reading %s's calls: %v", b.name, err)
	}
	var n bbCalls
	for _, tx := range out.Txs {
		for _, op := range tx.Ops {
			switch op.Data["action"] {
			case "map":
				n.Map++
			case "confirmSpend":
				n.Confirm++
			case nil:
				continue // the funding
			default:
				n.Other++
			}
			if tx.Status == "FAILED" {
				n.Failed++
			}
		}
	}
	return n
}

func (x *bbEnv) counts(bots []*bbBot) map[string]bbCalls {
	out := map[string]bbCalls{}
	for _, b := range bots {
		out[b.name] = x.calls(b)
	}
	return out
}

func bbSame(a, b map[string]bbCalls) bool {
	for k := range a {
		if a[k] != b[k] {
			return false
		}
	}
	return len(a) == len(b)
}

func (x *bbEnv) rc(account string) int64 {
	var out struct {
		RC *struct {
			Amount int64 `json:"amount"`
		} `json:"getAccountRC"`
	}
	if err := x.d.gqlQuery(x.ctx, 5, `query($a:String!){getAccountRC(account:$a){amount}}`, map[string]any{"a": account}, &out); err != nil || out.RC == nil {
		return -1
	}
	return out.RC.Amount
}

// step mines one Bitcoin block and relays its header to the contract.
func (x *bbEnv) step() uint64 {
	x.t.Helper()
	h, err := x.d.MineBlocks(x.ctx, 1)
	if err != nil {
		x.t.Fatalf("mine: %v", err)
	}
	f19RelayHeaders(x.t, x.d, x.ctx, x.cid, h)
	if got := contractLastHeight(x.t, x.d, x.ctx, x.cid); got < h {
		devnetSleep(15 * time.Second)
		f19RelayHeaders(x.t, x.d, x.ctx, x.cid, h)
	}
	return h
}

// round: one deposit and one withdrawal, then headers one by one. want = how many
// deposit calls AND how many withdrawal confirmations each bot pays for (a bot not
// named must pay for none); nil want only checks the money. afterPost runs once the
// Bitcoin payout is in the mempool.
func (x *bbEnv) round(name string, bots []*bbBot, afterPost func(), want map[string]int, burst bool) {
	t := x.t
	t.Helper()
	x.n++
	const dep, out = int64(2_000_000), int64(1_000_000)
	user := fmt.Sprintf("hive:bbuser%d", x.n)
	before := x.counts(bots)
	rc0 := map[string]int64{}
	addr := ""
	for _, b := range bots {
		rc0[b.name] = x.rc(b.did)
		if b.cmd == nil {
			continue
		}
		a := b.register("deposit_to=" + user)
		if addr != "" && a != addr {
			t.Fatalf("%s: %s gives %s, another bot %s", name, b.name, a, addr)
		}
		addr = a
	}

	// The withdrawal: the nodes sign it, the bots post it to Bitcoin.
	dest, err := x.d.bitcoinCli(x.ctx, "getnewaddress")
	if err != nil {
		t.Fatalf("getnewaddress: %v", err)
	}
	had := txSpendIds(t, x.d, x.ctx, x.cid)
	if s, tx := vstatusTx(t, x.d, x.ctx, 1, x.cid, "unmap", fmt.Sprintf(`{"amount":"%d","to":"%s"}`, out, dest)); !isOK(s) {
		t.Fatalf("%s: unmap %s %s", name, s, vfCallResult(x.d, x.ctx, 1, tx))
	}
	spend := ""
	inMempool := func() bool {
		if spend == "" {
			for _, id := range txSpendIds(t, x.d, x.ctx, x.cid) {
				if !contains(had, id) {
					spend = id
				}
			}
		}
		if spend == "" {
			return false
		}
		_, err := x.d.bitcoinCli(x.ctx, "getmempoolentry", spend)
		return err == nil
	}
	if err := pollUntil(x.ctx, 12*time.Minute, inMempool); err != nil {
		t.Fatalf("%s: the payout %q was never posted to Bitcoin", name, spend)
	}
	// Every running bot records the payout as sent, not only the one that won.
	_ = pollUntil(x.ctx, time.Minute, func() bool {
		for _, b := range bots {
			if _, ok := x.posts.Load(b.name + "/" + spend); b.cmd != nil && !ok {
				return false
			}
		}
		return true
	})
	if _, err := x.d.bitcoinCli(x.ctx, "sendtoaddress", addr, fmt.Sprintf("%d.%08d", dep/1e8, dep%int64(1e8))); err != nil {
		t.Fatalf("%s: deposit: %v", name, err)
	}
	if afterPost != nil {
		afterPost()
	}

	credited := func() int64 { return balanceSats(t, x.d, x.ctx, x.cid, user) }
	settled := func() bool { return !contains(txSpendIds(t, x.d, x.ctx, x.cid), spend) }
	done := func() bool { return credited() > 0 && settled() }
	var trace []string
	if burst {
		h, err := x.d.MineBlocks(x.ctx, 6)
		if err != nil {
			t.Fatalf("mine: %v", err)
		}
		f19RelayHeaders(t, x.d, x.ctx, x.cid, h)
		_ = pollUntil(x.ctx, 4*time.Minute, done)
		devnetSleep(60 * time.Second)
	} else {
		x.settle = 0
		hold := x.hold
		if hold == 0 {
			hold = 75 * time.Second
		}
		var due time.Time
		x.step() // the block with both transactions: depth 0
		for depth := 1; depth <= 5; depth++ {
			x.step()
			// Until this depth's bot has finished, or long enough to see that no bot
			// acts here (a call lands within about 30 s).
			wait := 45 * time.Second
			if depth == 2 {
				due = time.Now()
			}
			if depth >= 2 && !done() {
				_ = pollUntil(x.ctx, hold, done)
				wait = 20 * time.Second
			}
			if x.settle == 0 && !due.IsZero() && done() {
				x.settle = time.Since(due)
			}
			devnetSleep(wait)
			trace = append(trace, fmt.Sprintf("depth %d: %s", depth, x.delta(before, bots)))
		}
	}

	got := x.counts(bots)
	ok := done() && credited() == dep
	var rc []string
	for _, b := range bots {
		m, c := got[b.name].Map-before[b.name].Map, got[b.name].Confirm-before[b.name].Confirm
		if want != nil && (m != want[b.name] || c != want[b.name]) {
			ok = false
		}
		rc = append(rc, fmt.Sprintf("%s %d->%d", b.name, rc0[b.name], x.rc(b.did)))
	}
	received, _ := x.d.bitcoinCli(x.ctx, "getreceivedbyaddress", dest, "1")
	// The fee comes on top (no deduct flag): the payout is the full amount.
	if received != fmt.Sprintf("%d.%08d", out/1e8, out%int64(1e8)) {
		ok = false
	}
	x.c.rec("BB-"+strings.Fields(name)[0], name, ok, fmt.Sprintf(
		"credited=%d want=%d settled=%v payout-received=%s calls[%s] rc[%s] %s",
		credited(), dep, settled(), received, x.delta(before, bots), strings.Join(rc, ", "), strings.Join(trace, " | ")))
}

func (x *bbEnv) delta(before map[string]bbCalls, bots []*bbBot) string {
	var out []string
	for _, b := range bots {
		n, o := x.calls(b), before[b.name]
		out = append(out, fmt.Sprintf("%s(wait %d up=%v) map+%d confirm+%d failed+%d other+%d", b.name, b.wait, b.cmd != nil,
			n.Map-o.Map, n.Confirm-o.Confirm, n.Failed-o.Failed, n.Other-o.Other))
	}
	return strings.Join(out, "; ")
}

// ---------------------------------------------------------------------------
// The Esplora endpoints the bot uses, over the regtest bitcoind's RPC
// ---------------------------------------------------------------------------

type bbRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (x *bbEnv) rpc(out any, method string, params ...any) *bbRPCError {
	if params == nil {
		params = []any{}
	}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "1.0", "id": "bb", "method": method, "params": params})
	req, _ := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d/", x.d.cfg.BitcoindRPCPort), bytes.NewReader(body))
	req.SetBasicAuth("vsc-node-user", "vsc-node-pass")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return &bbRPCError{Code: -1, Message: err.Error()}
	}
	defer resp.Body.Close()
	var r struct {
		Result json.RawMessage `json:"result"`
		Error  *bbRPCError     `json:"error"`
	}
	if err := json.NewDecoder(bufio.NewReader(resp.Body)).Decode(&r); err != nil {
		return &bbRPCError{Code: -1, Message: err.Error()}
	}
	if r.Error != nil {
		return r.Error
	}
	if err := json.Unmarshal(r.Result, out); err != nil {
		return &bbRPCError{Code: -1, Message: err.Error()}
	}
	return nil
}

func (x *bbEnv) esplora(bot string) http.Handler {
	fail := func(w http.ResponseWriter, e *bbRPCError) {
		code := http.StatusBadGateway
		if e.Code == -5 || e.Code == -8 { // unknown tx or block; height out of range
			code = http.StatusNotFound
		}
		http.Error(w, e.Message, code)
	}
	m := http.NewServeMux()
	m.HandleFunc("GET /blocks/tip/height", func(w http.ResponseWriter, r *http.Request) {
		var h uint64
		if e := x.rpc(&h, "getblockcount"); e != nil {
			fail(w, e)
			return
		}
		fmt.Fprint(w, h)
	})
	m.HandleFunc("GET /block-height/{h}", func(w http.ResponseWriter, r *http.Request) {
		h, _ := strconv.Atoi(r.PathValue("h"))
		var hash string
		if e := x.rpc(&hash, "getblockhash", h); e != nil {
			fail(w, e)
			return
		}
		fmt.Fprint(w, hash)
	})
	m.HandleFunc("GET /block/{hash}/raw", func(w http.ResponseWriter, r *http.Request) {
		var s string
		if e := x.rpc(&s, "getblock", r.PathValue("hash"), 0); e != nil {
			fail(w, e)
			return
		}
		raw, _ := hex.DecodeString(s)
		_, _ = w.Write(raw)
	})
	m.HandleFunc("GET /block/{hash}/txids", func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Tx []string `json:"tx"`
		}
		if e := x.rpc(&b, "getblock", r.PathValue("hash"), 1); e != nil {
			fail(w, e)
			return
		}
		_ = json.NewEncoder(w).Encode(b.Tx)
	})
	// Every address is registered before it is paid, so its history is empty.
	m.HandleFunc("GET /address/{a}/txs/chain", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "[]") })
	m.HandleFunc("GET /tx/{id}/status", func(w http.ResponseWriter, r *http.Request) {
		var tx struct {
			BlockHash     string `json:"blockhash"`
			Confirmations int    `json:"confirmations"`
		}
		if e := x.rpc(&tx, "getrawtransaction", r.PathValue("id"), true); e != nil {
			fail(w, e)
			return
		}
		st := map[string]any{"confirmed": tx.Confirmations > 0}
		if tx.Confirmations > 0 {
			var hd struct {
				Height uint64 `json:"height"`
			}
			if e := x.rpc(&hd, "getblockheader", tx.BlockHash); e != nil {
				fail(w, e)
				return
			}
			st["block_hash"], st["block_height"] = tx.BlockHash, hd.Height
		}
		_ = json.NewEncoder(w).Encode(st)
	})
	m.HandleFunc("POST /tx", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var id string
		e := x.rpc(&id, "sendrawtransaction", strings.TrimSpace(string(raw)))
		var dec struct {
			TxID string `json:"txid"`
		}
		if x.rpc(&dec, "decoderawtransaction", strings.TrimSpace(string(raw))) == nil {
			x.posts.Store(bot+"/"+dec.TxID, true)
		}
		if e != nil {
			http.Error(w, "sendrawtransaction RPC error: "+e.Message, http.StatusBadRequest)
			return
		}
		fmt.Fprint(w, id)
	})
	return m
}
