package mapper

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"vsc-node/lib/btcvault"
	"vsc-node/modules/common"
	transactionpool "vsc-node/modules/transaction-pool"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const s5DepositAddr = "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"

// s5World: a bot with one deposit in block 100 whose map fails on chain with
// errText.
func s5World(t *testing.T, errText string) (*Bot, *mockGraphQL, *mockContractCaller, *mockStateStore, *mockAddressStore, *mockFailedTxStore, []byte) {
	t.Helper()
	bot, gql, caller, state, addr, _ := newTestBotWithMocks()
	failed := newMockFailedTxStore()
	bot.FailedTxDB = failed
	bot.vaultRegistryFn = func(context.Context) ([]btcvault.Vault, error) { return nil, nil }
	addr.instructions[s5DepositAddr] = "deposit_to=hive:testuser"
	blockBytes := buildTestBlock(t, s5DepositAddr, &chaincfg.TestNet4Params)
	require.NoError(t, state.SetBlockHeight(context.Background(), 100))
	gql.lastHeight = "200"
	gql.txStatuses = map[string]string{"mock-tx-id": "FAILED"}
	gql.txErrors = map[string]string{"mock-tx-id": errText}
	return bot, gql, caller, state, addr, failed, blockBytes
}

// BOT-DEADLETTER-PURGE-STUCK-1: a map refused for a condition of the moment
// (the contract paused, the bot short of RC) is not recorded and keeps its block; any
// other refusal is recorded, one whose reason cannot be read too.
func TestS5BTC_APassingRefusalKeepsTheBlock(t *testing.T) {
	for _, c := range []struct {
		name, errText string
		unreadable    bool
		kept          bool
	}{
		{"paused", "init_error: contract is paused", false, true},
		{"rc not met", "minimum RC requirement is not met. RCs available: 0", false, true},
		{"unreadable", "", true, false}, // recorded and tried again
		{"final", "proof_failed: merkle proof verification failed", false, false},
	} {
		bot, gql, _, state, _, failed, blockBytes := s5World(t, c.errText)
		if c.unreadable {
			gql.readErr = map[string]error{"FetchTransactionError": errors.New("gql down")}
		}
		advanced := bot.HandleMap(blockBytes, 100)
		h, _ := state.GetBlockHeight(context.Background())
		all, _ := failed.GetAll(context.Background())
		if c.kept {
			assert.False(t, advanced, c.name)
			assert.Equal(t, uint64(100), h, c.name+": block kept")
			assert.Len(t, all, 0, c.name+": not recorded")
		} else {
			assert.True(t, advanced, c.name)
			assert.Equal(t, uint64(101), h, c.name+": block advanced")
			assert.Len(t, all, 1, c.name+": recorded")
		}
	}
}

// A map that ran out of its RC limit is sent once more with the limit
// doubled, then recorded.
func TestS5BTC_ACostLimitFailureIsSentOnceDoubledThenRecorded(t *testing.T) {
	bot, _, caller, state, _, failed, blockBytes := s5World(t, "cost limit exceeded")
	assert.True(t, bot.HandleMap(blockBytes, 100))
	assert.Equal(t, []bool{false, true}, caller.boosted, "the map, then once with the doubled limit")
	all, _ := failed.GetAll(context.Background())
	assert.Len(t, all, 1, "then recorded")
	h, _ := state.GetBlockHeight(context.Background())
	assert.Equal(t, uint64(101), h)
}

// The doubled limit reaches the L2 transaction.
func TestS5BTC_TheBoostDoublesTheDeclaredLimit(t *testing.T) {
	for _, boost := range []bool{false, true} {
		gql := &mockGraphQL{nonces: map[string]uint64{}}
		bot, _ := buildBotForL2Test(t, gql)
		ctx := context.Background()
		if boost {
			ctx = withRcBoost(ctx)
		}
		_, err := bot.callContractL2(ctx, json.RawMessage(`{"tx_data":{"block_height":1,"raw_tx_hex":"ab","merkle_proof_hex":"cd","tx_index":0},"instructions":["to=alice"]}`), "map")
		require.NoError(t, err)
		raw, err := base64.URLEncoding.DecodeString(gql.submitted[0].TxB64)
		require.NoError(t, err)
		var shell transactionpool.VSCTransactionShell
		require.NoError(t, common.DecodeCbor(raw, &shell))
		want := uint64(10_000)
		if boost {
			want = 20_000
		}
		assert.Equal(t, want, shell.Headers.RcLimit, "boost %v", boost)
	}
}

