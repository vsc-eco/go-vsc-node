package mapper

import (
	"bytes"
	"context"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"vsc-node/cmd/mapping-bot/chain"
	contractinterface "vsc-node/cmd/mapping-bot/contract-interface"
	"vsc-node/cmd/mapping-bot/database"
	"vsc-node/lib/btcvault"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// BOT-TWO-RC-1: two bots with the same settings send the same call at the same
// moment and both pay RC for it. A backup bot (BackupWaitBlocks) acts later.

const backupTestAddr = "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"

// waitBot is a bot with the mainnet depth (4) that watches one deposit address
// and stands at block 100.
func waitBot(t *testing.T, wait uint64) (*Bot, *mockGraphQL, *mockContractCaller, *mockStateStore, *mockChainClient) {
	t.Helper()
	bot, gql, caller, state, addr, chainClient := newTestBotWithMocks()
	bot.Chain.ConfirmationsRequired = 4
	bot.BotConfig = &testBotConfig{backupWait: wait}
	gql.txStatuses = map[string]string{"mock-tx-id": "CONFIRMED"}
	addr.instructions[backupTestAddr] = "deposit_to=hive:testuser"
	require.NoError(t, state.SetBlockHeight(context.Background(), 100))
	return bot, gql, caller, state, chainClient
}

// observedOutputs is what the contract records once block's deposits are mapped.
func observedOutputs(t *testing.T, block []byte) map[string]bool {
	t.Helper()
	var b wire.MsgBlock
	require.NoError(t, b.Deserialize(bytes.NewReader(block)))
	out := map[string]bool{}
	for _, tx := range b.Transactions {
		for i := range tx.TxOut {
			out[tx.TxID()+":"+strconv.Itoa(i)] = true
		}
	}
	return out
}

// Today's loss: two bots with wait 0 both map the deposit when block 100 gets 4
// deep, because neither call has landed when the other bot looks.
func TestBackupWait_TwoMainBotsBothPay(t *testing.T) {
	block := buildTestBlock(t, backupTestAddr, &chaincfg.TestNet4Params)
	calls := 0
	for range 2 {
		bot, gql, caller, _, _ := waitBot(t, 0)
		gql.lastHeight = "104"
		require.True(t, bot.HandleMap(block, 100))
		calls += len(caller.getCalls())
	}
	assert.Equal(t, 2, calls)
}

func TestBackupWait_DepositLeftToTheMainBot(t *testing.T) {
	block := buildTestBlock(t, backupTestAddr, &chaincfg.TestNet4Params)
	bot, gql, caller, state, _ := waitBot(t, 1)

	gql.lastHeight = "104" // the main bot's turn
	assert.False(t, bot.HandleMap(block, 100))
	assert.Empty(t, caller.getCalls(), "a backup sends nothing at the main bot's depth")
	h, _ := state.GetBlockHeight(context.Background())
	assert.Equal(t, uint64(100), h, "the block is kept, not skipped")

	gql.observedTx = observedOutputs(t, block) // the main bot's map landed
	gql.lastHeight = "105"
	assert.True(t, bot.HandleMap(block, 100))
	assert.Empty(t, caller.getCalls(), "the deposit is credited: nothing to pay for")
	h, _ = state.GetBlockHeight(context.Background())
	assert.Equal(t, uint64(101), h)
}

func TestBackupWait_DepositTakenOverWhenTheMainBotIsDown(t *testing.T) {
	block := buildTestBlock(t, backupTestAddr, &chaincfg.TestNet4Params)
	bot, gql, caller, state, _ := waitBot(t, 1)

	gql.lastHeight = "105" // one block later and still not credited
	assert.True(t, bot.HandleMap(block, 100))
	calls := caller.getCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, "map", calls[0].Action)
	h, _ := state.GetBlockHeight(context.Background())
	assert.Equal(t, uint64(101), h)
}

// Three bots with the main one down: with their own numbers (1 and 2) one backup
// pays; with the same number both step in at once and both pay.
func TestBackupWait_EachBotNeedsItsOwnNumber(t *testing.T) {
	block := buildTestBlock(t, backupTestAddr, &chaincfg.TestNet4Params)
	for _, tc := range []struct {
		second, third uint64
		want          int
	}{{1, 2, 1}, {1, 1, 2}} {
		bot2, gql2, caller2, _, _ := waitBot(t, tc.second)
		bot3, gql3, caller3, _, _ := waitBot(t, tc.third)
		gql2.lastHeight, gql3.lastHeight = "105", "105"
		require.True(t, bot2.HandleMap(block, 100))
		third := bot3.HandleMap(block, 100) // same moment: bot 2's map has not landed yet
		assert.Equal(t, tc.third == tc.second, third)

		gql3.observedTx = observedOutputs(t, block) // it has landed by the next block
		gql3.lastHeight = "106"
		bot3.HandleMap(block, 100)
		assert.Len(t, append(caller2.getCalls(), caller3.getCalls()...), tc.want, "backups at %d and %d", tc.second, tc.third)
	}
}

