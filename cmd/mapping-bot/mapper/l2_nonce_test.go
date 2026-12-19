package mapper

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"vsc-node/modules/common"
	transactionpool "vsc-node/modules/transaction-pool"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// BOT-NONCE-CLASH-1: a deposit and a withdrawal confirmation due in the same
// block are sent before either is included. Each takes its own nonce.
func TestNextL2Nonce_CountsThePendingCall(t *testing.T) {
	gql := &mockGraphQL{nonces: map[string]uint64{}}
	bot, did := buildBotForL2Test(t, gql)
	gql.nonces[did.String()] = 17
	call := func(action string) error {
		_, err := bot.callContractL2(context.Background(), json.RawMessage(`{}`), action)
		return err
	}
	last := func() uint64 {
		t.Helper()
		raw, err := base64.URLEncoding.DecodeString(gql.submitted[len(gql.submitted)-1].TxB64)
		require.NoError(t, err)
		var shell transactionpool.VSCTransactionShell
		require.NoError(t, common.DecodeCbor(raw, &shell))
		return shell.Headers.Nonce
	}

	require.NoError(t, call("map"))
	assert.Equal(t, uint64(17), last())
	require.NoError(t, call("confirmSpend")) // the map is still pending
	assert.Equal(t, uint64(18), last(), "the second call must not reuse the pending call's nonce")

	gql.submitErr = errors.New("node unreachable")
	require.Error(t, call("map"))
	gql.submitErr = nil
	require.NoError(t, call("map"))
	assert.Equal(t, uint64(19), last(), "a refused submission uses no nonce")

	gql.nonces[did.String()] = 20 // all three are in a block
	require.NoError(t, call("map"))
	assert.Equal(t, uint64(20), last())

	// The last call never reached a block: the bot sends again at its nonce.
	bot.lastL2At = time.Now().Add(-l2PendingGrace)
	require.NoError(t, call("map"))
	assert.Equal(t, uint64(20), last(), "a lost call's nonce is used again, nothing stacks behind it")
}
