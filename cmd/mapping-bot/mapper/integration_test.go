package mapper

import (
	"bytes"
	"context"
	"encoding/hex"
	"log/slog"
	"testing"
	"time"
	"vsc-node/cmd/mapping-bot/chain"
	contractinterface "vsc-node/cmd/mapping-bot/contract-interface"
	"vsc-node/cmd/mapping-bot/database"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// testBotConfig is a minimal BotConfiger for mapper-package tests.
type testBotConfig struct{}

func (c *testBotConfig) ContractId() string { return "test-contract" }
func (c *testBotConfig) HttpPort() uint16   { return 0 }
func (c *testBotConfig) SignApiKey() string { return "" }
func (c *testBotConfig) OpsApiKey() string  { return "" }
func (c *testBotConfig) FilePath() string   { return "" }
func (c *testBotConfig) RcLimit() uint64    { return 10000 }

func (testBotConfig) Peers() []PeerBot                { return nil }
func (testBotConfig) PeerApiKey() string              { return "" }
func (testBotConfig) PeerSyncInterval() time.Duration { return time.Minute }
func (testBotConfig) StandbyDelayBlocks() uint64      { return 0 }

// newTestBotWithMocks creates a Bot wired to all mock dependencies.
// Returns the bot and all mocks so the caller can inspect/configure them.
func newTestBotWithMocks() (
	bot *Bot,
	gql *mockGraphQL,
	caller *mockContractCaller,
	state *mockStateStore,
	addr *mockAddressStore,
	chainClient *mockChainClient,
) {
	gql = &mockGraphQL{}
	caller = &mockContractCaller{}
	state = newMockStateStore()
	addr = newMockAddressStore()
	chainClient = newMockChainClient()

	bot = &Bot{
		L:           slog.Default(),
		BotConfig:   &testBotConfig{},
		ChainParams: &chaincfg.TestNet4Params,
		Chain: &chain.ChainConfig{
			Name:        "btc",
			AssetSymbol: "BTC",
			Client:      chainClient,
			ChainParams: &chaincfg.TestNet4Params,
		},
		Gql:     gql,
		Caller:  caller,
		StateDB: state,
		AddrDB:  addr,
		InstrDB: newMockInstructionStore(),
	}
	return
}

// buildMinimalBlock creates a coinbase-only Bitcoin block suitable for
// confirmSpend tests where only the block structure (not the payment) matters.
func buildMinimalBlock(t *testing.T) []byte {
	t.Helper()
	coinbaseTx := wire.NewMsgTx(wire.TxVersion)
	coinbaseTx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Hash: chainhash.Hash{}, Index: 0xffffffff},
		SignatureScript:  []byte{0x04, 0xff, 0xff, 0x00, 0x1d, 0x01, 0x04},
		Sequence:         0xffffffff,
	})
	coinbaseTx.AddTxOut(&wire.TxOut{Value: 50e8, PkScript: []byte{txscript.OP_TRUE}})

	block := wire.MsgBlock{
		Header: wire.BlockHeader{
			Version:    1,
			MerkleRoot: coinbaseTx.TxHash(),
			Timestamp:  time.Now(),
			Bits:       0x1d00ffff,
		},
		Transactions: []*wire.MsgTx{coinbaseTx},
	}

	var buf bytes.Buffer
	require.NoError(t, block.Serialize(&buf))
	return buf.Bytes()
}