// s5Record maps the block once with a final refusal: one recorded map.
func s5Record(t *testing.T) (*Bot, *mockGraphQL, *mockContractCaller, *mockAddressStore, *mockFailedTxStore) {
	t.Helper()
	bot, gql, caller, _, addr, failed, blockBytes := s5World(t, "proof_failed: merkle proof verification failed")
	require.True(t, bot.HandleMap(blockBytes, 100))
	all, _ := failed.GetAll(context.Background())
	require.Len(t, all, 1)
	return bot, gql, caller, addr, failed
}

func s5DueNow(bot *Bot) {
	bot.mapRetryMu.Lock()
	if len(bot.mapRetry) == 0 {
		bot.mapRetryMu.Unlock()
		panic("s5DueNow: no retry schedule yet; run RetryFailedMaps first")
	}
	for _, st := range bot.mapRetry {
		st.next = time.Now().Add(-time.Second)
	}
	bot.mapRetryMu.Unlock()
}

// A recorded map is mapped again by the bot after 1 h, then 2 h, ..., and once
// it lands the record is cleared.
func TestS5BTC_ARecordedMapIsMappedAgainOnItsBackoff(t *testing.T) {
	bot, gql, caller, _, failed := s5Record(t)
	calls := len(caller.getCalls())

	bot.RetryFailedMaps() // recorded just now: waits its first hour
	assert.Equal(t, calls, len(caller.getCalls()), "no retry before its first hour")

	s5DueNow(bot)
	bot.RetryFailedMaps() // fails again: recorded again, next in 2 h
	assert.Equal(t, calls+1, len(caller.getCalls()))
	all, _ := failed.GetAll(context.Background())
	assert.Len(t, all, 1)
	bot.mapRetryMu.Lock()
	for _, st := range bot.mapRetry {
		assert.Equal(t, 1, st.failures)
		assert.WithinDuration(t, time.Now().Add(2*time.Hour), st.next, time.Minute)
	}
	bot.mapRetryMu.Unlock()
	bot.RetryFailedMaps()
	assert.Equal(t, calls+1, len(caller.getCalls()), "no retry during the backoff")

	s5DueNow(bot)
	gql.txStatuses = map[string]string{"mock-tx-id": "CONFIRMED"}
	bot.RetryFailedMaps() // lands: cleared
	assert.Equal(t, calls+2, len(caller.getCalls()))
	all, _ = failed.GetAll(context.Background())
	assert.Len(t, all, 0, "the landed map's record is cleared")
	bot.RetryFailedMaps()
	assert.Len(t, bot.mapRetry, 0)
}

// Retries wait while the bot's RC is below the reserve; a never-creditable
// record (no map can carry it) is never retried; a deposit credited by someone
// else clears its record without a call.
func TestS5BTC_RetriesWaitForRCAndSkipTheUnmappable(t *testing.T) {
	bot, gql, caller, _, failed := s5Record(t)
	calls := len(caller.getCalls())
	bot.RetryFailedMaps() // its schedule exists, not due yet
	gql.accountRC = map[string]int64{bot.botEthDID.String(): sendHomeRcReserve - 1}
	s5DueNow(bot)
	bot.RetryFailedMaps()
	assert.Equal(t, calls, len(caller.getCalls()), "RC below the reserve: waits")

	gql.accountRC = nil
	all, _ := failed.GetAll(context.Background())
	_ = failed.Delete(context.Background(), all[0].TxId)
	require.NoError(t, failed.RecordFailed(context.Background(), "map-too-large-x", "map", all[0].Payload))
	bot.mapRetry = nil
	bot.RetryFailedMaps()
	assert.Len(t, bot.mapRetry, 0, "a map no call can carry gets no retry schedule")
	for _, st := range bot.mapRetry {
		st.next = time.Now().Add(-time.Second)
	}
	bot.RetryFailedMaps()
	assert.Equal(t, calls, len(caller.getCalls()), "a map no call can carry is not retried")

	_ = failed.Delete(context.Background(), "map-too-large-x")
	require.NoError(t, failed.RecordFailed(context.Background(), "mock-tx-id", "map", all[0].Payload))
	var in MappingInputData
	require.NoError(t, json.Unmarshal(all[0].Payload, &in))
	tx, err := decodeMapTx(in.TxData)
	require.NoError(t, err)
	gql.observedTx = map[string]bool{tx.TxID() + ":0": true}
	st := serveState(bot, nil)
	st.down = true
	bot.RetryFailedMaps()
	all, _ = failed.GetAll(context.Background())
	assert.Len(t, all, 1, "not known whether the contract holds it: it stays")
	st.down = false
	bot.RetryFailedMaps()
	assert.Equal(t, calls, len(caller.getCalls()), "credited by someone else: no call")
	all, _ = failed.GetAll(context.Background())
	assert.Len(t, all, 0, "and its record is cleared")
}

