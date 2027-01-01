package mapper

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"vsc-node/cmd/mapping-bot/chain"
	"vsc-node/cmd/mapping-bot/database"
	"vsc-node/lib/btcvault"
	"vsc-node/lib/dids"
	systemconfig "vsc-node/modules/common/system-config"

	"github.com/btcsuite/btcd/chaincfg"
	graphql "github.com/hasura/go-graphql-client"
)

type loggingTransport struct {
	transport http.RoundTripper
}

func (t *loggingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	reqDump, _ := httputil.DumpRequestOut(req, true)
	slog.Debug("HTTP request", "dump", string(reqDump))

	resp, err := t.transport.RoundTrip(req)
	if err != nil {
		return resp, err
	}

	respDump, _ := httputil.DumpResponse(resp, true)
	slog.Debug("HTTP response", "dump", string(respDump))

	return resp, err
}

const defaultGraphQLUrl = "https://api.vsc.eco/api/v1/graphql"

// BotConfiger is the interface for bot configuration, allowing test implementations.
type BotConfiger interface {
	ContractId() string
	HttpPort() uint16
	SignApiKey() string
	OpsApiKey() string
	FilePath() string
	RcLimit() uint64
	// Peers, PeerApiKey, PeerSyncInterval and StandbyDelayBlocks drive the
	// standby instances (BOT-PEER-SYNC-1 / BOT-STANDBY-1).
	Peers() []PeerBot
	PeerApiKey() string
	PeerSyncInterval() time.Duration
	StandbyDelayBlocks() uint64
}

type Bot struct {
	Db           *database.Database
	L            *slog.Logger
	Chain        *chain.ChainConfig // chain-specific client, parser, address generator
	ChainParams  *chaincfg.Params   // convenience alias for Chain.ChainParams
	BotConfig    BotConfiger
	SystemConfig systemconfig.SystemConfig

	// Optional interface overrides for testing. When nil, the Bot uses its own
	// concrete implementations (gqlClients, callContract, Db.State, Db.Addresses).
	Gql        GraphQLFetcher
	Caller     ContractCaller
	StateDB    StateStore
	AddrDB     AddressStore
	InstrDB    InstructionStore
	FailedTxDB FailedTxStore

	// GqlClient and GqlURL are single-endpoint overrides used in tests.
	// When set, they take priority over gqlClients/gqlURLs respectively.
	GqlClient *graphql.Client
	GqlURL    string

	// gqlURLs and gqlClients are the ordered list of VSC node GraphQL endpoints.
	// The first entry is tried first; subsequent entries are fallbacks.
	gqlURLs    []string
	gqlClients []*graphql.Client
	// gqlRank is the I-39 walk order (indices into gqlURLs / gqlClients, ranked
	// by freshness in RankGqlByHead); nil = as configured.
	gqlRank     atomic.Pointer[[]int]
	gqlCurrent  atomic.Int64 // how many of gqlRank, from the front, are current; 0 = not ranked
	gqlRankMu   sync.Mutex
	gqlRankedAt time.Time
	gqlBehind   atomic.Int64 // how many of gqlRank, from the back, are behind
	gqlHeads    []uint64     // the last head each told, and when it last moved
	gqlMovedAt  []time.Time

	lastBlockHeight atomic.Uint64
	lastBlockAt     atomic.Int64 // Unix nanoseconds; 0 means not yet set

	// Global retry throttle: only one retry request allowed per retryGlobalThrottle.
	retryMu           sync.Mutex
	lastGlobalRetryAt time.Time

	// Serializes L2 transaction submissions. The VSC node assigns nonces per
	// caller DID with strict gap-free ordering, so concurrent callers fetching
	// the same nonce would collide. Held across fetch → sign → submit so the
	// node observes our submissions in monotonic nonce order.
	l2SubmitMu sync.Mutex

	// L2 submission identity — secp256k1 key + derived did:pkh:eip155 DID.
	botEthKey *ecdsa.PrivateKey
	botEthDID dids.EthDID

	// Deposit addresses derived from instructions x vault generations (deposit_index.go).
	depositIdxOnce sync.Once
	depositIndex   *depositIndex

	// Bitcoin refund addresses to check for a refund to send home (send_home.go).
	refundWatchMu sync.Mutex
	refundWatch   map[string]*refundWatchEntry
	refundLate    map[string]lateRefund // off the watch, looked at now and then
	// pendingSenders: swap deposits mapped without a sender proof
	// (prove_sender.go), proven after the block.
	pendingSenders senderProofs
	// senderProbe: whether the deployed contract takes proveSender.
	senderProbe senderProofProbe
	// mapDone: maps (payload, so with their proof) of the block in work that were
	// refused for good (HandleMap only).
	mapDone    map[string]bool
	sendHomeMu sync.Mutex // one keeper pass at a time

	// HandleConfirmations only, by payout: missing from the contract's list on the last
	// pass, refused on chain at, offered to the network again at; and its last look.
	goneOnce       map[string]bool
	confirmRefused map[string]time.Time
	postedAgain    map[string]time.Time
	confirmLook    string
	confirmLookAt  time.Time

	// Recorded maps the bot maps again, and their purge alarms
	// (failed_map_retry.go, BOT-DEADLETTER-PURGE-STUCK-1).
	mapRetryMu  sync.Mutex
	mapRetry    map[string]*mapRetryState
	purgeAlarms []string
	// vaultRegistryFn replaces FetchVaultRegistry in tests.
	vaultRegistryFn func(context.Context) ([]btcvault.Vault, error)
}