// buildTestBlock creates a minimal Bitcoin block containing one coinbase tx
// and one payment tx that sends to the given address. Returns serialized block bytes.
func buildTestBlock(t *testing.T, destAddr string, params *chaincfg.Params) []byte {
	t.Helper()

	// Coinbase transaction
	coinbaseTx := wire.NewMsgTx(wire.TxVersion)
	coinbaseTx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Hash: chainhash.Hash{}, Index: 0xffffffff},
		SignatureScript:  []byte{0x04, 0xff, 0xff, 0x00, 0x1d, 0x01, 0x04},
		Sequence:         0xffffffff,
	})
	coinbaseTx.AddTxOut(&wire.TxOut{Value: 50e8, PkScript: []byte{txscript.OP_TRUE}})

	// Payment transaction to our deposit address
	paymentTx := wire.NewMsgTx(wire.TxVersion)
	// Dummy input (not validated in our tests)
	prevHash := coinbaseTx.TxHash()
	paymentTx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Hash: prevHash, Index: 0},
		SignatureScript:  []byte{txscript.OP_TRUE},
		Sequence:         0xffffffff,
	})

	// Create the output script for the destination address
	addr, err := btcutil.DecodeAddress(destAddr, params)
	require.NoError(t, err)
	pkScript, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)
	paymentTx.AddTxOut(&wire.TxOut{Value: 10000, PkScript: pkScript})

	// Build the block
	block := wire.MsgBlock{
		Header: wire.BlockHeader{
			Version:    1,
			PrevBlock:  chainhash.Hash{},
			MerkleRoot: chainhash.Hash{}, // will be filled below
			Timestamp:  time.Now(),
			Bits:       0x1d00ffff,
			Nonce:      0,
		},
		Transactions: []*wire.MsgTx{coinbaseTx, paymentTx},
	}

	// Compute merkle root
	txHashes := make([]*chainhash.Hash, len(block.Transactions))
	for i, tx := range block.Transactions {
		h := tx.TxHash()
		txHashes[i] = &h
	}
	merkleRoot := chainhash.DoubleHashH(append(txHashes[0][:], txHashes[1][:]...))
	block.Header.MerkleRoot = merkleRoot

	var buf bytes.Buffer
	require.NoError(t, block.Serialize(&buf))
	return buf.Bytes()
}

// buildTestBlockTwoPayments is like buildTestBlock but adds two payment txs to destAddr.
func buildTestBlockTwoPayments(t *testing.T, destAddr string, params *chaincfg.Params) []byte {
	t.Helper()

	coinbaseTx := wire.NewMsgTx(wire.TxVersion)
	coinbaseTx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Hash: chainhash.Hash{}, Index: 0xffffffff},
		SignatureScript:  []byte{0x04, 0xff, 0xff, 0x00, 0x1d, 0x01, 0x04},
		Sequence:         0xffffffff,
	})
	coinbaseTx.AddTxOut(&wire.TxOut{Value: 50e8, PkScript: []byte{txscript.OP_TRUE}})

	addr, err := btcutil.DecodeAddress(destAddr, params)
	require.NoError(t, err)
	pkScript, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)

	makePayment := func(prevHash chainhash.Hash, value int64) *wire.MsgTx {
		tx := wire.NewMsgTx(wire.TxVersion)
		tx.AddTxIn(&wire.TxIn{
			PreviousOutPoint: wire.OutPoint{Hash: prevHash, Index: 0},
			SignatureScript:  []byte{txscript.OP_TRUE},
			Sequence:         0xffffffff,
		})
		tx.AddTxOut(&wire.TxOut{Value: value, PkScript: pkScript})
		return tx
	}

	paymentTx1 := makePayment(coinbaseTx.TxHash(), 10000)
	paymentTx2 := makePayment(paymentTx1.TxHash(), 15000)

	block := wire.MsgBlock{
		Header: wire.BlockHeader{
			Version:    1,
			PrevBlock:  chainhash.Hash{},
			MerkleRoot: chainhash.Hash{},
			Timestamp:  time.Now(),
			Bits:       0x1d00ffff,
			Nonce:      0,
		},
		Transactions: []*wire.MsgTx{coinbaseTx, paymentTx1, paymentTx2},
	}
	// Merkle root correctness is not required for parser tests.
	block.Header.MerkleRoot = chainhash.DoubleHashH([]byte("test-merkle"))

	var buf bytes.Buffer
	require.NoError(t, block.Serialize(&buf))
	return buf.Bytes()
}

// ---------------------------------------------------------------------------
// TestHandleMap_EndToEnd
// ---------------------------------------------------------------------------

func TestHandleMap_EndToEnd(t *testing.T) {
	bot, gql, caller, state, addr, _ := newTestBotWithMocks()

	// Set contract's last height high enough that block 100 is already known
	gql.lastHeight = "200"
	gql.txStatuses = map[string]string{"mock-tx-id": "CONFIRMED"}

	// Register a known deposit address so ParseBlock can find it.
	// We need a real P2WSH address on testnet4.
	depositAddr := "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"
	addr.instructions[depositAddr] = "deposit_to=hive:testuser"

	// Build a block with a tx sending to that address
	blockBytes := buildTestBlock(t, depositAddr, &chaincfg.TestNet4Params)
	require.NoError(t, state.SetBlockHeight(context.Background(), 100))

	bot.HandleMap(blockBytes, 100)

	// Verify: contract caller should have received a "map" call
	calls := caller.getCalls()
	require.NotEmpty(t, calls, "expected at least one contract call")
	assert.Equal(t, "map", calls[0].Action)

	// Verify: block height was incremented
	h, err := state.GetBlockHeight(context.Background())
	require.NoError(t, err)
	assert.Equal(t, uint64(101), h)
}

