package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
	"vsc-node/cmd/mapping-bot/chain"
	contractinterface "vsc-node/cmd/mapping-bot/contract-interface"
	"vsc-node/cmd/mapping-bot/database"
	"vsc-node/cmd/mapping-bot/mapper"
	"vsc-node/modules/gql/clientkey"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/hasura/go-graphql-client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testBotConfig is a minimal BotConfiger implementation for tests.
type testBotConfig struct {
	primaryKey string
	backupKey  string
	peers      []mapper.PeerBot
	peerApiKey string
	standby    uint64
}

func (c *testBotConfig) ContractId() string { return "test-contract" }
func (c *testBotConfig) PrimaryKey() string { return c.primaryKey }
func (c *testBotConfig) BackupKey() string  { return c.backupKey }
func (c *testBotConfig) HttpPort() uint16   { return 8000 }
func (c *testBotConfig) SignApiKey() string { return "test-sign-key" }
func (c *testBotConfig) OpsApiKey() string  { return "test-ops-key" }
func (c *testBotConfig) FilePath() string   { return "test-config.json" }
func (c *testBotConfig) RcLimit() uint64    { return 10000 }

func (c *testBotConfig) Peers() []mapper.PeerBot         { return c.peers }
func (c *testBotConfig) PeerApiKey() string              { return c.peerApiKey }
func (c *testBotConfig) PeerSyncInterval() time.Duration { return time.Minute }
func (c *testBotConfig) StandbyDelayBlocks() uint64      { return c.standby }

// noopChainClient prevents any real blockchain calls from being made.
type noopChainClient struct {
	posted []string
}

func (n *noopChainClient) PostTx(rawTx string) error {
	n.posted = append(n.posted, rawTx)
	return nil
}
func (n *noopChainClient) GetAddressTxs(_ string) ([]chain.TxHistoryEntry, error) {
	return nil, nil
}
func (n *noopChainClient) GetRawBlock(_ string) ([]byte, error)               { return nil, nil }
func (n *noopChainClient) GetBlockHashAtHeight(_ uint64) (string, int, error) { return "", 0, nil }
func (n *noopChainClient) GetTipHeight() (uint64, error)                      { return 0, nil }
func (n *noopChainClient) GetTxStatus(_ string) (bool, error)                 { return false, nil }
func (n *noopChainClient) GetTxDetails(string) (chain.TxConfirmationDetails, error) {
	return chain.TxConfirmationDetails{}, nil
}

// Compressed secp256k1 public keys used only for tests (generator point G and 2G).
const (
	testPrimaryKeyHex = "0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"
	testBackupKeyHex  = "02c6047f9441ed7d6d3045406e95c07cd85c778e4b8cef3ca7abac09b95c709ee5"
)

