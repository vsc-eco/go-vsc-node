package mapper

import (
	"context"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// BOT-SLOT-BUDGET-1 (12-10, pre-mainnet): from consensus 0.20 a contract call is
// refused while the slot's user calls already used 15,000 RC ("this slot's
// contract calls have used their 15000 RC; send the call again in a later slot").
// Anyone with ~15k RC can fill the slot ahead of the bot's map. A refused map is
// not a refusal of the deposit: it is sent again, never recorded for a manual
// /retry, and the block is kept until a map lands.
func TestBOTSLOTBUDGET1_AFullSlotRefusalIsSentAgainNotRecorded(t *testing.T) {
	old := slotBudgetRetryDelay
	slotBudgetRetryDelay = 10 * time.Millisecond
	defer func() { slotBudgetRetryDelay = old }()
	bot, gql, caller, state, addr, _ := newTestBotWithMocks()
	failed := newMockFailedTxStore()
	bot.FailedTxDB = failed
	depositAddr := "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"
	addr.instructions[depositAddr] = "deposit_to=hive:testuser"
	blockBytes := buildTestBlock(t, depositAddr, &chaincfg.TestNet4Params)
	require.NoError(t, state.SetBlockHeight(context.Background(), 100))
	gql.lastHeight = "200"
	gql.txStatuses = map[string]string{"mock-tx-id": "FAILED"}
	gql.txErrors = map[string]string{"mock-tx-id": "this slot's contract calls have used their 15000 RC; send the call again in a later slot"}

	// Every attempt of this cycle meets a full slot: the block is kept, nothing recorded.
	assert.False(t, bot.HandleMap(blockBytes, 100))
	h, _ := state.GetBlockHeight(context.Background())
	assert.Equal(t, uint64(100), h, "the deposit's block must be kept, not skipped")
	all, _ := failed.GetAll(context.Background())
	assert.Len(t, all, 0, "a full-slot refusal is not recorded for /retry")
	assert.Len(t, caller.getCalls(), broadcastRetryAttempts, "each attempt sent the map again")

	// The next cycle's map lands: the block advances.
	gql.txStatuses = map[string]string{"mock-tx-id": "CONFIRMED"}
	gql.txErrors = nil
	assert.True(t, bot.HandleMap(blockBytes, 100))
	h, _ = state.GetBlockHeight(context.Background())
	assert.Equal(t, uint64(101), h)
}