func TestHandleExistingTxs_MapsHistoricalForNewAddress(t *testing.T) {
	bot, gql, caller, _, addr, chainClient := newTestBotWithMocks()
	gql.txStatuses = map[string]string{"mock-tx-id": "CONFIRMED"}

	depositAddr := "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"
	addr.instructions[depositAddr] = "deposit_to=hive:testuser"
	blockBytes := buildTestBlock(t, depositAddr, &chaincfg.TestNet4Params)

	var block wire.MsgBlock
	require.NoError(t, block.Deserialize(bytes.NewReader(blockBytes)))
	require.GreaterOrEqual(t, len(block.Transactions), 2)
	historicalTxID := block.Transactions[1].TxID()

	chainClient.rawBlocks["block-100"] = blockBytes
	chainClient.addressTxs[depositAddr] = []chain.TxHistoryEntry{
		{TxID: historicalTxID, Confirmed: true},
	}
	chainClient.txDetails[historicalTxID] = chain.TxConfirmationDetails{
		Confirmed:   true,
		BlockHeight: 100,
		BlockHash:   "block-100",
		TxIndex:     1,
	}

	bot.HandleExistingTxs(depositAddr)

	calls := caller.getCalls()
	require.NotEmpty(t, calls, "expected historical map call")
	assert.Equal(t, "map", calls[0].Action)
}

func TestHandleExistingTxs_MapsMultipleHistoryTxsInSameBlock(t *testing.T) {
	bot, gql, caller, _, addr, chainClient := newTestBotWithMocks()
	gql.txStatuses = map[string]string{"mock-tx-id": "CONFIRMED"}

	depositAddr := "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"
	addr.instructions[depositAddr] = "deposit_to=hive:testuser"
	blockBytes := buildTestBlockTwoPayments(t, depositAddr, &chaincfg.TestNet4Params)

	var block wire.MsgBlock
	require.NoError(t, block.Deserialize(bytes.NewReader(blockBytes)))
	require.GreaterOrEqual(t, len(block.Transactions), 3)
	txID1 := block.Transactions[1].TxID()
	txID2 := block.Transactions[2].TxID()

	chainClient.rawBlocks["block-200"] = blockBytes
	chainClient.addressTxs[depositAddr] = []chain.TxHistoryEntry{
		{TxID: txID1, Confirmed: true},
		{TxID: txID2, Confirmed: true},
	}
	chainClient.txDetails[txID1] = chain.TxConfirmationDetails{
		Confirmed:   true,
		BlockHeight: 200,
		BlockHash:   "block-200",
		TxIndex:     1,
	}
	chainClient.txDetails[txID2] = chain.TxConfirmationDetails{
		Confirmed:   true,
		BlockHeight: 200,
		BlockHash:   "block-200",
		TxIndex:     2,
	}

	bot.HandleExistingTxs(depositAddr)

	calls := caller.getCalls()
	require.Len(t, calls, 2, "expected one map call per historical tx in block")
	assert.Equal(t, "map", calls[0].Action)
	assert.Equal(t, "map", calls[1].Action)
}

// ---------------------------------------------------------------------------
// TestHandleMap_BlockNotYetInContract
// ---------------------------------------------------------------------------

func TestHandleMap_BlockNotYetInContract(t *testing.T) {
	bot, gql, caller, state, _, _ := newTestBotWithMocks()

	// Contract's last height is lower than the block we're processing
	gql.lastHeight = "50"

	bot.HandleMap([]byte{}, 100)

	// Should not call the contract or increment height
	assert.Empty(t, caller.getCalls())
	h, _ := state.GetBlockHeight(context.Background())
	assert.Equal(t, uint64(0), h)
}

// ---------------------------------------------------------------------------
// TestHandleUnmap_EndToEnd
// ---------------------------------------------------------------------------

