package tss

import (
	"context"
	"testing"
	"time"

	btss "github.com/bnb-chain/tss-lib/v3/tss"
)

// TSS-SIGN-UPDATE-NORECOVER-1 (master row 8, HIGH, fuzz-proven): a message
// that makes tss-lib panic inside UpdateFromBytes used to kill the whole node
// (the sign/keygen HandleP2P goroutine had no recover). Without the fix this
// test does not fail, it CRASHES the test binary — which is the bug.
type panicParty struct {
	btss.Party
	self *btss.PartyID
}

func (p panicParty) UpdateFromBytes([]byte, *btss.PartyID, bool) (bool, *btss.Error) {
	panic("malformed TSS message (tss-lib index out of range)")
}

func (p panicParty) PartyID() *btss.PartyID { return p.self }

func TestNoRecover_SignHandleP2PPanicDoesNotKillTheNode(t *testing.T) {
	mgr := newTestTssManager(t, "alice")
	d := &BaseDispatcher{
		tssMgr:       mgr,
		sessionId:    "sign-100-0-key",
		participants: []Participant{{Account: "alice"}, {Account: "mallory"}},
		started:      true,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.msgCtx, d.cancelMsgs = ctx, cancel
	sorted, self, _ := d.baseInfo()
	if self == nil || len(sorted) != 2 {
		t.Fatalf("test setup: self=%v sorted=%d", self, len(sorted))
	}
	d.party = panicParty{self: self}
	d.HandleP2P([]byte{0xff}, "mallory", true, "", "")
	deadline := time.Now().Add(2 * time.Second)
	for d.processing.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := d.processing.Load(); n != 0 {
		t.Fatalf("processing counter stuck at %d after the recovered panic", n)
	}
	if d.tssErr != nil {
		t.Fatalf("a recovered panic must NOT become a tssErr (CID divergence, CLAUDE.md N-L4): %v", d.tssErr)
	}
}
