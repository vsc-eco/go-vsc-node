package main

import (
	"context"
	"encoding/json"
	"math/big"
	"strings"
	"testing"
	"time"

	"vsc-node/lib/btcvault"
)

// lateBotWorld is a bot whose bridge replaced the vault a deposit in block 101 paid.
// answer is the bridge's refusal of a map's dry run ("": it goes through).
type lateBotWorld struct {
	dryRuns int
	t       *testing.T
	l2      *fakeL2
	cp      *Checkpoint
	cfg     EVMBotConfig
	answer  string
	tick    func()
}

func newLateBotWorld(t *testing.T) *lateBotWorld {
	l1 := newFakeL1()
	l2, gql, rpc, sub, cfg, old := bridgeWorld(t, l1, 101)
	w := &lateBotWorld{t: t, l2: l2, cfg: cfg}
	w.cfg.VaultAddress = rotAddr(2)
	w.cfg.Vaults = []string{strings.ToLower(old.Hex()), rotAddr(2)}
	w.cfg.VaultGens = []vaultGen{
		{Gen: 0, Status: btcvault.VaultStatusInactive, Address: strings.ToLower(old.Hex())},
		{Gen: 1, Status: btcvault.VaultStatusActive, Address: rotAddr(2)},
	}
	l2.sim = func(action string) map[string]any {
		if action == "map" {
			w.dryRuns++
		}
		if action == "map" && w.answer != "" {
			return map[string]any{"success": false, "err": "revert", "err_msg": w.answer, "rc_used": 100}
		}
		return map[string]any{"success": true, "ret": "", "rc_used": 900}
	}
	ethDeposit(t, l1.block(101), old, big.NewInt(1e18), nil)
	w.cp = &Checkpoint{LastScannedBlock: 100, SentWithdrawals: map[string]SentTx{}, BlockRetries: map[uint64]int{}, PendingMaps: map[string]PendingMap{}}
	w.tick = func() {
		t.Helper()
		// every tick starts from what is on disk, as after a restart
		b, err := json.Marshal(w.cp)
		if err != nil {
			t.Fatal(err)
		}
		cp := &Checkpoint{SentWithdrawals: map[string]SentTx{}, BlockRetries: map[uint64]int{}, PendingMaps: map[string]PendingMap{}}
		if err := json.Unmarshal(b, cp); err != nil {
			t.Fatal(err)
		}
		w.cp = cp
		if err := runOnce(context.Background(), rpc, gql, sub, w.cp, w.cfg, "vsc1bridge-primary"); err != nil {
			t.Fatal(err)
		}
	}
	return w
}

func (w *lateBotWorld) maps() int {
	n := 0
	for _, c := range submittedCalls(w.t, w.l2) {
		if c.Action == "map" {
			n++
		}
	}
	return n
}

// due lets the wait of every held deposit run out.
func (w *lateBotWorld) due() {
	for k, l := range w.cp.LateDeposits {
		l.NextAt = 0
		w.cp.LateDeposits[k] = l
	}
}

func (w *lateBotWorld) want(when string, maps, held int) {
	w.t.Helper()
	if got := w.maps(); got != maps || len(w.cp.LateDeposits) != held || len(w.cp.DeadLetters) != 0 {
		w.t.Fatalf("%s: %d maps sent, %d held, dead letters %+v; want %d and %d and none", when, got, len(w.cp.LateDeposits), w.cp.DeadLetters, maps, held)
	}
}

// The bridge holds the deposit at the first map. The bot asks again, for free, until the
// sweep has settled, sends the second map, and is done once the bridge says so.
func TestLateDeposit_IsMappedAgainAfterTheSweep(t *testing.T) {
	w := newLateBotWorld(t)
	w.tick()
	w.tick()
	w.want("after the first map", 1, 1)
	w.tick()
	w.want("before the wait is over", 1, 1)
	w.answer = "bad_input: not swept yet: this deposit is still at a replaced vault, map it again after the sweep"
	for i := 0; i < 5; i++ {
		w.due()
		w.dryRuns = 0
		w.tick()
		w.want("before the sweep", 1, 1)
		if w.dryRuns != 1 {
			t.Fatalf("%d dry runs in one round, want one", w.dryRuns)
		}
	}
	w.answer = "" // swept
	w.due()
	w.tick()
	w.tick()
	w.want("credited", 2, 0)
	w.answer = "bad_input: " + errAlreadyProcessed
	w.due()
	w.tick()
	w.want("a later round", 2, 0)
	w.cfg.VaultGens[0].Status = btcvault.VaultStatusPurged
	w.tick()
	w.want("its vault is closed", 2, 0)
}

// Its vault is closed right after the second map paid it: nothing is left for the operator.
func TestLateDeposit_PaidJustBeforeTheClosing(t *testing.T) {
	w := newLateBotWorld(t)
	w.tick()
	w.tick()
	w.due()
	w.tick() // the second map
	w.cfg.VaultGens[0].Status = btcvault.VaultStatusPurged
	w.tick()
	w.tick()
	w.want("paid, then closed", 2, 0)
}