func TestHandleUnmap_EndToEnd(t *testing.T) {
	bot, gql, _, state, _, _ := newTestBotWithMocks()
	raw, _ := oneInputTx(t, 1)

	sigHash := make([]byte, 32)
	sigHash[0] = 0xAA

	// GraphQL returns a new tx spend
	gql.txSpends = map[string]*contractinterface.SigningData{
		"txUnmap1": {
			Tx: raw,
			UnsignedSigHashes: []contractinterface.UnsignedSigHash{
				{Index: 0, SigHash: sigHash, WitnessScript: []byte{0xDE, 0xAD}},
			},
		},
	}

	// No signatures available yet
	gql.signatures = make(map[string]database.SignatureUpdate)

	bot.HandleUnmap()

	// Verify: tx was stored as pending
	tx, err := state.GetPendingTransaction(context.Background(), "txUnmap1")
	require.NoError(t, err)
	assert.Equal(t, database.TxStatePending, tx.State)
}

// ---------------------------------------------------------------------------
// TestHandleConfirmations_EndToEnd
// ---------------------------------------------------------------------------

func TestHandleConfirmations_EndToEnd(t *testing.T) {
	bot, gql, caller, state, _, chainClient := newTestBotWithMocks()

	// Contract height must be >= the confirmation block height.
	gql.lastHeight = "1000"
	// The mock caller returns "mock-tx-id"; tell the mock GQL it's confirmed.
	gql.txStatuses = map[string]string{"mock-tx-id": "CONFIRMED"}
	// The contract still lists the spend as pending (it has not settled yet).
	gql.txSpends = map[string]*contractinterface.SigningData{"txConfirm1": {}}

	// Add a sent tx to the state store
	sigHash := make([]byte, 32)
	sigHash[0] = 0xBB
	require.NoError(t, state.AddPendingTransaction(
		context.Background(), "txConfirm1", []byte{0x01},
		[]contractinterface.UnsignedSigHash{{Index: 0, SigHash: sigHash, WitnessScript: []byte{0x01}}},
	))
	require.NoError(t, state.MarkTransactionSent(context.Background(), "txConfirm1", 100))

	// Build a minimal block and wire up mock chain data
	blockBytes := buildMinimalBlock(t)
	var block wire.MsgBlock
	require.NoError(t, block.Deserialize(bytes.NewReader(blockBytes)))
	blockHash := block.BlockHash().String()

	chainClient.txDetails["txConfirm1"] = chain.TxConfirmationDetails{
		Confirmed:   true,
		BlockHeight: 500,
		BlockHash:   blockHash,
		TxIndex:     0,
	}
	chainClient.rawBlocks[blockHash] = blockBytes

	bot.HandleConfirmations()

	// Verify: contract caller received a "confirmSpend" call
	calls := caller.getCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, "confirmSpend", calls[0].Action)

	// Verify: tx is now confirmed in the state store
	state.mu.Lock()
	tx := state.txs["txConfirm1"]
	state.mu.Unlock()
	require.NotNil(t, tx)
	assert.Equal(t, database.TxStateConfirmed, tx.State)
}

// ---------------------------------------------------------------------------
// TestHandleConfirmations_NotYetConfirmed
// ---------------------------------------------------------------------------

func TestHandleConfirmations_NotYetConfirmed(t *testing.T) {
	bot, gql, caller, state, _, chainClient := newTestBotWithMocks()
	gql.lastHeight = "1000"

	sigHash := make([]byte, 32)
	sigHash[0] = 0xCC
	require.NoError(t, state.AddPendingTransaction(
		context.Background(), "txNotConfirmed", []byte{0x01},
		[]contractinterface.UnsignedSigHash{{Index: 0, SigHash: sigHash, WitnessScript: []byte{0x01}}},
	))
	require.NoError(t, state.MarkTransactionSent(context.Background(), "txNotConfirmed", 100))

	// Chain reports the tx as NOT confirmed
	chainClient.txStatuses["txNotConfirmed"] = false

	bot.HandleConfirmations()

	// Should not call the contract
	assert.Empty(t, caller.getCalls())

	// tx should still be in "sent" state
	state.mu.Lock()
	tx := state.txs["txNotConfirmed"]
	state.mu.Unlock()
	assert.Equal(t, database.TxStateSent, tx.State)
}

// ---------------------------------------------------------------------------
// TestHandleConfirmations_DelaysWhenBlockNotInContract
// ---------------------------------------------------------------------------

