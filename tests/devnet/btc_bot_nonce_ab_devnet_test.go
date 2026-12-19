//go:build evm_devnet

package devnet

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// TestBTCBotNonceAB: BOT-NONCE-CLASH-1, the bot before the fix (A) against the
// fixed one (B) on one devnet: same key, database, vault and contract, only the
// binary changes between rounds. Every round has one deposit and one withdrawal due
// at the same Bitcoin block, so the bot owes exactly two calls. First the bot runs
// alone, in the order A B B A A B, then next to a backup bot at wait 1.
//
//	BTC_BOT_AB_RUN=1 BTC_BOT_BIN_A=<before> BTC_BOT_BIN_B=<fixed> BTC_MAPPING_WASM_PATH=... \
//	  DEVNET_FLOOR_CONSENSUS=20 go test -tags evm_devnet -v -run TestBTCBotNonceAB -timeout 170m ./tests/devnet/
func TestBTCBotNonceAB(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	bins := map[string]string{"A": os.Getenv("BTC_BOT_BIN_A"), "B": os.Getenv("BTC_BOT_BIN_B")}
	if os.Getenv("BTC_BOT_AB_RUN") == "" || bins["A"] == "" || bins["B"] == "" {
		t.Skip("set BTC_BOT_AB_RUN=1, BTC_BOT_BIN_A and BTC_BOT_BIN_B")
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
	env := vfSetup(t, d, ctx, wasm, custodyHpin, 50_000_000, "nonce clash A/B")
	vfWaitV2On(t, d, ctx, custodyHpin)

	x := &bbEnv{t: t, d: d, ctx: ctx, cid: env.cid, c: &vfCase{t: t}, bin: bins["B"]}
	d.AddExternalHold("btc mapping bots", func() bool { return true })
	bot, backup := x.newBot("main", 0, 2), x.newBot("backup1", 1, 3)

	type tally struct {
		rounds, sent, landed, backupPaid, badMoney int
		settle                                     []string
	}
	sum := map[string]*tally{}
	run := func(setup, arm string, bots []*bbBot) {
		bot.stop()
		x.bin = bins[arm]
		bot.start()
		x.bin = bins["B"]
		devnetSleep(20 * time.Second)
		s := sum[setup+arm]
		if s == nil {
			s = &tally{}
			sum[setup+arm] = s
		}
		before, sent, bad := x.counts(bots), bbBroadcasts(t, bot), x.c.fail
		s.rounds++
		x.round(fmt.Sprintf("%s%d%s %s bot, %s", setup, s.rounds, arm,
			map[string]string{"A": "old", "B": "fixed"}[arm], map[string]string{"S": "alone", "W": "with a backup at 1"}[setup]),
			bots, nil, nil, false)
		after := x.counts(bots)
		s.badMoney += x.c.fail - bad
		s.sent += bbBroadcasts(t, bot) - sent
		s.landed += after["main"].Map + after["main"].Confirm - before["main"].Map - before["main"].Confirm
		s.backupPaid += after["backup1"].Map + after["backup1"].Confirm - before["backup1"].Map - before["backup1"].Confirm
		s.settle = append(s.settle, x.settle.Round(time.Second).String())
		t.Logf("AB %s%s so far: %+v", setup, arm, *s)
	}

	// Alone: the next header comes only once both calls are done, as on mainnet,
	// where a block takes ten minutes.
	x.hold = 6 * time.Minute
	for _, arm := range strings.Split("ABBAAB", "") {
		run("S", arm, []*bbBot{bot})
	}
	// With a backup: the next header comes after 75 s, a short Bitcoin block.
	x.hold = 0
	backup.start()
	for _, arm := range strings.Split("ABBA", "") {
		run("W", arm, []*bbBot{bot, backup})
	}

	line := func(k string) string { return fmt.Sprintf("%+v", *sum[k]) }
	x.c.rec("AB-OLD", "the old bot loses a call when two are due at once", sum["SA"].sent > 2*sum["SA"].rounds, "alone "+line("SA")+" with backup "+line("WA"))
	x.c.rec("AB-NEW", "the fixed bot sends exactly two calls, both land", sum["SB"].sent == 2*sum["SB"].rounds && sum["SB"].landed == 2*sum["SB"].rounds, "alone "+line("SB"))
	x.c.rec("AB-NEW-BACKUP", "next to the fixed bot the backup pays nothing",
		sum["WB"].sent == 2*sum["WB"].rounds && sum["WB"].landed == 2*sum["WB"].rounds && sum["WB"].backupPaid == 0, "with backup "+line("WB"))
	vfAssertContractIdentical(x.c, d, ctx, env.cid, vfAllNodes(5), 4*time.Minute, "AB-IDENT")
	x.c.summary("TestBTCBotNonceAB")
}

// bbBroadcasts counts the calls b's own log says it sent.
func bbBroadcasts(t *testing.T, b *bbBot) int {
	t.Helper()
	raw, err := os.ReadFile(b.log.Name())
	if err != nil {
		t.Fatalf("bot log: %v", err)
	}
	return strings.Count(string(raw), "L2 tx broadcast")
}
