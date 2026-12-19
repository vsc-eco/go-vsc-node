package mapper

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"vsc-node/cmd/mapping-bot/chain"
	contractinterface "vsc-node/cmd/mapping-bot/contract-interface"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stuckPayouts adds n sent txs that Bitcoin has not confirmed and the contract
// still lists as pending.
func stuckPayouts(t *testing.T, state *mockStateStore, gql *mockGraphQL, n int) []string {
	t.Helper()
	gql.txSpends = map[string]*contractinterface.SigningData{}
	ids := make([]string, n)
	for i := range ids {
		id := fmt.Sprintf("stuck%02d", i)
		ids[i] = id
		sigHash := make([]byte, 32)
		sigHash[0] = byte(0xA0 + i)
		require.NoError(t, state.AddPendingTransaction(context.Background(), id, []byte{0x01},
			[]contractinterface.UnsignedSigHash{{Index: 0, SigHash: sigHash, WitnessScript: []byte{0x01}}}))
		require.NoError(t, state.MarkTransactionSent(context.Background(), id, 100))
		gql.txSpends[id] = &contractinterface.SigningData{}
	}
	return ids
}

func (m *mockChainClient) counts() (tip, details int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tipCalls, m.detailCalls
}

// BOT-API-PACE-1: 10 stuck payouts are read from the chain API once per
// Bitcoin block, not on every pass (the testnet bot read them every 10 s).
func TestBotAPIPace_StuckPayoutsReadOncePerBlock(t *testing.T) {
	bot, gql, caller, state, _, chainClient := newTestBotWithMocks()
	gql.lastHeight = "1000"
	stuckPayouts(t, state, gql, 10)
	chainClient.tipHeight = 900

	for pass := 0; pass < 6; pass++ { // one minute of 10-second passes, same tip
		bot.HandleConfirmations()
	}
	tip, details := chainClient.counts()
	assert.Equal(t, 6, tip, "one tip read per pass")
	assert.Equal(t, 10, details, "each stuck payout read once at this tip, not 6 times")
	assert.Empty(t, caller.getCalls())

	// a block arrives: each is read again, once
	chainClient.mu.Lock()
	chainClient.tipHeight = 901
	chainClient.mu.Unlock()
	for pass := 0; pass < 6; pass++ {
		bot.HandleConfirmations()
	}
	_, details = chainClient.counts()
	assert.Equal(t, 20, details)
}

// A payout that confirms in the new block is proven at the next pass after the
// block, exactly as before.
func TestBotAPIPace_ConfirmationSeenAtTheNextBlock(t *testing.T) {
	bot, gql, caller, state, _, chainClient := newTestBotWithMocks()
	gql.lastHeight = "1000"
	gql.txStatuses = map[string]string{"mock-tx-id": "CONFIRMED"}
	gql.txSpends = map[string]*contractinterface.SigningData{"txOut": {}}
	sentTxConfirmedAt(t, state, chainClient, "txOut", 500)
	confirmed := chainClient.txDetails["txOut"]
	chainClient.txDetails["txOut"] = chain.TxConfirmationDetails{} // still in the mempool
	chainClient.tipHeight = 499

	bot.HandleConfirmations()
	bot.HandleConfirmations()
	assert.Empty(t, caller.getCalls())

	chainClient.mu.Lock()
	chainClient.txDetails["txOut"] = confirmed // mined in block 500
	chainClient.tipHeight = 500
	chainClient.mu.Unlock()
	bot.HandleConfirmations()
	calls := caller.getCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, "confirmSpend", calls[0].Action)
}

// When the tip cannot be read, the last status is reused (no read per tx), and
// a tx never read before is read.
func TestBotAPIPace_UnreadableTipReusesTheLastStatus(t *testing.T) {
	bot, gql, _, state, _, chainClient := newTestBotWithMocks()
	gql.lastHeight = "1000"
	stuckPayouts(t, state, gql, 3)
	chainClient.tipHeight = 900
	bot.HandleConfirmations()
	_, details := chainClient.counts()
	require.Equal(t, 3, details)

	chainClient.mu.Lock()
	chainClient.tipErr = errors.New("chain API paused after HTTP 429")
	chainClient.tipHeight = 901
	chainClient.mu.Unlock()
	bot.HandleConfirmations()
	_, details = chainClient.counts()
	assert.Equal(t, 3, details, "no tx read while the tip is unreadable")

	require.NoError(t, state.AddPendingTransaction(context.Background(), "fresh", []byte{0x01},
		[]contractinterface.UnsignedSigHash{{Index: 0, SigHash: make([]byte, 32), WitnessScript: []byte{0x01}}}))
	require.NoError(t, state.MarkTransactionSent(context.Background(), "fresh", 100))
	gql.txSpends["fresh"] = &contractinterface.SigningData{}
	bot.HandleConfirmations()
	_, details = chainClient.counts()
	assert.Equal(t, 4, details, "a tx never read is read even without the tip")
}

// A tx that is no longer sent is forgotten, so the memory does not grow.
func TestBotAPIPace_SettledTxIsForgotten(t *testing.T) {
	bot, gql, _, state, _, chainClient := newTestBotWithMocks()
	gql.lastHeight = "1000"
	stuckPayouts(t, state, gql, 2)
	chainClient.tipHeight = 900
	bot.HandleConfirmations()
	require.Len(t, bot.txChecks, 2)

	require.NoError(t, state.MarkTransactionConfirmed(context.Background(), "stuck00"))
	bot.HandleConfirmations()
	bot.txCheckMu.Lock()
	defer bot.txCheckMu.Unlock()
	assert.Len(t, bot.txChecks, 1)
	_, ok := bot.txChecks["stuck01"]
	assert.True(t, ok)
}