// failedTxDB returns the FailedTxStore to use — the override if set, otherwise Db.FailedTxs.
func (b *Bot) failedTxDB() FailedTxStore {
	if b.FailedTxDB != nil {
		return b.FailedTxDB
	}
	return b.Db.FailedTxs
}

// recordFailedTx persists a failed VSC tx to MongoDB.
func (b *Bot) recordFailedTx(ctx context.Context, txId, action string, payload json.RawMessage) error {
	if !json.Valid(payload) { // redriveSpend's bare txid: /health prints the record as JSON
		payload, _ = json.Marshal(string(payload))
	}
	err := b.failedTxDB().RecordFailed(ctx, txId, action, payload)
	if err != nil {
		b.L.Error("failed to persist failed tx", "txId", txId, "error", err)
	}
	return err
}

// clearFailedTxs removes persisted failure records once a retry succeeds.
func (b *Bot) clearFailedTxs(ctx context.Context, txIds []string) {
	for _, id := range txIds {
		if err := b.failedTxDB().Delete(ctx, id); err != nil && !errors.Is(err, database.ErrFailedTxNotFound) {
			b.L.Error("failed to delete failed tx record", "txId", id, "error", err)
		}
	}
}

// clearFailed removes the failure records of a call that went through later, so that
// /health does not go on naming it.
func (b *Bot) clearFailed(ctx context.Context, action string, payload json.RawMessage) {
	recs, _ := b.failedTxDB().GetAll(ctx)
	for _, r := range recs {
		if r.Action == action && string(r.Payload) == string(payload) {
			b.clearFailedTxs(ctx, []string{r.TxId})
		}
	}
}

const (
	// retryTxThrottle is the minimum time between retries of the same tx.
	retryTxThrottle = 2 * time.Minute
	// retryGlobalThrottle is the minimum time between any two retry requests.
	retryGlobalThrottle = 10 * time.Second
	// broadcastRetryAttempts is how many times a contract call will be re-broadcast
	// when the broadcast itself fails (network error, RPC down, etc.).
	// Terminal on-chain statuses (CONFIRMED, PROCESSED, FAILED) are NEVER
	// auto-retried — FAILED must be retried manually via /retry so operators
	// can inspect the failure first.
	broadcastRetryAttempts = 3
)