func TestHandleConfirmations_DelaysWhenBlockNotInContract(t *testing.T) {
	bot, gql, caller, state, _, chainClient := newTestBotWithMocks()

	// Contract is only at height 400 — the confirmation block is at 500.
	gql.lastHeight = "400"

	sigHash := make([]byte, 32)
	sigHash[0] = 0xDD
	require.NoError(t, state.AddPendingTransaction(
		context.Background(), "txDelay", []byte{0x01},
		[]contractinterface.UnsignedSigHash{{Index: 0, SigHash: sigHash, WitnessScript: []byte{0x01}}},
	))
	require.NoError(t, state.MarkTransactionSent(context.Background(), "txDelay", 100))

	blockBytes := buildMinimalBlock(t)
	var block wire.MsgBlock
	require.NoError(t, block.Deserialize(bytes.NewReader(blockBytes)))
	blockHash := block.BlockHash().String()
	chainClient.rawBlocks[blockHash] = blockBytes
	chainClient.txDetails["txDelay"] = chain.TxConfirmationDetails{
		Confirmed:   true,
		BlockHeight: 500,
		BlockHash:   blockHash,
		TxIndex:     0,
	}

	bot.HandleConfirmations()

	// Should NOT call confirmSpend — contract hasn't processed the block yet.
	assert.Empty(t, caller.getCalls())

	// tx should remain in "sent" state.
	state.mu.Lock()
	tx := state.txs["txDelay"]
	state.mu.Unlock()
	assert.Equal(t, database.TxStateSent, tx.State)
}

// ---------------------------------------------------------------------------
// TestProcessTxSpends_NewTransaction
// ---------------------------------------------------------------------------

func TestProcessTxSpends_NewTransaction(t *testing.T) {
	bot, _, _, state, _, _ := newTestBotWithMocks()
	raw, _ := oneInputTx(t, 1)

	sigHash := make([]byte, 32)
	sigHash[0] = 0x11
	spends := map[string]*contractinterface.SigningData{
		"txNew": {
			Tx: raw,
			UnsignedSigHashes: []contractinterface.UnsignedSigHash{
				{Index: 0, SigHash: sigHash, WitnessScript: []byte{0x01}},
			},
		},
	}

	bot.ProcessTxSpends(context.Background(), spends)

	tx, err := state.GetPendingTransaction(context.Background(), "txNew")
	require.NoError(t, err)
	assert.Equal(t, database.TxStatePending, tx.State)
	assert.Equal(t, uint64(1), tx.TotalSignatures)
}

// ---------------------------------------------------------------------------
// TestProcessTxSpends_AlreadySent
// ---------------------------------------------------------------------------

func TestProcessTxSpends_AlreadySent(t *testing.T) {
	bot, _, _, state, _, _ := newTestBotWithMocks()

	sigHash := make([]byte, 32)
	sigHash[0] = 0x22

	// Pre-populate: add and mark as sent
	require.NoError(t, state.AddPendingTransaction(
		context.Background(), "txAlreadySent", []byte{0x01},
		[]contractinterface.UnsignedSigHash{{Index: 0, SigHash: sigHash, WitnessScript: []byte{0x01}}},
	))
	require.NoError(t, state.MarkTransactionSent(context.Background(), "txAlreadySent", 100))

	spends := map[string]*contractinterface.SigningData{
		"txAlreadySent": {
			Tx: []byte{0x01},
			UnsignedSigHashes: []contractinterface.UnsignedSigHash{
				{Index: 0, SigHash: sigHash, WitnessScript: []byte{0x01}},
			},
		},
	}

	bot.ProcessTxSpends(context.Background(), spends)

	// Should still be in sent state, not re-added as pending
	state.mu.Lock()
	tx := state.txs["txAlreadySent"]
	state.mu.Unlock()
	assert.Equal(t, database.TxStateSent, tx.State)
}

// ---------------------------------------------------------------------------
// TestCheckSignatures_FullySigned
// ---------------------------------------------------------------------------