// The bridge from before the rule credits at the first map: one more dry run, nothing sent.
func TestLateDeposit_BridgeWithoutTheRule(t *testing.T) {
	w := newLateBotWorld(t)
	w.tick()
	w.tick()
	w.answer = "bad_input: " + errAlreadyProcessed
	w.due()
	for _, l := range w.cp.LateDeposits {
		w.cp.MapRetries = map[string]int{strings.ToLower(l.Dep.TxHash): 1}
	}
	w.tick()
	w.want("one map is enough", 1, 0)
	if len(w.cp.MapRetries) != 0 {
		t.Fatalf("a processed deposit is still counted as failing: %v", w.cp.MapRetries)
	}
}

// Another bot's map came first, in the dry run or on chain.
func TestLateDeposit_AnotherBotMappedItFirst(t *testing.T) {
	w := newLateBotWorld(t)
	w.answer = "bad_input: not swept yet"
	w.tick()
	w.want("held for the other bot's map", 0, 1)

	w = newLateBotWorld(t)
	w.l2.status = func(string) string { return "FAILED" }
	w.l2.errMsg = func(string) string { return "bad_input: not swept yet" }
	w.tick()
	w.tick()
	w.want("failed on chain", 1, 1)
}

// A deposit to the vault in use is not asked about again.
func TestLateDeposit_VaultInUseIsMappedOnce(t *testing.T) {
	w := newLateBotWorld(t)
	w.cfg.VaultGens[0].Status, w.cfg.VaultGens[1].Status = btcvault.VaultStatusActive, btcvault.VaultStatusPending
	w.tick()
	w.tick()
	w.want("mapped once", 1, 0)
}

// The vault closed with the deposit still held: only a person can do something about it.
func TestLateDeposit_ClosedVaultGoesToTheOperator(t *testing.T) {
	w := newLateBotWorld(t)
	w.tick()
	w.tick()
	w.want("held", 1, 1)
	w.cfg.VaultGens[0].Status = btcvault.VaultStatusPurged
	w.tick()
	if w.maps() != 1 || len(w.cp.LateDeposits) != 0 || len(w.cp.DeadLetters) != 1 || w.cp.DeadLetters[0].AutoRetry {
		t.Fatalf("%d maps, held %+v, dead letters %+v", w.maps(), w.cp.LateDeposits, w.cp.DeadLetters)
	}
}

// The bridge booked it, so a token minimum raised since does not drop it here.
func TestLateDeposit_RaisedMinimumDoesNotDropIt(t *testing.T) {
	d := detectedDeposit{TxHash: "0x1", TokenAddress: "0xT", Amount: big.NewInt(5)}
	mins := map[string]*big.Int{"0xt": big.NewInt(9)}
	if len(creditable([]detectedDeposit{d}, mins)) != 0 {
		t.Fatal("a new deposit below the minimum was kept")
	}
	cp := &Checkpoint{}
	cp.mapAfterSweep(d)
	for _, l := range cp.LateDeposits {
		if len(creditable([]detectedDeposit{l.Dep}, mins)) != 1 {
			t.Fatal("a held deposit was dropped")
		}
	}
}

// The emptied vault is not closed while the bridge holds a deposit there, for 7 days.
func TestLateDeposit_HoldsTheClosing(t *testing.T) {
	_, sub, view, closings := i26World(t)
	dep := detectedDeposit{BlockHeight: 12060988, TxHash: "0xb9b3", LogIndex: -1, DepositType: "eth", Vault: rotAddr(1)}
	cp := &Checkpoint{LastScannedBlock: 12061040, PendingMaps: map[string]PendingMap{}}
	cp.mapAfterSweep(dep)
	i26Drive(sub, cp, view)
	if n := closings(); n != 0 {
		t.Fatalf("%d calls that close the vault with a held deposit there", n)
	}
	for k := range cp.LateDeposits {
		if time.Unix(cp.LateDeposits[k].NextAt, 0).Before(time.Now()) {
			t.Fatal("no wait before the next map")
		}
		delete(cp.LateDeposits, k)
	}
	i26Drive(sub, cp, view)
	if n := closings(); n != 1 {
		t.Fatalf("%d calls that close the vault once nothing is held, want 1", n)
	}
}

// Another deposit of the same block is still stuck: the block's list and its "submitted"
// marks are kept. The held one is due again and must not be skipped, nor listed twice.
func TestLateDeposit_AnotherOfItsBlockIsStuck(t *testing.T) {
	late, stuck := detectedDeposit{BlockHeight: 7, TxHash: "0xaa", DepositType: "eth"}, detectedDeposit{BlockHeight: 7, TxHash: "0xbb", DepositType: "eth"}
	cp := &Checkpoint{
		WaitingDeposits: map[uint64][]detectedDeposit{7: {late, stuck}},
		BlockMapped:     map[uint64][]string{7: {depositKey(late), "another"}},
		LateDeposits:    map[string]lateDeposit{lateDepositKey(late): {Dep: late}},
	}
	requeueLateDeposits(cp, EVMBotConfig{})
	if w, m := cp.WaitingDeposits[7], cp.BlockMapped[7]; len(w) != 2 || len(m) != 1 || m[0] != "another" || len(cp.LateDeposits) != 0 {
		t.Fatalf("waiting %+v, marked %v, held %v", w, m, cp.LateDeposits)
	}
}