// ErrRetryThrottled is returned when a retry request is rejected due to throttling.
var ErrRetryThrottled = errors.New("retry throttled")

func isValidTxID(txId string) bool {
	return database.IsValidTxID(txId)
}

// RetryFailedTx re-submits a previously failed contract call identified by its VSC tx ID.
// Returns ErrRetryThrottled if the global or per-tx throttle is still active,
// or database.ErrFailedTxNotFound if no record exists for txId.
func (b *Bot) RetryFailedTx(ctx context.Context, txId string) error {
	if !isValidTxID(txId) {
		return fmt.Errorf("invalid txId")
	}

	// Global throttle first — rejecting here must not consume the per-tx
	// cooldown, since TryMarkRetrying writes lastRetriedAt and would block
	// this tx for 2 minutes even though no retry was attempted.
	b.retryMu.Lock()
	sinceGlobal := time.Since(b.lastGlobalRetryAt)
	if sinceGlobal < retryGlobalThrottle {
		b.retryMu.Unlock()
		return fmt.Errorf("%w: global retry cooldown (%.1fs remaining)",
			ErrRetryThrottled, (retryGlobalThrottle - sinceGlobal).Seconds())
	}
	b.lastGlobalRetryAt = time.Now()
	b.retryMu.Unlock()

	// Per-tx throttle — also serves as the existence check via
	// ErrFailedTxNotFound.
	allowed, err := b.failedTxDB().TryMarkRetrying(ctx, txId, retryTxThrottle)
	if err != nil {
		if errors.Is(err, database.ErrFailedTxNotFound) {
			return database.ErrFailedTxNotFound
		}
		return fmt.Errorf("retry check failed: %w", err)
	}
	if !allowed {
		return fmt.Errorf("%w: per-tx retry cooldown for %s", ErrRetryThrottled, txId)
	}

	rec, err := b.failedTxDB().GetOne(ctx, txId)
	if err != nil {
		return fmt.Errorf("failed to load tx %s for retry: %w", txId, err)
	}

	b.L.Info("retrying failed VSC tx", "txId", txId, "action", rec.Action)
	var in MappingInputData
	isMap := rec.Action == "map" && json.Unmarshal(rec.Payload, &in) == nil && in.TxData != nil
	if isMap {
		b.proveSenderBeforeMap(ctx, &in)
	}
	newTxId, retryErr := b.callWithRetry(ctx, refitStoredPayload(rec.Action, rec.Payload), rec.Action, broadcastRetryAttempts)
	// Delete the old record ONLY when the new broadcast reached a terminal
	// on-chain status (CONFIRMED/PROCESSED → nil, or FAILED → ErrTxFailed with
	// a fresh record already written inside callWithRetry). If the status is
	// still unknown — e.g. ctx cancelled mid-poll — keep the old record so the
	// operator doesn't lose tracking of an in-flight retry.
	terminal := retryErr == nil || errors.Is(retryErr, ErrTxFailed)
	if terminal && newTxId != "" && newTxId != txId {
		b.clearFailedTxs(ctx, []string{txId})
	}
	if isMap && retryErr == nil {
		b.mapped(ctx, &in)
	}
	return retryErr
}

// gql returns the GraphQLFetcher to use — the override if set, otherwise the Bot itself.
func (b *Bot) gql() GraphQLFetcher {
	if b.Gql != nil {
		return b.Gql
	}
	return b
}

// caller returns the ContractCaller to use — the override if set, otherwise
// a wrapper around the Bot's callContract method.
func (b *Bot) caller() ContractCaller {
	if b.Caller != nil {
		return b.Caller
	}
	return &botContractCaller{b}
}

// stateDB returns the StateStore to use — the override if set, otherwise Db.State.
func (b *Bot) stateDB() StateStore {
	if b.StateDB != nil {
		return b.StateDB
	}
	return b.Db.State
}