func TestCheckSignatures_FullySigned(t *testing.T) {
	bot, gql, _, state, _, _ := newTestBotWithMocks()

	sigHash := make([]byte, 32)
	sigHash[0] = 0xDD
	sigHashHex := hex.EncodeToString(sigHash)

	require.NoError(t, state.AddPendingTransaction(
		context.Background(), "txToSign", []byte{0x01},
		[]contractinterface.UnsignedSigHash{
			{Index: 0, SigHash: sigHash, WitnessScript: []byte{0xDE, 0xAD}},
		},
	))

	// Mock GraphQL returns a completed signature for this sighash.
	// Note: the mockStateStore uses the raw sigHash bytes as the key (string(sigHash)),
	// while the real DB uses hex-encoded strings. We need to match what
	// GetAllPendingSigHashes returns.
	fakeSig := make([]byte, 64)
	fakeSig[0] = 0xFF

	// GetAllPendingSigHashes in the mock returns string(sigHash) — raw bytes.
	// FetchSignatures receives those hashes and returns a map keyed by the same string.
	// So we key the mock signatures by string(sigHash) as well.
	gql.signatures = map[string]database.SignatureUpdate{
		string(sigHash): {Bytes: fakeSig},
	}

	fullySignedTxs, err := bot.CheckSignagures(context.Background())
	require.NoError(t, err)
	require.Len(t, fullySignedTxs, 1)
	assert.Equal(t, "txToSign", fullySignedTxs[0].TxID)

	// Verify FetchSignatures was called
	gql.mu.Lock()
	var fetchSigCalls int
	for _, c := range gql.calls {
		if c.Method == "FetchSignatures" {
			fetchSigCalls++
		}
	}
	gql.mu.Unlock()
	assert.Equal(t, 1, fetchSigCalls)
	_ = sigHashHex // used for documentation, the mock keys on raw bytes
}

// ---------------------------------------------------------------------------
// TestCheckSignatures_NoSignaturesAvailable
// ---------------------------------------------------------------------------

func TestCheckSignatures_NoSignaturesAvailable(t *testing.T) {
	bot, gql, _, state, _, _ := newTestBotWithMocks()

	sigHash := make([]byte, 32)
	sigHash[0] = 0xEE
	require.NoError(t, state.AddPendingTransaction(
		context.Background(), "txUnsigned", []byte{0x01},
		[]contractinterface.UnsignedSigHash{
			{Index: 0, SigHash: sigHash, WitnessScript: []byte{0x01}},
		},
	))

	// No signatures available
	gql.signatures = make(map[string]database.SignatureUpdate)

	fullySignedTxs, err := bot.CheckSignagures(context.Background())
	require.NoError(t, err)
	assert.Empty(t, fullySignedTxs)

	// tx should still be pending
	tx, err := state.GetPendingTransaction(context.Background(), "txUnsigned")
	require.NoError(t, err)
	assert.Equal(t, database.TxStatePending, tx.State)
}

// ---------------------------------------------------------------------------
// TestProcessTxSpends_MultipleMixed
// ---------------------------------------------------------------------------

func TestProcessTxSpends_MultipleMixed(t *testing.T) {
	bot, _, _, state, _, _ := newTestBotWithMocks()
	raw, _ := oneInputTx(t, 3)

	// Pre-populate one sent tx
	sigHash1 := make([]byte, 32)
	sigHash1[0] = 0x44
	require.NoError(t, state.AddPendingTransaction(
		context.Background(), "txSent", []byte{0x01},
		[]contractinterface.UnsignedSigHash{{Index: 0, SigHash: sigHash1, WitnessScript: []byte{0x01}}},
	))
	require.NoError(t, state.MarkTransactionSent(context.Background(), "txSent", 100))

	// Pre-populate one already pending
	sigHash2 := make([]byte, 32)
	sigHash2[0] = 0x55
	require.NoError(t, state.AddPendingTransaction(
		context.Background(), "txPending", []byte{0x02},
		[]contractinterface.UnsignedSigHash{{Index: 0, SigHash: sigHash2, WitnessScript: []byte{0x02}}},
	))

	// Incoming spends: one sent (skip), one pending (skip), one new (add)
	sigHash3 := make([]byte, 32)
	sigHash3[0] = 0x66
	spends := map[string]*contractinterface.SigningData{
		"txSent": {
			Tx:                []byte{0x01},
			UnsignedSigHashes: []contractinterface.UnsignedSigHash{{Index: 0, SigHash: sigHash1, WitnessScript: []byte{0x01}}},
		},
		"txPending": {
			Tx:                []byte{0x02},
			UnsignedSigHashes: []contractinterface.UnsignedSigHash{{Index: 0, SigHash: sigHash2, WitnessScript: []byte{0x02}}},
		},
		"txBrandNew": {
			Tx:                raw,
			UnsignedSigHashes: []contractinterface.UnsignedSigHash{{Index: 0, SigHash: sigHash3, WitnessScript: []byte{0x03}}},
		},
	}

	bot.ProcessTxSpends(context.Background(), spends)

	// txSent should still be sent
	state.mu.Lock()
	assert.Equal(t, database.TxStateSent, state.txs["txSent"].State)
	// txPending should still be pending (not duplicated)
	assert.Equal(t, database.TxStatePending, state.txs["txPending"].State)
	// txBrandNew should be newly added as pending
	assert.Equal(t, database.TxStatePending, state.txs["txBrandNew"].State)
	assert.Equal(t, 3, len(state.txs))
	state.mu.Unlock()
}

