package mapper

import (
	"context"
	"errors"
	"testing"
	"time"

	contractinterface "vsc-node/cmd/mapping-bot/contract-interface"
	"vsc-node/cmd/mapping-bot/database"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// BOT-PENDING-STALE-1: a pending record whose spend has left the contract must be
// dropped. Left in place it is never posted (BOT-ABANDON-1) and never pruned, but
// its sig hashes keep feeding /health pendingUnsigned, which serves a 503 that
// never clears. A standby instance meets this for every spend the primary settles.
func TestHandleUnmap_SettledSpendStopsCountingAsPending(t *testing.T) {
	bot, gql, _, state, _, chainClient := newTestBotWithMocks()
	sigHash := make([]byte, 32)
	sigHash[0] = 0xB7
	raw, txid := oneInputTx(t, 7)
	listed := map[string]*contractinterface.SigningData{
		txid: {
			Tx:                raw,
			UnsignedSigHashes: []contractinterface.UnsignedSigHash{{Index: 0, SigHash: sigHash, WitnessScript: []byte{0xBE, 0xEF}}},
		},
	}
	gql.txSpends = listed
	// No signature yet: the spend stays pending, waiting on TSS.
	chainClient.postTxErr = errors.New("should not be posted")
	now := time.Now()
	postNow = func() time.Time { return now }
	t.Cleanup(func() { postNow = time.Now })

	bot.HandleUnmap()
	hashes, err := state.GetAllPendingSigHashes(context.Background())
	require.NoError(t, err)
	require.Len(t, hashes, 1, "a spend the contract lists is tracked as pending")

	// The read failing is not evidence the spend settled — keep it.
	gql.mu.Lock()
	gql.txSpends = map[string]*contractinterface.SigningData{}
	gql.readErr = map[string]error{"FetchTxSpends": errors.New("node unreachable")}
	gql.mu.Unlock()
	bot.HandleUnmap()
	hashes, err = state.GetAllPendingSigHashes(context.Background())
	require.NoError(t, err)
	assert.Len(t, hashes, 1, "an unreadable spend list must not drop pending records")

	// A spend that has only just left the list is inside the grace, so a node
	// lagging behind the tip cannot make the bot forget a fresh spend.
	gql.mu.Lock()
	gql.readErr = nil
	gql.txSpends = map[string]*contractinterface.SigningData{}
	gql.mu.Unlock()
	bot.HandleUnmap()
	hashes, err = state.GetAllPendingSigHashes(context.Background())
	require.NoError(t, err)
	assert.Len(t, hashes, 1, "a spend inside the reconcile grace must be kept")

	// confirmSpend landed (here, from another instance): once the spend has been
	// off the list past the grace, the local record must go.
	now = now.Add(database.PendingReconcileGrace + time.Minute)
	bot.HandleUnmap()
	hashes, err = state.GetAllPendingSigHashes(context.Background())
	require.NoError(t, err)
	assert.Empty(t, hashes, "a spend the contract no longer lists must stop counting as pending")
}