// mockGQLServer returns an httptest.Server that responds to FetchPublicKeys queries
// with the test public keys, and returns empty state for everything else.
func mockGQLServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"data":{"getStateByKeys":{%q:%q,%q:%q}}}`,
			"pubkey", testPrimaryKeyHex,
			"backupkey", testBackupKeyHex,
		)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newTestBot(t *testing.T, db *database.Database) *mapper.Bot {
	t.Helper()
	gqlSrv := mockGQLServer(t)
	testChain := &chain.ChainConfig{
		Name:        "btc",
		AssetSymbol: "BTC",
		Client:      &noopChainClient{},
		AddressGen:  &chain.BTCAddressGenerator{Params: &chaincfg.TestNet4Params, BackupCSVBlocks: 2},
		ChainParams: &chaincfg.TestNet4Params,
	}
	return &mapper.Bot{
		Db:          db,
		GqlClient:   graphql.NewClient(gqlSrv.URL, gqlSrv.Client()),
		Chain:       testChain,
		ChainParams: testChain.ChainParams,
		BotConfig: &testBotConfig{
			primaryKey: testPrimaryKeyHex,
			backupKey:  testBackupKeyHex,
		},
		L: slog.Default(),
	}
}

func setupTestDatabase(t *testing.T) *database.Database {
	t.Helper()
	ctx := context.Background()
	db, err := database.New(ctx, "mongodb://localhost:27017", "mappingbottest_http")
	if err != nil {
		t.Skipf("MongoDB not available: %s", err)
	}
	t.Cleanup(func() {
		db.DropDatabase(context.Background())
		db.Close(context.Background())
	})
	return db
}

func TestRequestHandler(t *testing.T) {
	db := setupTestDatabase(t)
	bot := newTestBot(t, db)

	instruction := "deposit_to=hive:sudo-sandwich"

	primaryKey, err := hex.DecodeString(testPrimaryKeyHex)
	require.NoError(t, err)
	backupKey, err := hex.DecodeString(testBackupKeyHex)
	require.NoError(t, err)

	tag := sha256.Sum256([]byte(instruction))
	expectedAddr, _, err := createP2WSHAddressWithBackup(primaryKey, backupKey, tag[:], &chaincfg.TestNet4Params)
	require.NoError(t, err)

	body := requestBody{Instruction: instruction}

	t.Run("201 created", func(t *testing.T) {
		req := jsonRequest(t, http.MethodPost, "/", body)
		w := httptest.NewRecorder()
		requestHandler(t.Context(), bot).ServeHTTP(w, req)
		assert.Equal(t, http.StatusCreated, w.Code)

		stored, err := db.Addresses.GetInstruction(t.Context(), expectedAddr)
		require.NoError(t, err)
		assert.Equal(t, instruction, stored)
	})

	t.Run("200 idempotent on duplicate", func(t *testing.T) {
		req := jsonRequest(t, http.MethodPost, "/", body)
		w := httptest.NewRecorder()
		requestHandler(t.Context(), bot).ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("400 bad request missing instruction", func(t *testing.T) {
		req := jsonRequest(t, http.MethodPost, "/", map[string]string{})
		w := httptest.NewRecorder()
		requestHandler(t.Context(), bot).ServeHTTP(w, req)
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("405 method not allowed", func(t *testing.T) {
		req := jsonRequest(t, http.MethodGet, "/", body)
		w := httptest.NewRecorder()
		requestHandler(t.Context(), bot).ServeHTTP(w, req)
		assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
	})
}

// BOT-ADDR-2: a request records the instruction (the durable record the bot derives
// every generation's address from), and a repeat request renews it.
func TestRequestHandler_RecordsAndRenewsTheInstruction(t *testing.T) {
	db := setupTestDatabase(t)
	bot := newTestBot(t, db)
	instruction := "deposit_to=hive:renewal-check"
	body := requestBody{Instruction: instruction}

	w := httptest.NewRecorder()
	requestHandler(t.Context(), bot).ServeHTTP(w, jsonRequest(t, http.MethodPost, "/", body))
	require.Equal(t, http.StatusCreated, w.Code)
	all, err := db.Instructions.ListSince(t.Context(), time.Time{})
	require.NoError(t, err)
	assert.Equal(t, []string{instruction}, all)

	before := time.Now().UTC()
	w = httptest.NewRecorder()
	requestHandler(t.Context(), bot).ServeHTTP(w, jsonRequest(t, http.MethodPost, "/", body))
	require.Equal(t, http.StatusOK, w.Code, "the address response is unchanged")
	renewed, err := db.Instructions.ListSince(t.Context(), before)
	require.NoError(t, err)
	assert.Equal(t, []string{instruction}, renewed, "the repeat request renewed the instruction")
}

func TestSignHandler(t *testing.T) {
	db := setupTestDatabase(t)
	bot := newTestBot(t, db)

	sigHash := make([]byte, 32)
	sigHash[0] = 0xAB
	fakeSigHex := hex.EncodeToString(make([]byte, 64))

	signTxID := mkTxID("txSignTest")
	require.NoError(t, db.State.AddPendingTransaction(
		t.Context(),
		signTxID,
		[]byte{0x01, 0x02},
		[]contractinterface.UnsignedSigHash{
			{Index: 0, SigHash: sigHash, WitnessScript: []byte{0xDE, 0xAD}},
		},
	))

	t.Run("200 signature applied", func(t *testing.T) {
		body := map[string]any{
			"tx_id": signTxID,
			"signatures": []map[string]any{
				{"index": 0, "signature": fakeSigHex},
			},
		}
		req := signedJSONRequest(t, http.MethodPost, "/sign", body)
		w := httptest.NewRecorder()
		signHandler(t.Context(), bot).ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("404 tx not found", func(t *testing.T) {
		body := map[string]any{
			"tx_id": mkTxID("doesNotExist"),
			"signatures": []map[string]any{
				{"index": 0, "signature": fakeSigHex},
			},
		}
		req := signedJSONRequest(t, http.MethodPost, "/sign", body)
		w := httptest.NewRecorder()
		signHandler(t.Context(), bot).ServeHTTP(w, req)
		assert.Equal(t, http.StatusNotFound, w.Code)
	})

	t.Run("400 index out of range", func(t *testing.T) {
		oorTxID := mkTxID("txOOR")
		require.NoError(t, db.State.AddPendingTransaction(
			t.Context(),
			oorTxID,
			[]byte{0x01},
			[]contractinterface.UnsignedSigHash{{Index: 0, SigHash: make([]byte, 32), WitnessScript: []byte{0x01}}},
		))
		body := map[string]any{
			"tx_id": oorTxID,
			"signatures": []map[string]any{
				{"index": 99, "signature": fakeSigHex},
			},
		}
		req := signedJSONRequest(t, http.MethodPost, "/sign", body)
		w := httptest.NewRecorder()
		signHandler(t.Context(), bot).ServeHTTP(w, req)
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("400 invalid hex signature", func(t *testing.T) {
		badHexTxID := mkTxID("txBadHex")
		require.NoError(t, db.State.AddPendingTransaction(
			t.Context(),
			badHexTxID,
			[]byte{0x01},
			[]contractinterface.UnsignedSigHash{{Index: 0, SigHash: make([]byte, 32), WitnessScript: []byte{0x01}}},
		))
		body := map[string]any{
			"tx_id": badHexTxID,
			"signatures": []map[string]any{
				{"index": 0, "signature": "not-hex!"},
			},
		}
		req := signedJSONRequest(t, http.MethodPost, "/sign", body)
		w := httptest.NewRecorder()
		signHandler(t.Context(), bot).ServeHTTP(w, req)
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("400 missing required fields", func(t *testing.T) {
		req := signedJSONRequest(t, http.MethodPost, "/sign", map[string]any{})
		w := httptest.NewRecorder()
		signHandler(t.Context(), bot).ServeHTTP(w, req)
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})
}

func TestHealthHandler(t *testing.T) {
	db := setupTestDatabase(t)
	bot := newTestBot(t, db)

	req, err := http.NewRequest(http.MethodGet, "/health", nil)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	healthHandler(bot).ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)

	var resp healthResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
	assert.Equal(t, "starting", resp.Status)
}

// --- helpers ---

func jsonRequest(t *testing.T, method, path string, body any) *http.Request {
	t.Helper()
	buf := &bytes.Buffer{}
	require.NoError(t, json.NewEncoder(buf).Encode(body))
	req, err := http.NewRequest(method, path, buf)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	return req
}

// signedJSONRequest returns a jsonRequest with the testBotConfig SignApiKey
// applied as a bearer token, matching what /sign expects.
func signedJSONRequest(t *testing.T, method, path string, body any) *http.Request {
	t.Helper()
	req := jsonRequest(t, method, path, body)
	req.Header.Set("Authorization", "Bearer test-sign-key")
	return req
}

// mkTxID returns a deterministic 64-character hex string derived from label,
// suitable as a txID for state store methods that validate txID format.
func mkTxID(label string) string {
	b := make([]byte, 32)
	copy(b, label)
	return hex.EncodeToString(b)
}

// A deposit swap paid in BTC cannot pay out in BTC: the contract would hold it for
// a manual refund, so no address is issued for one.
func TestRequestHandler_RefusesAPayoutOnItsOwnChain(t *testing.T) {
	db := setupTestDatabase(t)
	bot := newTestBot(t, db)
	for _, dest := range []string{"BTC", "btc", " Btc "} {
		instr := "swap_to=hive:alice&swap_asset_out=hbd&refund_to=hive:alice&destination_chain=" + dest
		w := httptest.NewRecorder()
		requestHandler(t.Context(), bot).ServeHTTP(w, jsonRequest(t, http.MethodPost, "/", requestBody{Instruction: instr}))
		assert.Equal(t, http.StatusBadRequest, w.Code, dest)
	}
	w := httptest.NewRecorder()
	ok := "swap_to=hive:alice&swap_asset_out=hbd&refund_to=hive:alice&destination_chain=HIVE"
	requestHandler(t.Context(), bot).ServeHTTP(w, jsonRequest(t, http.MethodPost, "/", requestBody{Instruction: ok}))
	assert.Equal(t, http.StatusCreated, w.Code)
}

// A refund_to that is one of this bot's own deposit addresses would put a failed
// swap's refund straight back into the vault: refused. A refund_to of the
// sender's own address is issued.
func TestRequestHandler_RefusesARefundToItsOwnDepositAddress(t *testing.T) {
	db := setupTestDatabase(t)
	bot := newTestBot(t, db)
	deposit := "deposit_to=hive:refund-loop"
	w := httptest.NewRecorder()
	requestHandler(t.Context(), bot).ServeHTTP(w, jsonRequest(t, http.MethodPost, "/", requestBody{Instruction: deposit}))
	require.Equal(t, http.StatusCreated, w.Code)

	primaryKey, err := hex.DecodeString(testPrimaryKeyHex)
	require.NoError(t, err)
	backupKey, err := hex.DecodeString(testBackupKeyHex)
	require.NoError(t, err)
	tag := sha256.Sum256([]byte(deposit))
	vaultAddr, _, err := createP2WSHAddressWithBackup(primaryKey, backupKey, tag[:], &chaincfg.TestNet4Params)
	require.NoError(t, err)

	loop := "swap_to=hive:alice&swap_asset_out=hbd&destination_chain=HIVE&refund_to=" + vaultAddr
	w = httptest.NewRecorder()
	requestHandler(t.Context(), bot).ServeHTTP(w, jsonRequest(t, http.MethodPost, "/", requestBody{Instruction: loop}))
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "deposit addresses")

	own := "swap_to=hive:alice&swap_asset_out=hbd&destination_chain=HIVE&refund_to=tb1qrp33g0q5c5txsp9arysrx4k6zdkfs4nce4xj0gdcccefvpysxf3q0sl5k7"
	w = httptest.NewRecorder()
	requestHandler(t.Context(), bot).ServeHTTP(w, jsonRequest(t, http.MethodPost, "/", requestBody{Instruction: own}))
	assert.Equal(t, http.StatusCreated, w.Code)
}

// BOT-REGISTER-FLOOD-1 (H31, row 66): one client is capped at 20 registrations
// a minute; another client is unaffected.
func TestRequestHandlerRateLimited(t *testing.T) {
	db := setupTestDatabase(t)
	bot := newTestBot(t, db)
	saved := registerLimiter
	registerLimiter = clientkey.NewRateLimiter(20, 600, time.Minute, 4096)
	defer func() { registerLimiter = saved }()
	send := func(remote string, i int) int {
		req := jsonRequest(t, http.MethodPost, "/", requestBody{Instruction: fmt.Sprintf("deposit_to=hive:flood%d", i)})
		req.RemoteAddr = remote
		w := httptest.NewRecorder()
		requestHandler(t.Context(), bot).ServeHTTP(w, req)
		return w.Code
	}
	limited := 0
	for i := 0; i < 30; i++ {
		if send("203.0.113.9:1000", i) == http.StatusTooManyRequests {
			limited++
		}
	}
	if limited != 10 {
		t.Fatalf("30 registrations from one client: %d refused, want 10", limited)
	}
	if code := send("198.51.100.7:1000", 999); code == http.StatusTooManyRequests {
		t.Fatal("another client was refused")
	}
}

// BOT-PEER-SYNC-1: GET /instructions lets a standby instance catch up on the
// deposit instructions it never saw. The list names the VSC account behind every
// deposit address handed out, so it is gated on PeerApiKey — not public, and not
// the OpsApiKey a frontend or monitor may hold.
func TestInstructionsHandler(t *testing.T) {
	db := setupTestDatabase(t)
	bot := newTestBot(t, db)
	cfg := bot.BotConfig.(*testBotConfig)

	instruction := "deposit_to=hive:standby-sync"
	_, err := bot.TouchInstruction(t.Context(), instruction)
	require.NoError(t, err)

	t.Run("403 when PeerApiKey is unset", func(t *testing.T) {
		cfg.peerApiKey = ""
		req, err := http.NewRequest(http.MethodGet, "/instructions", nil)
		require.NoError(t, err)
		w := httptest.NewRecorder()
		instructionsHandler(t.Context(), bot).ServeHTTP(w, req)
		assert.Equal(t, http.StatusForbidden, w.Code, "the endpoint is off until a token is configured")
	})

	cfg.peerApiKey = "test-peer-key"
	t.Cleanup(func() { cfg.peerApiKey = "" })

	t.Run("401 without the token", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, "/instructions", nil)
		require.NoError(t, err)
		w := httptest.NewRecorder()
		instructionsHandler(t.Context(), bot).ServeHTTP(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code)
		assert.NotContains(t, w.Body.String(), instruction, "an unauthorized caller learns no instruction")
	})

	t.Run("401 with the ops token", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, "/instructions", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+cfg.OpsApiKey())
		w := httptest.NewRecorder()
		instructionsHandler(t.Context(), bot).ServeHTTP(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code, "ops access must not disclose depositor accounts")
	})

	t.Run("200 with the peer token", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, "/instructions", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer test-peer-key")
		w := httptest.NewRecorder()
		instructionsHandler(t.Context(), bot).ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)

		var resp mapper.InstructionsResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Contains(t, resp.Instructions, instruction)
		assert.False(t, resp.AsOf.IsZero(), "asOf is the caller's next cursor")
	})

	t.Run("400 on an unparseable since", func(t *testing.T) {
		req, err := http.NewRequest(http.MethodGet, "/instructions?since=yesterday", nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer test-peer-key")
		w := httptest.NewRecorder()
		instructionsHandler(t.Context(), bot).ServeHTTP(w, req)
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("a since after the request filters it out", func(t *testing.T) {
		future := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
		req, err := http.NewRequest(http.MethodGet, "/instructions?since="+url.QueryEscape(future), nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer test-peer-key")
		w := httptest.NewRecorder()
		instructionsHandler(t.Context(), bot).ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)

		var resp mapper.InstructionsResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.NotContains(t, resp.Instructions, instruction)
	})
}