// ---------------------------------------------------------------------------
// TestHandleConfirmations_MultipleTransactions
// ---------------------------------------------------------------------------

func TestHandleConfirmations_MultipleTransactions(t *testing.T) {
	bot, gql, caller, state, _, chainClient := newTestBotWithMocks()
	ctx := context.Background()

	// Contract height must be >= the confirmation block height.
	gql.lastHeight = "1000"
	// The mock caller returns "mock-tx-id"; tell the mock GQL it's confirmed.
	gql.txStatuses = map[string]string{"mock-tx-id": "CONFIRMED"}

	// Add two sent transactions
	gql.txSpends = map[string]*contractinterface.SigningData{"txA": {}, "txB": {}}
	for _, txID := range []string{"txA", "txB"} {
		sigHash := make([]byte, 32)
		sigHash[0] = txID[2] // use last char as distinguisher
		require.NoError(t, state.AddPendingTransaction(ctx, txID, []byte{0x01},
			[]contractinterface.UnsignedSigHash{{Index: 0, SigHash: sigHash, WitnessScript: []byte{0x01}}},
		))
		require.NoError(t, state.MarkTransactionSent(ctx, txID, 100))
	}

	// Build a minimal block and wire up mock chain data
	blockBytes := buildMinimalBlock(t)
	var block wire.MsgBlock
	require.NoError(t, block.Deserialize(bytes.NewReader(blockBytes)))
	blockHash := block.BlockHash().String()
	chainClient.rawBlocks[blockHash] = blockBytes

	// Only txA is confirmed
	chainClient.txDetails["txA"] = chain.TxConfirmationDetails{
		Confirmed:   true,
		BlockHeight: 500,
		BlockHash:   blockHash,
		TxIndex:     0,
	}
	// txB is not confirmed (zero-value details, Confirmed: false)

	bot.HandleConfirmations()

	// Only one confirmSpend call should have been made (for txA)
	calls := caller.getCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, "confirmSpend", calls[0].Action)

	// txA should be confirmed, txB still sent
	state.mu.Lock()
	assert.Equal(t, database.TxStateConfirmed, state.txs["txA"].State)
	assert.Equal(t, database.TxStateSent, state.txs["txB"].State)
	state.mu.Unlock()
}

// historicalScanWorld is TestHandleExistingTxs_MapsHistoricalForNewAddress's setup:
// one confirmed deposit in block 100 at a freshly known address.
func historicalScanWorld(t *testing.T) (*Bot, *mockGraphQL, *mockContractCaller) {
	t.Helper()
	bot, gql, caller, _, addr, chainClient := newTestBotWithMocks()
	gql.txStatuses = map[string]string{"mock-tx-id": "CONFIRMED"}
	bot.Chain.ConfirmationsRequired = 2 // as testnet3/testnet4 are

	depositAddr := "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"
	addr.instructions[depositAddr] = "deposit_to=hive:testuser"
	blockBytes := buildTestBlock(t, depositAddr, &chaincfg.TestNet4Params)
	var block wire.MsgBlock
	require.NoError(t, block.Deserialize(bytes.NewReader(blockBytes)))
	require.GreaterOrEqual(t, len(block.Transactions), 2)
	historicalTxID := block.Transactions[1].TxID()

	chainClient.rawBlocks["block-100"] = blockBytes
	chainClient.addressTxs[depositAddr] = []chain.TxHistoryEntry{{TxID: historicalTxID, Confirmed: true}}
	chainClient.txDetails[historicalTxID] = chain.TxConfirmationDetails{
		Confirmed: true, BlockHeight: 100, BlockHash: "block-100", TxIndex: 1,
	}
	return bot, gql, caller
}