func TestBackupWait_WithdrawalConfirmation(t *testing.T) {
	for _, mainUp := range []bool{true, false} {
		bot, gql, caller, state, chainClient := waitBot(t, 1)
		gql.txSpends = map[string]*contractinterface.SigningData{"txOut": {}}
		sentTxConfirmedAt(t, state, chainClient, "txOut", 500)

		gql.lastHeight = "504" // the main bot's turn
		bot.HandleConfirmations()
		assert.Empty(t, caller.getCalls(), "main bot up=%v", mainUp)

		want := 1
		if mainUp {
			gql.txSpends = map[string]*contractinterface.SigningData{} // settled
			want = 0
		}
		gql.lastHeight = "505"
		bot.HandleConfirmations()
		calls := caller.getCalls()
		require.Len(t, calls, want, "main bot up=%v", mainUp)
		if want == 1 {
			assert.Equal(t, "confirmSpend", calls[0].Action)
		}
		state.mu.Lock()
		assert.Equal(t, database.TxStateConfirmed, state.txs["txOut"].State, "main bot up=%v", mainUp)
		state.mu.Unlock()
	}
}

// The default is the contract's own depth, so the main bot is unchanged.
func TestBackupWait_ActHeight(t *testing.T) {
	for wait, want := range map[uint64]uint64{0: 104, 1: 105, 3: 107} {
		bot, _, _, _, _ := waitBot(t, wait)
		assert.Equal(t, want, bot.actHeightFor(100), "wait %d", wait)
		assert.Equal(t, uint64(104), bot.contractHeightNeededFor(100), "the contract's depth does not move (wait %d)", wait)
	}
}

// backupL2Config is l2TestBotConfig (a contract id the vault driver accepts) for
// a backup bot.
type backupL2Config struct{ l2TestBotConfig }

func (backupL2Config) BackupWaitBlocks() uint64 { return 1 }

// I-26 stays safe on a backup: block 96 is mappable at contract height 100 and
// this bot has not mapped it, so an Inactive vault is not retired. With the wait
// added to the retire check, 96 would count as "not mappable yet" and the vault
// would be purged with a deposit still unmapped.
func TestBackupWait_NeverRetiresAVaultEarly(t *testing.T) {
	contractId := l2TestBotConfig{}.ContractId()
	reset := func() {
		vaultOpMu.Lock()
		delete(lastVaultOpAt, contractId)
		vaultOpMu.Unlock()
	}
	reset()
	t.Cleanup(reset)
	bot := keyNode(t, map[string]string{
		contractinterface.VaultRegistryKey: hex.EncodeToString(append(
			vaultEntry(1, btcvault.VaultStatusInactive), vaultEntry(2, btcvault.VaultStatusActive)...)),
	})
	bot.BotConfig = backupL2Config{}
	caller := &mockContractCaller{}
	state := newMockStateStore()
	state.blockHeight = 96
	bot.Gql = &mockGraphQL{lastHeight: "100", txStatuses: map[string]string{"mock-tx-id": "CONFIRMED"}, keyCommitment: map[string]string{}}
	bot.Caller, bot.StateDB = caller, state
	bot.Chain = &chain.ChainConfig{Client: newMockChainClient(), ConfirmationsRequired: 4}
	bot.HandleVaultRotation()
	for _, c := range caller.getCalls() {
		assert.NotEqual(t, "retireVault", c.Action)
	}
}

// A config.json written before the field existed is a main bot's.
func TestBackupWait_Config(t *testing.T) {
	for raw, want := range map[string]uint64{
		`{"ContractId":"vsc1x","RcLimit":10000}`:                      0,
		`{"ContractId":"vsc1x","RcLimit":10000,"BackupWaitBlocks":1}`: 1,
	} {
		dir := t.TempDir()
		path := NewMappingBotConfig(dir).FilePath()
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(raw), 0o600))
		c := NewMappingBotConfig(dir)
		require.NoError(t, c.Init())
		assert.Equal(t, "vsc1x", c.ContractId(), "the file was read")
		assert.Equal(t, want, c.BackupWaitBlocks(), raw)
	}
}
