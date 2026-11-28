package admission

import (
	"fmt"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

func TestLimiterBurstThenRefill(t *testing.T) {
	now := time.Unix(1000, 0)
	l := NewLimiter(2, 5)
	l.SetClockForTest(func() time.Time { return now })
	a := peer.ID("a")
	for i := 0; i < 5; i++ {
		if !l.Allow(a, 1) {
			t.Fatalf("burst token %d refused", i)
		}
	}
	if l.Allow(a, 1) {
		t.Fatal("6th message in the same instant admitted past a burst of 5")
	}
	now = now.Add(time.Second) // +2 tokens
	if !l.Allow(a, 1) || !l.Allow(a, 1) || l.Allow(a, 1) {
		t.Fatal("refill after 1 s should admit exactly 2")
	}
	if !l.Allow(peer.ID("b"), 1) {
		t.Fatal("another author must have its own bucket")
	}
	if l.Allow(peer.ID("c"), 6) {
		t.Fatal("a cost above the burst must never be admitted")
	}
}

func TestLimiterBoundedUnderKeyRotation(t *testing.T) {
	l := NewLimiter(1, 1)
	for i := 0; i < maxTrackedAuthors*3; i++ {
		l.Allow(peer.ID(fmt.Sprint("fresh-", i)), 1)
	}
	if n := len(l.buckets); n > maxTrackedAuthors {
		t.Fatalf("author map grew to %d, cap %d", n, maxTrackedAuthors)
	}
}

func TestSeenFirstDuplicateForget(t *testing.T) {
	s := NewSeen()
	if !s.First("k", "a") || s.First("k", "a") || !s.First("k", "b") || !s.First("k2", "a") {
		t.Fatal("First must be true once per (key, author)")
	}
	s.Forget("k")
	if !s.First("k", "a") {
		t.Fatal("after Forget the key starts fresh")
	}
}

func TestPeerAccountsUnknownUntilStored(t *testing.T) {
	var pa PeerAccounts
	if _, _, known := pa.Lookup("x"); known {
		t.Fatal("no map stored yet must report known=false (callers fail open)")
	}
	pa.Store(map[peer.ID]string{}) // empty: ignored, keeps "unknown"
	if _, _, known := pa.Lookup("x"); known {
		t.Fatal("an empty rebuild must not replace the map")
	}
	pa.Store(map[peer.ID]string{"p": "alice"})
	if acc, member, known := pa.Lookup("p"); !known || !member || acc != "alice" {
		t.Fatal("stored member not found")
	}
	if _, member, known := pa.Lookup("q"); !known || member {
		t.Fatal("non-member must be known=true member=false")
	}
}

// Mainnet-conditions check: refusals are counted (and logged) so real mainnet
// rates can be observed.
func TestLimiterCountsDrops(t *testing.T) {
	l := NewLimiter(1, 2).Named("test")
	now := time.Unix(1000, 0)
	l.SetClockForTest(func() time.Time { return now })
	var a peer.ID = "a"
	for i := 0; i < 5; i++ {
		l.Allow(a, 1)
	}
	if l.Drops() != 3 {
		t.Fatalf("drops = %d, want 3 (burst 2 of 5)", l.Drops())
	}
	var nilL *Limiter
	if nilL.Drops() != 0 {
		t.Fatal("nil limiter drops")
	}
}
