package tss

import "testing"

// TSS-SESSION-IDX-SHIFT-1 (master row 30, devnet-proven 11-25): node A runs
// [signX, signY]; node B skipped signX locally (a transient FindKey error).
// The legacy, position-based name of signY differs between them, so B's signY
// session never meets its peers' and an honest node is blamed. Content-named
// (0.17.0), signY is the same session on both.
func TestSessionIds_NodeLocalSkipDoesNotRenameOthers(t *testing.T) {
	const bh = 240
	x := QueuedAction{Type: SignAction, KeyId: "vault-btc", Args: []byte("msg-x")}
	y := QueuedAction{Type: SignAction, KeyId: "vault-btc", Args: []byte("msg-y")}
	listA := []QueuedAction{x, y}
	listB := []QueuedAction{y}
	idOfY := func(list []QueuedAction, content bool) string {
		for i, a := range list {
			if string(a.Args) == "msg-y" {
				return tssSessionId(sessionPrefixSign, bh, i, a, content)
			}
		}
		return ""
	}
	if a, b := idOfY(listA, false), idOfY(listB, false); a == b {
		t.Fatalf("legacy names should differ (the bug): %s vs %s", a, b)
	}
	if a, b := idOfY(listA, true), idOfY(listB, true); a != b {
		t.Fatalf("content names differ: %s vs %s", a, b)
	}
	// Two different messages of one key stay two sessions; the same message
	// twice is one; prefixes are unchanged (accuse.go / tss.go prefix checks).
	if tssSessionId(sessionPrefixSign, bh, 0, x, true) == tssSessionId(sessionPrefixSign, bh, 1, y, true) {
		t.Fatal("two messages collapsed into one session")
	}
	if tssSessionId(sessionPrefixSign, bh, 0, x, true) != tssSessionId(sessionPrefixSign, bh, 5, x, true) {
		t.Fatal("the same message got two names")
	}
	r := QueuedAction{Type: ReshareAction, KeyId: "vault-btc"}
	if got := tssSessionId(sessionPrefixReshare, bh, 3, r, true); got != "reshare-240-vault-btc" {
		t.Fatalf("reshare name %q", got)
	}
	if got := tssSessionId(sessionPrefixReshare, bh, 3, r, false); got != "reshare-240-3-vault-btc" {
		t.Fatalf("legacy reshare name changed: %q", got)
	}
}