// The deposit's address no longer credited (its generation purged): no more
// retries, a hand-recovery alarm.
func TestS5BTC_APurgedGenerationStopsTheRetriesAndAlarms(t *testing.T) {
	bot, _, caller, addr, _ := s5Record(t)
	calls := len(caller.getCalls())
	bot.RetryFailedMaps() // its schedule exists, not due yet
	delete(addr.instructions, s5DepositAddr)
	bot.depositIdx().mu.Lock()
	delete(bot.depositIdx().byAddr, s5DepositAddr)
	bot.depositIdx().mu.Unlock()
	s5DueNow(bot)
	bot.RetryFailedMaps()
	assert.Equal(t, calls, len(caller.getCalls()), "no retry to a purged generation")
	alarms := bot.PurgeAlarms()
	require.Len(t, alarms, 1)
	assert.Contains(t, alarms[0], "recover it by hand")
}

// The alarm window: 7 days (1,008 blocks) before InactiveHeight + 4,320 on
// mainnet, the whole 144-block grace elsewhere.
func TestS5BTC_PurgeAlarmWindow(t *testing.T) {
	bot, _, _, _, _, _, _ := s5World(t, "")
	vaults := []btcvault.Vault{{Generation: 0, Status: btcvault.VaultStatusInactive, InactiveHeight: 1000}, {Generation: 1, Status: btcvault.VaultStatusActive}}
	d := failedDeposit{tx: "ab", block: 990, found: true, creditable: true, gens: []uint32{0}}
	bot.ChainParams = &chaincfg.MainNetParams
	assert.Empty(t, bot.failedMapPurgeAlarm(d, vaults, 1000+4320-1008-1, 0, false), "8 days out")
	a := bot.failedMapPurgeAlarm(d, vaults, 1000+4320-1008, 0, false)
	assert.True(t, strings.Contains(a, "generation 0") && strings.Contains(a, "5320"), a)
	assert.Empty(t, bot.failedMapPurgeAlarm(failedDeposit{tx: "cd", found: true, creditable: true, gens: []uint32{1}}, vaults, 5000, 0, false), "to the Active generation")
	bot.ChainParams = &chaincfg.TestNet4Params
	assert.NotEmpty(t, bot.failedMapPurgeAlarm(d, vaults, 1000, 0, false), "testnet: from the Inactive height")
}

// The doubled limit never goes above callAboveCapCeiling (row 96d's bound on a
// crafted deposit's map): a map already sized at the ceiling is not sent again.
func TestS5BTC_TheBoostStopsAtTheCeiling(t *testing.T) {
	for _, c := range []struct {
		name   string
		rcUsed int64
		want   uint64 // 0: not sent
	}{
		{"sized below half the ceiling: doubled", 40_000, 160_000},
		{"sized above half: up to the ceiling", 60_000, callAboveCapCeiling},
		{"sized at the ceiling: not sent", int64(simulateRcCap), 0},
	} {
		gql := &mockGraphQL{nonces: map[string]uint64{}, sim: &SimulatedCall{Success: true, RcUsed: c.rcUsed}}
		bot, _ := buildBotForL2Test(t, gql)
		_, err := bot.callContractL2(withRcBoost(context.Background()), json.RawMessage(`{"tx_data":{"block_height":1,"raw_tx_hex":"ab","merkle_proof_hex":"cd","tx_index":0},"instructions":["to=alice"]}`), "map")
		if c.want == 0 {
			assert.ErrorIs(t, err, errRcBoostAtCeiling, c.name)
			assert.Len(t, gql.submitted, 0, c.name)
			continue
		}
		require.NoError(t, err, c.name)
		raw, err := base64.URLEncoding.DecodeString(gql.submitted[0].TxB64)
		require.NoError(t, err)
		var shell transactionpool.VSCTransactionShell
		require.NoError(t, common.DecodeCbor(raw, &shell))
		assert.Equal(t, c.want, shell.Headers.RcLimit, c.name)
	}
}