// BOT-MAP-DEPTH-1 in the historical scan. The contract refuses a map whose block
// it does not hold deeply enough, and charges for it, so mapping the moment the
// scan finds a deposit burns RC on anything recent. The main loop has waited for
// the depth since Oct 2026; this path had not (testnet 2026-12-20: 2,930 RC on a
// deposit mined in the chain tip itself, found via a peer-pulled instruction).
func TestHandleExistingTxs_LeavesAShallowBlockToTheMainLoop(t *testing.T) {
	bot, gql, caller := historicalScanWorld(t)

	gql.lastHeight = "101" // block 100 needs 102: one short
	bot.HandleExistingTxs("tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx")
	assert.Empty(t, caller.getCalls(), "a shallow block is left to the main loop, not paid for here")

	gql.lastHeight = "102" // deep enough now
	bot.HandleExistingTxs("tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx")
	calls := caller.getCalls()
	require.Len(t, calls, 1, "and it is mapped once the depth is there")
	assert.Equal(t, "map", calls[0].Action)
}

// Below the prune floor the header is gone for good, so the map could never
// verify: skipping it saves a guaranteed, charged failure.
func TestHandleExistingTxs_SkipsABlockBelowThePruneFloor(t *testing.T) {
	bot, gql, caller := historicalScanWorld(t)
	gql.lastHeight = "500" // plenty deep
	gql.pruneFloor = "150" // but block 100 is under the floor

	bot.HandleExistingTxs("tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx")
	assert.Empty(t, caller.getCalls(), "no map for a block whose header the contract has dropped")
}

// An unreadable gate must not cost a deposit: a historical one behind the bot's
// own height has no second path to being credited.
func TestHandleExistingTxs_AnUnreadableHeightStillMaps(t *testing.T) {
	bot, gql, caller := historicalScanWorld(t)
	gql.readErr = map[string]error{"FetchLastHeight": assert.AnError}

	bot.HandleExistingTxs("tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx")
	assert.Len(t, caller.getCalls(), 1, "mapped anyway: losing it would be worse than one refused map")
}

// standbyBotConfig is testBotConfig with a StandbyDelayBlocks that is not zero.
type standbyBotConfig struct {
	testBotConfig
	delay uint64
}

func (c *standbyBotConfig) StandbyDelayBlocks() uint64 { return c.delay }

// BOT-STANDBY-2: the delay has to be counted in CONTRACT depth, because that is
// what every action waits on. Counted from the chain tip it never fired at all:
// the contract's headers come from the chain, so contractHeight >= h + C already
// implies tip >= h + C, and any delay <= C (4 mainnet, 2 testnet, README said 1)
// was spent before the depth gate opened. A standby then mapped in the same
// moment as the primary and paid RC racing it.
func TestStandbyDelayIsCountedInContractDepth(t *testing.T) {
	primary, _, _, _, _, _ := newTestBotWithMocks()
	primary.Chain.ConfirmationsRequired = 4 // as mainnet is

	standby, _, _, _, _, _ := newTestBotWithMocks()
	standby.Chain.ConfirmationsRequired = 4
	standby.BotConfig = &standbyBotConfig{delay: 1}

	assert.Equal(t, uint64(104), primary.contractHeightNeededToAct(100),
		"the primary acts at the plain confirmation depth")
	assert.Equal(t, uint64(105), standby.contractHeightNeededToAct(100),
		"a standby at 1 acts a full contract block later")
	assert.Equal(t, uint64(104), standby.contractHeightNeededFor(100),
		"the plain depth is unchanged, for the owner-only rotation driver")

	two := &standbyBotConfig{delay: 2}
	standby.BotConfig = two
	assert.Equal(t, uint64(106), standby.contractHeightNeededToAct(100),
		"a second standby is ordered behind the first")
}

// The regression itself: at the height the primary acts on, a standby must not.
func TestHandleMap_AStandbyWaitsOneBlockPastThePrimary(t *testing.T) {
	bot, gql, caller, _, addr, _ := newTestBotWithMocks()
	bot.Chain.ConfirmationsRequired = 2
	bot.BotConfig = &standbyBotConfig{delay: 1}
	gql.txStatuses = map[string]string{"mock-tx-id": "CONFIRMED"}

	depositAddr := "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"
	addr.instructions[depositAddr] = "deposit_to=hive:testuser"
	blockBytes := buildTestBlock(t, depositAddr, &chaincfg.TestNet4Params)

	gql.lastHeight = "102" // exactly the primary's threshold for block 100
	assert.False(t, bot.HandleMap(blockBytes, 100), "the block is kept, not mapped")
	assert.Empty(t, caller.getCalls(), "the standby does not race the primary here")

	gql.lastHeight = "103" // one deeper: the primary has had its turn
	require.True(t, bot.HandleMap(blockBytes, 100))
	calls := caller.getCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, "map", calls[0].Action)
}
