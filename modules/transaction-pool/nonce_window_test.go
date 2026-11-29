package transactionpool

import "testing"

// NEW-EDGE-2: one nonce window for submitted and gossiped transactions.
func TestNonceWindow(t *testing.T) {
	cases := []struct {
		nonce, confirmed uint64
		ok               bool
	}{
		{0, 0, true}, {5, 5, true}, {105, 5, true},
		{106, 5, false}, // past the cap: refused by gossip too now
		{4, 5, false},   // below the confirmed nonce
		{100, 0, true}, {101, 0, false},
	}
	for _, c := range cases {
		if got := nonceWindowError(c.nonce, c.confirmed) == nil; got != c.ok {
			t.Fatalf("nonce %d confirmed %d: admitted=%v, want %v", c.nonce, c.confirmed, got, c.ok)
		}
	}
}