// addrDB returns the AddressStore to use — the override if set, otherwise Db.Addresses.
func (b *Bot) addrDB() AddressStore {
	if b.AddrDB != nil {
		return b.AddrDB
	}
	return b.Db.Addresses
}

// instrDB returns the InstructionStore to use: the override if set, otherwise
// Db.Instructions. A Bot built without a database (unit tests that only parse)
// watches no stored instructions.
func (b *Bot) instrDB() InstructionStore {
	if b.InstrDB != nil {
		return b.InstrDB
	}
	if b.Db != nil && b.Db.Instructions != nil {
		return b.Db.Instructions
	}
	return noInstructions{}
}

type noInstructions struct{}

func (noInstructions) Touch(context.Context, string) (bool, error)            { return false, nil }
func (noInstructions) MarkDeposit(context.Context, string) error              { return nil }
func (noInstructions) ListSince(context.Context, time.Time) ([]string, error) { return nil, nil }

// botContractCaller wraps the Bot's callContract method to satisfy ContractCaller.
type botContractCaller struct{ b *Bot }

func (c *botContractCaller) CallContract(ctx context.Context, contractInput json.RawMessage, action string) (string, error) {
	return c.b.callContract(ctx, contractInput, action)
}

func (b *Bot) setLastBlock(height uint64) {
	b.lastBlockHeight.Store(height)
	b.lastBlockAt.Store(time.Now().UnixNano())
}

// LastBlock returns the most recently processed block height and when it was processed.
// Returns a zero time if no block has been processed yet this session.
func (b *Bot) LastBlock() (height uint64, at time.Time) {
	height = b.lastBlockHeight.Load()
	if ns := b.lastBlockAt.Load(); ns != 0 {
		at = time.Unix(0, ns)
	}
	return
}

// ErrTxFailed is returned when a VSC transaction reaches the FAILED status.
var ErrTxFailed = fmt.Errorf("VSC transaction failed")

