package mapper

import (
	"context"
	"testing"
)

// BOT-RC-ALLIN-1 / H32 (row 111): above the dry-run cap the bot declares a
// bounded rc_limit and keeps a reserve, never everything it holds.
func TestAboveCapDeclaresBoundedAndKeepsReserve(t *testing.T) {
	gql := &mockGraphQL{}
	bot, did := buildBotForL2Test(t, gql)
	for _, c := range []struct {
		held, ceiling, want uint64
	}{
		{465_785, vaultOpRcLimit, aboveCapMax},             // was 465,785 (all of it)
		{250_000, vaultOpRcLimit, 250_000 - aboveCapReserve}, // was 250,000
		{465_785, callAboveCapCeiling, callAboveCapCeiling},  // map / confirmSpend
	} {
		gql.accountRC = map[string]int64{did.String(): int64(c.held)}
		got, err := bot.sizeAboveDryRunCap(context.Background(), did.String(), "migrateVault", c.ceiling)
		if err != nil || got != c.want {
			t.Errorf("held %d ceiling %d: declared %d (%v), want %d", c.held, c.ceiling, got, err, c.want)
		}
		if got > c.held-aboveCapReserve {
			t.Errorf("held %d: declared %d leaves less than the %d reserve", c.held, got, aboveCapReserve)
		}
	}
	// Just above the cap plus the reserve is not enough: refused, nothing declared.
	gql.accountRC = map[string]int64{did.String(): int64(simulateRcCap + aboveCapReserve)}
	if _, err := bot.sizeAboveDryRunCap(context.Background(), did.String(), "migrateVault", vaultOpRcLimit); err == nil {
		t.Error("declared an op the bot cannot pay while keeping its reserve")
	}
}
