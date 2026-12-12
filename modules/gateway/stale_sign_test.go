package gateway

import "testing"

// GW-STALE-SIGN-1: a co-signer must not sign for a height more than 10 blocks
// past what it has processed. It used to accept (waitCheckBh returned nil), so
// a co-signer whose processing trailed the Hive head rebuilt a payout batch from
// state in which an already-mined batch was still pending, and signed a second,
// different valid payout of the same withdrawals. Heights it has processed (up
// to 10 back) are still answered at once.
func TestWaitCheckBhRefusesHeightFarPastProcessed(t *testing.T) {
	ms := &MultiSig{}
	cases := []struct {
		processed, requested uint64
		ok                   bool
	}{
		{121, 140, false}, // 19 ahead: refused at once (was accepted)
		{100, 140, false}, // far ahead: refused
		{140, 140, true},  // processed: answered
		{145, 140, true},  // 5 past: answered
		{150, 140, true},  // 10 past: answered
		{151, 140, false}, // 11 past: too far into past (unchanged)
	}
	for _, c := range cases {
		ms.bh = c.processed
		err := ms.waitCheckBh(20, c.requested)
		if (err == nil) != c.ok {
			t.Errorf("processed %d, requested %d: err=%v, want ok=%v", c.processed, c.requested, err, c.ok)
		}
	}
}