// callWithRetry broadcasts a contract call and monitors its on-chain status.
// It only retries the broadcast itself (network/RPC failures that mean the tx
// was never posted). Once a tx is accepted by the node, the on-chain status is
// treated as terminal — FAILED is recorded once and returned to the caller,
// never auto-retried. Operators decide whether to resubmit via /retry.
//
// Returns the txId of the last attempt (empty if all broadcasts failed) and
// an error: nil on CONFIRMED/PROCESSED, ErrTxFailed on FAILED, or the
// broadcast/context error otherwise.
func (b *Bot) callWithRetry(ctx context.Context, payload json.RawMessage, action string, maxBroadcastAttempts int) (string, error) {
	var lastErr error
	for attempt := 1; attempt <= maxBroadcastAttempts; attempt++ {
		txId, err := b.caller().CallContract(ctx, payload, action)
		if err != nil {
			// Broadcast itself failed — retry with backoff. No failed-tx record
			// is written here since we don't yet have a txId; only terminal
			// on-chain statuses produce a FailedVscTx entry.
			lastErr = err
			if attempt < maxBroadcastAttempts {
				backoff := time.Duration(attempt) * 2 * time.Second
				b.L.Debug("broadcast failed, retrying", "action", action, "attempt", attempt, "backoff", backoff, "error", err)
				select {
				case <-time.After(backoff):
				case <-ctx.Done():
					return "", ctx.Err()
				}
			}
			continue
		}

		// Broadcast succeeded — wait for on-chain resolution.
		status, err := b.awaitTxStatus(ctx, txId, action)
		if err != nil {
			// Context cancelled or similar — stop entirely.
			return txId, fmt.Errorf("error polling tx %s status: %w", txId, err)
		}

		switch status {
		case "CONFIRMED", "PROCESSED":
			b.L.Info("VSC transaction confirmed", "action", action, "txId", txId, "status", status)
			return txId, nil
		case "FAILED":
			// BOT-SLOT-BUDGET-1: from consensus 0.20 a call is refused while its
			// slot's user calls already used 15,000 RC. Nothing is wrong with the
			// call: send it again in a later slot instead of recording it for a
			// manual /retry. If every attempt is refused the error is not
			// ErrTxFailed, so a map keeps its block for the next cycle.
			msg, msgErr := b.gql().FetchTransactionError(ctx, txId)
			if msgErr == nil && strings.Contains(msg, errSlotBudget) {
				b.L.Warn("BOT-SLOT-BUDGET-1: the slot was full; sending the call again in a later slot", "action", action, "txId", txId, "attempt", attempt)
				lastErr = fmt.Errorf("slot budget refused %s (%s): %s", action, txId, msg)
				if attempt < maxBroadcastAttempts {
					select {
					case <-time.After(slotBudgetRetryDelay):
					case <-ctx.Done():
						return "", ctx.Err()
					}
				}
				continue
			}
			if action == "map" {
				// BOT-DEADLETTER-PURGE-STUCK-1: a map refused for a condition of
				// the moment is not recorded; its block is kept for the next cycle.
				if why := passingMapFailure(msg, msgErr); why != "" {
					b.L.Warn("map failed for a condition of the moment; not recorded, the block is kept", "txId", txId, "why", why)
					return txId, fmt.Errorf("%w (%s): %s", errMapRetryLater, txId, why)
				}
				// One that ran out of its RC limit is sent once more with the limit
				// doubled, then recorded.
				if strings.Contains(msg, errCostLimitText) && !rcBoosted(ctx) {
					b.L.Warn("map ran out of its RC limit; sending it once more with the limit doubled", "txId", txId)
					id2, err2 := b.callWithRetry(withRcBoost(ctx), payload, action, 1)
					if err2 == nil || errors.Is(err2, ErrTxFailed) {
						return id2, err2
					}
					b.L.Warn("the doubled-limit map was not sent or has no final result; recording the first failure", "txId", txId, "err", err2)
				}
			}
			b.L.Warn("VSC transaction failed on-chain", "action", action, "txId", txId)
			if rerr := b.recordFailedTx(ctx, txId, action, payload); rerr != nil && action == "map" {
				// Not on record, nobody would try it again: its block is kept.
				return txId, fmt.Errorf("%w (%s): the failure is not on record: %v", errMapRetryLater, txId, rerr)
			}
			return txId, fmt.Errorf("%w: action=%s txId=%s", ErrTxFailed, action, txId)
		default:
			// awaitTxStatus only returns CONFIRMED/PROCESSED/FAILED or a ctx
			// error, but guard against future additions instead of re-looping.
			return txId, fmt.Errorf("unexpected tx status %q for action=%s txId=%s", status, action, txId)
		}
	}
	return "", lastErr
}

// errSlotBudget: the node's text for a call the 0.20 slot budget refused
// (go-vsc-node slot_call_budget.go slotCallBudgetUsedResult).
const errSlotBudget = "send the call again in a later slot"

// slotBudgetRetryDelay: wait before re-sending a call the slot budget refused
// (a slot is 10 Hive blocks, 30 s). A var so tests can shorten it.
var slotBudgetRetryDelay = 30 * time.Second

const (
	// initialStatusDelay is how long to wait after broadcast before the first
	// status poll, giving the VSC node time to index the transaction.
	initialStatusDelay = 10 * time.Second
	// statusPollInterval is how often to re-check after the initial delay.
	statusPollInterval = 15 * time.Second
)

// awaitTxStatus waits for a broadcast transaction to reach a terminal status.
// It sleeps initialStatusDelay before the first poll, then polls every
// statusPollInterval. It never returns while the tx is INCLUDED/UNCONFIRMED —
// only CONFIRMED, PROCESSED, FAILED, or a context error will end the loop.
func (b *Bot) awaitTxStatus(ctx context.Context, txId string, action string) (string, error) {
	// Initial delay — give the node time to ingest the Hive block.
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(initialStatusDelay):
	}

	for {
		status, err := b.gql().FetchTransactionStatus(ctx, txId)
		if err != nil {
			// Transaction may not be indexed yet — keep polling.
			b.L.Debug("tx status not available yet", "action", action, "txId", txId, "error", err)
		} else {
			b.L.Debug("polled tx status", "action", action, "txId", txId, "status", status)
			switch status {
			case "CONFIRMED", "PROCESSED", "FAILED":
				return status, nil
			}
			// INCLUDED / UNCONFIRMED — keep polling.
		}

		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(statusPollInterval):
		}
	}
}