// A recorded map that ran out of its RC limit is priced by its instruction:
// the bot does not map it again on the backoff (a crafted deposit would drain
// the bot's RC each time); it stays recorded for the operator.
func TestS5BTC_ACostLimitRecordIsNotRetried(t *testing.T) {
	bot, _, caller, _, _, failed, blockBytes := s5World(t, "cost limit exceeded")
	require.True(t, bot.HandleMap(blockBytes, 100))
	calls := len(caller.getCalls())
	bot.RetryFailedMaps() // its schedule exists, not due yet
	s5DueNow(bot)
	bot.RetryFailedMaps()
	assert.Equal(t, calls, len(caller.getCalls()), "not mapped again")
	s5DueNow(bot)
	bot.RetryFailedMaps()
	assert.Equal(t, calls, len(caller.getCalls()), "nor on a later pass")
	all, _ := failed.GetAll(context.Background())
	assert.Len(t, all, 1, "still recorded for the operator")
}

// Retries wait while the contract is paused or its pause flag cannot be read
// (every map is refused then, and charged), and go on after the unpause.
func TestS5BTC_RetriesWaitWhilePaused(t *testing.T) {
	bot, gql, caller, _, _ := s5Record(t)
	calls := len(caller.getCalls())
	bot.RetryFailedMaps() // its schedule exists, not due yet
	gql.paused = true
	s5DueNow(bot)
	bot.RetryFailedMaps()
	assert.Equal(t, calls, len(caller.getCalls()), "paused: waits")
	gql.paused = false
	gql.readErr = map[string]error{"FetchPaused": errors.New("gql down")}
	bot.RetryFailedMaps()
	assert.Equal(t, calls, len(caller.getCalls()), "flag unreadable: waits")
	gql.readErr = nil
	bot.RetryFailedMaps()
	assert.Equal(t, calls+1, len(caller.getCalls()), "unpaused: mapped again")
}

// A deposit whose block is below the contract's prune floor can never be mapped
// again: verifyTransaction reads the header out of contract state at that height
// and pruning deleted it, so the proof cannot be rebuilt whatever the generation
// still says. Stop retrying (each try is refused on chain and charged anyway) and
// send the operator to hand recovery instead of /retry.
func TestS5BTC_APrunedBlockStopsTheRetriesAndAlarms(t *testing.T) {
	bot, gql, caller, _, _ := s5Record(t)
	calls := len(caller.getCalls())
	// The deposit is in block 100; the contract has pruned everything under 150.
	gql.pruneFloor = "150"
	bot.vaultRegistryFn = func(context.Context) ([]btcvault.Vault, error) {
		// Its generation is still Inactive and still credited - the old alarm
		// looked only at this and told the operator to retry.
		return []btcvault.Vault{{Generation: 0, Status: btcvault.VaultStatusInactive, InactiveHeight: 90}}, nil
	}

	bot.RetryFailedMaps()
	s5DueNow(bot)
	bot.RetryFailedMaps()
	assert.Equal(t, calls, len(caller.getCalls()), "no retry for a deposit whose header is pruned")

	alarms := bot.PurgeAlarms()
	require.Len(t, alarms, 1)
	assert.Contains(t, alarms[0], "prune floor", alarms[0])
	assert.Contains(t, alarms[0], "recover it by hand", alarms[0])
	assert.NotContains(t, alarms[0], "/retry",
		"the whole point: it must stop telling the operator to retry something unprovable")
}

// The floor only decides when it was actually read, and only for blocks under it.
func TestS5BTC_PurgeAlarmPruneFloor(t *testing.T) {
	bot, _, _, _, _, _, _ := s5World(t, "")
	vaults := []btcvault.Vault{{Generation: 0, Status: btcvault.VaultStatusActive}}
	d := failedDeposit{tx: "ab", block: 990, found: true, creditable: true, gens: []uint32{0}}

	a := bot.failedMapPurgeAlarm(d, vaults, 5000, 1000, true)
	assert.Contains(t, a, "prune floor", "below the floor: unprovable")

	assert.Empty(t, bot.failedMapPurgeAlarm(d, vaults, 5000, 990, true),
		"at the floor its header is still kept")
	assert.Empty(t, bot.failedMapPurgeAlarm(d, vaults, 5000, 0, false),
		"an unreadable floor judges nothing, as in the confirmSpend pass")
}
