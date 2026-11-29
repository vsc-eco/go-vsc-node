package gateway

import "testing"

// NEW-GW-1 (master row 1) was killed on adjudication partly because two payout
// txs from different action heights can never both be valid: the heights are
// mainnetActionInterval Hive blocks (3 s each) apart, and each payout tx
// expires 30 s after its own ref block (lib/hive/hive.go populateSigningProps).
// If either number moves so the window overlaps, that kill no longer holds.
func TestNewGW1_ActionIntervalOutlivesPayoutExpiry(t *testing.T) {
	const hiveBlockSeconds = 3
	const payoutExpirySeconds = 30
	if mainnetActionInterval*hiveBlockSeconds <= payoutExpirySeconds {
		t.Fatalf("mainnet action interval %d blocks (%d s) no longer outlives the %d s payout expiry: two payouts of one withdrawal could both be valid (NEW-GW-1)",
			mainnetActionInterval, mainnetActionInterval*hiveBlockSeconds, payoutExpirySeconds)
	}
}