// isAlreadyBroadcast reports a broadcast refused only because the network already
// has this exact transaction: mined ("Transaction outputs already in utxo set", or
// "Transaction already in block chain" on older nodes, both RPC -27) or waiting in
// the mempool ("txn-already-in-mempool", "txn-already-known"). The txid commits to
// the whole transaction, so the job is done.
//
// BOT-BCAST-1 (testnet 2026-10-06): this used to be retried as a failure, so the tx
// was never marked sent, never reached confirmSpend, and was re-posted every cycle
// forever. It happens whenever someone else broadcast the spend first: another bot
// instance, a restart onto an empty database, or the old bot before an upgrade.
func isAlreadyBroadcast(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	for _, s := range []string{
		"already in utxo set",
		"already in block chain",
		"txn-already-in-mempool",
		"txn-same-nonwitness-data-in-mempool",
		"txn-already-known",
	} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// postTxWithRetry retries a transaction broadcast up to maxAttempts times with exponential backoff.
func (b *Bot) postTxWithRetry(rawTx string, maxAttempts int) error {
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		lastErr = b.Chain.Client.PostTx(rawTx)
		if lastErr == nil {
			return nil
		}
		if isAlreadyBroadcast(lastErr) {
			b.L.Info("tx already on chain or in the mempool; treating it as broadcast", "detail", lastErr)
			return nil
		}
		if attempt < maxAttempts {
			backoff := time.Duration(attempt) * 2 * time.Second
			b.L.Debug("PostTx failed, retrying", "attempt", attempt, "backoff", backoff, "error", lastErr)
			time.Sleep(backoff)
		}
	}
	return lastErr
}

// NewBot creates a bot instance for the given chain configuration.
func NewBot(
	db *database.Database,
	chainCfg *chain.ChainConfig,
	mappingBotConfig MappingBotConfig,
	systemConfig systemconfig.SystemConfig,
) (*Bot, error) {
	gqlAddrs := mappingBotConfig.Get().ConnectedGraphQLAddrs
	if len(gqlAddrs) == 0 {
		return nil, fmt.Errorf("ConnectedGraphQLAddrs must have at least one entry")
	}

	gqlClients := make([]*graphql.Client, len(gqlAddrs))
	for i, addr := range gqlAddrs {
		// review2 LOW #117 (sweep): timeout client, not http.DefaultClient,
		// so a hung GraphQL peer node can't block the bot forever.
		gqlClients[i] = graphql.NewClient(addr, gqlHTTPClient)
	}

	// Load or generate the bot's L2 signing key. Failure here is fatal since
	// all contract calls go through the L2 path.
	priv, generated, err := mappingBotConfig.BotEthKey()
	if err != nil {
		return nil, fmt.Errorf("L2 signing key unavailable: %w", err)
	}
	ethDID := mappingBotConfig.BotEthDID(priv)
	if generated {
		slog.Warn("generated new L2 signing key — fund this DID with HBD before the bot can submit transactions",
			"did", ethDID.String())
	}

	return &Bot{
		Db:           db,
		L:            slog.Default(),
		Chain:        chainCfg,
		ChainParams:  chainCfg.ChainParams,
		BotConfig:    mappingBotConfig,
		SystemConfig: systemConfig,
		gqlURLs:      gqlAddrs,
		gqlClients:   gqlClients,
		botEthKey:    priv,
		botEthDID:    ethDID,
	}, nil
}
