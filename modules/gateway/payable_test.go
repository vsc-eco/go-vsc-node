package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"vsc-node/lib/test_utils"
	systemconfig "vsc-node/modules/common/system-config"
	ledgerDb "vsc-node/modules/db/vsc/ledger"

	"github.com/vsc-eco/hivego"
)

// namedAcctClient answers a Hive account lookup with every requested name
// except the missing ones, or with err.
type namedAcctClient struct {
	missing map[string]bool
	err     error
}

func (c namedAcctClient) GetAccount(names []string) ([]hivego.AccountData, error) {
	if c.err != nil {
		return nil, c.err
	}
	var out []hivego.AccountData
	for _, n := range names {
		if !c.missing[n] {
			out = append(out, hivego.AccountData{Name: n})
		}
	}
	return out, nil
}

// payoutCreator records the vsc.actions header and every transfer's destination.
type payoutCreator struct {
	stubHiveCreator
	headerJSON string
	paid       []string
}

func (c *payoutCreator) CustomJson(_ []string, _ []string, id string, jsonStr string) hivego.HiveOperation {
	if id == "vsc.actions" {
		c.headerJSON = jsonStr
	}
	return nil
}

func (c *payoutCreator) Transfer(_ string, to string, _ string, _ string, _ string) hivego.HiveOperation {
	c.paid = append(c.paid, to)
	return nil
}

func (c *payoutCreator) settled(t *testing.T) []string {
	t.Helper()
	var h struct {
		Ops []string `json:"ops"`
	}
	if err := json.Unmarshal([]byte(c.headerJSON), &h); err != nil {
		t.Fatalf("vsc.actions header %q: %v", c.headerJSON, err)
	}
	return h.Ops
}

func gwWithdraw(id, to, memo string) ledgerDb.ActionRecord {
	return ledgerDb.ActionRecord{Id: id, Status: "pending", Amount: 1000, Asset: "hbd", To: "hive:" + to, Memo: memo, Type: "withdraw", BlockHeight: 1}
}

func runBatch(t *testing.T, client hiveAccountClient, actions ...ledgerDb.ActionRecord) (*payoutCreator, error) {
	t.Helper()
	m := make(map[string]ledgerDb.ActionRecord, len(actions))
	for _, a := range actions {
		m[a.Id] = a
	}
	creator := &payoutCreator{}
	ms := &MultiSig{sconf: systemconfig.MocknetConfig(), ledgerActions: &test_utils.MockActionsDb{Actions: m},
		hiveCreator: creator, accountClient: client}
	_, err := ms.executeActions(20)
	return creator, err
}

// runBatchParity is runBatch with the gateway settlement-parity rules in force
// (GatewaySettlementParityHeight <= the tick), where the size budget applies.
func runBatchParity(t *testing.T, client hiveAccountClient, actions ...ledgerDb.ActionRecord) (*payoutCreator, error) {
	t.Helper()
	m := make(map[string]ledgerDb.ActionRecord, len(actions))
	for _, a := range actions {
		m[a.Id] = a
	}
	creator := &payoutCreator{}
	ms := &MultiSig{sconf: parityConf{SystemConfig: systemconfig.MocknetConfig(), height: 20}, ledgerActions: &test_utils.MockActionsDb{Actions: m},
		hiveCreator: creator, accountClient: client}
	_, err := ms.executeActions(20)
	return creator, err
}

// NEW-GW-2: one withdrawal Hive refuses used to fail the whole payout batch
// every tick (Hive applies a transaction all or nothing), freezing every later
// payout. It is now settled without a transfer and the rest are paid.
func TestNewGW2_UnpayableWithdrawalDoesNotBlockTheBatch(t *testing.T) {
	cases := []struct {
		name   string
		poison ledgerDb.ActionRecord
	}{
		{"destination does not exist", gwWithdraw("a1", "nonexistzz123", "x")},
		{"name Hive's rule rejects (2-char segment)", gwWithdraw("a1", "ab.cde", "x")},
		{"name Hive's rule rejects (hyphen ends a segment)", gwWithdraw("a1", "abc-.def", "x")},
		{"memo over Hive's limit", gwWithdraw("a1", "bob", strings.Repeat("m", hiveMaxMemoSize))},
		{"memo not UTF-8", gwWithdraw("a1", "bob", "\xff\xfe")},
	}
	for _, c := range cases {
		creator, err := runBatch(t, namedAcctClient{missing: map[string]bool{"nonexistzz123": true}},
			c.poison, gwWithdraw("a2", "alice", "ok"))
		if err != nil {
			t.Fatalf("%s: executeActions: %v", c.name, err)
		}
		if got := strings.Join(creator.paid, ","); got != "alice" {
			t.Errorf("%s: transfers built for %q, want only alice (an unpayable transfer fails the whole Hive tx)", c.name, got)
		}
		if got := strings.Join(creator.settled(t), ","); got != "a1,a2" {
			t.Errorf("%s: header settles %q, want a1,a2 (the unpayable one settled too, so it cannot hold the queue)", c.name, got)
		}
	}
}

// A memo at the limit, and a valid name, are still paid.
func TestNewGW2_PayableEdgesStillPaid(t *testing.T) {
	creator, err := runBatch(t, namedAcctClient{}, gwWithdraw("a1", "abc.def-1", strings.Repeat("m", hiveMaxMemoSize-1)))
	if err != nil || len(creator.paid) != 1 {
		t.Fatalf("2047-byte memo to abc.def-1: paid=%v err=%v, want paid", creator.paid, err)
	}
}

// Individually valid transfers can still overflow Hive's transaction size; the
// batch stops at the byte budget and the rest wait, in order, for the next tick.
func TestNewGW2_BatchStaysUnderHiveTxSize(t *testing.T) {
	var acts []ledgerDb.ActionRecord
	for i := 0; i < 60; i++ {
		acts = append(acts, gwWithdraw(fmt.Sprintf("a%02d", i), "alice", strings.Repeat("m", hiveMaxMemoSize-1)))
	}
	// Below the settlement-parity height the batch is built as before (every id
	// is listed up front, so deferring would settle a payable withdrawal unpaid):
	// all 60 go into one batch, as today.
	if pre, err := runBatch(t, namedAcctClient{}, acts...); err != nil || len(pre.paid) != 60 {
		t.Fatalf("pre-parity: %d of 60 transfers (err %v), want 60 (unchanged)", len(pre.paid), err)
	}
	creator, err := runBatchParity(t, namedAcctClient{}, acts...)
	if err != nil {
		t.Fatal(err)
	}
	n := len(creator.paid)
	if n == 0 || n == 60 {
		t.Fatalf("%d of 60 max-memo transfers in one batch; want a budget-bounded subset", n)
	}
	if bytes := n * hiveTransferOpSize("vsc.gateway", "alice", strings.Repeat("m", hiveMaxMemoSize-1)); bytes > maxBatchTransferBytes {
		t.Fatalf("batch carries %d transfer bytes, budget %d", bytes, maxBatchTransferBytes)
	}
	settled := creator.settled(t)
	if len(settled) != n || settled[0] != "a00" || settled[n-1] != fmt.Sprintf("a%02d", n-1) {
		t.Fatalf("header settles %d (%v..), want exactly the %d paid, oldest first", len(settled), settled[:1], n)
	}
}

// A failed lookup (or no client) must not turn a payable withdrawal into an
// unpaid one, and must not stop payouts: the batch is built as it was before
// the existence check (a missing destination is paid as before; the name, memo
// and size checks, which need no lookup, still apply).
func TestNewGW2_LookupFailureKeepsTodaysBatch(t *testing.T) {
	for name, client := range map[string]hiveAccountClient{"rpc error": namedAcctClient{err: errors.New("rpc down")}, "no client": nil} {
		creator, err := runBatch(t, client, gwWithdraw("a1", "nonexistzz123", "x"), gwWithdraw("a2", "alice", "ok"), gwWithdraw("a3", "ab.cde", "x"))
		if err != nil {
			t.Fatalf("%s: executeActions: %v (a failed lookup must not stop payouts)", name, err)
		}
		if got := strings.Join(creator.paid, ","); got != "nonexistzz123,alice" {
			t.Errorf("%s: transfers %q, want nonexistzz123,alice (today's batch; only the lookup-free check drops ab.cde)", name, got)
		}
		if got := strings.Join(creator.settled(t), ","); got != "a1,a2,a3" {
			t.Errorf("%s: header settles %q, want a1,a2,a3", name, got)
		}
	}
}

func TestIsValidHiveAccountName(t *testing.T) {
	for name, want := range map[string]bool{
		"bob": true, "magi.test1": true, "abc.def-1": true, "a-b-c": true, "vsc.gateway": true,
		"ab": false, "ab.cde": false, "abc.de": false, "a--bc": true, "abc-": false, "abc-.def": false, "1abc": false,
		"Abc": false, "abc..def": false, "abcdefghijklmnopq": false, "abc_def": false,
	} {
		if got := isValidHiveAccountName(name); got != want {
			t.Errorf("isValidHiveAccountName(%q) = %v, want %v", name, got, want)
		}
	}
}

// The destination lookup is bounded (consequence gate on F04 v2): a hung Hive
// API on a cosigner must not hang its batch build; it falls back to the batch
// as built before the check.
type hungAcctClient struct{ release chan struct{} }

func (h hungAcctClient) GetAccount(names []string) ([]hivego.AccountData, error) {
	<-h.release
	return nil, nil
}

func TestNewGW2_HungLookupFallsBackFast(t *testing.T) {
	old := destLookupTimeout
	destLookupTimeout = 200 * time.Millisecond
	defer func() { destLookupTimeout = old }()
	h := hungAcctClient{release: make(chan struct{})}
	defer close(h.release)
	start := time.Now()
	creator, err := runBatch(t, h, gwWithdraw("a1", "alice", "ok"))
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("batch build took %v behind a hung lookup", d)
	}
	if len(creator.paid) != 1 {
		t.Fatalf("fallback batch paid %v, want alice (built as before the check)", creator.paid)
	}
	// A second batch while the first lookup is still hung skips the lookup at
	// once (at most one in flight).
	start = time.Now()
	if _, err := runBatch(t, h, gwWithdraw("a2", "alice", "ok")); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("second batch waited %v although a lookup was already in flight", d)
	}
}
