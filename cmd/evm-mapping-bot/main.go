package main

// EVM Mapping Bot — standalone runner for Ethereum deposit scanning,
// withdrawal TX assembly, broadcast, and confirmSpend submission.
//
// Uses go-vsc-node's transaction-pool and dids packages for L2 submission.
// Signs transactions with an secp256k1 key (BOT_ETH_PRIVKEY env var).
//
// Usage:
//   evm-mapping-bot  (configure via env vars)

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	neturl "net/url"
	"os"
	"os/signal"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"vsc-node/lib/buildinfo"
	"vsc-node/lib/dids"
	"vsc-node/lib/utils"
	"vsc-node/modules/common/params"
	"vsc-node/modules/db/vsc/contracts"
	transactionpool "vsc-node/modules/transaction-pool"

	ethCrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multicodec"
	"github.com/multiformats/go-multihash"
	"golang.org/x/crypto/sha3"
)

// ---------------------------------------------------------------------------
// Config
// ---------------------------------------------------------------------------

type EVMBotConfig struct {
	// Paused: the bridge's pause flag at this tick (I-13); the calls the
	// bridge refuses while paused are skipped, everything else runs.
	Paused         bool
	EthRPC         string
	VaultAddress   string            // 0x... lowercase
	Tokens         map[string]string // ERC-20 address (lowercase) → name for logs (parseTokens)
	ContractID     string
	GraphQLURLs    []string
	PollInterval   time.Duration
	Network        string
	CheckpointFile string
	NetID          string // vsc-mainnet or vsc-testnet
	RcLimit        uint64
	// A01: the bridge's vault generations. Vaults are the fund-holding
	// addresses whose deposits the bridge credits (VaultAddress, the active
	// one, among them); ActiveGen is the active generation (0 before any
	// rotation). Refreshed every tick from the bridge's registry.
	Vaults []string
	// VaultsUnknown: set when the bot starts, cleared once Vaults is the
	// bridge's current fund-holding set (a registry read succeeded, or the
	// bridge has no registry and the configured address is its only vault).
	// While set, no block is scanned for deposits. RESTART-VAULTS-1.
	VaultsUnknown bool
	ActiveGen     uint32
	// VaultGens is every generation of the last registry read; a withdrawal is
	// signed by the key of the generation it was issued from (ROT-HALT-1: a
	// retiring generation finishes its own in-flight withdrawals).
	VaultGens []vaultGen
}

// vaultGen returns generation gen of the last registry read.
func (c EVMBotConfig) vaultGen(gen uint32) *vaultGen {
	for i := range c.VaultGens {
		if c.VaultGens[i].Gen == gen {
			return &c.VaultGens[i]
		}
	}
	return nil
}

// spendKeyID is the TSS key that signs a withdrawal issued from vault: that
// generation's key (a retiring one finishes its own in-flight withdrawals),
// else fallback (the active key, or a bridge before any rotation).
func (c EVMBotConfig) spendKeyID(vault, fallback string) string {
	for _, g := range c.VaultGens {
		if g.Address != "" && strings.EqualFold(g.Address, vault) {
			return g.KeyID
		}
	}
	return fallback
}

// spendVault is the address a pending spend was issued from, lowercase.
func spendVault(ps *PendingSpend, fallback string) string {
	if isValidEthAddress(ps.VaultAtQueue) {
		return strings.ToLower(ps.VaultAtQueue)
	}
	return fallback
}

// scanVaults is the set of vault addresses whose deposits are scanned.
func (c EVMBotConfig) scanVaults() []string {
	if len(c.Vaults) > 0 {
		return c.Vaults
	}
	return []string{c.VaultAddress}
}

// l2Submitter handles L2 transaction signing and submission.
type l2Submitter struct {
	ethKey *ecdsa.PrivateKey
	did    dids.EthDID
	gql    *vscGraphQL
	cfg    EVMBotConfig
	mu     sync.Mutex // serializes L2 submissions for nonce ordering

	// B-R1: the node's account nonce counts only transactions a block has
	// included, and its pool takes a second transaction at that nonce, then
	// deletes it once the first is included. next is the nonce after this
	// bot's last accepted submission, so the calls of one tick take n, n+1, ...
	// Guarded by mu.
	next      uint64
	haveNext  bool
	seeded    bool      // the bot's own pending transactions were read once at start
	holeSince time.Time // first "missing previous nonce" refusal since the last accepted submission

	// B-R1b (TX-GOSSIP-STALL, devnet FS2/FS6): the account nonce last read and
	// when it last moved. The bot's own node can hold its transaction while the
	// nodes that would include it never received it; then the account nonce
	// stops moving and every later call stacks behind the lost one. Guarded by mu.
	lastConfirmed  uint64
	confirmedSince time.Time
	now            func() time.Time // nil: time.Now (tests set it)

	// I-8: the signed bytes of the bot's accepted transactions above the
	// account nonce, by nonce, for rebroadcastStalled; and its own reading of
	// when the account nonce last moved. Guarded by mu.
	held        map[uint64]heldL2Tx
	rbConfirmed uint64
	rbSince     time.Time
	rbAt        time.Time
}

// heldL2Tx is one accepted L2 transaction, as submitted.
type heldL2Tx struct{ tx, sig string }

// stallRebroadcastAfter: how long the account nonce may stay put with the
// bot's transactions above it before they are re-broadcast to every endpoint;
// stallRebroadcastEvery: how often while it stays put. A re-broadcast sends
// the same bytes (the same transaction id, the pool keeps one), so it can be
// sooner than the B-R1b resend.
var (
	stallRebroadcastAfter = 2 * time.Minute
	stallRebroadcastEvery = 2 * time.Minute
)

// nonceStallGrace: how long the account nonce may stay put while the bot has
// transactions above it before the bot starts again from the account nonce,
// as the BTC mapping bot does on every call (mapper/call_contract_l2.go: a
// fresh account nonce per submission). Longer than a short L2 halt, so a
// healthy pipeline is not reset by an ordinary pause.
var nonceStallGrace = 5 * time.Minute

// maxPendingL2: the most of its own transactions the bot keeps above the
// account nonce. Past it the bot waits for the chain instead of stacking more
// (FS2 stacked 100, the node's cap, and the bridge froze).
var maxPendingL2 uint64 = 32

// deadLetterRetryQueue: operator retry requests for dead-lettered deposits
// (POST /retry, retry.go); nil until main sets it.
var deadLetterRetryQueue *deadLetterRetries

// errL2PipelineFull: the bot already has maxPendingL2 transactions above the
// account nonce; the call is left for a later tick.
var errL2PipelineFull = errors.New("bot has maxPendingL2 transactions pending above the account nonce")

func (s *l2Submitter) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// nonceHoleGrace: how long the node may keep refusing the bot's next nonce
// for a missing previous one before the bot starts again from the account
// nonce. Short refusals are gossip catching up (the previous transaction went
// to another node); a longer one means that transaction is gone.
var nonceHoleGrace = 2 * time.Minute

func main() {
	cfg := parseConfig()

	// Initialize L2 signing key
	ethKey, did := initEthKey(cfg)

	slog.Info("evm-mapping-bot starting",
		"git_commit", buildinfo.Commit(),
		"rpc", rpcHosts(cfg.EthRPC),
		"vault", cfg.VaultAddress,
		"contract", cfg.ContractID,
		"tokens", len(cfg.Tokens),
		"network", cfg.Network,
		"netId", cfg.NetID,
		"did", did.String(),
	)

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	shutdownCtx = ctx

	if err := RunLoop(ctx, cfg, ethKey, did); err != nil && err != context.Canceled {
		slog.Error("bot exited with error", "err", err)
		os.Exit(1)
	}
	slog.Info("bot shut down cleanly")
}

func parseConfig() EVMBotConfig {
	rcLimit := uint64(10000)
	if v := os.Getenv("RC_LIMIT"); v != "" {
		if parsed, err := strconv.ParseUint(v, 10, 64); err == nil {
			rcLimit = parsed
		}
	}

	cfg := EVMBotConfig{
		EthRPC:         envOrDefault("ETH_RPC", "http://localhost:8545"),
		VaultAddress:   strings.ToLower(envOrDefault("VAULT_ADDRESS", "")),
		ContractID:     envOrDefault("CONTRACT_ID", ""),
		PollInterval:   12 * time.Second,
		Network:        envOrDefault("NETWORK", "mainnet"),
		Tokens:         map[string]string{},
		GraphQLURLs:    strings.Split(os.Getenv("GRAPHQL_URLS"), ","),
		CheckpointFile: envOrDefault("CHECKPOINT_FILE", "evm-bot-checkpoint.json"),
		NetID:          envOrDefault("NET_ID", "vsc-mainnet"),
		RcLimit:        rcLimit,
	}

	tokens, err := parseTokens(cfg.Network, os.Getenv("TOKENS"))
	if err != nil {
		slog.Error("bad TOKENS", "err", err)
		os.Exit(1)
	}
	cfg.Tokens = tokens

	if cfg.ContractID == "" {
		slog.Error("CONTRACT_ID must be set")
		os.Exit(1)
	}
	// B17: the old default, api.vsc.eco, has been dead since 2026-09-17, so a
	// bot started without GRAPHQL_URLS silently did nothing. Require it.
	if os.Getenv("GRAPHQL_URLS") == "" {
		slog.Error("GRAPHQL_URLS must be set (comma-separated Magi GraphQL endpoints)")
		os.Exit(1)
	}

	// A18: the vault is the bridge's TSS key address, which RunLoop reads from
	// the node; VAULT_ADDRESS is optional and, when set, must match it.
	//
	// MED-44 (EVM-B-M4): validate the vault address FORMAT, not just non-empty.
	// A zero address (0x000...0) or any non-20-byte / non-hex string previously
	// passed the "!= \"\"" check, after which the bot would treat burns to
	// address(0) as deposits and sign withdrawals the contract can never confirm.
	if cfg.VaultAddress != "" && !isValidEthAddress(cfg.VaultAddress) {
		slog.Error("VAULT_ADDRESS is not a valid 20-byte hex Ethereum address (or is the zero address)",
			"vault", cfg.VaultAddress)
		os.Exit(1)
	}

	return cfg
}

// parseTokens is the set of ERC-20 contracts the bot watches for deposits:
// USDC on mainnet, plus TOKENS, comma-separated token addresses, on any
// network (a testnet bridge has no tokens otherwise). A malformed entry is an
// error, never skipped: its deposits would go unmapped. The value names the
// token in logs only; the bridge's registry holds its symbol.
func parseTokens(network, tokensEnv string) (map[string]string, error) {
	tokens := map[string]string{}
	if network == "mainnet" {
		tokens["0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48"] = "usdc"
	}
	for _, a := range strings.Split(tokensEnv, ",") {
		a = strings.ToLower(strings.TrimSpace(a))
		if a == "" {
			continue
		}
		if !isValidEthAddress(a) {
			return nil, fmt.Errorf("token %q is not a 0x-prefixed 20-byte hex address", a)
		}
		if _, ok := tokens[a]; !ok {
			tokens[a] = a
		}
	}
	return tokens, nil
}

// isValidEthAddress reports whether s is a 0x-prefixed 20-byte hex address that
// is not the zero address. Used to reject vault misconfiguration at startup.
func isValidEthAddress(s string) bool {
	if !strings.HasPrefix(s, "0x") && !strings.HasPrefix(s, "0X") {
		return false
	}
	body := s[2:]
	if len(body) != 40 {
		return false
	}
	raw, err := hex.DecodeString(body)
	if err != nil {
		return false
	}
	allZero := true
	for _, b := range raw {
		if b != 0 {
			allZero = false
			break
		}
	}
	return !allZero
}

// initEthKey loads or generates the secp256k1 private key for L2 signing:
// BOT_ETH_PRIVKEY if set, else the key file (BOT_ETH_KEY_FILE, default the
// checkpoint path + ".key"), else a new key written to that file (0600).
//
// LOW 71: a generated key used to be written to the log in hex. The key holds
// the bot's HBD (its RC) and its relayer registration, and logs are copied
// around; it is now kept only in the key file and never logged.
func initEthKey(cfg EVMBotConfig) (*ecdsa.PrivateKey, dids.EthDID) {
	keyHex, source := os.Getenv("BOT_ETH_PRIVKEY"), "BOT_ETH_PRIVKEY"
	keyFile := envOrDefault("BOT_ETH_KEY_FILE", cfg.CheckpointFile+".key")
	if keyHex == "" {
		if b, err := os.ReadFile(keyFile); err == nil {
			keyHex, source = strings.TrimSpace(string(b)), keyFile
		}
	}
	if keyHex != "" {
		priv, err := ethCrypto.HexToECDSA(keyHex)
		if err != nil {
			slog.Error("invalid L2 signing key", "source", source, "err", err)
			os.Exit(1)
		}
		did := dids.NewEthDID(ethCrypto.PubkeyToAddress(priv.PublicKey).Hex())
		slog.Info("loaded L2 signing key", "source", source, "did", did.String())
		return priv, did
	}

	priv, err := ethCrypto.GenerateKey()
	if err != nil {
		slog.Error("failed to generate signing key", "err", err)
		os.Exit(1)
	}
	if err := os.WriteFile(keyFile, []byte(hex.EncodeToString(ethCrypto.FromECDSA(priv))), 0600); err != nil {
		slog.Error("cannot save the generated L2 signing key; set BOT_ETH_PRIVKEY or a writable BOT_ETH_KEY_FILE", "path", keyFile, "err", err)
		os.Exit(1)
	}
	did := dids.NewEthDID(ethCrypto.PubkeyToAddress(priv.PublicKey).Hex())
	slog.Warn("generated a new L2 signing key: fund this DID with HBD and register it as a relayer before the bot can map deposits",
		"did", did.String(), "keyFile", keyFile)
	return priv, did
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// ---------------------------------------------------------------------------
// Checkpoint — persists last scanned block + sent withdrawal TXs to disk.
// On restart, the bot resumes from its last checkpoint. Deposits already
// submitted are idempotent (contract's o-{height} observed list deduplicates).
// ---------------------------------------------------------------------------

type Checkpoint struct {
	LastScannedBlock uint64            `json:"last_scanned_block"`
	SentWithdrawals  map[string]SentTx `json:"sent_withdrawals"`
	// VaultTxs: every transaction a vault sent, as the block scan saw it
	// (SUBST-PROVE-1), keyed vaultTxKey(vault, nonce).
	VaultTxs     map[string]minedVaultTx `json:"vault_txs,omitempty"`
	BlockRetries map[uint64]int          `json:"block_retries,omitempty"`
	// PendingMaps: map calls submitted to L2 whose on-chain result is not
	// known yet, keyed by L2 tx id (B4).
	PendingMaps map[string]PendingMap `json:"pending_maps,omitempty"`
	// LateDeposits: deposits at a replaced vault, mapped once and to be mapped
	// again after its sweep (late_deposits.go).
	LateDeposits map[string]lateDeposit `json:"late_deposits,omitempty"`
	// DeadLetters: deposits the bot will not map automatically, with the
	// reason, kept for an operator (B4/B6); an AutoRetry one is mapped again
	// on the next tick (I-46).
	DeadLetters []DeadLetter `json:"dead_letters,omitempty"`
	// MapVanishes: how many times a deposit's map vanished (the node no longer
	// knew it), by deposit tx in lowercase (I-46).
	MapVanishes map[string]int `json:"map_vanishes,omitempty"`
	// MapRcFails: how many times a deposit's map ran out of its RC limit on
	// chain ("cost limit exceeded"), by deposit tx in lowercase
	// (BOT-RC-EXHAUST-1).
	MapRcFails map[string]int `json:"map_rc_fails,omitempty"`
	// MapRetries: how many times a deposit went on the dead-letter backoff
	// (BOT-DEADLETTER-PURGE-STUCK-1), for the next wait; cleared once it lands.
	MapRetries map[string]int `json:"map_retries,omitempty"`
	// rcShort: this tick the bot holds too little RC to send an RcWait
	// dead letter again. Set every tick, never saved.
	rcShort bool
	// purgeAlarms: BOT-DEADLETTER-PURGE-STUCK-1, the dead letters near or
	// past their generation's purge (deadLetterPurgeAlarms). Set every tick,
	// never saved.
	purgeAlarms []string
	// RP-9: blocks whose header the bot needs stored (first seen, unix), the
	// EIP-2935 proofs fetched for them by root block, and since when the
	// operator has been asked for a proof (NEEDS_FILE).
	HeaderNeeds map[uint64]int64 `json:"header_needs,omitempty"`
	// WaitingDeposits: deposits found in blocks whose header is not stored yet.
	WaitingDeposits map[uint64][]detectedDeposit `json:"waiting_deposits,omitempty"`
	AttestCache     map[uint64]*attestEntry      `json:"attest_cache,omitempty"`
	WantProofSince  int64                        `json:"want_proof_since,omitempty"`
	// WantBatchSince/WantBatchTip: the operator's batch clock (the needs file's
	// "since"), restarted when the proven tip moves (I-43); WantProofSince keeps
	// counting for the A10 alarm.
	WantBatchSince int64 `json:"want_batch_since,omitempty"`
	// PurgeWantTip: an Inactive generation's purge waits only for the stored L1
	// height to reach this (I-38); writeNeedsFile asks for a proof until it does.
	PurgeWantTip uint64 `json:"purge_want_tip,omitempty"`
	// RegistrySeen: a read has shown this bridge has a vault registry, so a
	// later "no registry" answer (a node behind its creation, or one that
	// misses the key locally) is not taken as the vault set (RESTART-VAULTS-1).
	RegistrySeen bool `json:"registry_seen,omitempty"`
	// DepositAttestWantTip: a generation's MagiDeposit waits to be attested
	// until the stored L1 height reaches this finalized block, where its code
	// already is (EVM-ATTEST-NEED-1); writeNeedsFile asks for a proof until then.
	DepositAttestWantTip uint64 `json:"deposit_attest_want_tip,omitempty"`
	WantBatchTip         uint64 `json:"want_batch_tip,omitempty"`
	// AttestSentAt / LinkSentAt: when attestations from a root, and a run of
	// linked headers, were last submitted. An L2 call executes a few blocks
	// later; resending it every tick until then would burn RC.
	AttestSentAt map[uint64]int64 `json:"attest_sent_at,omitempty"`
	LinkSentAt   int64            `json:"link_sent_at,omitempty"`
	// ReceiptSettles: ETH withdrawals closed on their inclusion proof
	// (CONFIRM-RECEIPT-CAP-1) that settleWithdrawalReceipt has not settled yet,
	// by the bridge's record key (wic-{block}-{index}).
	ReceiptSettles map[string]receiptSettle `json:"receipt_settles,omitempty"`
	// ClosedChecks: withdrawals the bridge closed without this bot seeing its
	// own confirm land, to check for an inclusion close by someone else.
	ClosedChecks map[string]closedCheck `json:"closed_checks,omitempty"`
	// ProofWindow: whether the L1 RPC served the last eth_getProof at a
	// finalized block (1), refused it (-1), or was not asked yet (0).
	ProofWindow int `json:"proof_window,omitempty"`
	// SentSweeps: A01 migration sweeps the bot broadcast, by "{gen}-{nonce}".
	SentSweeps map[string]SentSweep `json:"sent_sweeps,omitempty"`
	// BlockMapped: the deposits (depositKey) of an unfinished block whose
	// maps were already submitted, so the block's retry skips them
	// (TICKSTALL-1). Dropped when the block finishes.
	BlockMapped map[uint64][]string `json:"block_mapped,omitempty"`
	Version     int                 `json:"version"`
	mu          sync.Mutex
	// depositWork: a deposit was submitted or dead-lettered earlier in this
	// tick (not saved). A block that then runs out of time is not blamed.
	depositWork bool
	// scanned (EVM-CATCHUP-1, not saved): the deposits of blocks past
	// LastScannedBlock that the scan has already fetched, kept across ticks so
	// a fetch is never thrown away because a block before it failed or the
	// tick ran out of time. scannedFor is the vault and token set they were
	// scanned for (scanSetKey); another set clears them.
	scanned    map[uint64][]detectedDeposit
	scannedFor string
	// scanWorkers: the prefetch's concurrency for the next tick (0: the
	// maximum); halved after a tick in which a block failed, doubled after a
	// clean one (EVM-CATCHUP-1).
	scanWorkers int
}

// PendingMap is a submitted map call awaiting its on-chain result.
type PendingMap struct {
	Block       uint64 `json:"block"`
	DepositTx   string `json:"deposit_tx"`
	SubmittedAt int64  `json:"submitted_at"`
	Vault       string `json:"vault,omitempty"` // the deposit's (I-26)
	// Late: the deposit, when it is at a replaced vault (late_deposits.go).
	Late *detectedDeposit `json:"late,omitempty"`
}

// DeadLetter is a deposit the bot gave up mapping, and why.
type DeadLetter struct {
	Block     uint64 `json:"block"`
	DepositTx string `json:"deposit_tx"`
	MapTxId   string `json:"map_tx_id,omitempty"`
	Reason    string `json:"reason"`
	At        int64  `json:"at"`
	// AutoRetry: the map vanished rather than failed, so the bot maps the
	// deposit again itself (I-46); not one for the operator.
	AutoRetry bool `json:"auto_retry,omitempty"`
	// RcWait: the map failed because the bot was short of RC
	// (BOT-RC-EXHAUST-1). An AutoRetry one that waits until the bot holds RC
	// again, so the retries do not eat the RC that is coming back.
	RcWait bool `json:"rc_wait,omitempty"`
	// Vault: the vault generation's address the deposit paid, lower case
	// (BOT-DEADLETTER-PURGE-STUCK-1). Empty on one from before the field: its
	// generation is unknown, so it is alerted on, never held for.
	Vault string `json:"vault,omitempty"`
	// RetryAt: an AutoRetry one on its backoff is mapped again from then on
	// (unix seconds; 0: the next unpaused tick).
	RetryAt int64 `json:"retry_at,omitempty"`
}

// deadLetter puts a deposit whose map failed for a reason that may pass back
// on the bot's own retry path, on a backoff of 1 h doubling to 24 h, until the
// deposit's generation is Purged (BOT-DEADLETTER-PURGE-STUCK-1, the THORChain
// way). It used to wait for the operator's /retry, and every such dead letter
// held every purge until then: a rotation stalled on an operator. The purge no
// longer waits; a deposit still uncredited near its generation's purge is
// alerted on (deadLetterPurgeAlarms). Caller must not hold cp.mu.
func (cp *Checkpoint) deadLetter(block uint64, depositTx, mapTxId, vault, reason string) {
	key := strings.ToLower(depositTx)
	cp.mu.Lock()
	if cp.MapRetries == nil {
		cp.MapRetries = map[string]int{}
	}
	cp.MapRetries[key]++
	n := cp.MapRetries[key]
	wait := mapRetryBackoff(n)
	cp.DeadLetters = append(cp.DeadLetters, DeadLetter{Block: block, DepositTx: depositTx, MapTxId: mapTxId, Reason: reason, At: time.Now().Unix(),
		AutoRetry: true, Vault: strings.ToLower(vault), RetryAt: time.Now().Add(wait).Unix()})
	cp.mu.Unlock()
	slog.Error("deposit dead-lettered: mapping it again after a backoff",
		"block", block, "tx", depositTx, "mapTx", mapTxId, "reason", reason, "try", n, "wait", wait)
}

// deadLetterFinal records a deposit no map from this bot can credit (its
// payload is over the node's cap, its map is over the dry-run RC cap, its
// token is not registered): for the operator, alerted on near its
// generation's purge, holding nothing. Caller must not hold cp.mu.
func (cp *Checkpoint) deadLetterFinal(block uint64, depositTx, mapTxId, vault, reason string) {
	slog.Error("deposit dead-lettered: it will not be mapped automatically",
		"block", block, "tx", depositTx, "mapTx", mapTxId, "reason", reason)
	cp.mu.Lock()
	cp.DeadLetters = append(cp.DeadLetters, DeadLetter{Block: block, DepositTx: depositTx, MapTxId: mapTxId, Reason: reason, At: time.Now().Unix(), Vault: strings.ToLower(vault)})
	cp.mu.Unlock()
}

// mapRetryBackoff is the wait before a dead-lettered deposit's try n+1: 1 h
// doubling to 24 h, so a deposit failing for the whole ~31-day mainnet purge
// window costs about 35 failed maps.
func mapRetryBackoff(n int) time.Duration {
	if n < 1 {
		n = 1
	}
	if n > 6 {
		return 24 * time.Hour
	}
	return min(time.Hour<<(n-1), 24*time.Hour)
}

// mapVanishRetries: how many times a deposit whose map vanished is mapped
// again by the bot before it is left to the operator (I-46).
const mapVanishRetries = 3

// mapVanished handles a map the node no longer knows long after it was sent
// (I-46, testnet 11-05 18:38: the map lost its nonce to another of the bot's
// calls and the pool deleted it). It never failed on chain, so, as B-R1 does
// for a confirmSpend and the BTC bot for a map that did not land
// (BOT-MAP-SKIP-1), the deposit is mapped again: up to mapVanishRetries times,
// then it is left to the operator. A map that did land after all is refused
// as already processed on the retry, which closes it.
func (cp *Checkpoint) mapVanished(block uint64, depositTx, mapTxId, vault, reason string) {
	cp.mapAgain(block, depositTx, mapTxId, vault, reason, "its map vanished",
		"I-46: the node no longer knows this deposit's map (it lost its nonce or was dropped); mapping the deposit again")
}

// mapAgain puts a deposit whose map did not credit it, through no fault of the
// deposit, on the bot's own retry path (an AutoRetry dead letter, re-scanned
// and mapped on a later unpaused tick): up to mapVanishRetries times per
// deposit, then on the backoff (deadLetter).
func (cp *Checkpoint) mapAgain(block uint64, depositTx, mapTxId, vault, reason, what, logMsg string) {
	key := strings.ToLower(depositTx)
	cp.mu.Lock()
	if cp.MapVanishes == nil {
		cp.MapVanishes = map[string]int{}
	}
	cp.MapVanishes[key]++
	n := cp.MapVanishes[key]
	cp.mu.Unlock()
	if n > mapVanishRetries {
		cp.deadLetter(block, depositTx, mapTxId, vault, fmt.Sprintf("%s; %s %d times", reason, what, n))
		return
	}
	slog.Warn(logMsg, "block", block, "tx", depositTx, "mapTx", mapTxId, "try", n, "of", mapVanishRetries)
	cp.mu.Lock()
	cp.DeadLetters = append(cp.DeadLetters, DeadLetter{Block: block, DepositTx: depositTx, MapTxId: mapTxId, Reason: reason, At: time.Now().Unix(), AutoRetry: true, Vault: strings.ToLower(vault)})
	cp.mu.Unlock()
}

// mapDone forgets a deposit's vanished maps once one lands (I-46).
func (cp *Checkpoint) mapDone(depositTx string) {
	cp.mu.Lock()
	delete(cp.MapVanishes, strings.ToLower(depositTx))
	delete(cp.MapRcFails, strings.ToLower(depositTx))
	delete(cp.MapRetries, strings.ToLower(depositTx))
	cp.mu.Unlock()
}

// The node's texts for a call that failed for RC (state-processing
// transactions.go): the payer held under the 100 RC minimum when the call ran,
// or the call used up its limit. A call runs with min(RC held, rc_limit), so an
// ordinary map also ends "cost limit exceeded" when the bot is short of RC.
const (
	errRcNotMet  = "minimum RC requirement is not met"
	errCostLimit = "cost limit exceeded"
	// errSlotBudget: the 0.20 slot budget refused the call (go-vsc-node
	// slot_call_budget.go slotCallBudgetUsedResult). Nothing is wrong with the
	// deposit or the bot's RC; the same call is good in a later slot.
	errSlotBudget = "send the call again in a later slot"
)

// slotBudgetRetryDelay: a call the slot budget refused is sent again after one
// slot (10 Hive blocks, 30 s). A var so tests can shorten it.
var slotBudgetRetryDelay = 30 * time.Second

// mapCostLimitRetries: how many times a deposit whose map ran out of its RC
// limit is mapped again by the bot before it is left to the operator. Each of
// those failures costs RC, so this stays small; a map that failed "RC
// requirement not met" cost 100 RC and is not counted.
const mapCostLimitRetries = 1

// mapAgainForRC puts a deposit whose map failed on chain for the bot's RC back
// on the bot's own retry path (BOT-RC-EXHAUST-1, testnet 11-17 16:18: the bot
// ran out of RC during a header catch-up, two ordinary deposits' maps failed
// "minimum RC requirement is not met. RCs available: 0" and were given up on,
// "a map that fails on chain is final"). Nothing is wrong with such a deposit.
// It is mapped again once the bot holds RC (RcWait). costLimit counts the
// failure, at most mapCostLimitRetries per deposit, then the backoff.
func (cp *Checkpoint) mapAgainForRC(block uint64, depositTx, mapTxId, vault, reason string, costLimit bool) {
	key := strings.ToLower(depositTx)
	if costLimit {
		cp.mu.Lock()
		if cp.MapRcFails == nil {
			cp.MapRcFails = map[string]int{}
		}
		cp.MapRcFails[key]++
		n := cp.MapRcFails[key]
		cp.mu.Unlock()
		if n > mapCostLimitRetries {
			cp.deadLetter(block, depositTx, mapTxId, vault, fmt.Sprintf("%s; its map ran out of its RC limit %d times", reason, n))
			return
		}
	}
	slog.Warn("BOT-RC-EXHAUST-1: the map failed for the bot's RC; mapping the deposit again once the bot holds RC",
		"block", block, "tx", depositTx, "mapTx", mapTxId, "reason", reason)
	cp.mu.Lock()
	cp.DeadLetters = append(cp.DeadLetters, DeadLetter{Block: block, DepositTx: depositTx, MapTxId: mapTxId, Reason: reason, At: time.Now().Unix(), AutoRetry: true, RcWait: true, Vault: strings.ToLower(vault)})
	cp.mu.Unlock()
}

// rcWaitFactor: an RcWait dead letter is sent again when the bot holds this
// many times the configured map limit, so the retry does not run on the last
// RC and fail the same way.
const rcWaitFactor = 2

// noteBotRC sets cp.rcShort for this tick: whether the RcWait dead letters
// still wait. It reads the bot's RC only when there is one waiting; an
// unreadable RC keeps them waiting.
func (cp *Checkpoint) noteBotRC(ctx context.Context, gql *vscGraphQL, did string, rcLimit uint64) {
	cp.mu.Lock()
	waiting := false
	for _, dl := range cp.DeadLetters {
		if dl.AutoRetry && (dl.RcWait || dl.RetryAt != 0) {
			waiting = true
			break
		}
	}
	cp.mu.Unlock()
	short := false
	if waiting {
		available, known, err := gql.fetchAccountRC(ctx, did)
		short = err != nil || !known || available < int64(rcWaitFactor*rcLimit)
	}
	cp.mu.Lock()
	cp.rcShort = short
	cp.mu.Unlock()
}

// isDeadLettered reports whether depositTx is in the dead letters.
func (cp *Checkpoint) isDeadLettered(depositTx string) bool {
	cp.mu.Lock()
	defer cp.mu.Unlock()
	for _, dl := range cp.DeadLetters {
		if strings.EqualFold(dl.DepositTx, depositTx) {
			return true
		}
	}
	return false
}

// deadLetterKeep is how long a dead letter stays for an operator's retry
// (PS-6, the BTC mapping bot prunes its failed-tx store after 30 days,
// 25499491): without it the list, written into the checkpoint every tick, only
// grew.
const deadLetterKeep = 30 * 24 * time.Hour

// pruneDeadLetters drops dead letters older than deadLetterKeep.
func (cp *Checkpoint) pruneDeadLetters(now time.Time) {
	cp.mu.Lock()
	defer cp.mu.Unlock()
	kept := cp.DeadLetters[:0]
	for _, d := range cp.DeadLetters {
		if d.At == 0 || now.Sub(time.Unix(d.At, 0)) <= deadLetterKeep { // no time recorded: age unknown, kept
			kept = append(kept, d)
		} else {
			slog.Warn("PS-6: dead letter dropped after 30 days; the deposit stays on L1 unmapped", "block", d.Block, "tx", d.DepositTx, "reason", d.Reason)
			delete(cp.MapVanishes, strings.ToLower(d.DepositTx))
		}
	}
	cp.DeadLetters = kept
}

const blockRetryAlertThreshold = 10

// checkpointVersion is the on-disk schema version. Bumping the struct layout
// MUST bump this so a future bot refuses to silently consume a stale layout.
// Version 2 added PendingMaps and DeadLetters; a version 1 file loads as is
// (the new fields start empty), and a version 1 bot refuses a version 2 file.
// Version 3 added BlockMapped; version 1 and 2 files load as is.
const checkpointVersion = 3

type SentTx struct {
	SignedTxHex string `json:"signed_tx_hex"`
	TxHash      string `json:"tx_hash"`
	Nonce       uint64 `json:"nonce"`
	// Vault is the address that sent it (A01: each vault generation counts its
	// nonces from 0, so an entry is only meaningful for its own vault).
	Vault  string `json:"vault,omitempty"`
	SentAt int64  `json:"sent_at"`
	// UnsignedTxHex is the PendingSpend tx this broadcast signed; a different
	// one at the same nonce means an admin replaceWithdrawal re-signed it (B1).
	UnsignedTxHex string `json:"unsigned_tx_hex,omitempty"`
	// PrevTxHashes are earlier broadcasts at this nonce (replaced ones): any of
	// them may be the one that mines.
	PrevTxHashes []string `json:"prev_tx_hashes,omitempty"`
	// LastBroadcastAt drives re-posting an unmined tx (B8).
	LastBroadcastAt int64 `json:"last_broadcast_at,omitempty"`
	// ConfirmTxId is the submitted confirmSpend awaiting its on-chain result;
	// ConfirmFailures / NextConfirmAt back off after it fails (B4, B16).
	ConfirmTxId     string `json:"confirm_tx_id,omitempty"`
	ConfirmFailures int    `json:"confirm_failures,omitempty"`
	NextConfirmAt   int64  `json:"next_confirm_at,omitempty"`
	// ConfirmSubmittedAt: when ConfirmTxId was submitted (B-R1). One the node
	// still does not know confirmVanishGrace later is gone, and is re-sent.
	ConfirmSubmittedAt int64 `json:"confirm_submitted_at,omitempty"`
	// FinalAt: when the bot first saw the withdrawal mined and final (RP-6
	// confirm-lag alarm).
	FinalAt int64 `json:"final_at,omitempty"`
	// MinedBlock: the final block it mined in, once seen while an earlier
	// withdrawal held the confirm queue (I-21), so its header is asked for once.
	MinedBlock uint64 `json:"mined_block,omitempty"`
	// Foreign: TxHash is a vault transaction the bot did not broadcast, seen
	// mined at this nonce by the block scan (SUBST-PROVE-1). SignedTxHex is
	// empty: there is nothing of ours to re-post.
	Foreign bool `json:"foreign,omitempty"`
}

// confirmVanishGrace: a submitted confirmSpend the node has no record of after
// this long was deleted from the pool (it lost its nonce) and never ran.
var confirmVanishGrace = 10 * time.Minute

// checkRelayerRegistered reports whether the bot's DID is a registered relayer
// (B10).
//
// It used to log this at ERROR, saying the contract refuses ETH deposit maps
// without the registration. That was true of the May 2026 contract, whose
// HandleMap gated the native-ETH branch on IsWhitelistedRelayer because routing
// intent then came from the relayer-supplied params.Instructions. Intent now
// comes from the PROVEN L1 calldata, params.Instructions is dead, and the map
// export has no caller gate at all -- IsWhitelistedRelayer has exactly two
// callers left in the contract: retryPayoutReturn, and sendHome with owed=1
// (which also accepts the owed address itself). Verified against the deployed
// contract 2026-12-05; this bot mapped real deposits on testnet while
// unregistered.
//
// So an unregistered bot maps fine. The registration only buys retryPayoutReturn
// and the ability to refund someone else's owed-home balance. Logged at INFO: an
// ERROR here sends an operator chasing a problem that is not there.
func checkRelayerRegistered(ctx context.Context, gql *vscGraphQL, contractID, did string) {
	state, err := gql.fetchContractState(ctx, contractID, []string{"rl-" + did})
	if err != nil {
		slog.Warn("could not check the relayer registration", "did", did, "err", err)
		return
	}
	if state["rl-"+did] != "1" {
		slog.Info("this bot's DID is not a registered relayer: maps and withdrawals are unaffected; only retryPayoutReturn and refunding another address's owed-home need it",
			"did", did, "contract", contractID)
	}
}

// rebroadcastInterval: an unmined withdrawal tx is re-posted this often (B8).
var rebroadcastInterval = 5 * time.Minute

// confirmBackoffBase: after the nth on-chain failure of a confirmSpend the bot
// waits confirmBackoffBase * 2^(n-1), at most an hour, before re-submitting.
var confirmBackoffBase = 5 * time.Minute

func confirmBackoff(failures int) time.Duration {
	d := confirmBackoffBase
	for i := 1; i < failures && d < time.Hour; i++ {
		d *= 2
	}
	if d > time.Hour {
		d = time.Hour
	}
	return d
}

func loadCheckpoint(path string) *Checkpoint {
	cp := &Checkpoint{
		SentWithdrawals: make(map[string]SentTx),
		BlockRetries:    make(map[uint64]int),
		PendingMaps:     make(map[string]PendingMap),
		Version:         checkpointVersion,
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return cp
	}
	// MED-43 / MED-137 (EVM-B-M2/M8, m59 F11): do NOT discard the unmarshal
	// error. A corrupt/partial checkpoint previously yielded Checkpoint{} —
	// the bot then re-scanned from block 1 and could rebroadcast already-sent
	// withdrawals at reused L1 nonces. On a decode error, fail closed: refuse
	// to start from a phantom-empty state rather than silently re-scanning.
	if err := json.Unmarshal(data, cp); err != nil {
		slog.Error("checkpoint file is corrupt — refusing to start from an empty state to avoid re-scan / nonce-reuse; move or repair the file",
			"path", path, "err", err)
		os.Exit(1)
	}
	// MED-43: reject an unknown on-disk schema version rather than mis-reading
	// fields written by an incompatible build.
	if cp.Version != 0 && cp.Version != 1 && cp.Version != 2 && cp.Version != checkpointVersion {
		slog.Error("checkpoint schema version mismatch — refusing to start",
			"path", path, "fileVersion", cp.Version, "expected", checkpointVersion)
		os.Exit(1)
	}
	cp.Version = checkpointVersion
	if cp.SentWithdrawals == nil {
		cp.SentWithdrawals = make(map[string]SentTx)
	}
	if cp.BlockRetries == nil {
		cp.BlockRetries = make(map[uint64]int)
	}
	if cp.PendingMaps == nil {
		cp.PendingMaps = make(map[string]PendingMap)
	}
	return cp
}

func (cp *Checkpoint) save(path string) {
	cp.mu.Lock()
	defer cp.mu.Unlock()
	cp.Version = checkpointVersion
	data, err := json.MarshalIndent(cp, "", "  ")
	if err != nil {
		slog.Error("checkpoint marshal failed", "err", err)
		return
	}
	tmpPath := path + ".tmp"
	// MED-120 / MED-90 (SSH-9 / OP-2): the checkpoint holds SignedTxHex and the
	// last-scanned block — broadcast-replay + OPSEC surface. Write 0600 so it is
	// not world-readable on shared hosts.
	if err := os.WriteFile(tmpPath, data, 0600); err != nil {
		slog.Error("checkpoint write failed", "path", tmpPath, "err", err)
		return
	}
	if err := os.Rename(tmpPath, path); err != nil {
		slog.Error("checkpoint rename failed", "err", err)
	}
}

// acquireCheckpointLock takes an exclusive advisory lock on a sidecar lock file
// next to the checkpoint. MED-91 (M32-NEW-9): two bot instances pointed at the
// same checkpoint would otherwise race competing broadcasts at the same L2/L1
// nonce. A non-blocking flock makes a second instance fail fast instead of
// silently double-broadcasting. The returned *os.File must be kept open for the
// lifetime of the process (closing releases the lock).
func acquireCheckpointLock(path string) (*os.File, error) {
	lockPath := path + ".lock"
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open lock file %s: %w", lockPath, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another bot instance already holds %s: %w", lockPath, err)
	}
	return f, nil
}

// ---------------------------------------------------------------------------
// Ethereum RPC client — thin wrapper for JSON-RPC calls.
// ---------------------------------------------------------------------------

// ethRPC is the bot's L1 JSON-RPC client. ETH_RPC may list several
// endpoints, comma separated (B14): a call moves to the next one only when an
// endpoint does not answer (transport, HTTP status, or an unreadable body),
// never on a JSON-RPC error or null result, which are the chain's answer. A
// lying endpoint can only stall the bot: every proof is checked against the
// verifier's ZK-proven headers.
type ethRPC struct {
	urls   []string
	client *http.Client
	// B-R4: index of the endpoint that last answered; calls start there, so a
	// hung primary costs its timeout once rather than on every call.
	start atomic.Int64
	// heads is the highest block each endpoint has reported (A19).
	heads []atomic.Uint64
}

func newEthRPC(urls string) *ethRPC {
	e := &ethRPC{client: utils.NewHTTPClient(30 * time.Second)} // I-35: HTTP/2 health checks
	for _, u := range strings.Split(urls, ",") {
		if u = strings.TrimSpace(u); u != "" {
			e.urls = append(e.urls, u)
		}
	}
	e.heads = make([]atomic.Uint64, len(e.urls))
	return e
}

// logsAt is eth_getLogs for a range ending at toBlock (A19, BI1). With
// several endpoints a call fails over per call, and a lagging endpoint
// answers [] for a block it has not seen (geth clamps a log range to its
// head): the block was then marked scanned and its ERC-20 and MagiDeposit
// deposits were never mapped, with no error and no alarm. An empty answer is
// now taken only from an endpoint whose head has reached toBlock; otherwise
// the next endpoint is asked, and with none the block fails and is retried.
// A non-empty answer stands (a lagging node has no logs past its head). With
// one endpoint the block itself came from it, so no check is needed.
func (e *ethRPC) logsAt(ctx context.Context, params string, toBlock uint64) (json.RawMessage, error) {
	if len(e.urls) <= 1 {
		return e.callCtx(ctx, "eth_getLogs", params)
	}
	body := fmt.Sprintf(`{"jsonrpc":"2.0","method":"eth_getLogs","params":[%s],"id":1}`, params)
	var lastErr error
	first := int(e.start.Load())
	for k := range e.urls {
		i := (first + k) % len(e.urls)
		res, answered, err := e.callOne(ctx, e.urls[i], "eth_getLogs", body)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !answered {
			lastErr = err
			continue
		}
		if err != nil {
			return nil, err
		}
		var logs []json.RawMessage
		if json.Unmarshal(res, &logs) == nil && len(logs) == 0 && !e.reached(ctx, i, toBlock) {
			lastErr = fmt.Errorf("A19: endpoint %d has not reached block %d; its empty logs answer is not taken", i, toBlock)
			slog.Warn("A19: an endpoint behind the block answered no logs; asking the next", "endpoint", i, "block", toBlock)
			continue
		}
		if i != first {
			e.start.Store(int64(i))
		}
		return res, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no ETH RPC endpoint configured")
	}
	return nil, lastErr
}

// reached reports whether endpoint i's head is at least block (cached: a head
// only moves forward).
func (e *ethRPC) reached(ctx context.Context, i int, block uint64) bool {
	if e.heads[i].Load() >= block {
		return true
	}
	res, answered, err := e.callOne(ctx, e.urls[i], "eth_blockNumber", `{"jsonrpc":"2.0","method":"eth_blockNumber","params":[],"id":1}`)
	if !answered || err != nil {
		return false
	}
	var h string
	if json.Unmarshal(res, &h) != nil {
		return false
	}
	head := hexToUint64(h)
	for cur := e.heads[i].Load(); head > cur && !e.heads[i].CompareAndSwap(cur, head); cur = e.heads[i].Load() {
	}
	return head >= block
}

// maxHTTPResponseBytes caps how many bytes we will read from any single HTTP
// response body (JSON-RPC or GraphQL). MED-57 (EVM-B-M5 / F-ST-2 / F-MON-3 /
// EH-MED-5): a hostile or buggy upstream RPC/GQL endpoint could otherwise stream
// an unbounded body into io.ReadAll and OOM-kill the bot, halting the bridge. A
// legitimate eth_getBlockByNumber with full txs for a ~300-tx ETH block is well
// under this. 32 MiB holds the receipts and blocks of a gas limit of 168
// million (60 on 26.12.2026).
const maxHTTPResponseBytes = 32 << 20

// gqlPerURLTimeout bounds how long any single GraphQL endpoint may take before
// the bot abandons it and rotates to the next URL. MED-116 (m39 F-INJ-B4): the
// GraphQL clients walk all configured URLs sequentially; without a per-URL cap a
// slow-loris endpoint (or several) could hold each request for the full client
// Timeout, so N URLs serialized into N*30s and stalled the withdrawal pipeline.
// A tight per-URL deadline makes a hung endpoint fail fast and bounds the total
// walk to len(urls)*gqlPerURLTimeout (further clamped by the parent context).
const gqlPerURLTimeout = 12 * time.Second

// readBodyCapped reads up to maxHTTPResponseBytes from r and returns an error if
// the body exceeds the cap (rather than silently truncating, which would corrupt
// JSON decoding). MED-57: mirrors the io.LimitReader(body, max+1) bounded-read
// pattern already used at modules/wasm/runtime_ipc/setup_unix.go:89.
func readBodyCapped(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxHTTPResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxHTTPResponseBytes {
		return nil, fmt.Errorf("response body exceeds %d byte cap", maxHTTPResponseBytes)
	}
	return data, nil
}

// shutdownCtx ends when the bot is told to stop (SIGINT/SIGTERM). The L1 calls
// that take no tick context use it (I-34, testnet 11-05 01:28: a SIGTERM was
// not honored for 75 s, until a SIGQUIT, because the block scan's eth_getLogs
// calls ran on context.Background(): each call up to 30 s, per endpoint, per
// head check, per retry). A stop now ends them; the block is failed and
// scanned again on the next start.
var shutdownCtx = context.Background()

// estimateTransferGas is eth_estimateGas for a 1-wei ETH transfer from `from`
// to `to` (what the recipient's code needs to accept ETH).
func (e *ethRPC) estimateTransferGas(ctx context.Context, from, to string) (uint64, error) {
	res, err := e.callCtx(ctx, "eth_estimateGas", fmt.Sprintf(`{"from":%q,"to":%q,"value":"0x1"}`, from, to))
	if err != nil {
		return 0, err
	}
	var hexGas string
	if err := json.Unmarshal(res, &hexGas); err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimPrefix(hexGas, "0x"), 16, 64)
}

func (e *ethRPC) call(method string, params string) (json.RawMessage, error) {
	return e.callCtx(shutdownCtx, method, params)
}

// callCtx is call bounded by ctx: a call still waiting when ctx ends is
// abandoned (TICKSTALL-1: a block's proof fetch must not outlast the tick).
func (e *ethRPC) callCtx(ctx context.Context, method string, params string) (json.RawMessage, error) {
	body := fmt.Sprintf(`{"jsonrpc":"2.0","method":"%s","params":[%s],"id":1}`, method, params)
	var lastErr, capErr error
	first := int(e.start.Load())
	for k := range e.urls {
		i := (first + k) % len(e.urls)
		res, answered, err := e.callOne(ctx, e.urls[i], method, body)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if answered && method == "eth_getProof" && isProofCapabilityErr(err) {
			// I-5: the endpoint cannot serve this proof (its proof window or
			// state history is shorter than the block needs); another may.
			capErr = err
			if k+1 < len(e.urls) {
				slog.Warn("I-5: ETH RPC endpoint cannot serve this proof, trying the next", "endpoint", i, "method", method, "err", err)
			}
			continue
		}
		if answered {
			if i != first {
				e.start.Store(int64(i))
			}
			return res, err
		}
		lastErr = err
		if k+1 < len(e.urls) {
			slog.Warn("B14: ETH RPC endpoint did not answer, trying the next", "endpoint", i, "method", method, "err", err)
		}
	}
	// An endpoint that did not answer may serve the proof next time; only
	// when every endpoint answered "cannot" is that the answer (I-18).
	if lastErr != nil {
		return nil, lastErr
	}
	if capErr != nil {
		return nil, capErr
	}
	return nil, errors.New("no ETH RPC endpoint configured")
}

// rpcAnswerError is a JSON-RPC error an endpoint answered with: the chain's
// (or that endpoint's) answer, not an endpoint that failed to answer (B14).
type rpcAnswerError struct{ Message string }

func (e *rpcAnswerError) Error() string { return "rpc error: " + e.Message }

// proofCapabilityErrs are eth_getProof answers that say the endpoint keeps
// too little state for the block, not that the request is wrong (I-5:
// publicnode's proof window is under Sepolia's ~70-block finality lag).
var proofCapabilityErrs = []string{
	"maximum proof window", // publicnode, erigon-style: "distance to target block exceeds maximum proof window"
	"missing trie node",    // geth hash-scheme pruned state
	"historical state",     // geth path-scheme: "historical state ... is not available"
	"state is not available",
	"state not available",
	"state histories",
	"pruned",
}

// isProofCapabilityErr reports whether err is an endpoint's answer that it
// cannot serve the proof at that block (I-5).
func isProofCapabilityErr(err error) bool {
	var ae *rpcAnswerError
	if !errors.As(err, &ae) {
		return false
	}
	m := strings.ToLower(ae.Message)
	for _, p := range proofCapabilityErrs {
		if strings.Contains(m, p) {
			return true
		}
	}
	return false
}

// isThrottleAnswer reports whether a JSON-RPC error is the endpoint refusing
// for load (I-32, testnet 11-05: thirdweb answers HTTP 200 with code -32005
// "Rate limit exceeded"; EIP-1474's -32005 is "limit exceeded"; some providers
// put 429 in the JSON code). Not the chain's answer: the call never ran.
func isThrottleAnswer(code int, msg string) bool {
	if code == -32005 || code == 429 {
		return true
	}
	m := strings.ToLower(msg)
	return strings.Contains(m, "rate limit") || strings.Contains(m, "too many requests")
}

// isRPCAnswer reports whether err is an endpoint's answer (a JSON-RPC error
// or a null result), as opposed to no endpoint answering (transport, HTTP
// status, timeout): the latter may succeed on the next tick (I-18).
func isRPCAnswer(err error) bool {
	var ae *rpcAnswerError
	return errors.As(err, &ae) || (err != nil && strings.Contains(err.Error(), "null result from"))
}

// redactURL keeps only the scheme and host of the URL in an HTTP request
// error: hosted RPC URLs carry the provider's API key in the path or query,
// and the error reaches the logs and the /health report (S-1).
func redactURL(err error) error {
	var ue *neturl.Error
	if errors.As(err, &ue) {
		if p, perr := neturl.Parse(ue.URL); perr == nil && p.Host != "" {
			ue.URL = p.Scheme + "://" + p.Host
		} else {
			ue.URL = "(endpoint)"
		}
	}
	return err
}

// rpcHosts names the configured ETH RPC endpoints by host only: hosted RPC
// URLs usually carry the provider's API key in the path or query.
func rpcHosts(urls string) string {
	var hosts []string
	for _, u := range strings.Split(urls, ",") {
		if p, err := neturl.Parse(strings.TrimSpace(u)); err == nil && p.Host != "" {
			hosts = append(hosts, p.Host)
		} else if strings.TrimSpace(u) != "" {
			hosts = append(hosts, "(unparsed)")
		}
	}
	return strings.Join(hosts, ",")
}

// callOne sends body to url. answered is false when the endpoint gave no
// usable answer (the caller tries the next one).
func (e *ethRPC) callOne(ctx context.Context, url, method, body string) (res json.RawMessage, answered bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		return nil, false, redactURL(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, false, redactURL(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("rpc HTTP %d", resp.StatusCode)
	}
	// MED-57: bound the response body so a hostile RPC cannot OOM the bot.
	raw, err := readBodyCapped(resp.Body)
	if err != nil {
		return nil, false, fmt.Errorf("read rpc response: %w", err)
	}

	var result struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, false, fmt.Errorf("malformed rpc response: %w", err)
	}
	res, err = result.Result, nil
	if result.Error != nil {
		if isThrottleAnswer(result.Error.Code, result.Error.Message) {
			// I-32: a rate limit sent as a JSON-RPC error in a 200 is no
			// answer, like an HTTP 429: fail over, and retry later.
			return nil, false, fmt.Errorf("rpc rate limited (code %d): %s", result.Error.Code, result.Error.Message)
		}
		return nil, true, &rpcAnswerError{Message: result.Error.Message}
	}
	if result.Result == nil || string(result.Result) == "null" {
		return nil, true, fmt.Errorf("null result from %s", method)
	}
	return res, true, nil
}

func (e *ethRPC) getFinalizedBlock() (uint64, error) {
	data, err := callRetry(shutdownCtx, e, "eth_getBlockByNumber", `"finalized", false`) // P5
	if err != nil {
		return 0, err
	}
	var block struct {
		Number string `json:"number"`
	}
	json.Unmarshal(data, &block)
	return hexToUint64(block.Number), nil
}

func (e *ethRPC) getBlockWithTxs(height uint64) (json.RawMessage, error) {
	return callRetry(shutdownCtx, e, "eth_getBlockByNumber", fmt.Sprintf(`"0x%x", true`, height)) // P5
}

func (e *ethRPC) getReceipt(txHash string) (json.RawMessage, error) {
	return callRetry(shutdownCtx, e, "eth_getTransactionReceipt", fmt.Sprintf(`"%s"`, txHash)) // P5
}

// getTransactionByHash fetches the canonical transaction object for a hash.
// MED-50: used to cross-check that a receipt returned by "already mined"
// recovery actually corresponds to a transaction the RPC knows about, so a
// hostile RPC cannot fabricate a receipt for a hash we never broadcast.
func (e *ethRPC) getTransactionByHash(txHash string) (json.RawMessage, error) {
	return callRetry(shutdownCtx, e, "eth_getTransactionByHash", fmt.Sprintf(`"%s"`, txHash)) // P5
}

// broadcastTx sends a signed tx and returns its hash. NEW-BOT-2: the hash is
// computed here from the signed bytes (keccak256 of the raw, EIP-2718 typed,
// tx), as a sweep's is, not taken from the RPC's answer: a withdrawal's receipt
// is looked up by this hash, so a wrong one from a faulty or hostile endpoint
// would leave the bot never seeing its own withdrawal mine. A different answer
// is logged.
func (e *ethRPC) broadcastTx(signedTxHex string) (string, error) {
	raw, err := hex.DecodeString(strings.TrimPrefix(signedTxHex, "0x"))
	if err != nil {
		return "", fmt.Errorf("signed tx is not hex: %w", err)
	}
	data, err := e.call("eth_sendRawTransaction", fmt.Sprintf(`"0x%s"`, signedTxHex))
	if err != nil {
		return "", err
	}
	txHash := ethCrypto.Keccak256Hash(raw).Hex()
	var answered string
	if json.Unmarshal(data, &answered) != nil || !strings.EqualFold(answered, txHash) {
		slog.Warn("NEW-BOT-2: the RPC answered a different hash for the broadcast tx; using the tx's own", "answered", string(data), "hash", txHash)
	}
	return txHash, nil
}

// fetchContractPaused reports whether the contract refuses what a pause refuses: its
// "paused" state key is "1", or a theft was proven ("th", the contract's isPaused).
// MED-51 (F-M37-7): lets the tick loop detect a paused contract and back off
// instead of burning RC retrying calls that the contract will reject.
func fetchContractPaused(ctx context.Context, gql *vscGraphQL, contractID string) (bool, error) {
	state, err := gql.fetchContractState(ctx, contractID, []string{"paused", "th"})
	if err != nil {
		return false, err
	}
	return state["paused"] == "1" || state["th"] != "", nil
}

// ---------------------------------------------------------------------------
// VSC GraphQL client — queries contract state and submits L2 transactions.
// ---------------------------------------------------------------------------

type vscGraphQL struct {
	urls   []string
	client *http.Client
	// ranked is urls ordered by freshness (I-39, rankByHead); nil = urls.
	ranked   atomic.Pointer[[]string]
	rankMu   sync.Mutex
	rankedAt time.Time
}

// I-39 (devnet 11-05): a GraphQL endpoint cut off from its Magi peers kept
// answering from a frozen state, and the bot, which fails over only on an
// error, read it as truth: a deposit whose header the live chain stored 17 s
// into the cut was mapped 44 s after the heal. A cut-off node's last processed
// Hive block stops (TestC1104_StaleNodeHeadExperiment: frozen at 114 from 40 s
// into the cut while the others reached 158; caught up 20 s after the heal), so
// every gqlRankEvery the endpoints are ranked by it: one more than
// gqlStaleBlocks behind the best is walked last (still a last resort). One that
// does not answer the head query keeps its place; the walk's failover handles it.
const gqlStaleBlocks = 10 // Hive blocks, ~30 s

var gqlRankEvery = 30 * time.Second

// order is the endpoint walk order: ranked by freshness, or as configured.
func (g *vscGraphQL) order() []string {
	if p := g.ranked.Load(); p != nil {
		return *p
	}
	return g.urls
}

// rankByHead re-ranks the endpoints by their last processed Hive block, at most
// once per gqlRankEvery.
func (g *vscGraphQL) rankByHead(ctx context.Context) {
	if len(g.urls) < 2 {
		return
	}
	g.rankMu.Lock()
	if !g.rankedAt.IsZero() && time.Since(g.rankedAt) < gqlRankEvery {
		g.rankMu.Unlock()
		return
	}
	g.rankedAt = time.Now()
	g.rankMu.Unlock()
	heads := make([]uint64, len(g.urls))
	known := make([]bool, len(g.urls))
	var wg sync.WaitGroup
	for i, u := range g.urls {
		wg.Add(1)
		go func(i int, u string) {
			defer wg.Done()
			if h, err := g.headOf(ctx, u); err == nil {
				heads[i], known[i] = h, true
			}
		}(i, u)
	}
	wg.Wait()
	var best uint64
	for i := range heads {
		if known[i] && heads[i] > best {
			best = heads[i]
		}
	}
	var fresh, stale []string
	for i, u := range g.urls {
		if known[i] && heads[i]+gqlStaleBlocks < best {
			stale = append(stale, u)
			continue
		}
		fresh = append(fresh, u)
	}
	out := append(fresh, stale...)
	prev := g.order()
	g.ranked.Store(&out)
	if strings.Join(prev, ",") != strings.Join(out, ",") {
		if len(stale) > 0 {
			slog.Warn("I-39: a GraphQL endpoint is behind the others; it is read last until it catches up", "behind", stale, "best_block", best)
		} else {
			slog.Info("I-39: every GraphQL endpoint is current again", "best_block", best)
		}
	}
}

// headOf is an endpoint's last processed Hive block (localNodeInfo).
func (g *vscGraphQL) headOf(ctx context.Context, url string) (uint64, error) {
	body, _ := json.Marshal(map[string]any{"query": `{ localNodeInfo { last_processed_block } }`})
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	raw, err := g.doGQL(cctx, url, body)
	if err != nil {
		return 0, err
	}
	var out struct {
		Data struct {
			LocalNodeInfo *struct {
				LastProcessedBlock uint64 `json:"last_processed_block"`
			} `json:"localNodeInfo"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Data.LocalNodeInfo == nil {
		return 0, fmt.Errorf("no localNodeInfo from %s", url)
	}
	return out.Data.LocalNodeInfo.LastProcessedBlock, nil
}

func newVSCGraphQL(urls []string) *vscGraphQL {
	return &vscGraphQL{urls: urls, client: utils.NewHTTPClient(30 * time.Second)} // I-35
}

func (g *vscGraphQL) query(ctx context.Context, gqlQuery string, variables map[string]interface{}) (json.RawMessage, error) {
	body, _ := json.Marshal(map[string]interface{}{
		"query":     gqlQuery,
		"variables": variables,
	})

	var lastErr error
	urls := g.order() // I-39: freshest endpoints first
	for i, url := range urls {
		// MED-115 (m39 F-INJ-B3): rotating to a fallback endpoint after a primary
		// failure must NOT be silent. A transient 502 on URL[0] followed by a 200
		// from a less-trusted fallback previously looked identical to a clean
		// success — there was no signal the bot had degraded to a secondary
		// source (and may be acting on its possibly-staler data). We still fail
		// CLOSED on total exhaustion (return error below); here we make every
		// fall-through observable so a stuck-on-fallback condition is detectable.
		res, err := g.doGQL(ctx, url, body)
		if err != nil {
			lastErr = err
			if i < len(urls)-1 {
				slog.Warn("MED-115: GraphQL endpoint failed — rotating to next endpoint (degraded to fallback; data may be staler)",
					"failedURL", url, "err", err)
			}
			continue
		}

		var result struct {
			Data   json.RawMessage `json:"data"`
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}
		if err := json.Unmarshal(res, &result); err != nil {
			lastErr = fmt.Errorf("decode: %w", err)
			if i < len(urls)-1 {
				slog.Warn("MED-115: GraphQL endpoint returned undecodable body — rotating to next endpoint",
					"failedURL", url, "err", err)
			}
			continue
		}
		if len(result.Errors) > 0 {
			// A GraphQL-level error is an authoritative answer from the endpoint,
			// not a transport failure — do NOT silently rotate past it (that would
			// be the fail-open the audit flags). Fail closed.
			return nil, fmt.Errorf("graphql error: %s", result.Errors[0].Message)
		}
		return result.Data, nil
	}
	return nil, fmt.Errorf("all graphql endpoints failed: %w", lastErr)
}

// doGQL performs one POST to a single GraphQL endpoint with a per-URL deadline,
// reads the response under a size cap, and validates the HTTP status. It is the
// shared per-endpoint primitive for the URL-rotation loops.
//   - MED-116 (m39 F-INJ-B4): each attempt gets its own bounded sub-context
//     (gqlPerURLTimeout, further clamped by the parent ctx) so one slow-loris
//     endpoint cannot consume the whole client Timeout and serialize N URLs into
//     N*30s — a hung endpoint fails fast and the walk rotates on.
//   - MED-57 (EVM-B-M5): the body is read through readBodyCapped so a hostile
//     endpoint cannot OOM the bot with an unbounded response.
func (g *vscGraphQL) doGQL(ctx context.Context, url string, body []byte) (json.RawMessage, error) {
	reqCtx, cancel := context.WithTimeout(ctx, gqlPerURLTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := g.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	raw, err := readBodyCapped(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response from %s: %w", url, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}
	return raw, nil
}

// fetchContractState reads keys from the EVM mapping contract's state.
func (g *vscGraphQL) fetchContractState(ctx context.Context, contractID string, keys []string) (map[string]string, error) {
	return g.fetchContractStateEnc(ctx, contractID, keys, "raw")
}

// fetchContractStateHex reads binary state values (the verifier's b-, hr-):
// the node returns each hex-encoded; this decodes them. A raw read would carry
// non-UTF-8 bytes through JSON, which mangles them.
func (g *vscGraphQL) fetchContractStateHex(ctx context.Context, contractID string, keys []string) (map[string]string, error) {
	st, err := g.fetchContractStateEnc(ctx, contractID, keys, "hex")
	if err != nil {
		return nil, err
	}
	for k, v := range st {
		b, derr := hex.DecodeString(v)
		if derr != nil {
			return nil, fmt.Errorf("state %s is not hex: %w", k, derr)
		}
		st[k] = string(b)
	}
	return st, nil
}

// maxStateKeysPerQuery is the node's getStateByKeys limit (gql
// schema.resolvers.go: "number of state keys to query must be between 1 and
// 100").
const maxStateKeysPerQuery = 100

func (g *vscGraphQL) fetchContractStateEnc(ctx context.Context, contractID string, keys []string, encoding string) (map[string]string, error) {
	// PS-5 (BTC mapping-bot 4a158b42 parity): over the node's limit the whole
	// read failed, so with more than 100 header needs or parked deposit blocks
	// (after an outage) headersStored errored every tick: no header was
	// attested and nothing mapped, and the backlog only grew. Larger reads go
	// in pages.
	if len(keys) > maxStateKeysPerQuery {
		out := make(map[string]string, len(keys))
		for i := 0; i < len(keys); i += maxStateKeysPerQuery {
			page, err := g.fetchContractStateEnc(ctx, contractID, keys[i:min(i+maxStateKeysPerQuery, len(keys))], encoding)
			if err != nil {
				return nil, err
			}
			for k, v := range page {
				out[k] = v
			}
		}
		return out, nil
	}
	data, err := g.query(ctx,
		`query GetState($contractId: String!, $keys: [String!]!, $encoding: String) {
			getStateByKeys(contractId: $contractId, keys: $keys, encoding: $encoding)
		}`,
		map[string]interface{}{
			"contractId": contractID,
			"keys":       keys,
			"encoding":   encoding,
		},
	)
	if err != nil {
		return nil, err
	}

	var parsed struct {
		GetStateByKeys json.RawMessage `json:"getStateByKeys"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, fmt.Errorf("decode state: %w", err)
	}

	result := make(map[string]string)

	var obj map[string]string
	if json.Unmarshal(parsed.GetStateByKeys, &obj) == nil {
		return obj, nil
	}

	var arr []string
	if json.Unmarshal(parsed.GetStateByKeys, &arr) == nil {
		for i, v := range arr {
			if i < len(keys) {
				result[keys[i]] = v
			}
		}
		return result, nil
	}

	return result, nil
}

// fetchTransactionStatus returns an L2 transaction's status (UNCONFIRMED,
// INCLUDED, CONFIRMED, FAILED), as the BTC mapping bot reads it.
func (g *vscGraphQL) fetchTransactionStatus(ctx context.Context, txID string) (string, error) {
	data, err := g.query(ctx,
		`query FindTransaction($filterOptions: TransactionFilter) {
			findTransaction(filterOptions: $filterOptions) {
				status
			}
		}`,
		map[string]interface{}{"filterOptions": map[string]interface{}{"byId": txID}},
	)
	if err != nil {
		return "", err
	}
	var parsed struct {
		FindTransaction []struct {
			Status string `json:"status"`
		} `json:"findTransaction"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return "", fmt.Errorf("decode transaction: %w", err)
	}
	if len(parsed.FindTransaction) == 0 {
		return "", fmt.Errorf("transaction %s: %w", txID, errTxNotFound)
	}
	return parsed.FindTransaction[0].Status, nil
}

// fetchTransactionError returns the contract error a FAILED transaction ended
// with: its result in the contract output of the block that ran it ("" when
// none is recorded).
func (g *vscGraphQL) fetchTransactionError(ctx context.Context, txID string) (string, error) {
	results, err := g.fetchTransactionResults(ctx, txID)
	if err != nil {
		return "", err
	}
	for _, r := range results {
		if r.ErrMsg != "" {
			return r.ErrMsg, nil
		}
	}
	return "", nil
}

// txResult is a transaction's result in one contract's output of the block that
// ran it (modules/db/vsc/contracts ContractOutputResults).
type txResult struct {
	Contract string   `json:"-"`
	Ret      string   `json:"ret"`
	ErrMsg   string   `json:"errMsg"`
	Logs     []string `json:"logs"`
}

// fetchTransactionResult is the result in contract's output: for the contract a
// call named, its return value and logs. Zero when none is recorded.
func (g *vscGraphQL) fetchTransactionResult(ctx context.Context, txID, contract string) (txResult, error) {
	results, err := g.fetchTransactionResults(ctx, txID)
	if err != nil {
		return txResult{}, err
	}
	for _, r := range results {
		if r.Contract == contract {
			return r, nil
		}
	}
	return txResult{}, nil
}

// fetchTransactionResults reads the transaction's result in every contract
// output that holds one. A call that also touched another contract (the bridge
// reading its verifier) has one per contract, in no fixed order, and only the
// called contract's carries the return value (state-processing, ProcessTxBatch).
func (g *vscGraphQL) fetchTransactionResults(ctx context.Context, txID string) ([]txResult, error) {
	data, err := g.query(ctx,
		`query FindTransaction($filterOptions: TransactionFilter) {
			findTransaction(filterOptions: $filterOptions) {
				output { id }
			}
		}`,
		map[string]interface{}{"filterOptions": map[string]interface{}{"byId": txID}},
	)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		FindTransaction []struct {
			Output []struct {
				ID string `json:"id"`
			} `json:"output"`
		} `json:"findTransaction"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, fmt.Errorf("decode transaction: %w", err)
	}
	if len(parsed.FindTransaction) == 0 {
		return nil, fmt.Errorf("transaction %s: %w", txID, errTxNotFound)
	}
	var results []txResult
	for _, o := range parsed.FindTransaction[0].Output {
		raw, err := g.query(ctx, `query($c: String!) { getDagByCID(cidString: $c) }`, map[string]interface{}{"c": o.ID})
		if err != nil {
			return nil, err
		}
		var dag struct {
			GetDagByCID string `json:"getDagByCID"`
		}
		var out struct {
			ContractID string     `json:"contract_id"`
			Inputs     []string   `json:"inputs"`
			Results    []txResult `json:"results"`
		}
		if err := json.Unmarshal(raw, &dag); err != nil {
			return nil, fmt.Errorf("decode output %s: %w", o.ID, err)
		}
		if err := json.Unmarshal([]byte(dag.GetDagByCID), &out); err != nil {
			return nil, fmt.Errorf("decode output %s: %w", o.ID, err)
		}
		for i, in := range out.Inputs {
			if in == txID && i < len(out.Results) {
				r := out.Results[i]
				r.Contract = out.ContractID
				results = append(results, r)
			}
		}
	}
	return results, nil
}

// errAlreadyProcessed is the bridge's refusal of a deposit it has credited
// (account-mapping ErrAlreadyObserved).
const errAlreadyProcessed = "deposit already processed"

// errContractPaused is the bridge's refusal of any paused-gated call
// (account-mapping AssertNotPaused).
const errContractPaused = "contract is paused"

// errTokenNotRegistered: the bridge's text for a deposit of a token it has not
// registered (account-mapping proof.go ErrInvalidToken).
const errTokenNotRegistered = "token not registered"

// errReportedVault: the bridge's text for a deposit at a reported vault, mined after it was
// replaced (account-mapping deposit_targets.go errReportedVault).
const errReportedVault = "this vault was robbed and is replaced"

// errTxNotFound: the node holds no transaction with that id. Right after a
// submission that can be gossip; much later the transaction is gone (the pool
// deletes one that loses its nonce to another).
var errTxNotFound = errors.New("transaction not found")

// fetchTopPendingNonce returns the highest nonce among the account's own
// transactions still waiting in the node's pool (found=false: none).
func (g *vscGraphQL) fetchTopPendingNonce(ctx context.Context, account string) (top uint64, found bool, err error) {
	data, err := g.query(ctx,
		`query PendingTxs($filterOptions: TransactionFilter) {
			findTransaction(filterOptions: $filterOptions) {
				nonce
				required_auths
			}
		}`,
		map[string]interface{}{"filterOptions": map[string]interface{}{"byAccount": account, "byStatus": "UNCONFIRMED", "limit": 100}},
	)
	if err != nil {
		return 0, false, err
	}
	var parsed struct {
		FindTransaction []struct {
			Nonce         uint64   `json:"nonce"`
			RequiredAuths []string `json:"required_auths"`
		} `json:"findTransaction"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return 0, false, fmt.Errorf("decode pending transactions: %w", err)
	}
	for _, tx := range parsed.FindTransaction {
		// byAccount also matches transactions that only pay the account.
		if len(tx.RequiredAuths) != 1 || tx.RequiredAuths[0] != account {
			continue
		}
		if !found || tx.Nonce > top {
			top, found = tx.Nonce, true
		}
	}
	return top, found, nil
}

// fetchTssSignatures queries getTssRequests for completed signatures.
func (g *vscGraphQL) fetchTssSignatures(ctx context.Context, keyID string, msgHexList []string) (map[string]TssSignature, error) {
	data, err := g.query(ctx,
		`query GetTssRequests($keyId: String!, $msgHex: [String!]!) {
			getTssRequests(keyId: $keyId, msgHex: $msgHex) {
				msg
				sig
				status
			}
		}`,
		map[string]interface{}{
			"keyId":  keyID,
			"msgHex": msgHexList,
		},
	)
	if err != nil {
		return nil, err
	}

	var parsed struct {
		GetTssRequests []struct {
			Msg    string `json:"msg"`
			Sig    string `json:"sig"`
			Status string `json:"status"`
		} `json:"getTssRequests"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return nil, fmt.Errorf("decode tss: %w", err)
	}

	out := make(map[string]TssSignature)
	for _, r := range parsed.GetTssRequests {
		if r.Status != "complete" {
			continue
		}
		sigBytes, err := hex.DecodeString(r.Sig)
		if err != nil {
			slog.Warn("invalid signature hex from TSS", "msg", r.Msg, "err", err)
			continue
		}
		out[r.Msg] = TssSignature{Bytes: sigBytes}
	}
	return out, nil
}

type TssSignature struct {
	Bytes []byte
}

// FetchAccountNonce queries the VSC node for the next unused nonce of a given
// account (did:pkh:eip155:1:0x...). Used as the nonce header on L2 txs.
func (g *vscGraphQL) FetchAccountNonce(ctx context.Context, account string) (uint64, error) {
	reqBody, _ := json.Marshal(map[string]any{
		"query":     `query($a: String!){ getAccountNonce(account: $a){ nonce } }`,
		"variables": map[string]any{"a": account},
	})

	var lastErr error
	urls := g.order() // I-39: freshest endpoints first
	for i, url := range urls {
		// MED-57 + MED-116: capped read + per-URL deadline via doGQL.
		raw, err := g.doGQL(ctx, url, reqBody)
		if err != nil {
			lastErr = err
			if i < len(urls)-1 {
				slog.Warn("MED-115: nonce endpoint failed — rotating to next endpoint",
					"failedURL", url, "err", err)
			}
			continue
		}

		var result struct {
			Data struct {
				GetAccountNonce struct {
					Nonce uint64 `json:"nonce"`
				} `json:"getAccountNonce"`
			} `json:"data"`
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			lastErr = fmt.Errorf("decode nonce: %w", err)
			if i < len(urls)-1 {
				slog.Warn("MED-115: nonce endpoint returned undecodable body — rotating to next endpoint",
					"failedURL", url, "err", err)
			}
			continue
		}
		if len(result.Errors) > 0 {
			return 0, fmt.Errorf("graphql error: %s", result.Errors[0].Message)
		}
		return result.Data.GetAccountNonce.Nonce, nil
	}
	return 0, fmt.Errorf("all graphql endpoints failed (FetchAccountNonce): %w", lastErr)
}

// SubmitTransactionV1 submits a signed VSC L2 transaction via the node's
// submitTransactionV1 mutation and returns the resulting CID tx ID.
func (g *vscGraphQL) SubmitTransactionV1(ctx context.Context, txB64, sigB64 string) (string, error) {
	reqBody, _ := json.Marshal(map[string]any{
		"query":     `query($tx: String!, $sig: String!){ submitTransactionV1(tx: $tx, sig: $sig){ id } }`,
		"variables": map[string]any{"tx": txB64, "sig": sigB64},
	})

	var lastErr error
	urls := g.order() // I-39: freshest endpoints first
	for i, url := range urls {
		// MED-57 + MED-116: capped read + per-URL deadline via doGQL. Rotation
		// semantics are unchanged from the original loop; L2 nonce-reuse / double-
		// submit safety on this broadcast path is enforced upstream in
		// callContractL2/callWithRetry (errNonceConsumed, context-done abort).
		raw, err := g.doGQL(ctx, url, reqBody)
		if err != nil {
			lastErr = err
			if i < len(urls)-1 {
				slog.Warn("MED-115: submit endpoint failed — rotating to next endpoint",
					"failedURL", url, "err", err)
			}
			continue
		}

		var result struct {
			Data struct {
				SubmitTransactionV1 struct {
					ID *string `json:"id"`
				} `json:"submitTransactionV1"`
			} `json:"data"`
			Errors []struct {
				Message string `json:"message"`
			} `json:"errors"`
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			lastErr = fmt.Errorf("decode submit: %w", err)
			if i < len(urls)-1 {
				slog.Warn("MED-115: submit endpoint returned undecodable body — rotating to next endpoint",
					"failedURL", url, "err", err)
			}
			continue
		}
		if len(result.Errors) > 0 {
			return "", fmt.Errorf("graphql error: %s", result.Errors[0].Message)
		}
		if result.Data.SubmitTransactionV1.ID == nil {
			return "", fmt.Errorf("submitTransactionV1 returned nil id")
		}
		return *result.Data.SubmitTransactionV1.ID, nil
	}
	return "", fmt.Errorf("all graphql endpoints failed (SubmitTransactionV1): %w", lastErr)
}

// ---------------------------------------------------------------------------
// L2 contract call — mirrors mapper.Bot.callContractL2
// ---------------------------------------------------------------------------

// errPayloadTooLarge: callContractL2 refused a payload over the node's
// contract-payload cap before submitting it.
var errPayloadTooLarge = errors.New("contract call payload over the node's cap")

// callContractL2 submits a vsc.call contract invocation through the VSC L2
// transaction pool using the bot's did:pkh:eip155 identity.
func (s *l2Submitter) callContractL2(
	ctx context.Context,
	contractID string,
	action string,
	payload json.RawMessage,
	rcOverride uint64,
) (string, error) {
	// EVM-T1: every node fails a contract call whose payload is over
	// MAX_CONTRACT_PAYLOAD_SIZE (state-processing, checked before execution),
	// which is below the pool's MAX_TX_SIZE checked further down. Refuse it here
	// and log it, rather than submit a call that cannot succeed.
	if n := nodePayloadSize(payload); n > params.MAX_CONTRACT_PAYLOAD_SIZE {
		slog.Error("contract call payload exceeds the node's payload cap",
			"action", action,
			"payload_size", n,
			"limit", params.MAX_CONTRACT_PAYLOAD_SIZE,
		)
		return "", fmt.Errorf("%w: %s payload is %d bytes as the node counts it (limit %d)", errPayloadTooLarge, action, n, params.MAX_CONTRACT_PAYLOAD_SIZE)
	}

	// Serialize concurrent L2 submissions for nonce ordering.
	s.mu.Lock()
	defer s.mu.Unlock()

	did := s.did

	nonce, err := s.nextNonce(ctx, did.String())
	if err != nil {
		return "", fmt.Errorf("fetch L2 nonce: %w", err)
	}

	rcLimit := s.cfg.RcLimit
	// MED-99 (M33-M6): allow per-call RcLimit escalation so a large-instruction
	// (gas-bomb) deposit that exceeds the default RC budget can be recovered by
	// retrying with a higher limit instead of being permanently dead-lettered.
	if rcOverride > 0 {
		rcLimit = rcOverride
	} else {
		// P6 (BTC bot parity, mapper/call_contract_l2.go sizeCallByDryRun): a
		// call with no explicit limit is sized from its dry run.
		sized, serr := s.sizeCallByDryRun(ctx, contractID, action, string(payload), rcLimit)
		if serr != nil {
			return "", serr
		}
		rcLimit = sized
	}
	call := &transactionpool.VscContractCall{
		ContractId: contractID,
		Action:     action,
		Payload:    string(payload),
		RcLimit:    rcLimit,
		Intents:    []contracts.Intent{},
		Caller:     did.String(),
		NetId:      s.cfg.NetID,
	}
	op, err := call.SerializeVSC()
	if err != nil {
		return "", fmt.Errorf("serialize L2 op: %w", err)
	}

	vscTx := transactionpool.VSCTransaction{
		Ops:     []transactionpool.VSCTransactionOp{op},
		Nonce:   nonce,
		NetId:   s.cfg.NetID,
		RcLimit: rcLimit,
	}

	crafter := transactionpool.TransactionCrafter{
		Identity: dids.NewEthProvider(s.ethKey),
		Did:      did,
	}
	sTx, err := crafter.SignFinal(vscTx)
	if err != nil {
		return "", fmt.Errorf("sign L2 tx: %w", err)
	}

	if len(sTx.Tx) > transactionpool.MAX_TX_SIZE {
		slog.Error("L2 transaction exceeds maximum size",
			"action", action,
			"cbor_size", len(sTx.Tx),
			"limit", transactionpool.MAX_TX_SIZE,
		)
		return "", fmt.Errorf("L2 tx too large: %d bytes (limit %d)", len(sTx.Tx), transactionpool.MAX_TX_SIZE)
	}

	txID, err := s.gql.SubmitTransactionV1(
		ctx,
		base64.URLEncoding.EncodeToString(sTx.Tx),
		base64.URLEncoding.EncodeToString(sTx.Sig),
	)
	if err != nil && isNonceTooFastErr(err) {
		// B-R1b: the node caps an account at 100 pending nonces above its
		// account nonce; reaching it means the earlier ones are not landing.
		// Continue from the account nonce at once.
		slog.Warn("B-R1b: the node refuses nonces this far ahead; continuing from the account nonce",
			"action", action, "nonce", nonce, "err", err)
		s.haveNext, s.holeSince = false, time.Time{}
		return "", fmt.Errorf("broadcast L2 tx: %w", err)
	}
	if err != nil && isMissingPrevNonceErr(err) {
		// B-R1: the node does not hold the bot's previous transaction. Give
		// gossip nonceHoleGrace to bring it; past that, refill from the
		// account nonce.
		if s.holeSince.IsZero() {
			s.holeSince = time.Now()
		} else if time.Since(s.holeSince) > nonceHoleGrace {
			slog.Warn("B-R1: the node still lacks the bot's previous L2 transaction; continuing from the account nonce",
				"action", action, "nonce", nonce, "since", s.holeSince)
			s.haveNext, s.holeSince = false, time.Time{}
		}
		return "", fmt.Errorf("broadcast L2 tx: %w", err)
	}
	if err != nil {
		// MED-98 (M33-M4): the bot uses a single freshly-fetched L2 account
		// nonce per submission. If a prior attempt actually landed (but the bot
		// observed an error), this attempt reuses a now-consumed nonce and the
		// node rejects it as "nonce too low" / "already known" / "duplicate".
		// Re-fetching the same stale nonce and retrying forever would stall ALL
		// subsequent submissions. Treat an already-consumed-nonce rejection as
		// terminal-progress (errNonceConsumed) so the retry layer stops cleanly
		// instead of wedging — the next tick re-derives a fresh nonce.
		if isNonceConsumedErr(err) {
			// B-R7: the transaction that holds the nonce is most likely this
			// one (an earlier attempt that reached the node): its id is the
			// CID of these bytes, so the caller can still follow its result.
			id := localTxID(sTx.Tx)
			slog.Warn("MED-98: L2 nonce already consumed (prior submission likely landed) — not stalling on a stale-nonce retry",
				"action", action, "nonce", nonce, "id", id, "err", err)
			return id, fmt.Errorf("%w: %v", errNonceConsumed, err)
		}
		return "", fmt.Errorf("broadcast L2 tx: %w", err)
	}
	s.next, s.haveNext, s.holeSince = nonce+1, true, time.Time{}
	if s.held == nil {
		s.held = map[uint64]heldL2Tx{}
	}
	s.held[nonce] = heldL2Tx{tx: base64.URLEncoding.EncodeToString(sTx.Tx), sig: base64.URLEncoding.EncodeToString(sTx.Sig)}

	slog.Info("L2 tx broadcast",
		"id", txID,
		"action", action,
		"nonce", nonce,
		"cbor_size", len(sTx.Tx),
		"did", did.String(),
		"rcLimit", rcLimit,
	)
	return txID, nil
}

// callWithRetry submits an L2 contract call with retry logic.
// Retries up to maxAttempts times on broadcast failure with exponential backoff.
func (s *l2Submitter) callWithRetry(
	ctx context.Context,
	contractID string,
	action string,
	payload json.RawMessage,
	maxAttempts int,
) (string, error) {
	var lastErr error
	var rcOverride uint64 // 0 = use configured default
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		txID, err := s.callContractL2(ctx, contractID, action, payload, rcOverride)
		if err == nil {
			return txID, nil
		}
		// MED-98 (M33-M4): if the prior submission already consumed the nonce
		// (it landed), do NOT keep retrying at a stale nonce — that would stall
		// every later submission. Stop cleanly; the next tick re-derives a fresh
		// nonce and the contract dedupes the already-landed action.
		if errors.Is(err, errNonceConsumed) {
			slog.Info("L2 submission nonce already consumed — prior attempt landed; not retrying",
				"action", action, "id", txID)
			return txID, nil
		}
		// B-R1b: the bot is waiting for the chain to take its pending calls;
		// retrying inside this tick cannot change that.
		if errors.Is(err, errL2PipelineFull) {
			return "", err
		}
		// BOT-RC-EXHAUST-1: a map over the dry-run cap is not sent; trying again
		// in this tick gives the same dry run.
		if errors.Is(err, errMapOverDryRunCap) || errors.Is(err, errMapNotSwept) || errors.Is(err, errMapProcessed) {
			return "", err
		}
		lastErr = err
		slog.Warn("L2 submission failed",
			"action", action,
			"attempt", attempt,
			"maxAttempts", maxAttempts,
			"err", err,
		)
		// MED-49 (F-M22-MED-5): if the surrounding context has been cancelled or
		// has timed out, the previous SubmitTransactionV1 may have reached the
		// node even though we observed an error. Retrying would re-fetch a fresh
		// nonce and re-submit the SAME action, double-spending RC (and, for
		// withdrawals, risking a second L1 broadcast). Stop retrying on an
		// ambiguous context-done outcome rather than risk a double-submit.
		if ctx.Err() != nil {
			return "", fmt.Errorf("L2 submission aborted (context done; prior attempt outcome ambiguous, not retrying to avoid double-submit): %w", lastErr)
		}
		// MED-99 (M33-M6) + MED-96 (M33-H1): on an RC-exhaustion error (a
		// gas-bomb payload) OR an RC-contention rejection (a competing bot
		// outbidding the honest bot on L2 mempool RC), escalate the RcLimit for
		// the next attempt (bounded). This lets a gas-bomb-sized payload be
		// recovered and lets the honest bot out-bid contention rather than be
		// censored. Full anti-censorship is a protocol-level priority concern
		// (structural) — this is the bot-local mitigation.
		// I-44 (testnet 11-05 14:50): "not enough RCS available: A < B" says the
		// account holds less RC than the limit; a higher limit can only be refused
		// the same way. The escalation is for a payload that needs more than its limit.
		// EVM-RC-ESCALATE-LOOSE-1 / H32 (rows 93, 111): this used to match any
		// error containing "rc" and one of exceed / limit / insufficient / ...,
		// or mempool / too many / priority ("source", "force", an RPC 429 all
		// qualified), and to quadruple the limit each time up to 2^22. A call
		// that then runs out is charged its full rc_limit, so a stray match
		// could cost the bot millions of RC. The node has exactly one
		// submission refusal a higher limit fixes, and it names the amount:
		// "rc_limit insufficient for declared ops: <limit> < <needed>"
		// (transaction-pool.go). The next attempt declares that need plus a
		// quarter; the node has no RC-priority mempool, so nothing else
		// escalates.
		if need, ok := rcLimitNeeded(err); ok {
			next := need + need/4
			const maxRcEscalation = 1 << 22 // hard ceiling so escalation is bounded
			if next > maxRcEscalation {
				next = maxRcEscalation
			}
			if next > rcOverride {
				rcOverride = next
			}
			slog.Warn("rc_limit below what the node requires for the declared ops — raising it for the next attempt",
				"action", action, "needed", need, "newRcLimit", rcOverride)
		}
		if attempt < maxAttempts {
			backoff := time.Duration(attempt) * 2 * time.Second
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
	}
	return "", fmt.Errorf("all %d L2 submission attempts failed: %w", maxAttempts, lastErr)
}

// errNonceConsumed is a sentinel: the L2 account nonce used for a submission was
// already consumed by a prior attempt that actually landed. MED-98 — callers
// must treat this as terminal-progress, NOT a retryable failure.
var errNonceConsumed = errors.New("l2 nonce already consumed")

// nextNonce picks the nonce for the next submission (caller holds s.mu): the
// account nonce, or the one after the bot's last accepted submission while
// that is higher. At start it reads the bot's own transactions still in the
// pool, so a restart does not reuse the nonce of a call made before it.
func (s *l2Submitter) nextNonce(ctx context.Context, account string) (uint64, error) {
	confirmed, err := s.gql.FetchAccountNonce(ctx, account)
	if err != nil {
		return 0, err
	}
	if !s.seeded {
		top, found, err := s.gql.fetchTopPendingNonce(ctx, account)
		if err != nil {
			return 0, fmt.Errorf("read pending L2 transactions: %w", err)
		}
		s.seeded = true
		if found && top+1 > confirmed {
			s.next, s.haveNext = top+1, true
		}
	}
	now := s.clock()
	if s.confirmedSince.IsZero() || confirmed != s.lastConfirmed {
		s.lastConfirmed, s.confirmedSince = confirmed, now
	}
	if s.haveNext && s.next > confirmed {
		if now.Sub(s.confirmedSince) > nonceStallGrace {
			// B-R1b: the chain has not taken the bot's next transaction for
			// nonceStallGrace. Continue from the account nonce (the BTC bot's
			// rule): the call goes out again at the stuck nonce and reaches the
			// nodes that lack the earlier one; the pool keeps one per nonce.
			slog.Warn("B-R1b: the account nonce has not moved; continuing from it",
				"confirmed", confirmed, "next", s.next, "since", s.confirmedSince)
			s.haveNext = false
			s.confirmedSince = now
			return confirmed, nil
		}
		if s.next-confirmed >= maxPendingL2 {
			return 0, fmt.Errorf("%w (%d above account nonce %d)", errL2PipelineFull, s.next-confirmed, confirmed)
		}
		return s.next, nil
	}
	// I-19 (testnet 11-04): nothing of the bot's is above the account nonce,
	// so nothing can be stuck: the stall clock starts now, with the call that
	// takes this nonce. Counted from the last account-nonce change instead,
	// any quiet period over nonceStallGrace (idle, or RC refusals) made the
	// next call after this one look stalled and go out again at this nonce:
	// two calls on one nonce, the pool keeps one, the other is lost while the
	// bot logs both as sent (attestHeaders@76 07:18, @192 12:10).
	s.confirmedSince = now
	return confirmed, nil
}

// rebroadcastStalled is I-8 (TX-GOSSIP-STALL live on testnet 11-04 03:54,
// nonces 29-35 stuck 30+ min): the node the bot submitted to kept its
// transactions and never gossiped them, so no block took them, and B-R1b
// resends only when the bot makes a new call, which a bot whose work waits on
// the stuck transactions never does. Run every tick: when the account nonce
// has not moved for stallRebroadcastAfter with the bot's transactions above
// it, the same signed bytes go to every endpoint (each node that lacked them
// ingests and gossips them; the ones that have them return the same id), at
// most every stallRebroadcastEvery. No nonce is reused and nothing new is
// signed. The clock starts when the bot has something above the account nonce
// (an idle stretch is not a stall, I-19).
func (s *l2Submitter) rebroadcastStalled(ctx context.Context) {
	s.mu.Lock()
	idle := len(s.held) == 0
	s.mu.Unlock()
	if idle {
		return
	}
	confirmed, err := s.gql.FetchAccountNonce(ctx, s.did.String())
	if err != nil {
		return
	}
	now := s.clock()
	s.mu.Lock()
	for n := range s.held {
		if n < confirmed {
			delete(s.held, n)
		}
	}
	if len(s.held) == 0 {
		s.rbSince = time.Time{}
		s.mu.Unlock()
		return
	}
	if s.rbSince.IsZero() || confirmed != s.rbConfirmed {
		s.rbConfirmed, s.rbSince = confirmed, now
	}
	if now.Sub(s.rbSince) < stallRebroadcastAfter || now.Sub(s.rbAt) < stallRebroadcastEvery {
		s.mu.Unlock()
		return
	}
	s.rbAt = now
	nonces := make([]uint64, 0, len(s.held))
	for n := range s.held {
		nonces = append(nonces, n)
	}
	sort.Slice(nonces, func(i, j int) bool { return nonces[i] < nonces[j] })
	txs := make([]heldL2Tx, len(nonces))
	for i, n := range nonces {
		txs[i] = s.held[n]
	}
	since := s.rbSince
	s.mu.Unlock()
	slog.Warn("I-8: the account nonce has not moved with the bot's calls pending; re-broadcasting them to every endpoint",
		"confirmed", confirmed, "pending", len(txs), "from", nonces[0], "since", since)
	for _, tx := range txs {
		s.gql.submitEverywhere(ctx, tx.tx, tx.sig)
	}
}

// submitEverywhere posts one signed L2 transaction to every endpoint (I-8).
// An endpoint's answer is not needed: the bot follows the transaction by its
// account nonce.
func (g *vscGraphQL) submitEverywhere(ctx context.Context, txB64, sigB64 string) {
	reqBody, _ := json.Marshal(map[string]any{
		"query":     `query($tx: String!, $sig: String!){ submitTransactionV1(tx: $tx, sig: $sig){ id } }`,
		"variables": map[string]any{"tx": txB64, "sig": sigB64},
	})
	for _, url := range g.urls {
		if _, err := g.doGQL(ctx, url, reqBody); err != nil {
			slog.Debug("I-8: re-broadcast to an endpoint failed", "err", err)
		}
	}
}

// localTxID is the id the node gives a submitted transaction: the CID
// (dag-cbor, sha2-256) of its bytes, signature excluded
// (transactionpool.IngestTx).
func localTxID(tx []byte) string {
	c, err := cid.Prefix{Version: 1, Codec: uint64(multicodec.DagCbor), MhType: uint64(multihash.SHA2_256), MhLength: -1}.Sum(tx)
	if err != nil {
		return ""
	}
	return c.String()
}

// sizeCallByDryRun raises the rc_limit of a call that carries no explicit
// one (map, drainWithdrawalQueue, ...) to what its dry run shows it needs, as
// the BTC mapping bot does for every non-vault call (BOT-CONF-RC: on testnet a
// confirmSpend that needed 16,752 RC failed on chain under the flat 10,000 and
// drained the bot's RC; a map that fails on chain is final). Twice the dry run's
// rc_used; a dry run that hit its own cap is sized from the RC the bot holds,
// at most vaultOpRcLimit. Never lowers the configured limit; an unavailable or
// refused dry run leaves it unchanged, and the node stays the judge of the call.
//
// A map is the exception to "sized from the RC the bot holds": what a map costs
// is the depositor's choice (its instruction), a call that uses up its limit is
// charged all of it, and real maps cost a few thousand RC. One whose dry run
// hits the cap (simulateRcCap) is not sent at all: errMapOverDryRunCap, and the
// deposit goes to the operator at no cost (BOT-RC-EXHAUST-1).
func (s *l2Submitter) sizeCallByDryRun(ctx context.Context, contractID, action, payload string, configured uint64) (uint64, error) {
	sim, err := s.gql.simulateContractCall(ctx, s.did.String(), contractID, action, payload)
	if err != nil {
		return configured, nil
	}
	if !sim.Success {
		if action == "map" && strings.Contains(sim.ErrMsg, errNotSwept) {
			return 0, errMapNotSwept
		}
		if action == "map" && strings.Contains(sim.ErrMsg, errAlreadyProcessed) {
			return 0, errMapProcessed
		}
		if sim.Err == "gas_limit_hit" {
			if action == "map" {
				return 0, errMapOverDryRunCap
			}
			available, known, rerr := s.gql.fetchAccountRC(ctx, s.did.String())
			switch {
			case rerr != nil || !known:
				return max(configured, vaultOpRcLimit), nil
			case available > int64(simulateRcCap):
				return max(configured, min(uint64(available), vaultOpRcLimit)), nil
			}
		}
		return configured, nil
	}
	if need := uint64(sim.RcUsed) * 2; need > configured {
		return need, nil
	}
	return configured, nil
}

// errMapOverDryRunCap: a map's dry run used up the dry-run cap, so the map
// needs more RC than the bot will declare for a depositor-priced call.
var errMapOverDryRunCap = errors.New("the map's dry run hit the RC cap")

// isNonceTooFastErr: the pool refused a nonce more than 100 above the
// account nonce (transaction-pool.go "nonce incrementing too fast").
func isNonceTooFastErr(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "nonce incrementing too fast")
}

// isMissingPrevNonceErr: the pool refused a nonce above the account nonce
// because it holds no transaction at the nonce before it.
func isMissingPrevNonceErr(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "missing previous nonce")
}

// isNonceConsumedErr reports whether an L2 submission error indicates the nonce
// was already used (the prior attempt landed). MED-98.
func isNonceConsumedErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "nonce too low") ||
		strings.Contains(msg, "nonce already") ||
		strings.Contains(msg, "already known") ||
		strings.Contains(msg, "duplicate") ||
		strings.Contains(msg, "already in pool") ||
		strings.Contains(msg, "already exists")
}

// isRcBalanceShortErr: the node refused a call because the account holds less
// RC than the call's limit (transaction-pool.go "not enough RCS available").
func isRcBalanceShortErr(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "not enough rcs available")
}

// rcLimitNeeded parses the node's one rc_limit refusal that a higher limit
// fixes: "rc_limit insufficient for declared ops: <limit> < <needed>"
// (modules/transaction-pool). ok=false for every other error.
func rcLimitNeeded(err error) (uint64, bool) {
	if err == nil {
		return 0, false
	}
	const marker = "rc_limit insufficient for declared ops: "
	msg := err.Error()
	i := strings.Index(msg, marker)
	if i < 0 {
		return 0, false
	}
	var have, need uint64
	if _, serr := fmt.Sscanf(msg[i+len(marker):], "%d < %d", &have, &need); serr != nil || need == 0 {
		return 0, false
	}
	return need, true
}

// ---------------------------------------------------------------------------
// Deposit scanning
// ---------------------------------------------------------------------------

// TransferEventSig is keccak256("Transfer(address,address,uint256)")
const TransferEventSig = "ddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"

type detectedDeposit struct {
	BlockHeight  uint64
	TxIndex      int
	LogIndex     int // -1 for native ETH
	TxHash       string
	DepositType  string // "eth", "erc20" or "contract"
	TokenAddress string // the token (erc20, or a MagiDeposit token deposit)
	// Amount deposited (wei or token units; nil in a checkpoint from before
	// DUST-1), checked against the bridge's minimum deposit.
	Amount *big.Int `json:",omitempty"`
	// Vault is the vault generation's address the deposit paid, lower case
	// (empty in a checkpoint from before I-26): retireVault waits while a
	// deposit to an Inactive generation is unmapped.
	Vault string `json:",omitempty"`
	// Held: the bridge has booked it and holds it (late_deposits.go), so a
	// minimum raised since then does not drop it.
	Held bool `json:",omitempty"`
}

type blockScanResult struct {
	Deposits []detectedDeposit
	BlockRaw json.RawMessage // full block JSON for proof construction
	VaultTxs []minedVaultTx  // every transaction a vault sent in the block (SUBST-PROVE-1)
}

// SUBST-PROVE-1 (rows 4 and 54: EVM-THEFT-FEE-SUBSTITUTION-BLIND-1,
// EVM-THEFT-NONCE-SUBSTITUTION-1): confirmSpend proves whichever transaction
// mined at a withdrawal's nonce, and the bridge settles it if it is a version
// the bridge signed or sets the theft halt if it is not (another content, or
// gas terms above every signed version). The bot only ever proved the hashes
// it broadcast itself, so a copy the vault key holder re-signed (same nonce,
// another tip or content) was never proven: the bridge never saw it, the head
// withdrawal stayed open for good (holding every later one) and no halt was
// set; the count-based reportUnauthorizedSpend cannot see it (the nonce count
// matches). Devnet 12-07: a 1 ETH fee burned that way, th unset after 6 min.
// THORChain's Ethereum scanner reports every transaction a vault sends
// (getTxInFromTransaction, isFromVault) and the chain judges it against the
// scheduled outbound; this is that: the block scan, which already reads every
// transaction of every block, notes each one sent by a vault, and the
// withdrawal at that nonce adopts it when it is not one of the bot's own.
type minedVaultTx struct {
	Vault  string `json:"v"`
	Nonce  uint64 `json:"n"`
	Hash   string `json:"h"`
	Proved bool   `json:"p,omitempty"` // proven once without settling the nonce: not proven again
}

func vaultTxKey(vault string, nonce uint64) string {
	return strings.ToLower(vault) + "|" + strconv.FormatUint(nonce, 10)
}

// noteVaultTxsLocked records the scan's vault transactions; cp.mu is held.
// A known one keeps its record (and its Proved mark).
func (cp *Checkpoint) noteVaultTxsLocked(txs []minedVaultTx) {
	for _, tx := range txs {
		if cp.VaultTxs == nil {
			cp.VaultTxs = map[string]minedVaultTx{}
		}
		k := vaultTxKey(tx.Vault, tx.Nonce)
		if _, ok := cp.VaultTxs[k]; !ok {
			cp.VaultTxs[k] = tx
		}
	}
}

// minedVaultTxAt is the transaction vault sent at nonce, if the scan saw one
// that was not proven already.
func (cp *Checkpoint) minedVaultTxAt(vault string, nonce uint64) (string, bool) {
	cp.mu.Lock()
	defer cp.mu.Unlock()
	tx, ok := cp.VaultTxs[vaultTxKey(vault, nonce)]
	if !ok || tx.Proved || tx.Hash == "" {
		return "", false
	}
	return tx.Hash, true
}

// sentHash reports whether h is one of the broadcasts at stx's nonce.
func sentHash(stx SentTx, h string) bool {
	for _, x := range append([]string{stx.TxHash}, stx.PrevTxHashes...) {
		if strings.EqualFold(x, h) {
			return true
		}
	}
	return false
}

// blockScanEntry pairs a scanBlock result with its error for the parallel
// prefetch path (MED-47). A nil err means the result is usable.
type blockScanEntry struct {
	result *blockScanResult
	err    error
}

// scanBlocksParallel prefetches scanBlock results for the inclusive block range
// [from, to] concurrently using a bounded worker pool, and returns them keyed by
// block height. MED-47 (EVM-B-M7): scanBlock is read-only on the RPC and
// independent per block, so the heavy serial RPC latency can be parallelized.
// The CALLER still consumes results in strict ascending block order and stops at
// the first error/gap, preserving the original checkpoint-advancement semantics
// (advance only through the highest contiguous successfully-scanned block).
func scanBlocksParallel(ctx context.Context, rpc *ethRPC, from, to uint64, cfg EVMBotConfig) map[uint64]blockScanEntry {
	if to < from {
		return make(map[uint64]blockScanEntry)
	}
	heights := make([]uint64, 0, to-from+1)
	for h := from; h <= to; h++ {
		heights = append(heights, h)
	}
	return scanHeightsParallel(ctx, rpc, heights, cfg, maxScanWorkers)
}

// maxScanWorkers bounds the prefetch's concurrency so a wide window cannot
// open thousands of sockets.
const maxScanWorkers = 8

// scanHeightsParallel is scanBlocksParallel for a list of heights, fed to the
// workers in the order given (EVM-CATCHUP-1: only the blocks not already
// fetched on an earlier tick).
func scanHeightsParallel(ctx context.Context, rpc *ethRPC, list []uint64, cfg EVMBotConfig, workers int) map[uint64]blockScanEntry {
	out := make(map[uint64]blockScanEntry)
	if len(list) == 0 {
		return out
	}

	if workers < 1 || workers > maxScanWorkers {
		workers = maxScanWorkers
	}
	if span := len(list); span < workers {
		workers = span
	}

	heights := make(chan uint64)
	var mu sync.Mutex
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func() {
			defer wg.Done()
			for h := range heights {
				// Honor cancellation so a timed-out tick stops issuing RPC.
				if ctx.Err() != nil {
					return
				}
				// C-ER1 (round3): runOnceSafe's recover() only catches panics in
				// the tick goroutine — Go's recover() does NOT cross goroutine
				// boundaries. A panic in this worker (scanBlock parses the most
				// attacker-influenced data: hostile RPC block/log/receipt JSON)
				// would otherwise crash the WHOLE bot process, bypassing the
				// MED-46 recover entirely. Wrap each per-height scan in its own
				// recover so a worker panic degrades to a per-block ERROR (the
				// caller stops at the first error/gap and retries the window)
				// rather than killing the bridge. Never record a silent success:
				// on panic we write an error entry, so the block is treated as
				// failed and re-scanned, not skipped.
				res, err := scanBlockSafe(rpc, h, cfg.scanVaults(), cfg.Tokens)
				mu.Lock()
				out[h] = blockScanEntry{result: res, err: err}
				mu.Unlock()
			}
		}()
	}

feed:
	for _, h := range list {
		select {
		case <-ctx.Done():
			break feed
		case heights <- h:
		}
	}
	close(heights)
	wg.Wait()
	return out
}

// scanBlockSafe wraps scanBlock with a per-height recover (C-ER1, round3). A
// panic inside a worker goroutine cannot be caught by runOnceSafe's recover
// (recover is per-goroutine), so without this a malformed-RPC-induced panic in
// scanBlock would crash the whole bot. On panic we return a non-nil error so
// the block is treated as failed (re-scanned), never a silent success.
func scanBlockSafe(rpc *ethRPC, height uint64, vaults []string, tokens map[string]string) (res *blockScanResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			res = nil
			err = fmt.Errorf("scanBlock panic at height %d: %v", height, r)
		}
	}()
	return scanBlock(rpc, height, vaults, tokens)
}

// A01: vaults are every fund-holding vault generation's address; the block is
// fetched once and each address is scanned (late deposits to a superseded
// generation are credited and swept).
func scanBlock(rpc *ethRPC, height uint64, vaults []string, tokens map[string]string) (*blockScanResult, error) {
	rcache := receiptCache{} // SCAN-AMPLIFY-1: one receipt download per transaction in this block
	blockHex := fmt.Sprintf("0x%x", height)
	// P5: one refused or dropped call must not stop the scan at this block
	// for the whole tick (the BTC bot retries every chain call: callWithRetry).
	blockData, err := callRetry(shutdownCtx, rpc, "eth_getBlockByNumber", fmt.Sprintf(`"%s", true`, blockHex))
	if err != nil {
		return nil, fmt.Errorf("fetch block %d: %w", height, err)
	}

	var block struct {
		TxRoot       string `json:"transactionsRoot"`
		ReceiptsRoot string `json:"receiptsRoot"`
		Transactions []struct {
			Hash  string `json:"hash"`
			From  string `json:"from"`
			To    string `json:"to"`
			Value string `json:"value"`
			Nonce string `json:"nonce"`
		} `json:"transactions"`
	}
	if err := json.Unmarshal(blockData, &block); err != nil {
		return nil, fmt.Errorf("parse block %d: %w", height, err)
	}
	// SCAN-PROVE-1: a scanned block is never read again, so an answer that leaves
	// a transaction out must fail the block (it is scanned again, from the next
	// endpoint if there is one). The receipts say how many there are; without
	// them, only an empty list can be told from the header (go-ethereum's client,
	// which THORChain scans with, checks that much).
	receipts := provenReceipts(rpc, height, block.ReceiptsRoot)
	if n := len(block.Transactions); n < len(receipts) ||
		receipts == nil && n == 0 && !bytes.Equal(hexToBytes(block.TxRoot), emptyTrieRoot) {
		rpc.start.Add(1)
		return nil, fmt.Errorf("block %d: the answer has %d transactions, not what its header commits to", height, n)
	}

	result := &blockScanResult{BlockRaw: blockData}
	isVault := map[string]bool{}
	for _, v := range vaults {
		if v != "" {
			isVault[strings.ToLower(v)] = true
		}
	}

	// SUBST-PROVE-1: every transaction a vault sent (its nonce from the block,
	// no extra call).
	for _, tx := range block.Transactions {
		if from := strings.ToLower(tx.From); isVault[from] && tx.Hash != "" && tx.Nonce != "" {
			result.VaultTxs = append(result.VaultTxs, minedVaultTx{Vault: from, Nonce: hexToUint64(tx.Nonce), Hash: strings.ToLower(tx.Hash)})
		}
	}

	// Detect ETH deposits: direct transfers to a vault. A transfer FROM one of
	// the vault's own addresses (a migration sweep, A01) is the vault moving
	// its funds, not a deposit: the bridge refuses it.
	for i, tx := range block.Transactions {
		if isVault[strings.ToLower(tx.To)] && hexNonZero(tx.Value) && !isVault[strings.ToLower(tx.From)] {
			// SCAN-AMPLIFY-1: a transfer below the bridge's minimum deposit is never
			// credited (creditable drops it after the scan, DUST-1); skip it before
			// its receipt is fetched, so a block of one-wei transfers to the vault
			// costs no receipt download each.
			if v, ok := new(big.Int).SetString(strings.TrimPrefix(tx.Value, "0x"), 16); ok && v.Cmp(minETHDeposit) < 0 {
				continue
			}
			// FAILDEP-1: a reverted transfer is in the block but moved nothing
			// (Glamsterdam reverts one that creates the vault's account at
			// 21,000 gas); the bridge refuses it, so it is not a deposit.
			ok, err := txSucceeded(rpc, tx.Hash)
			if err != nil {
				return nil, fmt.Errorf("receipt of %s in block %d: %w", tx.Hash, height, err)
			}
			if !ok {
				slog.Warn("FAILDEP-1: a transfer to the vault reverted on L1; nothing arrived, not mapped", "block", height, "tx", tx.Hash)
				continue
			}
			amount, _ := new(big.Int).SetString(strings.TrimPrefix(tx.Value, "0x"), 16)
			result.Deposits = append(result.Deposits, detectedDeposit{
				BlockHeight: height,
				TxIndex:     i,
				LogIndex:    -1,
				TxHash:      tx.Hash,
				DepositType: "eth",
				Amount:      amount,
				Vault:       strings.ToLower(tx.To),
			})
		}
	}

	for _, vaultAddr := range vaults {
		if vaultAddr == "" {
			continue
		}
		if err := scanVaultLogs(rpc, rcache, receipts, height, strings.ToLower(vaultAddr), isVault, tokens, result); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// scanVaultLogs adds the ERC-20 and MagiDeposit deposits of one vault address
// in block height to result.
func scanVaultLogs(rpc *ethRPC, rcache receiptCache, receipts []receiptForProof, height uint64, vaultLower string, isVault map[string]bool, tokens map[string]string, result *blockScanResult) error {
	// Detect ERC-20 deposits: Transfer events to vault
	for tokenAddr := range tokens {
		vaultPadded := "0x000000000000000000000000" + strings.TrimPrefix(vaultLower, "0x")
		logsParams := fmt.Sprintf(
			`{"fromBlock":"0x%x","toBlock":"0x%x","address":"%s","topics":["0x%s",null,"%s"]}`,
			height, height, tokenAddr, TransferEventSig, vaultPadded,
		)
		// B-R2: any error below fails the block, which is retried next tick
		// (runOnce stops at the first failed block); skipping it lost the
		// deposit while the block was marked scanned.
		logsData, err := scanLogs(rpc, receipts, logsParams, height, []string{tokenAddr}, TransferEventSig, vaultPadded)
		if err != nil {
			return fmt.Errorf("eth_getLogs token %s block %d: %w", tokenAddr, height, err)
		}

		var logs []struct {
			TransactionIndex string   `json:"transactionIndex"`
			TransactionHash  string   `json:"transactionHash"`
			LogIndex         string   `json:"logIndex"`
			Data             string   `json:"data"`
			Topics           []string `json:"topics"`
		}
		if err := json.Unmarshal(logsData, &logs); err != nil {
			return fmt.Errorf("parse eth_getLogs token %s block %d: %w", tokenAddr, height, err)
		}

		for _, log := range logs {
			// A01: a token transfer from one of the vault's own addresses (a
			// migration sweep) is not a deposit; the bridge refuses it.
			if len(log.Topics) > 1 && len(log.Topics[1]) >= 40 && isVault["0x"+strings.ToLower(log.Topics[1][len(log.Topics[1])-40:])] {
				continue
			}
			// W4-A CRIT #14 + F2 hardening: the contract reader expects the
			// PER-RECEIPT log position (0..N-1 within the receipt's own logs
			// list), but eth_getLogs returns the BLOCK-LEVEL logIndex.
			// Resolve the per-receipt position by finding the SPECIFIC log
			// in the receipt that matches this block-level index. A tx
			// emitting two Transfer(token -> vault) logs previously had
			// both deposits collide on observed-index 0; matching by the
			// block-level index gives each deposit a distinct per-receipt
			// position.
			if log.LogIndex == "" {
				return fmt.Errorf("eth_getLogs returned a log with no logIndex (non-standard RPC), tx %s token %s", log.TransactionHash, tokenAddr)
			}
			perReceiptIdx, lookupErr := lookupPerReceiptLogIndex(rpc, rcache, log.TransactionHash, tokenAddr, vaultPadded, hexToUint64(log.LogIndex))
			if lookupErr != nil {
				return fmt.Errorf("CRIT #14: per-receipt logIndex lookup, tx %s token %s: %w", log.TransactionHash, tokenAddr, lookupErr)
			}
			result.Deposits = append(result.Deposits, detectedDeposit{
				BlockHeight:  height,
				TxIndex:      int(hexToUint64(log.TransactionIndex)),
				LogIndex:     perReceiptIdx,
				TxHash:       log.TransactionHash,
				DepositType:  "erc20",
				TokenAddress: tokenAddr,
				Amount:       new(big.Int).SetBytes(hexToBytes(log.Data)),
				Vault:        vaultLower,
			})
		}
	}

	// RP-7: MagiDeposit deposits (and MagiDepositV2's, AFFILIATE-HBD-1). The
	// token Transfer that paid one is credited through its Deposit log; the
	// bridge refuses it as a plain ERC-20 deposit.
	if dcs := depositContracts(vaultLower); len(dcs) > 0 {
		deps, paid, err := scanContractDepositsCached(rpc, rcache, receipts, height, dcs, vaultLower)
		if err != nil {
			return err
		}
		kept := result.Deposits[:0]
		for _, d := range result.Deposits {
			if d.DepositType == "erc20" && paid[strings.ToLower(d.TxHash)+"#"+strconv.Itoa(d.LogIndex)] {
				continue
			}
			kept = append(kept, d)
		}
		result.Deposits = append(kept, deps...)
	}
	return nil
}

// vaultSetKnown reports whether the last registry read gives the deposit scan
// its full vault set (RESTART-VAULTS-1): a registry with an active generation
// (also recorded in cp.RegistrySeen), or no registry on a bridge where none
// was ever seen (its configured address is its only vault). A read error, a
// registry with no active generation, or "no registry" after one was seen
// keep the scan on hold.
func vaultSetKnown(v vaultView, vErr error, cp *Checkpoint) bool {
	if vErr != nil {
		return false
	}
	if v.Registry {
		cp.mu.Lock()
		cp.RegistrySeen = true
		cp.mu.Unlock()
		return v.Active != nil && v.Active.Address != ""
	}
	cp.mu.Lock()
	seen := cp.RegistrySeen
	cp.mu.Unlock()
	return !seen
}

// receiptCache holds the receipts one block scan downloaded, by transaction
// hash (SCAN-AMPLIFY-1, audit 11-18): every matching log looked its receipt up
// again, so one transaction carrying 400 dust Transfer logs to the vault cost
// 400 full receipt downloads (96 MB in the audit's run) per scan attempt, and
// a single failed call restarted the block. Only successful answers are kept;
// the cache lives for one scanBlock call.
type receiptCache map[string]json.RawMessage

func (c receiptCache) get(rpc *ethRPC, txHash string) (json.RawMessage, error) {
	k := strings.ToLower(txHash)
	if r, ok := c[k]; ok {
		return r, nil
	}
	r, err := rpc.getReceipt(txHash)
	if err != nil {
		return nil, err
	}
	c[k] = r
	return r, nil
}

// lookupPerReceiptLogIndex resolves the per-receipt logIndex (0..N-1 within
// the receipt's own Logs list) for a specific log identified by its block-
// level logIndex. eth_getLogs returns block-level indices; the contract
// reader expects per-receipt. Without this resolver a multi-Transfer-log
// tx would map every deposit to per-receipt position 0 (W4-A CRIT #14), or
// to the first matching position if a naive scan is used (F2-bot variant
// of the same bug).
func lookupPerReceiptLogIndex(rpc *ethRPC, rcache receiptCache, txHash, tokenAddr, vaultPaddedTopic string, blockLogIndex uint64) (int, error) {
	receiptData, err := rcache.get(rpc, txHash)
	if err != nil {
		return -1, fmt.Errorf("getReceipt %s: %w", txHash, err)
	}
	var receipt struct {
		Logs []struct {
			Address  string   `json:"address"`
			Topics   []string `json:"topics"`
			LogIndex string   `json:"logIndex"` // block-level index
		} `json:"logs"`
	}
	if err := json.Unmarshal(receiptData, &receipt); err != nil {
		return -1, fmt.Errorf("decode receipt %s: %w", txHash, err)
	}
	wantedAddr := strings.ToLower(strings.TrimPrefix(tokenAddr, "0x"))
	wantedTopic := strings.ToLower(vaultPaddedTopic)
	// F2: resolve the per-receipt array position of the SPECIFIC block-level
	// log (matched by its block-level logIndex), NOT the first matching log.
	for i, log := range receipt.Logs {
		// F2 hardening: a non-standard RPC omitting logIndex would make
		// hexToUint64("")==0 silently match only block index 0 — surface a
		// distinct, retryable error instead of mis-resolving the position.
		if log.LogIndex == "" {
			return -1, fmt.Errorf("receipt %s log lacks logIndex (non-standard RPC); cannot resolve per-receipt index", txHash)
		}
		if hexToUint64(log.LogIndex) != blockLogIndex {
			continue
		}
		// Sanity-check the resolved log really is the expected Transfer(token -> vault).
		if strings.ToLower(strings.TrimPrefix(log.Address, "0x")) != wantedAddr ||
			len(log.Topics) < 3 ||
			strings.ToLower(strings.TrimPrefix(log.Topics[0], "0x")) != TransferEventSig ||
			strings.ToLower(log.Topics[2]) != wantedTopic {
			return -1, fmt.Errorf("log at block-level index %d in receipt %s is not the expected Transfer(token=%s -> vault)", blockLogIndex, txHash, tokenAddr)
		}
		return i, nil
	}
	return -1, fmt.Errorf("log with block-level index %d not found in receipt %s for token %s", blockLogIndex, txHash, tokenAddr)
}

// buildMapPayload constructs the JSON for a "map" contract call from a
// proven trie leaf (the transaction for an ETH deposit, the receipt for an
// ERC-20 deposit) and its proof nodes.
func buildMapPayload(deposit detectedDeposit, leaf []byte, proofNodes, receiptNodes [][]byte) json.RawMessage {
	proofHex := ""
	for _, node := range proofNodes {
		proofHex += hex.EncodeToString(node)
	}

	txData := map[string]interface{}{
		"block_height":     deposit.BlockHeight,
		"tx_index":         deposit.TxIndex,
		"raw_hex":          hex.EncodeToString(leaf),
		"merkle_proof_hex": proofHex,
		"deposit_type":     deposit.DepositType,
	}
	if deposit.DepositType == "erc20" {
		txData["log_index"] = deposit.LogIndex
		txData["token_address"] = deposit.TokenAddress
	}
	if receiptNodes != nil { // FAILDEP-1: base64, the receipt is the leaf
		txData["receipt_proof"] = base64.StdEncoding.EncodeToString(bytes.Join(receiptNodes, nil))
	}

	payload := map[string]interface{}{
		"tx_data":      txData,
		"instructions": []string{},
	}
	data, _ := json.Marshal(payload)
	// ETH-PAYLOAD-1: this form sends the tx twice in hex (raw_hex, and the leaf
	// inside merkle_proof_hex), so a deposit tx above ~600 bytes in a busy block
	// takes the payload past the node's cap and the deposit could never be
	// mapped. Over the cap, send the tx-trie nodes once in base64 (tx_proof; the
	// leaf is the tx), as confirmSweep does. Only then: a payload under the cap
	// stays byte-identical, so a bridge wasm without tx_proof maps everything it
	// mapped before, whichever of the bot and the contract is updated first.
	if deposit.DepositType == "eth" && nodePayloadSize(data) > params.MAX_CONTRACT_PAYLOAD_SIZE {
		delete(txData, "raw_hex")
		delete(txData, "merkle_proof_hex")
		txData["tx_proof"] = base64.StdEncoding.EncodeToString(bytes.Join(proofNodes, nil))
		data, _ = json.Marshal(payload)
	}
	return data
}

// ---------------------------------------------------------------------------
// Withdrawal pipeline — getTssRequests → AttachSignature → broadcast
// ---------------------------------------------------------------------------

// PendingSpend mirrors the contract's PendingSpend stored at state key d-{nonce}.
//
// H-F1 (round3): the contract stores this as JSON (contract/mapping/withdrawal.go
// StorePendingSpend → json.Marshal; v18 §AE migration from pipe-delimited). The
// JSON tags here MUST match the contract struct (withdrawal.go:76-91) EXACTLY:
//
//	nonce, amount, from, to, asset, unsigned_tx_hex, block_height,
//	vault_at_queue, token_address (omitempty)
//
// The old bot parser did strings.Split(raw, "|"), which on a JSON string yields
// ONE field → len<7 → nil → every withdrawal wedged. VaultAtQueue was also
// entirely absent from the bot struct (the contract ecrecovers confirmSpend
// against it). Both are now present.
type PendingSpend struct {
	Nonce         uint64   `json:"nonce"`
	Amount        *big.Int `json:"amount"` // wei; the contract stores a big.Int
	From          string   `json:"from"`
	To            string   `json:"to"`
	Asset         string   `json:"asset"`
	UnsignedTxHex string   `json:"unsigned_tx_hex"`
	BlockHeight   uint64   `json:"block_height"`
	VaultAtQueue  string   `json:"vault_at_queue"`
	TokenAddress  string   `json:"token_address,omitempty"`
}

// parsePendingSpend decodes the contract's JSON-encoded PendingSpend (H-F1).
// Returns nil on a malformed/empty entry or a non-positive Amount / empty
// UnsignedTxHex (the same validation the prior pipe parser enforced), so the
// caller routes to "no usable pending spend" rather than assembling a bad tx.
func parsePendingSpend(nonce uint64, raw string) *PendingSpend {
	ps := &PendingSpend{}
	if err := json.Unmarshal([]byte(raw), ps); err != nil {
		return nil
	}
	// The contract keys the entry by nonce; trust the caller's nonce over any
	// in-band value (mirrors contract GetPendingSpend which sets ps.Nonce=nonce).
	ps.Nonce = nonce
	if ps.Amount == nil || ps.Amount.Sign() <= 0 {
		return nil
	}
	if ps.UnsignedTxHex == "" {
		return nil
	}
	return ps
}

// parseDERSignature extracts r, s from a DER-encoded ECDSA signature.
func parseDERSignature(der []byte) (r, s []byte, err error) {
	if len(der) < 8 || der[0] != 0x30 {
		return nil, nil, fmt.Errorf("not a DER signature: len=%d", len(der))
	}
	// MED-72 (T4): support both short-form and long-form DER length encoding of
	// the outer SEQUENCE. secp256k1 sigs are always 70-72B (short form) today,
	// but a long-form length (high bit of the length byte set) was previously
	// mis-parsed as a literal length, silently corrupting r/s extraction.
	seqLen, hdrLen, lerr := decodeDERLength(der, 1)
	if lerr != nil {
		return nil, nil, fmt.Errorf("DER sequence length: %w", lerr)
	}
	pos := 1 + hdrLen
	if pos+seqLen > len(der) {
		return nil, nil, fmt.Errorf("DER sequence length %d exceeds data length %d", seqLen, len(der))
	}

	if pos >= len(der) || der[pos] != 0x02 {
		return nil, nil, fmt.Errorf("missing INTEGER tag for r at pos %d", pos)
	}
	pos++
	if pos >= len(der) {
		return nil, nil, fmt.Errorf("truncated DER: no r length byte")
	}
	rLen, rHdr, rerr := decodeDERLength(der, pos)
	if rerr != nil {
		return nil, nil, fmt.Errorf("DER r length: %w", rerr)
	}
	pos += rHdr
	if pos+rLen > len(der) {
		return nil, nil, fmt.Errorf("r length %d exceeds remaining %d bytes", rLen, len(der)-pos)
	}
	r = der[pos : pos+rLen]
	pos += rLen

	if pos >= len(der) || der[pos] != 0x02 {
		return nil, nil, fmt.Errorf("missing INTEGER tag for s at pos %d", pos)
	}
	pos++
	if pos >= len(der) {
		return nil, nil, fmt.Errorf("truncated DER: no s length byte")
	}
	sLen, sHdr, serr := decodeDERLength(der, pos)
	if serr != nil {
		return nil, nil, fmt.Errorf("DER s length: %w", serr)
	}
	pos += sHdr
	if pos+sLen > len(der) {
		return nil, nil, fmt.Errorf("s length %d exceeds remaining %d bytes", sLen, len(der)-pos)
	}
	s = der[pos : pos+sLen]

	for len(r) > 1 && r[0] == 0 {
		r = r[1:]
	}
	for len(s) > 1 && s[0] == 0 {
		s = s[1:]
	}

	r = padLeft(r, 32)
	s = padLeft(s, 32)

	return r, s, nil
}

// decodeDERLength decodes a DER length field starting at off in der. It returns
// the decoded length value and the number of bytes the length field occupied
// (1 for short form, 1+N for long form). MED-72 (T4): handles long-form
// lengths (lengths >= 128) which the previous single-byte parse mishandled.
func decodeDERLength(der []byte, off int) (length int, hdrLen int, err error) {
	if off >= len(der) {
		return 0, 0, fmt.Errorf("truncated: no length byte at %d", off)
	}
	b := der[off]
	if b < 0x80 {
		// short form: the byte IS the length.
		return int(b), 1, nil
	}
	n := int(b & 0x7f)
	if n == 0 || n > 4 {
		// n==0 is indefinite form (not valid in DER); n>4 would overflow an int
		// length for our purposes and is far beyond any secp256k1 signature.
		return 0, 0, fmt.Errorf("unsupported long-form length-of-length %d", n)
	}
	if off+1+n > len(der) {
		return 0, 0, fmt.Errorf("truncated long-form length")
	}
	val := 0
	for i := 0; i < n; i++ {
		val = (val << 8) | int(der[off+1+i])
	}
	return val, 1 + n, nil
}

func padLeft(b []byte, size int) []byte {
	if len(b) >= size {
		return b[len(b)-size:]
	}
	padded := make([]byte, size)
	copy(padded[size-len(b):], b)
	return padded
}

// attachSignatureToTx creates a signed EIP-1559 TX from the unsigned TX bytes + (v, r, s).
func attachSignatureToTx(unsignedTxHex string, v byte, r, s []byte) (string, error) {
	unsignedBytes, err := hex.DecodeString(unsignedTxHex)
	if err != nil {
		return "", fmt.Errorf("decode unsigned tx: %w", err)
	}

	if len(unsignedBytes) < 2 {
		return "", fmt.Errorf("unsigned tx too short: %d bytes", len(unsignedBytes))
	}
	if unsignedBytes[0] != 0x02 {
		return "", fmt.Errorf("not an EIP-1559 tx (type prefix 0x%x)", unsignedBytes[0])
	}

	rlpPayload := unsignedBytes[1:] // strip 0x02 prefix

	contentStart, contentLen, err := decodeRLPListHeader(rlpPayload)
	if err != nil {
		return "", fmt.Errorf("decode unsigned RLP: %w", err)
	}
	content := rlpPayload[contentStart : contentStart+contentLen]

	vRLP := encodeRLPByte(v)
	rRLP := encodeRLPBytes(r)
	sRLP := encodeRLPBytes(s)

	signedContent := make([]byte, 0, len(content)+len(vRLP)+len(rRLP)+len(sRLP))
	signedContent = append(signedContent, content...)
	signedContent = append(signedContent, vRLP...)
	signedContent = append(signedContent, rRLP...)
	signedContent = append(signedContent, sRLP...)

	signedRLP := encodeRLPList(signedContent)

	signedTx := make([]byte, 0, 1+len(signedRLP))
	signedTx = append(signedTx, 0x02)
	signedTx = append(signedTx, signedRLP...)

	return hex.EncodeToString(signedTx), nil
}

// computeSighash computes keccak256 of the unsigned EIP-1559 TX (0x02 || RLP).
func computeSighash(unsignedTxHex string) (string, error) {
	unsignedBytes, err := hex.DecodeString(unsignedTxHex)
	if err != nil {
		return "", err
	}
	hash := keccak256(unsignedBytes)
	return hex.EncodeToString(hash), nil
}

// signedTxSigns reports whether signedHex (attachSignatureToTx's output) is
// unsignedHex with a signature attached: the signed list's items are the
// unsigned list's followed by v, r and s, so its content starts with the
// unsigned content.
func signedTxSigns(signedHex, unsignedHex string) bool {
	content := func(h string) ([]byte, bool) {
		b, err := hex.DecodeString(strings.TrimPrefix(h, "0x"))
		if err != nil || len(b) < 2 || b[0] != 0x02 {
			return nil, false
		}
		start, n, err := decodeRLPListHeader(b[1:])
		if err != nil || start+n > len(b)-1 {
			return nil, false
		}
		return b[1+start : 1+start+n], true
	}
	sc, ok1 := content(signedHex)
	uc, ok2 := content(unsignedHex)
	return ok1 && ok2 && len(sc) > len(uc) && bytes.Equal(sc[:len(uc)], uc)
}

// ---------------------------------------------------------------------------
// Minimal RLP helpers — just enough for signature attachment.
// ---------------------------------------------------------------------------

func decodeRLPListHeader(data []byte) (contentStart int, contentLen int, err error) {
	if len(data) == 0 {
		return 0, 0, fmt.Errorf("empty data")
	}
	b := data[0]
	if b >= 0xc0 && b <= 0xf7 {
		length := int(b - 0xc0)
		if 1+length > len(data) {
			return 0, 0, fmt.Errorf("short-form list length %d exceeds data length %d", length, len(data))
		}
		return 1, length, nil
	}
	if b >= 0xf8 {
		lenOfLen := int(b - 0xf7)
		if len(data) < 1+lenOfLen {
			return 0, 0, fmt.Errorf("truncated list length")
		}
		var length int
		for i := 0; i < lenOfLen; i++ {
			length = (length << 8) | int(data[1+i])
		}
		if 1+lenOfLen+length > len(data) {
			return 0, 0, fmt.Errorf("long-form list length %d exceeds data length %d", length, len(data))
		}
		return 1 + lenOfLen, length, nil
	}
	return 0, 0, fmt.Errorf("not an RLP list: prefix 0x%x", b)
}

func encodeRLPByte(v byte) []byte {
	if v == 0 {
		return []byte{0x80} // empty bytes
	}
	if v < 0x80 {
		return []byte{v}
	}
	return []byte{0x81, v}
}

func encodeRLPBytes(b []byte) []byte {
	stripped := b
	for len(stripped) > 0 && stripped[0] == 0 {
		stripped = stripped[1:]
	}
	if len(stripped) == 0 {
		return []byte{0x80}
	}
	if len(stripped) == 1 && stripped[0] < 0x80 {
		return []byte{stripped[0]}
	}
	if len(stripped) <= 55 {
		out := make([]byte, 1+len(stripped))
		out[0] = 0x80 + byte(len(stripped))
		copy(out[1:], stripped)
		return out
	}
	lenBytes := encodeLength(len(stripped))
	out := make([]byte, 1+len(lenBytes)+len(stripped))
	out[0] = 0xb7 + byte(len(lenBytes))
	copy(out[1:], lenBytes)
	copy(out[1+len(lenBytes):], stripped)
	return out
}

func encodeRLPList(content []byte) []byte {
	if len(content) <= 55 {
		out := make([]byte, 1+len(content))
		out[0] = 0xc0 + byte(len(content))
		copy(out[1:], content)
		return out
	}
	lenBytes := encodeLength(len(content))
	out := make([]byte, 1+len(lenBytes)+len(content))
	out[0] = 0xf7 + byte(len(lenBytes))
	copy(out[1:], lenBytes)
	copy(out[1+len(lenBytes):], content)
	return out
}

func encodeLength(n int) []byte {
	if n < 256 {
		return []byte{byte(n)}
	}
	if n < 65536 {
		return []byte{byte(n >> 8), byte(n)}
	}
	return []byte{byte(n >> 16), byte(n >> 8), byte(n)}
}

// ---------------------------------------------------------------------------
// Keccak256
// ---------------------------------------------------------------------------

func keccak256(data []byte) []byte {
	h := sha3.NewLegacyKeccak256()
	h.Write(data)
	return h.Sum(nil)
}

// ---------------------------------------------------------------------------
// Receipt proof construction for confirmSpend.
// ---------------------------------------------------------------------------

type receiptForProof struct {
	Status            string `json:"status"`
	CumulativeGasUsed string `json:"cumulativeGasUsed"`
	LogsBloom         string `json:"logsBloom"`
	TransactionHash   string `json:"transactionHash"`
	TransactionIndex  string `json:"transactionIndex"`
	Type              string `json:"type"`
	Logs              []struct {
		Address string   `json:"address"`
		Topics  []string `json:"topics"`
		Data    string   `json:"data"`
		// not in the encoding; eth_getLogs answers them too (SCAN-PROVE-1)
		TransactionHash  string `json:"transactionHash"`
		TransactionIndex string `json:"transactionIndex"`
		LogIndex         string `json:"logIndex"`
	} `json:"logs"`
}

// confirmSpendRequest mirrors the contract's mapping.ConfirmSpendRequest
// (contract/mapping/types.go:58-72), whose canonical wire schema is exported by
// the contract as confirmSpendSchema. H-F2 (round3): the old payload emitted a
// nested {tx_data:{block_height,tx_index,raw_hex,merkle_proof_hex}} (the DEPOSIT
// envelope), which the flat intent-bound confirmSpend ABI ignores entirely —
// every field decoded zero → confirmSpend ALWAYS reverted on the intent gate.
// The contract verifies BOTH a transactions-trie proof (tx_proof against
// header.TransactionsRoot) AND a receipts-trie proof (receipt_proof against
// header.ReceiptsRoot) for the SAME tx_index, plus the 4 intent_* fields
// (verified == PendingSpend BEFORE any proof work, HIGH #13).
//
// EVM-T1: the proofs are base64 and the tx and receipt are not sent on their
// own (the contract takes them from the proven leaves). The hex payload with
// both leaves repeated went over the node's 8,192-byte contract-payload cap for
// a withdrawal mined late in a large block, and then no withdrawal could settle.
type confirmSpendRequest struct {
	BlockHeight  uint64 `json:"block_height"`
	TxIndex      uint64 `json:"tx_index"`
	TxProof      string `json:"tx_proof"`      // base64 (standard, padded): concatenated tx-trie nodes
	ReceiptProof string `json:"receipt_proof"` // base64 (standard, padded): concatenated receipt-trie nodes
	IntentNonce  uint64 `json:"intent_nonce"`
	IntentTo     string `json:"intent_to"`
	IntentAmount string `json:"intent_amount"` // decimal wei; the contract decodes it as a string
	IntentAsset  string `json:"intent_asset"`
}

// buildConfirmSpendPayload assembles the flat 8-field ConfirmSpendRequest
// (H-F2). It builds a transactions-trie proof and a receipts-trie proof for the
// withdrawal tx at txIndex, and carries the intent fields from the PendingSpend
// the bot already parsed (ps). The contract uses the same tx_index as the trie
// key for BOTH proofs, so a single index drives both legs.
func buildConfirmSpendPayload(ctx context.Context, rpc *ethRPC, txHash string, blockHeight uint64, txIndex int, ps *PendingSpend) (json.RawMessage, error) {
	if ps == nil {
		return nil, fmt.Errorf("confirmSpend: nil pending spend (intent fields unavailable)")
	}
	bp, err := fetchBlockProofs(ctx, rpc, blockHeight, true)
	if err != nil {
		return nil, fmt.Errorf("confirmSpend: %w", err)
	}
	if txIndex < 0 || txIndex >= len(bp.hashes) {
		return nil, fmt.Errorf("confirmSpend: txIndex %d out of range (block has %d txs)", txIndex, len(bp.hashes))
	}

	// --- Transactions-trie leg: tx_proof (its leaf is the raw typed tx RLP).
	// Mirrors the deposit path (buildMapPayloadFrom): the raw tx bytes
	// returned by eth_getRawTransactionByHash are exactly the trie leaf value,
	// so the reconstructed root matches header.TransactionsRoot. The contract
	// parses the proven leaf as the withdrawal tx.
	_, txProofNodes, err := bp.txProof(txIndex)
	if err != nil {
		return nil, fmt.Errorf("confirmSpend: %w", err)
	}
	// --- Receipts-trie leg: receipt_proof (its leaf is the receipt).
	_, rcptProofNodes, err := bp.receiptProof(txIndex)
	if err != nil {
		return nil, fmt.Errorf("confirmSpend: %w", err)
	}

	return confirmSpendPayload(blockHeight, txIndex, txProofNodes, rcptProofNodes, ps)
}

// txProof is the tx at index i (the trie leaf) and its proof against the
// block's TransactionsRoot.
func (bp *blockProofs) txProof(i int) ([]byte, [][]byte, error) {
	if bp.raw == nil {
		return nil, nil, errors.New("tx proof: raw txs not fetched")
	}
	return trieProof("tx", bp.raw, i)
}

// receiptProof is the receipt at index i (the trie leaf) and its proof
// against the block's ReceiptsRoot.
func (bp *blockProofs) receiptProof(i int) ([]byte, [][]byte, error) {
	return trieProof("receipt", bp.receipts, i)
}

func trieProof(what string, values [][]byte, i int) ([]byte, [][]byte, error) {
	if i < 0 || i >= len(values) {
		return nil, nil, fmt.Errorf("txIndex %d out of range (block has %d txs)", i, len(values))
	}
	keys := make([][]byte, len(values))
	for k := range keys {
		keys[k] = rlpEncodeUint64(uint64(k))
	}
	_, nodes, leaf := buildMPTProof(keys, values, i)
	if nodes == nil {
		return nil, nil, fmt.Errorf("%s proof construction failed: txIndex %d / %d txs", what, i, len(values))
	}
	return leaf, nodes, nil
}

// callRetry is callCtx retried a few times after a short pause: one block's
// proof is hundreds of calls made proofFetchWorkers at a time, and one call a
// rate-limited RPC refuses (HTTP 429) or drops must not fail the whole fetch.
func callRetry(ctx context.Context, rpc *ethRPC, method, params string) (json.RawMessage, error) {
	var err error
	for attempt := 0; attempt < len(callRetryPauses)+1; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(callRetryPauses[attempt-1]):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		var res json.RawMessage
		if res, err = rpc.callCtx(ctx, method, params); err == nil || ctx.Err() != nil {
			return res, err
		}
	}
	return nil, err
}

// callRetryNoAnswer is callRetry for a call whose JSON-RPC error answer is
// final (a method an endpoint does not serve): only a call no endpoint
// answered is retried (I-16).
func callRetryNoAnswer(ctx context.Context, rpc *ethRPC, method, params string) (json.RawMessage, error) {
	var err error
	for attempt := 0; attempt < len(callRetryPauses)+1; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(callRetryPauses[attempt-1]):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		var res json.RawMessage
		if res, err = rpc.callCtx(ctx, method, params); err == nil || ctx.Err() != nil || isRPCAnswer(err) {
			return res, err
		}
	}
	return nil, err
}

// logsAtRetry is logsAt retried after callRetryPauses. Every attempt keeps
// logsAt's A19 rule (an empty answer counts only from an endpoint that has
// reached the block), so a retry can only replace a failure with an answer
// that rule accepts, never with a lagging endpoint's empty list.
func logsAtRetry(rpc *ethRPC, params string, toBlock uint64) (json.RawMessage, error) {
	var err error
	for attempt := 0; attempt < len(callRetryPauses)+1; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(callRetryPauses[attempt-1]):
			case <-shutdownCtx.Done():
				return nil, shutdownCtx.Err()
			}
		}
		var res json.RawMessage
		if res, err = rpc.logsAt(shutdownCtx, params, toBlock); err == nil {
			return res, nil
		}
		if shutdownCtx.Err() != nil {
			return nil, shutdownCtx.Err()
		}
	}
	return nil, err
}

var receiptsWait = 3 * time.Second // ten times what a public endpoint takes (26.12.: 0.31 s at most in 40 blocks)

// provenReceipts is block height's receipts from the first endpoint whose
// eth_getBlockReceipts answer rebuilds the header's receiptsRoot, or nil when
// none does: the scan then goes on as it did before SCAN-PROVE-1. Each endpoint
// is asked, because not every provider serves the method, and for receiptsWait at
// most: a silent one would cost every block the client's whole timeout.
func provenReceipts(rpc *ethRPC, height uint64, receiptsRoot string) []receiptForProof {
	body := fmt.Sprintf(`{"jsonrpc":"2.0","method":"eth_getBlockReceipts","params":["0x%x"],"id":1}`, height)
	var err error
	for k, first := 0, int(rpc.start.Load()); k < len(rpc.urls); k++ {
		rs := []receiptForProof{}
		var data json.RawMessage
		ctx, cancel := context.WithTimeout(shutdownCtx, receiptsWait)
		if data, _, err = rpc.callOne(ctx, rpc.urls[(first+k)%len(rpc.urls)], "eth_getBlockReceipts", body); err == nil {
			err = json.Unmarshal(data, &rs)
		}
		cancel()
		enc := make([][]byte, len(rs))
		for i := range rs {
			enc[i] = encodeReceiptRLP(&rs[i])
		}
		if err == nil && bytes.Equal(listRoot(enc), hexToBytes(receiptsRoot)) {
			return rs
		}
	}
	slog.Warn("SCAN-PROVE-1: no receipts that fit the block's header; an empty eth_getLogs answer is believed for this block", "block", height, "err", err)
	return nil
}

// scanLogs is what eth_getLogs answers for addrs, topic0 and topic2 ("" is any)
// in one block, read from the block's proven receipts when there are any.
// A19 believed an empty answer of any endpoint whose head had reached the block,
// and always that of a single endpoint; behind a load balancer the head and the
// log index are different servers. The receipts decide now.
func scanLogs(rpc *ethRPC, receipts []receiptForProof, params string, height uint64, addrs []string, topic0, topic2 string) (json.RawMessage, error) {
	if receipts == nil {
		return logsAtRetry(rpc, params, height)
	}
	logs := []any{}
	for _, r := range receipts {
		for _, l := range r.Logs {
			if len(l.Topics) > 0 && strings.EqualFold(l.Topics[0], "0x"+topic0) &&
				(topic2 == "" || len(l.Topics) > 2 && strings.EqualFold(l.Topics[2], topic2)) &&
				slices.ContainsFunc(addrs, func(a string) bool { return strings.EqualFold(a, l.Address) }) {
				logs = append(logs, l)
			}
		}
	}
	return json.Marshal(logs)
}

// callRetryPauses: the pauses before callRetry's retries.
var callRetryPauses = []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second}

// scanBlockRetryPauses: the pauses before rescanFailedBlock scans a failed
// block again (EVM-CATCHUP-1).
var scanBlockRetryPauses = []time.Duration{2 * time.Second, 5 * time.Second}

// scanWalkReserve: the part of the deposit phase the parallel prefetch leaves
// to the in-order walk, which scans a block the prefetch did not get, or got
// a failure for, itself (EVM-CATCHUP-1). It covers scanBlockRetryPauses.
var scanWalkReserve = 8 * time.Second

// errNotFetched: the prefetch ran out of time before this block.
var errNotFetched = errors.New("block not fetched this tick")

// withReserve is ctx ending reserve before ctx's own deadline (ctx itself
// when it has none, or when less than reserve is left).
func withReserve(ctx context.Context, reserve time.Duration) (context.Context, context.CancelFunc) {
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) > reserve {
		return context.WithDeadline(ctx, dl.Add(-reserve))
	}
	return context.WithCancel(ctx)
}

// scanSetKey identifies what a block scan looked for: the vault addresses and
// the tokens. A kept scan result is used only under the same key, so a vault
// generation or token added since is never missed in a block fetched before.
func scanSetKey(cfg EVMBotConfig) string {
	v := make([]string, 0, len(cfg.scanVaults()))
	for _, a := range cfg.scanVaults() {
		v = append(v, strings.ToLower(a))
	}
	sort.Strings(v)
	t := make([]string, 0, len(cfg.Tokens))
	for a, sym := range cfg.Tokens {
		t = append(t, strings.ToLower(a)+"="+sym)
	}
	sort.Strings(t)
	return strings.Join(v, ",") + "|" + strings.Join(t, ",")
}

// rescanFailedBlock scans block h again after each of scanBlockRetryPauses,
// while ctx (the deposit phase) has time, and returns the first success or
// the last failure. now: a failed block before it in this tick was just
// scanned on a retry, so the first attempt goes without a pause (the blocks
// the same throttled burst failed then cost no pause each).
//
// EVM-CATCHUP-1 (testnet 11-18): a scan stopped at its first failed block and
// tried again only on the next ~60 s tick, dropping the blocks the workers had
// already fetched after it. A rate limit that outlasted logsAtRetry's pauses
// (1.75 s) failed about one block a tick, so the scan moved ~5 blocks a minute,
// Ethereum's own pace: after a 3 h outage the bot stayed ~1,000 blocks behind
// for hours. The BTC bot retries the block it failed on after a short sleep
// and goes on (cmd/mapping-bot main loop, SleepInterval), and THORChain's
// block scanner does the same after block_height_discover_back_off (5 s); this
// is that, inside the tick. The block is retried alone, after the parallel
// burst that the rate limit answered. Only a success is returned as a
// success: a block that keeps failing still stops the scan (B-R2).
func rescanFailedBlock(ctx context.Context, rpc *ethRPC, h uint64, cfg EVMBotConfig, sr blockScanEntry, now bool) blockScanEntry {
	if len(scanBlockRetryPauses) == 0 || ctx.Err() != nil {
		return sr
	}
	if now {
		res, err := scanBlockSafe(rpc, h, cfg.scanVaults(), cfg.Tokens)
		if err == nil {
			return blockScanEntry{result: res}
		}
		sr = blockScanEntry{result: res, err: err}
	}
	for i, pause := range scanBlockRetryPauses {
		slog.Warn("EVM-CATCHUP-1: block scan failed, scanning it again", "block", h, "attempt", i+1, "pause", pause, "err", sr.err)
		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return sr
		}
		res, err := scanBlockSafe(rpc, h, cfg.scanVaults(), cfg.Tokens)
		sr = blockScanEntry{result: res, err: err}
		if err == nil {
			return sr
		}
	}
	return sr
}

// forEachParallel runs f(0..n-1) on up to workers goroutines and returns the
// first error, or ctx's once it ends; no new f starts after either. A panic
// in f (hostile RPC data) is that index's error: recover does not cross
// goroutines, so it would otherwise kill the bot (C-ER1).
func forEachParallel(ctx context.Context, n, workers int, f func(i int) error) error {
	if workers > n {
		workers = n
	}
	var (
		next  atomic.Int64
		mu    sync.Mutex
		first error
		wg    sync.WaitGroup
	)
	fail := func(err error) {
		mu.Lock()
		if first == nil {
			first = err
		}
		mu.Unlock()
	}
	failed := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return first != nil
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !failed() && ctx.Err() == nil {
				i := int(next.Add(1) - 1)
				if i >= n {
					return
				}
				if err := func() (err error) {
					defer func() {
						if r := recover(); r != nil {
							err = fmt.Errorf("panic at index %d: %v", i, r)
						}
					}()
					return f(i)
				}(); err != nil {
					fail(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if first != nil {
		return first
	}
	return ctx.Err()
}

// confirmSpendPayload encodes a ConfirmSpendRequest from the two proofs' nodes.
func confirmSpendPayload(blockHeight uint64, txIndex int, txProofNodes, rcptProofNodes [][]byte, ps *PendingSpend) (json.RawMessage, error) {
	req := confirmSpendRequest{
		BlockHeight:  blockHeight,
		TxIndex:      uint64(txIndex),
		TxProof:      base64.StdEncoding.EncodeToString(bytes.Join(txProofNodes, nil)),
		ReceiptProof: base64.StdEncoding.EncodeToString(bytes.Join(rcptProofNodes, nil)),
		IntentNonce:  ps.Nonce,
		IntentTo:     ps.To,
		IntentAmount: ps.Amount.String(),
		IntentAsset:  ps.Asset,
	}

	data, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("confirmSpend marshal: %w", err)
	}
	return data, nil
}

func encodeReceiptRLP(r *receiptForProof) []byte {
	status := hexToUint64(r.Status)
	cumGas := hexToUint64(r.CumulativeGasUsed)
	bloom := hexToBytes(r.LogsBloom)

	// CC-1 (H-F2 receipt leg): receipt-trie byte-string fields (bloom, log
	// address, log topics, log data) MUST be RLP-encoded VERBATIM. The previous
	// encodeRLPBytes stripped leading zero bytes, so the reconstructed receipts
	// root != header.ReceiptsRoot and the contract receipt-proof verify
	// (handlers.go:592-599) reverted on ~every withdrawal (guaranteed for ETH:
	// a no-log receipt's all-zero 256-byte bloom became 0x80 instead of the
	// canonical 0xb9 0x01 0x00 <256B>). rlpEncodeRaw is byte-identical to the
	// contract's rlp.EncodeBytes (evm-mapping-contract/contract/rlp/encode.go:5)
	// used by the contract monitor's EncodeReceipt (monitor/receipt.go:62-102).
	// The integer fields keep their integer-RLP encoders: status via
	// encodeRLPByte (0->0x80, 1->0x01) and cumulativeGasUsed via
	// rlpEncodeUint64Bytes — both match rlp.EncodeUint64.
	logItems := make([][]byte, len(r.Logs))
	for i, log := range r.Logs {
		addr := hexToBytes(log.Address)
		topicItems := make([][]byte, len(log.Topics))
		for j, t := range log.Topics {
			topicItems[j] = rlpEncodeRaw(hexToBytes(t))
		}
		topicsList := encodeRLPList(concatBytes(topicItems...))
		data := hexToBytes(log.Data)
		logItems[i] = encodeRLPList(concatBytes(
			rlpEncodeRaw(addr),
			topicsList,
			rlpEncodeRaw(data),
		))
	}
	logsList := encodeRLPList(concatBytes(logItems...))

	receiptBody := concatBytes(
		encodeRLPByte(byte(status)),
		rlpEncodeUint64Bytes(cumGas),
		rlpEncodeRaw(bloom),
		logsList,
	)
	receiptRLP := encodeRLPList(receiptBody)

	txType := hexToUint64(r.Type)
	if txType > 0 {
		typed := make([]byte, 1+len(receiptRLP))
		typed[0] = byte(txType)
		copy(typed[1:], receiptRLP)
		return typed
	}
	return receiptRLP
}

func rlpEncodeUint64(v uint64) []byte {
	if v == 0 {
		return []byte{0x80}
	}
	if v < 128 {
		return []byte{byte(v)}
	}
	var buf [8]byte
	i := 7
	for v > 0 {
		buf[i] = byte(v)
		v >>= 8
		i--
	}
	b := buf[i+1:]
	out := make([]byte, 1+len(b))
	out[0] = 0x80 + byte(len(b))
	copy(out[1:], b)
	return out
}

func rlpEncodeUint64Bytes(v uint64) []byte {
	return rlpEncodeUint64(v)
}

// ---------------------------------------------------------------------------
// Inline MPT trie — ported from monitor/trie.go.
// ---------------------------------------------------------------------------

func rlpEncodeRaw(b []byte) []byte {
	if len(b) == 1 && b[0] <= 0x7f {
		return b
	}
	if len(b) <= 55 {
		out := make([]byte, 1+len(b))
		out[0] = 0x80 + byte(len(b))
		copy(out[1:], b)
		return out
	}
	lenBytes := encodeLength(len(b))
	out := make([]byte, 1+len(lenBytes)+len(b))
	out[0] = 0xb7 + byte(len(lenBytes))
	copy(out[1:], lenBytes)
	copy(out[1+len(lenBytes):], b)
	return out
}

func rlpEncodeRawList(items ...[]byte) []byte {
	var payload []byte
	for _, item := range items {
		payload = append(payload, item...)
	}
	return encodeRLPList(payload)
}

type mptNode interface {
	mptHash() []byte
	mptEncode() []byte
}

type mptLeaf struct {
	keyNibbles []byte
	value      []byte
}

type mptBranch struct {
	children [16]mptNode
	value    []byte
}

type mptExtension struct {
	keyNibbles []byte
	child      mptNode
}

func (n *mptLeaf) mptEncode() []byte {
	compact := nibblesToCompact(n.keyNibbles, true)
	return rlpEncodeRawList(rlpEncodeRaw(compact), rlpEncodeRaw(n.value))
}

func (n *mptLeaf) mptHash() []byte {
	enc := n.mptEncode()
	if len(enc) < 32 {
		return enc
	}
	return keccak256(enc)
}

func (n *mptBranch) mptEncode() []byte {
	items := make([][]byte, 17)
	for i := 0; i < 16; i++ {
		if n.children[i] == nil {
			items[i] = rlpEncodeRaw(nil)
		} else {
			childEnc := n.children[i].mptEncode()
			if len(childEnc) < 32 {
				items[i] = childEnc
			} else {
				items[i] = rlpEncodeRaw(keccak256(childEnc))
			}
		}
	}
	items[16] = rlpEncodeRaw(n.value)
	return rlpEncodeRawList(items...)
}

func (n *mptBranch) mptHash() []byte {
	return keccak256(n.mptEncode())
}

func (n *mptExtension) mptEncode() []byte {
	compact := nibblesToCompact(n.keyNibbles, false)
	childEnc := n.child.mptEncode()
	var childRef []byte
	if len(childEnc) < 32 {
		childRef = childEnc
	} else {
		childRef = rlpEncodeRaw(keccak256(childEnc))
	}
	return rlpEncodeRawList(rlpEncodeRaw(compact), childRef)
}

func (n *mptExtension) mptHash() []byte {
	return keccak256(n.mptEncode())
}

func nibblesToCompact(nibbles []byte, isLeaf bool) []byte {
	var prefix byte
	if isLeaf {
		prefix = 2
	}
	odd := len(nibbles) % 2
	if odd == 1 {
		prefix |= 1
	}
	var compact []byte
	if odd == 1 {
		compact = append(compact, (prefix<<4)|nibbles[0])
		for i := 1; i < len(nibbles); i += 2 {
			compact = append(compact, (nibbles[i]<<4)|nibbles[i+1])
		}
	} else {
		compact = append(compact, prefix<<4)
		for i := 0; i < len(nibbles); i += 2 {
			compact = append(compact, (nibbles[i]<<4)|nibbles[i+1])
		}
	}
	return compact
}

func keyToNibbles(key []byte) []byte {
	nibbles := make([]byte, len(key)*2)
	for i, b := range key {
		nibbles[i*2] = b >> 4
		nibbles[i*2+1] = b & 0x0f
	}
	return nibbles
}

func mptBuildTrie(keys [][]byte, values [][]byte) mptNode {
	if len(keys) == 0 {
		return nil
	}
	nibbleKeys := make([][]byte, len(keys))
	for i, k := range keys {
		nibbleKeys[i] = keyToNibbles(k)
	}
	return mptBuildNode(nibbleKeys, values, 0)
}

func mptBuildNode(keys [][]byte, values [][]byte, depth int) mptNode {
	if len(keys) == 0 {
		return nil
	}
	if len(keys) == 1 {
		return &mptLeaf{keyNibbles: keys[0][depth:], value: values[0]}
	}
	commonLen := mptCommonPrefixLen(keys, depth)
	if commonLen > 0 {
		return &mptExtension{
			keyNibbles: keys[0][depth : depth+commonLen],
			child:      mptBuildNode(keys, values, depth+commonLen),
		}
	}
	branch := &mptBranch{}
	for nibble := byte(0); nibble < 16; nibble++ {
		var subKeys [][]byte
		var subVals [][]byte
		for i, k := range keys {
			if depth < len(k) && k[depth] == nibble {
				subKeys = append(subKeys, k)
				subVals = append(subVals, values[i])
			}
		}
		if len(subKeys) > 0 {
			branch.children[nibble] = mptBuildNode(subKeys, subVals, depth+1)
		}
	}
	for i, k := range keys {
		if len(k) == depth {
			branch.value = values[i]
		}
	}
	return branch
}

func mptCommonPrefixLen(keys [][]byte, depth int) int {
	if len(keys) <= 1 {
		return 0
	}
	first := keys[0]
	maxLen := len(first) - depth
	for _, k := range keys[1:] {
		kLen := len(k) - depth
		if kLen < maxLen {
			maxLen = kLen
		}
	}
	common := 0
	for i := 0; i < maxLen; i++ {
		match := true
		for _, k := range keys[1:] {
			if k[depth+i] != first[depth+i] {
				match = false
				break
			}
		}
		if !match {
			break
		}
		common++
	}
	return common
}

func mptGenerateProof(root mptNode, key []byte) [][]byte {
	nibbles := keyToNibbles(key)
	var proof [][]byte
	mptCollectProof(root, nibbles, 0, &proof)
	return proof
}

func mptCollectProof(node mptNode, nibbles []byte, depth int, proof *[][]byte) {
	if node == nil {
		return
	}
	*proof = append(*proof, node.mptEncode())
	switch n := node.(type) {
	case *mptLeaf:
		// leaf is terminal
	case *mptBranch:
		if depth < len(nibbles) {
			child := n.children[nibbles[depth]]
			if child != nil {
				mptCollectProof(child, nibbles, depth+1, proof)
			}
		}
	case *mptExtension:
		mptCollectProof(n.child, nibbles, depth+len(n.keyNibbles), proof)
	}
}

func mptTrieRoot(root mptNode) []byte {
	if root == nil {
		return keccak256(rlpEncodeRaw(nil))
	}
	return root.mptHash()
}

func buildMPTProof(keys, values [][]byte, targetIndex int) (root []byte, proof [][]byte, targetValue []byte) {
	if targetIndex < 0 || targetIndex >= len(values) || len(keys) != len(values) {
		return nil, nil, nil
	}
	trie := mptBuildTrie(keys, values)
	root = mptTrieRoot(trie)
	targetKey := rlpEncodeUint64(uint64(targetIndex))
	proof = mptGenerateProof(trie, targetKey)
	targetValue = values[targetIndex]
	return root, proof, targetValue
}

// ---------------------------------------------------------------------------
// RunLoop — the main bot loop.
// ---------------------------------------------------------------------------

func RunLoop(ctx context.Context, cfg EVMBotConfig, ethKey *ecdsa.PrivateKey, did dids.EthDID) error {
	cfg.VaultsUnknown = true // RESTART-VAULTS-1: no deposit scan until the vault set is read
	rpc := newEthRPC(cfg.EthRPC)
	gql := newVSCGraphQL(cfg.GraphQLURLs)
	cp := loadCheckpoint(cfg.CheckpointFile)

	// MED-91 (M32-NEW-9): take an exclusive lock so a second bot instance
	// pointed at the same checkpoint cannot double-broadcast at the same nonce.
	lockFile, err := acquireCheckpointLock(cfg.CheckpointFile)
	if err != nil {
		return fmt.Errorf("checkpoint lock: %w", err)
	}
	defer lockFile.Close()

	submitter := &l2Submitter{
		ethKey: ethKey,
		did:    did,
		gql:    gql,
		cfg:    cfg,
	}

	// EVM contract creates key with ID "primary" (BTC contract uses "main")
	tssKeyID := cfg.ContractID + "-primary"

	checkRelayerRegistered(ctx, gql, cfg.ContractID, did.String())

	// A18: the contract credits only deposits to its TSS key's address, so that
	// address is the vault. MED-4 used to only log a mismatch with
	// VAULT_ADDRESS, and the bot then scanned for deposits the contract
	// refuses. Wait for keygen, and refuse a VAULT_ADDRESS that differs.
	vault, err := waitForTssVault(ctx, gql, submitter, cfg.ContractID, tssKeyID, cfg.VaultAddress, cfg.PollInterval)
	if err != nil {
		return err
	}
	cfg.VaultAddress = vault

	if err := checkChainID(ctx, rpc, gql, cfg.ContractID); err != nil {
		return err
	}
	if err := startBlock(ctx, gql, cp, cfg); err != nil {
		return err
	}
	slog.Info("MagiDeposit address (RP-7)", "address", depositContractAddress(vault), "v2", depositContractAddressV2(vault))

	health := newBotHealth(cfg.PollInterval)
	deadLetterRetryQueue = newDeadLetterRetries(os.Getenv("OPS_API_KEY"))
	deadLetterRetryQueue.isDeadLetter = cp.isDeadLettered
	if addr := os.Getenv("HEALTH_ADDR"); addr != "" {
		go serveHealth(addr, health, deadLetterRetryQueue)
	}

	slog.Info("loaded checkpoint", "lastBlock", cp.LastScannedBlock, "pendingTxs", len(cp.SentWithdrawals))

	pausedSeen := false
	for {
		select {
		case <-ctx.Done():
			cp.save(cfg.CheckpointFile)
			return ctx.Err()
		default:
		}

		// I-13 (testnet 11-04 05:07-05:28): a paused bridge refuses maps,
		// unmaps, drains, vault ops and refund confirms, and the bot used to
		// skip the whole tick (MED-51, backing off to 10 min), so it also
		// stopped confirming paid withdrawals, attesting headers, re-posting
		// signed withdrawals and reporting custody and theft (the reporter is
		// what sets the theft halt), and saw the unpause up to 10 min late.
		// Now only the refused calls are skipped, at the normal interval.
		pauseCtx, pauseCancel := context.WithTimeout(ctx, 15*time.Second)
		paused, pErr := fetchContractPaused(pauseCtx, gql, cfg.ContractID)
		pauseCancel()
		cfg.Paused = pErr == nil && paused
		if cfg.Paused != pausedSeen {
			if cfg.Paused {
				slog.Warn("I-13: the bridge is paused: maps, drains and vault ops wait; confirms of paid withdrawals, attestations and the custody/theft reporter go on")
			} else {
				slog.Info("I-13: the bridge is unpaused")
			}
			pausedSeen = cfg.Paused
		}

		// TOKEN-RATE-1: before anything that issues a payout, so the first one
		// after a new header pays its gas at that block's ETH price.
		if !cfg.Paused {
			ownBudget(ctx, tokenRateBudget, func(c context.Context) { driveTokenRatesSafe(c, rpc, gql, submitter, cfg) })
		}

		loopCtx, loopCancel := context.WithTimeout(ctx, 60*time.Second)

		// A01: follow the bridge's vault generations. The active generation's
		// address and key serve withdrawals; every fund-holding generation's
		// address is scanned for deposits.
		var view vaultView
		v, vErr := fetchVaultView(loopCtx, gql, cfg.ContractID)
		if vErr != nil {
			slog.Warn("A01: vault registry unreadable; rotation ops wait", "err", vErr)
		}
		// RESTART-VAULTS-1. Unread in this round counts as unknown too: scanning on with
		// the old set would leave out the vault that has just come into use.
		cfg.VaultsUnknown = !vaultSetKnown(v, vErr, cp)
		if vErr == nil && v.Registry && v.Active != nil && v.Active.Address != "" {
			view = v
			if !strings.EqualFold(cfg.VaultAddress, v.Active.Address) {
				slog.Info("vault generation is active", "generation", v.Active.Gen, "vault", v.Active.Address, "key", v.Active.KeyID)
			}
			cfg.VaultAddress, cfg.ActiveGen, cfg.Vaults, tssKeyID = v.Active.Address, v.Active.Gen, v.fundHolding(), v.Active.KeyID
			cfg.VaultGens = v.Gens
		}

		// BOT-DEADLETTER-PURGE-STUCK-1: dead letters near their generation's purge
		notePurgeAlarms(loopCtx, gql, cp, cfg)
		gql.rankByHead(loopCtx) // I-39
		err := runOnceSafe(loopCtx, rpc, gql, submitter, cp, cfg, tssKeyID)
		if err != nil {
			slog.Error("loop tick failed", "err", err)
		}
		submitter.rebroadcastStalled(loopCtx) // I-8
		loopCancel()
		// OQ-11 (I-34, testnet 11-05 01:32): after a tick overran its 60 s on a slow
		// scan block, the rotation step and the custody reporter ran on the expired
		// context and did nothing (a reporter round lost for 10 min). Each now gets
		// its own budget from the loop's parent context (a stop still ends them), as
		// the BTC bot runs HandleVaultRotation each cycle outside the scan's deadline.
		if !cfg.Paused { // every vault op is pause-gated (BTC bot BOT-PAUSE-1)
			ownBudget(ctx, stepBudget, func(c context.Context) { driveVaultRotationSafe(c, rpc, gql, submitter, cp, cfg, view) })
		}
		ownBudget(ctx, stepBudget, func(c context.Context) { driveReporterSafe(c, rpc, gql, submitter, cfg, view) }) // B6

		if err == nil && cfg.Paused {
			err = errors.New("contract is paused")
		}
		health.recordTick(time.Now(), err, cp)
		if health.due(time.Now()) {
			hctx, hcancel := context.WithTimeout(ctx, 30*time.Second)
			cp.mu.Lock()
			wantSince := cp.WantProofSince
			cp.mu.Unlock()
			health.check(hctx, time.Now(), gql, rpc, cfg.ContractID, cfg.healthKeys(tssKeyID), did.String(), cfg.scanVaults(), cfg.Tokens, wantSince, cfg.depositVaultsWithPending(hctx, gql))
			hcancel()
		}

		cp.save(cfg.CheckpointFile)

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(cfg.PollInterval):
		}
	}
}

// stepBudget is the rotation step's and the reporter's own deadline per tick.
const stepBudget = 60 * time.Second

// ownBudget runs f on its own deadline d under parent (OQ-11): a step after a
// slow part of the tick does not inherit that part's expired context.
func ownBudget(parent context.Context, d time.Duration, f func(context.Context)) {
	c, cancel := context.WithTimeout(parent, d)
	defer cancel()
	f(c)
}

// runOnceSafe wraps runOnce with a panic recover. MED-46 (EVM-B-M6): a latent
// panic in any tick stage (hostile RPC, malformed data, nil deref) would
// otherwise kill the bot and halt the bridge. Recover, log, and let the loop
// retry on the next tick.
func runOnceSafe(
	ctx context.Context,
	rpc *ethRPC,
	gql *vscGraphQL,
	submitter *l2Submitter,
	cp *Checkpoint,
	cfg EVMBotConfig,
	tssKeyID string,
) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("recovered panic in runOnce: %v", r)
			slog.Error("recovered from panic in tick — bot continues", "panic", r)
		}
	}()
	return runOnce(ctx, rpc, gql, submitter, cp, cfg, tssKeyID)
}

// fetchTssVault returns the ETH address of the bridge's TSS key when the key
// holds one the way the contract reads it (mapping.TssVaultAddress): active,
// or deprecated and renewable. ok=false: no key yet (before keygen), a retired
// key, or a public key that is not a secp256k1 point.
func fetchTssVault(ctx context.Context, gql *vscGraphQL, tssKeyID string) (vault, pubHex string, active, ok bool, err error) {
	data, err := gql.query(ctx,
		`query GetKey($id: String!){ getTssKey(keyId: $id){ status public_key } }`,
		map[string]interface{}{"id": tssKeyID},
	)
	if err != nil {
		return "", "", false, false, err
	}
	var parsed struct {
		GetTssKey *struct {
			Status    string `json:"status"`
			PublicKey string `json:"public_key"`
		} `json:"getTssKey"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		return "", "", false, false, err
	}
	k := parsed.GetTssKey
	if k == nil || (k.Status != "active" && k.Status != "deprecated") {
		return "", "", false, false, nil
	}
	addr, ok := tssPubKeyToAddress(k.PublicKey)
	return addr, strings.ToLower(strings.TrimPrefix(k.PublicKey, "0x")), k.Status == "active", ok, nil
}

// waitForTssVault blocks until the bridge's TSS key exists and the contract
// treats its address as the vault, and returns that address. A configured
// VAULT_ADDRESS that is a different address is an error: the bot would watch an
// address the contract does not credit.
//
// E23: the contract refuses deposits to the key's address until the key has
// signed the vault check message and someone has shown it the signature
// (account-mapping mapping/vaultcheck.go). While it waits the bot does both
// (driveVaultCheck), so a fresh bridge goes live on its own.
//
// CG-A4: once the bridge has rotated, the vault is the registry's active
// generation, and it is taken from there. Generation 0's key ("-primary") is no
// longer renewed once that generation holds nothing, and is retired; waiting on
// it kept a restarted bot from ever starting. A registry with an Active
// generation exists only after that generation passed its check (attestVault
// for generation 0, activateKey for later ones), so the vault is live.
func waitForTssVault(ctx context.Context, gql *vscGraphQL, sub *l2Submitter, contractID, tssKeyID, configured string, poll time.Duration) (string, error) {
	var vc vaultCheckTimes
	for {
		rctx, rcancel := context.WithTimeout(ctx, 15*time.Second)
		view, verr := fetchVaultView(rctx, gql, contractID)
		rcancel()
		if verr == nil && view.Registry && view.Active != nil && view.Active.Address != "" {
			return registryVault(view, configured)
		}
		qctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		vault, pub, active, ok, err := fetchTssVault(qctx, gql, tssKeyID)
		cancel()
		switch {
		case err != nil:
			slog.Warn("A18: could not fetch the TSS key (retrying)", "keyId", tssKeyID, "err", err)
		case !ok:
			slog.Info("A18: waiting for the bridge's TSS key", "keyId", tssKeyID)
		case configured != "" && !strings.EqualFold(vault, configured):
			return "", fmt.Errorf("VAULT_ADDRESS %s is not the bridge's TSS key address %s; the contract credits only deposits to the key's address", configured, vault)
		default:
			dctx, dcancel := context.WithTimeout(ctx, time.Minute)
			live, derr := driveVaultCheck(dctx, gql, sub, contractID, tssKeyID, vault, pub, active, &vc)
			dcancel()
			if live {
				slog.Info("A18: vault is the TSS key's address", "keyId", tssKeyID, "vault", vault)
				return vault, nil
			}
			if derr != nil {
				slog.Warn("E23: vault check step failed (retrying)", "vault", vault, "err", derr)
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(poll):
		}
	}
}

// registryVault is the active generation's address of a rotated bridge. A
// configured VAULT_ADDRESS must be one of the bridge's fund-holding addresses
// (the contract credits deposits to every one of them); one that is not the
// active generation's is logged, and the active one is used, as the main loop
// does on every tick.
func registryVault(view vaultView, configured string) (string, error) {
	active := view.Active.Address
	if configured != "" && !strings.EqualFold(configured, active) {
		known := false
		for _, a := range view.fundHolding() {
			if strings.EqualFold(a, configured) {
				known = true
			}
		}
		if !known {
			return "", fmt.Errorf("VAULT_ADDRESS %s is not an address of the bridge's vault (active generation %d is %s); the contract credits only deposits to its vault generations", configured, view.Active.Gen, active)
		}
		slog.Warn("CG-A4: VAULT_ADDRESS is an older vault generation's address; using the active generation's", "configured", configured, "generation", view.Active.Gen, "vault", active)
	}
	// The same line as the key path: devnet tests and operators wait for it.
	slog.Info("A18: vault is the TSS key's address", "keyId", view.Active.KeyID, "generation", view.Active.Gen, "vault", active)
	return active, nil
}

// vaultCheckRetry is how long the bot waits for the TSS group's check
// signature before asking for it again (the node keeps one request per
// message, so a repeat only costs the call's RC).
const vaultCheckRetry = 10 * time.Minute

// vaultAttestRetry: after submitting attestVault, how long the bot waits for
// the contract to show the key verified before attesting again (B-R6: it
// attested on every poll until the first call landed).
const vaultAttestRetry = 2 * time.Minute

// vaultCheckTimes: when driveVaultCheck last asked for the check signature
// (or warned about a deprecated key) and last attested it.
type vaultCheckTimes struct {
	requested, attested time.Time
}

// vaultCheckDigest mirrors account-mapping mapping.VaultCheckDigest: the
// personal_sign digest of the text naming the contract, its L1 chain and the key.
func vaultCheckDigest(contractID string, chainID uint64, pubHex string) []byte {
	msg := "magi evm vault check-signature v1:" + contractID + ":" + strconv.FormatUint(chainID, 10) + ":" + pubHex
	return ethCrypto.Keccak256([]byte("\x19Ethereum Signed Message:\n" + strconv.Itoa(len(msg)) + msg))
}

// driveVaultCheck reports whether the contract has verified the key pub. If
// not, it attests the key's check signature once the TSS group has produced
// it, or asks for one (again after vaultCheckRetry).
func driveVaultCheck(ctx context.Context, gql *vscGraphQL, sub *l2Submitter, contractID, tssKeyID, vault, pub string, active bool, vc *vaultCheckTimes) (bool, error) {
	st, err := gql.fetchContractState(ctx, contractID, []string{"vaultok", "chainid"})
	if err != nil {
		return false, err
	}
	if st["vaultok"] != "" && strings.EqualFold(st["vaultok"], pub) {
		return true, nil
	}
	if !active {
		// B-R6: the contract takes requestVaultCheck and attestVault only for
		// an active key, so for a deprecated one both calls fail on chain and
		// only burn RC. Its vault was never verified: deposits stay refused
		// until the key is renewed.
		if time.Since(vc.requested) >= vaultCheckRetry {
			slog.Warn("E23: the bridge's TSS key is deprecated and its vault was never verified; waiting for a renewed key",
				"keyId", tssKeyID, "vault", vault)
			vc.requested = time.Now()
		}
		return false, nil
	}
	chainID, _ := strconv.ParseUint(st["chainid"], 10, 64)
	if chainID == 0 {
		chainID = 1 // the contract's chainId() default
	}
	digest := hex.EncodeToString(vaultCheckDigest(contractID, chainID, pub))
	sigs, err := gql.fetchTssSignatures(ctx, tssKeyID, []string{digest})
	if err != nil {
		return false, err
	}
	if sig, ok := sigs[digest]; ok {
		if time.Since(vc.attested) < vaultAttestRetry {
			return false, nil // the last attest has not landed yet
		}
		rsv, err := vaultCheckRSV(sig.Bytes, digest, vault)
		if err != nil {
			return false, err
		}
		payload, _ := json.Marshal(map[string]string{"signature": hex.EncodeToString(rsv)})
		tx, err := sub.callWithRetry(ctx, contractID, "attestVault", payload, 3)
		if err == nil {
			vc.attested = time.Now()
			slog.Info("E23: attested the vault key's check signature", "vault", vault, "tx", tx)
		}
		return false, err // live once the call lands; the next poll reads it
	}
	if time.Since(vc.requested) < vaultCheckRetry {
		return false, nil
	}
	tx, err := sub.callWithRetry(ctx, contractID, "requestVaultCheck", json.RawMessage(`{}`), 3)
	if err != nil {
		return false, err
	}
	vc.requested = time.Now()
	slog.Info("E23: asked the TSS key to sign the vault check message", "vault", vault, "tx", tx)
	return false, nil
}

// vaultCheckRSV turns the TSS group's DER signature over digestHex into the
// r||s||v attestVault takes: s low (the contract recovers strictly) and the v
// that recovers vault.
func vaultCheckRSV(der []byte, digestHex, vault string) ([]byte, error) {
	r, s, err := parseDERSignature(der)
	if err != nil {
		return nil, err
	}
	n := ethCrypto.S256().Params().N
	if sv := new(big.Int).SetBytes(s); sv.Cmp(new(big.Int).Rsh(n, 1)) > 0 {
		s = sv.Sub(n, sv).FillBytes(make([]byte, 32))
	}
	digest, _ := hex.DecodeString(digestHex)
	for v := byte(0); v < 2; v++ {
		sig := append(append(append([]byte{}, r...), s...), v)
		if pub, err := ethCrypto.SigToPub(digest, sig); err == nil && strings.EqualFold(ethCrypto.PubkeyToAddress(*pub).Hex(), vault) {
			return sig, nil
		}
	}
	return nil, errors.New("the TSS signature over the vault check message does not recover the vault")
}

// tssPubKeyToAddress derives the lowercase 0x ETH address from a hex-encoded
// secp256k1 public key (uncompressed 65-byte or compressed 33-byte). Returns
// ok=false if the encoding is not a recognized secp256k1 pubkey.
func tssPubKeyToAddress(pk string) (string, bool) {
	pk = strings.TrimPrefix(strings.TrimPrefix(pk, "0x"), "0X")
	raw, err := hex.DecodeString(pk)
	if err != nil {
		return "", false
	}
	switch len(raw) {
	case 65:
		pub, err := ethCrypto.UnmarshalPubkey(raw)
		if err != nil {
			return "", false
		}
		return strings.ToLower(ethCrypto.PubkeyToAddress(*pub).Hex()), true
	case 33:
		pub, err := ethCrypto.DecompressPubkey(raw)
		if err != nil {
			return "", false
		}
		return strings.ToLower(ethCrypto.PubkeyToAddress(*pub).Hex()), true
	default:
		return "", false
	}
}

func runOnce(
	ctx context.Context,
	rpc *ethRPC,
	gql *vscGraphQL,
	submitter *l2Submitter,
	cp *Checkpoint,
	cfg EVMBotConfig,
	tssKeyID string,
) error {
	// ---------------------------------------------------------------
	// STEP 1: Get finalized block height from Ethereum
	// ---------------------------------------------------------------
	finalized, err := rpc.getFinalizedBlock()
	if err != nil {
		return fmt.Errorf("get finalized block: %w", err)
	}

	// ---------------------------------------------------------------
	// STEP 2-3: Scan finalized blocks for deposits.
	// RP-9: the verifier stores a header only for blocks the bridge uses, so
	// the scan runs to the finalized block; a block's deposits are parked
	// (WaitingDeposits) and mapped once its header is stored (handleHeaderNeeds
	// asks for it). Blocks without deposits need no header.
	// TICKSTALL-1: every deposit block is parked, also one whose header is
	// already stored (it is mapped below in the same tick), so each block is
	// scanned once: re-scanning an unfinished block every tick cost a receipt
	// call per deposit and could use up the deposit phase before any mapping.
	// ---------------------------------------------------------------
	scanUpTo := finalized
	const maxBlocksPerTick = 100
	if scanUpTo > cp.LastScannedBlock+maxBlocksPerTick {
		scanUpTo = cp.LastScannedBlock + maxBlocksPerTick
	}

	// TICKSTALL-1: scanning and mapping deposits get at most
	// depositPhaseBudget of the tick, so the withdrawal, confirmation and
	// header steps below always run with time left. A block not finished in
	// time keeps its progress and continues next tick.
	depCtx, depCancel := context.WithTimeout(ctx, depositPhaseBudget)
	defer depCancel()
	cp.mu.Lock()
	cp.depositWork = false
	cp.mu.Unlock()

	// MED-47 (EVM-B-M7): scanBlock issues many serial RPC calls per block
	// (1 eth_getBlockByNumber + N eth_getLogs + per-log receipt lookups). Done
	// strictly serially across up to maxBlocksPerTick blocks, this is the tick's
	// dominant latency and can starve the 60s loopCtx. scanBlock is read-only on
	// the RPC (http.Client is concurrency-safe) and stateless per block, so we
	// PREFETCH the scan results concurrently with a bounded worker pool, then
	// process them below in STRICT block order. The checkpoint-advancement and
	// stop-at-first-failure semantics are unchanged — only the I/O is parallel.
	// RESCAN-STARVE-1 (devnet BB2, 11-13): map the deposits already parked
	// first, then scan with what is left of the deposit phase. A bot far behind
	// (restarted with an empty checkpoint, or on a slow RPC) used to spend the
	// whole phase scanning every tick, so deposits parked with their header
	// stored were never mapped until the scan caught up, and retireVault waited
	// on them (I-26). Mapping the parked deposits is finite work; the scan of a
	// moving chain is not, so the finite work goes first and the scan keeps the
	// rest (no fixed cap: a fixed share slowed every catch-up). Deposits the
	// scan finds below are mapped in the same tick if time is left. This first
	// pass gets at most half the phase: a parked block whose maps keep failing
	// is retried every tick (it is not dead-lettered), and with no bound it and
	// a slow RPC could hold the scan still instead.
	if !cfg.Paused { // I-13: a paused bridge refuses maps; the found deposits stay parked
		cp.noteBotRC(ctx, gql, submitter.did.String(), cfg.RcLimit)
		if !cfg.VaultsUnknown { // RESTART-VAULTS-1: its rescan watches cfg.scanVaults()
			requeueDeadLetters(rpc, cp, cfg, deadLetterRetryQueue) // P7: operator retries
			requeueLateDeposits(cp, cfg)
		}
		parkedCtx, parkedCancel := context.WithTimeout(depCtx, depositPhaseBudget/2)
		mapWaitingDeposits(parkedCtx, rpc, gql, submitter, cp, cfg, 0)
		parkedCancel()
	}
	scanFrom := cp.LastScannedBlock + 1
	// RESTART-VAULTS-1 (audit 11-18): cfg.Vaults (every fund-holding
	// generation's address) is filled only by a successful registry read. Until
	// one after a start, scanVaults falls back to the configured active address,
	// so a deposit to an older generation that still holds funds would be
	// scanned past, never parked, and lost at that generation's purge. Scan
	// nothing until the vault set is known; the blocks stay unscanned.
	if cfg.VaultsUnknown {
		slog.Warn("RESTART-VAULTS-1: the vault registry could not be read; not scanning for deposits until it is", "next_block", scanFrom)
		scanUpTo = cp.LastScannedBlock
	}
	// EVM-CATCHUP-1: blocks fetched on an earlier tick are kept (cp.scanned),
	// so the prefetch asks only for the rest, and it stops feeding blocks
	// scanWalkReserve before the phase ends so the walk below has time to scan
	// a block itself.
	scanKey := scanSetKey(cfg)
	cp.mu.Lock()
	if cp.scanned == nil || cp.scannedFor != scanKey {
		cp.scanned, cp.scannedFor = map[uint64][]detectedDeposit{}, scanKey
	}
	for h := range cp.scanned {
		if h <= cp.LastScannedBlock || h > scanUpTo {
			delete(cp.scanned, h)
		}
	}
	var need []uint64
	for h := scanFrom; h <= scanUpTo; h++ {
		if _, ok := cp.scanned[h]; !ok {
			need = append(need, h)
		}
	}
	cp.mu.Unlock()
	var scanResults map[uint64]blockScanEntry
	if len(need) > 0 {
		// While the RPC refuses calls the prefetch backs off to fewer workers,
		// down to one block at a time in order, as the BTC bot and THORChain's
		// Ethereum scanner always scan: parallel workers would only take the
		// scarce calls from the block the walk needs next. A failed block
		// halves the workers for the next tick, a clean tick doubles them, up
		// to maxScanWorkers.
		workers := cp.scanWorkers
		if workers < 1 || workers > maxScanWorkers {
			workers = maxScanWorkers
		}
		pctx, pcancel := withReserve(depCtx, scanWalkReserve)
		scanResults = scanHeightsParallel(pctx, rpc, need, cfg, workers)
		pcancel()
		failed := 0
		cp.mu.Lock()
		for h, e := range scanResults {
			if e.err == nil && e.result != nil {
				cp.scanned[h] = e.result.Deposits
				cp.noteVaultTxsLocked(e.result.VaultTxs)
			} else {
				failed++
			}
		}
		switch {
		case failed > 0:
			cp.scanWorkers = max(1, workers/2)
		case workers < maxScanWorkers:
			cp.scanWorkers = min(maxScanWorkers, 2*workers)
		}
		cp.mu.Unlock()
		if failed > 0 && workers > 1 {
			slog.Warn("EVM-CATCHUP-1: blocks failed while scanning in parallel; fewer scan workers next tick", "failed", failed, "workers", workers, "next", max(1, workers/2))
		}
	}

	var tokenMins map[string]*big.Int
	minsRead := false
	rescued := false // a failed block of this tick scanned on a retry: the rate limit has passed
	for h := cp.LastScannedBlock + 1; h <= scanUpTo; h++ {
		cp.mu.Lock()
		deps, have := cp.scanned[h]
		cp.mu.Unlock()
		if !have {
			// Not fetched yet (the prefetch ran out of time) or failed: scan it
			// here, in order, as the BTC bot does with the block it is on.
			sr, tried := scanResults[h]
			if !tried {
				sr = blockScanEntry{err: errNotFetched}
			}
			sr = rescanFailedBlock(depCtx, rpc, h, cfg, sr, rescued || !tried)
			if sr.err != nil {
				if tried {
					slog.Error("scan block failed", "block", h, "err", sr.err)
				}
				break // stop scanning at the first gap/failure; retry next tick
			}
			if tried {
				rescued = true
			}
			deps = sr.result.Deposits
			cp.mu.Lock()
			cp.noteVaultTxsLocked(sr.result.VaultTxs)
			cp.mu.Unlock()
		}
		if len(deps) > 0 {
			if !minsRead {
				tokenMins, minsRead = tokenDepositMins(depCtx, gql, cfg), true
			}
			deps = creditable(deps, tokenMins) // DUST-1
		}
		if n := len(deps); n > 0 {
			slog.Info("deposits detected", "block", h, "count", n)
		}
		cp.mu.Lock()
		if len(deps) > 0 {
			if cp.WaitingDeposits == nil {
				cp.WaitingDeposits = map[uint64][]detectedDeposit{}
			}
			cp.WaitingDeposits[h] = deps
		}
		cp.LastScannedBlock = h
		delete(cp.scanned, h)
		cp.mu.Unlock()
	}

	// ---------------------------------------------------------------
	// STEP 4: Build proofs and submit map calls for the blocks this scan
	// parked whose header is stored, oldest first (the earlier ones were
	// mapped before the scan, RESCAN-STARVE-1). A block whose map fails, or
	// that runs out of the deposit phase's time, stays parked and continues
	// next tick, skipping the deposits whose maps were already submitted
	// (TICKSTALL-1). A re-submission of a processed deposit is harmless — the
	// contract deduplicates via the observed block list.
	// ---------------------------------------------------------------
	if !cfg.Paused && cp.LastScannedBlock >= scanFrom {
		mapWaitingDeposits(depCtx, rpc, gql, submitter, cp, cfg, scanFrom)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}

	// B4: resolve the map calls submitted on earlier ticks.
	resolvePendingMaps(ctx, gql, cp)

	// HEADERNEED-STARVE (11-13): withdrawals and confirmations get at most
	// withdrawConfirmBudget of the tick, so the steps after them (queue drain,
	// gas refunds, header needs) always run with time left. Run on the rest of
	// the shared tick, a slow RPC in these two steps handed those an expired
	// context every tick: a newly needed header never reached the operator's
	// needs file and queued withdrawals were not drained while the RPC stayed
	// slow. Unfinished work continues next tick, as in the deposit phase.
	wcCtx, wcCancel := context.WithTimeout(ctx, withdrawConfirmBudget)

	// ---------------------------------------------------------------
	// STEP 5: Handle withdrawals
	// ---------------------------------------------------------------
	handleWithdrawals(wcCtx, rpc, gql, cp, cfg, tssKeyID)

	// ---------------------------------------------------------------
	// STEP 6: Handle confirmations
	// ---------------------------------------------------------------
	handleConfirmations(wcCtx, rpc, gql, submitter, cp, cfg)
	wcCancel()

	// RP-11: issue queued withdrawals into free slots (refused while paused).
	if !cfg.Paused {
		drainIfQueued(ctx, gql, submitter, cfg)
	}

	// EVM-FEE-1: settle the real gas of mined withdrawals (refused while paused).
	if !cfg.Paused {
		refundWithdrawalGasIfOpen(ctx, rpc, gql, submitter, cfg)
	}
	// CONFIRM-RECEIPT-CAP-1: settle the withdrawals closed on inclusion (a
	// revert refund is refused while paused, A04).
	if !cfg.Paused {
		settleWithdrawalReceipts(ctx, rpc, gql, submitter, cp, cfg)
	}

	// PAYOUT-1: send a failed swap's refund home on Ethereum (send_home.go).
	var owedGas owedGasEstimator
	if rpc != nil && cfg.VaultAddress != "" {
		owedGas = func(ctx context.Context, to string) (uint64, error) {
			return rpc.estimateTransferGas(ctx, cfg.VaultAddress, to)
		}
	}
	sendHomeOwed(ctx, gql, submitter, cfg, owedGas)
	retryHeldReturns(ctx, gql, submitter, cfg)
	// AUTO-ROLL: roll the head withdrawal when it cannot mine (auto_roll.go).
	rollStuckHead(ctx, gql, submitter, cfg, l1For(rpc))

	// RP-9: store the headers deposits and confirmations wait on; tell the
	// operator when a proof is needed.
	handleHeaderNeeds(ctx, rpc, gql, submitter, cp, cfg)

	return nil
}

// mapDeposits submits a map for each deposit of block h. It reports whether
// any failed (the block is then retried next tick; re-sending one already
// processed is harmless, the bridge deduplicates).
func mapDeposits(ctx context.Context, rpc *ethRPC, submitter *l2Submitter, cp *Checkpoint, cfg EVMBotConfig, h uint64, deps []detectedDeposit) bool {
	// TICKSTALL-1: the block's proof material is fetched once for all its
	// deposits, and a deposit whose map was submitted on an earlier tick of an
	// unfinished block is not sent again, so a block that takes several ticks
	// still finishes.
	cp.mu.Lock()
	done := map[string]bool{}
	for _, k := range cp.BlockMapped[h] {
		done[k] = true
	}
	othersWorked := cp.depositWork
	cp.mu.Unlock()
	needRaw := false
	for _, dep := range deps {
		if !done[depositKey(dep)] && dep.DepositType == "eth" {
			needRaw = true
		}
	}
	var bp *blockProofs
	blockFailed, progressed, noTime := false, false, false
	rcOnly := true // I-44: every failed map in this block was an RC refusal
	for _, dep := range deps {
		if done[depositKey(dep)] {
			continue
		}
		if ctx.Err() != nil {
			// Out of time for deposits this tick: the rest wait for the next.
			// A block given no time at all has not failed.
			blockFailed, noTime = true, bp == nil && !progressed
			break
		}
		if bp == nil {
			var err error
			if bp, err = fetchBlockProofs(ctx, rpc, h, needRaw); err != nil {
				slog.Error("fetch block for proof", "block", h, "err", err)
				blockFailed = true
				break
			}
		}
		payload := buildMapPayloadFrom(bp, dep)
		if payload == nil {
			slog.Error("failed to build map payload", "block", h, "tx", dep.TxHash)
			blockFailed = true
			continue
		}
		// B6: a map payload over the node's contract-payload cap can never
		// be submitted, on any retry. Anyone can make one (a 1-wei deposit
		// with ~2 KB of calldata), so holding the block for it would stop
		// every later deposit. Dead-letter it and move on.
		if n := nodePayloadSize(payload); n > params.MAX_CONTRACT_PAYLOAD_SIZE {
			cp.deadLetterFinal(h, dep.TxHash, "", dep.Vault, fmt.Sprintf("map payload is %d bytes as the node counts it, over the node's %d-byte contract-payload cap", n, params.MAX_CONTRACT_PAYLOAD_SIZE))
			markMapped(cp, h, dep)
			continue
		}

		txID, err := submitter.callWithRetry(ctx, cfg.ContractID, "map", payload, 3)
		if errors.Is(err, errMapOverDryRunCap) {
			// Not sent, nothing spent. Like B6 it must not hold the block:
			// anyone can make such a deposit.
			cp.deadLetterFinal(h, dep.TxHash, "", dep.Vault, fmt.Sprintf("the map needs more than %d RC (its dry run hit the cap): not sent, left to the operator", simulateRcCap))
			markMapped(cp, h, dep)
			continue
		}
		if errors.Is(err, errMapNotSwept) || errors.Is(err, errMapProcessed) {
			if errors.Is(err, errMapNotSwept) {
				cp.mapAfterSweep(dep)
			} else {
				cp.mapDone(dep.TxHash)
			}
			slog.Info("map not sent", "block", h, "tx", dep.TxHash, "why", err)
			markMapped(cp, h, dep)
			continue
		}
		if err != nil {
			slog.Error("map submission failed — block checkpoint will NOT advance",
				"block", h, "tx", dep.TxHash, "err", err)
			blockFailed = true
			rcOnly = rcOnly && isRcBalanceShortErr(err)
			continue
		}
		if txID != "" {
			pm := PendingMap{Block: h, DepositTx: dep.TxHash, SubmittedAt: time.Now().Unix(), Vault: dep.Vault}
			if supersededVault(cfg.VaultGens, dep.Vault) {
				late := dep
				pm.Late = &late
			}
			cp.mu.Lock()
			cp.PendingMaps[txID] = pm
			cp.mu.Unlock()
		}
		markMapped(cp, h, dep)
		progressed = true
	}

	cp.mu.Lock()
	defer cp.mu.Unlock()
	if !blockFailed {
		delete(cp.BlockRetries, h)
		delete(cp.BlockMapped, h)
		return false
	}
	if progressed {
		// Unfinished but moving: not a stuck block.
		delete(cp.BlockRetries, h)
		slog.Info("block's deposits continue next tick", "block", h, "submitted", len(cp.BlockMapped[h]), "deposits", len(deps))
		return true
	}
	if noTime || ctx.Err() != nil && othersWorked {
		return true // out of time after other blocks' work this tick
	}
	cp.BlockRetries[h]++
	retries := cp.BlockRetries[h]
	if retries >= blockRetryAlertThreshold && rcOnly {
		// I-44: every refusal was the bot's RC; the block maps once RC refills.
		slog.Warn("block held for the bot's RC: its maps are refused until RC refills (no manual step; fund the bot's RC if this lasts)",
			"block", h, "retries", retries, "minutes_stuck", retries*int(cfg.PollInterval.Seconds())/60)
	} else if retries >= blockRetryAlertThreshold {
		slog.Error("CRITICAL: block has been failing for multiple ticks — manual intervention required",
			"block", h,
			"retries", retries,
			"minutes_stuck", retries*int(cfg.PollInterval.Seconds())/60,
		)
	} else {
		slog.Warn("one or more deposits failed in block, will retry next tick",
			"block", h, "retries", retries)
	}
	return true
}

// depositKey names a deposit within its block: its tx and, for a log-based
// deposit, the log's position in the receipt (ETH deposits have -1).
func depositKey(d detectedDeposit) string {
	return strings.ToLower(d.TxHash) + "#" + strconv.Itoa(d.LogIndex)
}

// markMapped records that dep's map was submitted (or dead-lettered) while its
// block h is unfinished (TICKSTALL-1).
func markMapped(cp *Checkpoint, h uint64, dep detectedDeposit) {
	cp.mu.Lock()
	defer cp.mu.Unlock()
	if cp.BlockMapped == nil {
		cp.BlockMapped = map[uint64][]string{}
	}
	cp.BlockMapped[h] = append(cp.BlockMapped[h], depositKey(dep))
	cp.depositWork = true
}

// mapWaitingDeposits maps the parked deposit blocks at or above from whose
// header is stored, oldest first, and asks for the headers of the others
// (RP-9). from 0 is every parked block.
func mapWaitingDeposits(ctx context.Context, rpc *ethRPC, gql *vscGraphQL, submitter *l2Submitter, cp *Checkpoint, cfg EVMBotConfig, from uint64) {
	cp.mu.Lock()
	var blocks []uint64
	for h := range cp.WaitingDeposits {
		if h >= from {
			blocks = append(blocks, h)
		}
	}
	cp.mu.Unlock()
	if len(blocks) == 0 {
		return
	}
	sort.Slice(blocks, func(i, j int) bool { return blocks[i] < blocks[j] })
	stored, err := headersStored(ctx, gql, cfg.ContractID, blocks)
	if err != nil {
		return
	}
	var mins map[string]*big.Int
	for _, h := range blocks {
		if !stored[h] {
			noteHeaderNeed(cp, h)
			continue
		}
		cp.mu.Lock()
		deps := cp.WaitingDeposits[h]
		cp.mu.Unlock()
		if mins == nil {
			mins = tokenDepositMins(ctx, gql, cfg)
		}
		deps = creditable(deps, mins) // a retry brings its transaction's dust back
		if mapDeposits(ctx, rpc, submitter, cp, cfg, h, deps) {
			continue
		}
		cp.mu.Lock()
		delete(cp.WaitingDeposits, h)
		cp.mu.Unlock()
	}
}

func handleWithdrawals(
	ctx context.Context,
	rpc *ethRPC,
	gql *vscGraphQL,
	cp *Checkpoint,
	cfg EVMBotConfig,
	tssKeyID string,
) {
	if cfg.VaultsUnknown {
		return // RESTART-VAULTS-1: whose numbers they are is unknown, and the cleanup below deletes the others'
	}
	state, err := gql.fetchContractState(ctx, cfg.ContractID, []string{"n", "np", "wnh"})
	if err != nil {
		slog.Debug("fetch nonce state failed", "err", err)
		return
	}

	confirmedNonce, _ := strconv.ParseUint(state["n"], 10, 64)
	pendingNonce, _ := strconv.ParseUint(state["np"], 10, 64)
	// The nonces belong to the active generation, or (wnh) to a superseded
	// one still settling the withdrawals it issued before its cut-over.
	owner := cfg.VaultAddress
	if h, err := strconv.ParseUint(state["wnh"], 10, 32); err == nil && state["wnh"] != "" {
		if g := cfg.vaultGen(uint32(h)); g != nil && g.Address != "" {
			owner = g.Address
		}
	}

	// LOW 17: drop entries for nonces the contract has already closed (a
	// withdrawal settled by another bot, or cleared by an admin).
	// CONFIRM-RECEIPT-CAP-1: each is checked later for an inclusion close by
	// someone else, which is then settled from its receipt.
	cp.mu.Lock()
	for k, stx := range cp.SentWithdrawals {
		// A01: an entry of another vault generation than the one holding the
		// nonces (they restart at a hand-off), or one from before the field
		// once the nonces belong to a rotated vault.
		otherVault := owner != "" && ((stx.Vault != "" && !strings.EqualFold(stx.Vault, owner)) || (stx.Vault == "" && cfg.ActiveGen > 0 && strings.EqualFold(owner, cfg.VaultAddress)))
		if stx.Nonce < confirmedNonce || otherVault {
			delete(cp.SentWithdrawals, k)
			cp.noteClosedCheckLocked(stx)
		}
	}
	// SUBST-PROVE-1: a transaction of the nonces' vault below the closed
	// nonces, or of another vault no longer scanned, is done with.
	scannedVault := map[string]bool{}
	for _, v := range cfg.scanVaults() {
		scannedVault[strings.ToLower(v)] = true
	}
	for k, r := range cp.VaultTxs {
		if ownerTx := owner != "" && strings.EqualFold(r.Vault, owner); (ownerTx && r.Nonce < confirmedNonce) || (!ownerTx && !scannedVault[r.Vault]) {
			delete(cp.VaultTxs, k)
		}
	}
	cp.mu.Unlock()

	// RP-11: up to maxInFlightWithdrawals are in flight on consecutive vault
	// nonces; broadcast each (L1 mines them in nonce order).
	for nonce := confirmedNonce; nonce < pendingNonce && nonce < confirmedNonce+maxInFlightWithdrawals; nonce++ {
		broadcastWithdrawal(ctx, rpc, gql, cp, cfg, tssKeyID, nonce)
	}
}

// broadcastWithdrawal broadcasts the TSS-signed withdrawal at nonce once its
// signature is out, or re-posts / follows a replacement of one already sent.
func broadcastWithdrawal(
	ctx context.Context,
	rpc *ethRPC,
	gql *vscGraphQL,
	cp *Checkpoint,
	cfg EVMBotConfig,
	tssKeyID string,
	nonce uint64,
) {
	nonceKey := strconv.FormatUint(nonce, 10)
	cp.mu.Lock()
	existing, alreadySent := cp.SentWithdrawals[nonceKey]
	cp.mu.Unlock()

	spendKey := "d-" + nonceKey
	spendState, err := gql.fetchContractState(ctx, cfg.ContractID, []string{spendKey})
	if err != nil {
		slog.Warn("fetch pending spend failed", "nonce", nonce, "err", err)
		return
	}

	spendData, ok := spendState[spendKey]
	if !ok || spendData == "" {
		slog.Warn("pending spend not found in contract state", "nonce", nonce)
		return
	}

	ps := parsePendingSpend(nonce, spendData)
	if ps == nil {
		slog.Error("failed to parse pending spend", "nonce", nonce, "raw", spendData)
		return
	}

	// SUBST-PROVE-1: the vault already sent a transaction at this nonce that
	// is not one of the bot's broadcasts (a copy re-signed by whoever holds
	// the vault key, or a version another relayer sent). Track it: the
	// confirmation proves it, and the bridge settles it or sets the theft halt.
	vault := spendVault(ps, cfg.VaultAddress)
	if h, ok := cp.minedVaultTxAt(vault, nonce); ok && !(alreadySent && sentHash(existing, h)) {
		slog.Warn("SUBST-PROVE-1: the vault sent a transaction at this withdrawal's nonce that the bot did not broadcast; proving it (the bridge settles a version it signed and sets the theft halt on anything else)",
			"nonce", nonce, "vault", vault, "txHash", h)
		recordSent(cp, nonceKey, SentTx{Vault: vault, TxHash: h, Nonce: nonce, SentAt: time.Now().Unix(), Foreign: true},
			ps.UnsignedTxHex, existing, alreadySent)
		return
	}

	if alreadySent {
		// A checkpoint v1 entry has no UnsignedTxHex. B-R5: adopt the queued
		// tx only if the entry's signed tx is that tx; one an admin replaced
		// before the upgrade falls through to the replacement below.
		if existing.UnsignedTxHex == "" && signedTxSigns(existing.SignedTxHex, ps.UnsignedTxHex) {
			existing.UnsignedTxHex = ps.UnsignedTxHex
		}
		if ps.UnsignedTxHex == existing.UnsignedTxHex {
			rebroadcastIfUnmined(rpc, cp, nonceKey, existing)
			return
		}
		// B1: an admin replaceWithdrawal re-signed this nonce (a higher fee for
		// a tx stuck underpriced). The bot used to keep waiting on the old tx
		// forever. Broadcast the replacement; the old hash stays tracked, since
		// whichever of the two mines settles the nonce.
		slog.Info("withdrawal re-signed (replaceWithdrawal or rollWithdrawal), broadcasting the new tx",
			"nonce", nonce, "oldTxHash", existing.TxHash)
	}

	sighash, err := computeSighash(ps.UnsignedTxHex)
	if err != nil {
		slog.Error("compute sighash failed", "nonce", nonce, "err", err)
		return
	}

	slog.Info("pending withdrawal found, checking for TSS signature",
		"nonce", nonce,
		"asset", ps.Asset,
		"amount", ps.Amount,
		"to", ps.To,
		"sighash", sighash,
	)

	signatures, err := gql.fetchTssSignatures(ctx, cfg.spendKeyID(ps.VaultAtQueue, tssKeyID), []string{sighash})
	if err != nil {
		slog.Warn("fetch TSS signatures failed", "err", err)
		return
	}

	sig, found := signatures[sighash]
	if !found {
		slog.Debug("TSS signature not ready yet", "sighash", sighash)
		return
	}

	r, s, err := parseDERSignature(sig.Bytes)
	if err != nil {
		slog.Error("parse DER signature failed", "err", err)
		return
	}

	// A20 (BI4): the recovery id is found here, against the address the
	// withdrawal is sent from (as the vault check and the sweeps do), not by
	// which broadcast an RPC accepts: one that does not check the sender took
	// v=0 whatever it was (15 of 40 in the probe), and the bot recorded and
	// re-sent a transaction from nobody. S is made low (EIP-2). A record from
	// before VaultAtQueue keeps both tries.
	vs := []byte{0, 1}
	if isValidEthAddress(ps.VaultAtQueue) {
		rsv, rerr := vaultCheckRSV(sig.Bytes, sighash, ps.VaultAtQueue)
		if rerr != nil {
			slog.Error("withdrawal signature does not recover the vault it is sent from", "nonce", nonce, "vault", ps.VaultAtQueue, "err", rerr)
			return
		}
		r, s, vs = rsv[:32], rsv[32:64], []byte{rsv[64]}
	}

	var signedTxHex, txHash string
	var bErr error
	for _, v := range vs {
		cand, aErr := attachSignatureToTx(ps.UnsignedTxHex, v, r, s)
		if aErr != nil {
			slog.Error("attach signature failed", "err", aErr)
			return
		}
		if txHash, bErr = rpc.broadcastTx(cand); bErr == nil {
			signedTxHex = cand
			break
		}
		slog.Debug("withdrawal broadcast failed", "v", v, "err", bErr)
	}
	if bErr != nil {
		slog.Warn("withdrawal broadcast failed, checking if already mined", "err", bErr)
		for _, tryV := range vs {
			candidate, aErr := attachSignatureToTx(ps.UnsignedTxHex, tryV, r, s)
			if aErr != nil {
				continue
			}
			candidateBytes, _ := hex.DecodeString(candidate)
			candidateHash := fmt.Sprintf("0x%x", keccak256(candidateBytes))
			receiptData, rErr := rpc.getReceipt(candidateHash)
			if rErr != nil || receiptData == nil {
				continue
			}
			// MED-50 (F-M22-MED-8): do NOT trust a receipt blindly. A
			// hostile RPC can fabricate a receipt for a hash we never
			// landed, making the bot record a phantom SentTx and stall the
			// confirmation loop forever. Cross-check that the RPC also
			// returns a real transaction object for this exact hash, AND
			// that the canonical tx hash it reports matches what we asked
			// for.
			txData, txErr := rpc.getTransactionByHash(candidateHash)
			if txErr != nil || txData == nil {
				slog.Warn("MED-50: receipt present but no matching transaction object — ignoring (possible hostile RPC)",
					"candidateHash", candidateHash)
				continue
			}
			var txObj struct {
				Hash string `json:"hash"`
			}
			if json.Unmarshal(txData, &txObj) != nil ||
				!strings.EqualFold(txObj.Hash, candidateHash) {
				slog.Warn("MED-50: transaction object hash mismatch — ignoring (possible hostile RPC)",
					"candidateHash", candidateHash, "rpcHash", txObj.Hash)
				continue
			}
			var receipt struct {
				Status string `json:"status"`
			}
			if json.Unmarshal(receiptData, &receipt) != nil || receipt.Status == "" {
				continue
			}
			slog.Info("withdrawal TX already mined on chain, recovering",
				"txHash", candidateHash, "status", receipt.Status, "nonce", nonce)
			recordSent(cp, nonceKey, SentTx{
				Vault:       spendVault(ps, cfg.VaultAddress),
				SignedTxHex: candidate,
				TxHash:      candidateHash,
				Nonce:       nonce,
				SentAt:      time.Now().Unix(),
			}, ps.UnsignedTxHex, existing, alreadySent)
			return
		}
		return
	}

	slog.Info("withdrawal TX broadcast to Ethereum",
		"txHash", txHash,
		"nonce", nonce,
		"asset", ps.Asset,
		"amount", ps.Amount,
		"to", ps.To,
	)

	recordSent(cp, nonceKey, SentTx{
		Vault:       spendVault(ps, cfg.VaultAddress),
		SignedTxHex: signedTxHex,
		TxHash:      txHash,
		Nonce:       nonce,
		SentAt:      time.Now().Unix(),
	}, ps.UnsignedTxHex, existing, alreadySent)
}

// recordSent stores the broadcast at nonceKey. A replacement keeps the earlier
// hashes at this nonce (PrevTxHashes) and the original send time.
func recordSent(cp *Checkpoint, nonceKey string, stx SentTx, unsignedTxHex string, prev SentTx, replacing bool) {
	stx.UnsignedTxHex = unsignedTxHex
	if stx.Vault == "" {
		stx.Vault = prev.Vault
	}
	stx.LastBroadcastAt = time.Now().Unix()
	if replacing {
		stx.PrevTxHashes = append(append([]string{}, prev.PrevTxHashes...), prev.TxHash)
		stx.SentAt = prev.SentAt
	}
	cp.mu.Lock()
	cp.SentWithdrawals[nonceKey] = stx
	cp.mu.Unlock()
}

// rebroadcastIfUnmined re-posts an unmined withdrawal tx every
// rebroadcastInterval. B8: an L1 tx can leave every mempool (its fee cap fell
// below a rising base fee, the RPC node restarted), and the bot used to poll its
// receipt forever; with one withdrawal queue that froze every withdrawal.
// Re-posting the same signed tx is harmless: same hash, and a node that still
// holds it answers "already known".
func rebroadcastIfUnmined(rpc *ethRPC, cp *Checkpoint, nonceKey string, stx SentTx) {
	if stx.SignedTxHex == "" || time.Since(time.Unix(stx.LastBroadcastAt, 0)) < rebroadcastInterval {
		return // SUBST-PROVE-1: an adopted transaction is already mined; nothing of ours to re-post
	}
	for _, h := range append([]string{stx.TxHash}, stx.PrevTxHashes...) {
		if r, err := rpc.getReceipt(h); err == nil && r != nil {
			return // mined: handleConfirmations takes it from here
		}
	}
	if _, err := rpc.broadcastTx(stx.SignedTxHex); err != nil {
		slog.Warn("re-posting the unmined withdrawal tx", "nonce", stx.Nonce, "txHash", stx.TxHash, "err", err)
	} else {
		slog.Info("withdrawal tx not mined yet, re-posted", "nonce", stx.Nonce, "txHash", stx.TxHash)
	}
	stx.LastBroadcastAt = time.Now().Unix()
	cp.mu.Lock()
	cp.SentWithdrawals[nonceKey] = stx
	cp.mu.Unlock()
}

func handleConfirmations(
	ctx context.Context,
	rpc *ethRPC,
	gql *vscGraphQL,
	submitter *l2Submitter,
	cp *Checkpoint,
	cfg EVMBotConfig,
) {
	cp.mu.Lock()
	sent := make(map[string]SentTx)
	for k, v := range cp.SentWithdrawals {
		sent[k] = v
	}
	cp.mu.Unlock()

	if len(sent) == 0 {
		return
	}

	store := func(nonceKey string, stx SentTx) {
		cp.mu.Lock()
		cp.SentWithdrawals[nonceKey] = stx
		cp.mu.Unlock()
	}
	// RP-11: several withdrawals can be in flight; the bridge confirms them in
	// nonce order (confirmSpend checks the head). Walk them in that order: a
	// withdrawal is confirmed once every one before it is confirmed or has its
	// confirmSpend submitted (the bot's L2 calls execute in submission order).
	nst, err := gql.fetchContractState(ctx, cfg.ContractID, []string{"n"})
	if err != nil {
		return
	}
	nextConfirmable, _ := strconv.ParseUint(nst["n"], 10, 64)
	keys := make([]string, 0, len(sent))
	for k := range sent {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return sent[keys[i]].Nonce < sent[keys[j]].Nonce })
	var later []string // withdrawals behind an unconfirmed earlier one (I-21)
	defer func() { noteLaterWithdrawalHeaders(ctx, rpc, gql, cp, cfg, later) }()
	for _, nonceKey := range keys {
		stx := sent[nonceKey]
		select {
		case <-ctx.Done():
			return
		default:
		}

		// B4 / B16: a submitted confirmSpend is settled by its on-chain result.
		// The bot used to drop the withdrawal as soon as the L2 pool took the
		// call; one that then failed on chain was re-found and re-sent every
		// couple of ticks, burning RC. Now: CONFIRMED closes it, FAILED waits a
		// backoff before re-sending, anything else is still pending.
		if stx.ConfirmTxId != "" {
			status, err := gql.fetchTransactionStatus(ctx, stx.ConfirmTxId)
			switch {
			case err == nil && (status == "CONFIRMED" || status == "PROCESSED"):
				slog.Info("confirmSpend confirmed on chain", "nonce", stx.Nonce, "l2Tx", stx.ConfirmTxId)
				cp.mu.Lock()
				delete(cp.SentWithdrawals, nonceKey)
				// SUBST-PROVE-1: a substituted one leaves the nonce open (the
				// bridge set the halt, or the owner acknowledged it): proving
				// it again would only spend RC every tick.
				if k := vaultTxKey(stx.Vault, stx.Nonce); stx.Foreign {
					if r, ok := cp.VaultTxs[k]; ok && strings.EqualFold(r.Hash, stx.TxHash) {
						r.Proved = true
						cp.VaultTxs[k] = r
					}
				}
				cp.mu.Unlock()
				if stx.Nonce == nextConfirmable {
					nextConfirmable++
				}
			case err == nil && status == "FAILED":
				msg, merr := gql.fetchTransactionError(ctx, stx.ConfirmTxId)
				if merr != nil {
					// CG-A3: the failure's reason is not readable; read it again next tick.
					slog.Warn("could not read why confirmSpend failed; reading again next tick", "nonce", stx.Nonce, "l2Tx", stx.ConfirmTxId, "err", merr)
					break
				}
				if strings.Contains(msg, errSlotBudget) {
					// BOT-SLOT-BUDGET-1: the call's slot was full, so it never ran.
					// Sent again next slot, not counted in ConfirmFailures: a
					// griefer filling slots must not push the confirm out to the
					// hour-long backoff (each refusal costs the bot 100 RC and the
					// griefer at least 15,000).
					slog.Warn("BOT-SLOT-BUDGET-1: confirmSpend's slot was full; sending it again next slot", "nonce", stx.Nonce, "l2Tx", stx.ConfirmTxId)
					stx.ConfirmTxId = ""
					stx.NextConfirmAt = time.Now().Add(slotBudgetRetryDelay).Unix()
					store(nonceKey, stx)
					break
				}
				stx.ConfirmFailures++
				wait := confirmBackoff(stx.ConfirmFailures)
				slog.Error("confirmSpend failed on chain, re-sending after a backoff",
					"nonce", stx.Nonce, "l2Tx", stx.ConfirmTxId, "failures", stx.ConfirmFailures, "backoff", wait)
				stx.ConfirmTxId = ""
				stx.NextConfirmAt = time.Now().Add(wait).Unix()
				store(nonceKey, stx)
			case errors.Is(err, errTxNotFound):
				// B-R1: the pool deletes a transaction that loses its nonce
				// to another, so one the node still does not know is gone.
				// Without this the withdrawal was never closed.
				switch {
				case stx.ConfirmSubmittedAt == 0: // an entry from before the field
					stx.ConfirmSubmittedAt = time.Now().Unix()
					store(nonceKey, stx)
				case time.Since(time.Unix(stx.ConfirmSubmittedAt, 0)) > confirmVanishGrace:
					slog.Error("confirmSpend is unknown to the node long after its submission; re-sending",
						"nonce", stx.Nonce, "l2Tx", stx.ConfirmTxId, "submittedAt", stx.ConfirmSubmittedAt)
					stx.ConfirmTxId, stx.ConfirmSubmittedAt = "", 0
					store(nonceKey, stx)
				}
			default:
				// Still pending: the next withdrawal's confirm may follow it.
				if stx.Nonce == nextConfirmable {
					nextConfirmable++
				}
			}
			continue
		}
		if stx.Nonce != nextConfirmable {
			if stx.Nonce > nextConfirmable {
				later = append(later, nonceKey)
			}
			continue // an earlier withdrawal is not confirmed yet
		}
		if stx.NextConfirmAt != 0 && time.Now().Unix() < stx.NextConfirmAt {
			continue
		}

		// The tx that mined: this broadcast, or an earlier one at the same
		// nonce that a replacement superseded (B1).
		var receiptData json.RawMessage
		var err error
		for _, h := range append([]string{stx.TxHash}, stx.PrevTxHashes...) {
			if receiptData, err = rpc.getReceipt(h); err == nil && receiptData != nil {
				stx.TxHash = h
				break
			}
		}
		if err != nil || receiptData == nil {
			slog.Debug("receipt not available yet", "txHash", stx.TxHash, "err", err)
			continue
		}

		var receipt struct {
			Status           string `json:"status"`
			BlockNumber      string `json:"blockNumber"`
			TransactionIndex string `json:"transactionIndex"`
		}
		if err := json.Unmarshal(receiptData, &receipt); err != nil {
			slog.Warn("parse receipt failed", "txHash", stx.TxHash, "err", err)
			continue
		}

		blockNum := hexToUint64(receipt.BlockNumber)
		txIndex := int(hexToUint64(receipt.TransactionIndex))
		status := hexToUint64(receipt.Status)

		finalized, err := rpc.getFinalizedBlock()
		if err != nil {
			continue
		}
		if blockNum > finalized {
			slog.Debug("TX mined but not yet finalized", "txHash", stx.TxHash, "block", blockNum, "finalized", finalized)
			continue
		}

		// RP-6: a withdrawal mined and final but not confirmed for long holds
		// the queue head; confirmSpend is permissionless, so alert loudly.
		if stx.FinalAt == 0 {
			stx.FinalAt = time.Now().Unix()
			store(nonceKey, stx)
		} else if lag := time.Since(time.Unix(stx.FinalAt, 0)); lag > confirmLagAlarm {
			slog.Error("RP-6 CRITICAL: a mined withdrawal is still unconfirmed; it holds every later withdrawal",
				"nonce", stx.Nonce, "txHash", stx.TxHash, "block", blockNum, "finalFor", lag.Round(time.Minute))
		}

		// RP-9: confirmSpend proves against the header of the block it mined
		// in; ask for it until the verifier stores it.
		if st, err := headersStored(ctx, gql, cfg.ContractID, []uint64{blockNum}); err != nil || !st[blockNum] {
			if err == nil {
				noteHeaderNeed(cp, blockNum)
			}
			slog.Debug("waiting for the header of the withdrawal's block", "txHash", stx.TxHash, "block", blockNum)
			continue
		}

		if status != 1 && cfg.Paused {
			// I-13: the confirm of a reverted withdrawal refunds it, and a
			// paused bridge refuses refunds (errRefundWhilePaused).
			slog.Debug("reverted withdrawal: its refund confirm waits for the unpause", "txHash", stx.TxHash, "nonce", stx.Nonce)
			continue
		}
		if status == 1 {
			slog.Info("withdrawal TX confirmed successfully on L1",
				"txHash", stx.TxHash,
				"block", blockNum,
			)
		} else {
			slog.Warn("withdrawal TX REVERTED on L1 — contract will refund user",
				"txHash", stx.TxHash,
				"block", blockNum,
				"status", status,
			)
		}

		// H-F2 (round3): confirmSpend is intent-bound — the contract verifies the
		// 4 intent_* fields against the PendingSpend at the confirmed nonce BEFORE
		// any proof work (HIGH #13). SentTx does not carry To/Amount/Asset, so
		// re-fetch the PendingSpend from contract state (key d-{nonce}) and parse
		// it with the JSON parser (H-F1). The intent fields MUST equal the stored
		// PendingSpend, so reading it from the contract is the authoritative source.
		spendKey := "d-" + strconv.FormatUint(stx.Nonce, 10)
		spendState, sErr := gql.fetchContractState(ctx, cfg.ContractID, []string{spendKey})
		if sErr != nil {
			slog.Warn("confirmSpend: fetch pending spend failed", "txHash", stx.TxHash, "nonce", stx.Nonce, "err", sErr)
			continue
		}
		ps := parsePendingSpend(stx.Nonce, spendState[spendKey])
		if ps == nil {
			// The pending spend is gone (nonce already advanced/cleared) or
			// unparseable. Don't fabricate intent fields — skip and let the
			// nonce-advance reconciliation below clear stale entries.
			slog.Warn("confirmSpend: pending spend missing/unparseable — skipping",
				"txHash", stx.TxHash, "nonce", stx.Nonce, "raw", spendState[spendKey])
			continue
		}

		payload, err := buildConfirmSpendPayload(ctx, rpc, stx.TxHash, blockNum, txIndex, ps)
		if err != nil {
			slog.Error("build confirmSpend payload failed", "txHash", stx.TxHash, "err", err)
			continue
		}
		// CONFIRM-RECEIPT-CAP-1: an ETH withdrawal whose receipt makes the
		// confirm too large for the node (its recipient logged KBs) is closed on
		// its inclusion proof alone, as the BTC bridge closes a payout;
		// settleWithdrawalReceipts settles it from the receipt afterwards.
		byInclusion := false
		if n := nodePayloadSize(payload); n > params.MAX_CONTRACT_PAYLOAD_SIZE && ps.Asset == "eth" {
			short, sErr := withoutReceiptProof(payload)
			if sErr != nil {
				slog.Error("build the inclusion-only confirmSpend failed", "txHash", stx.TxHash, "err", sErr)
				continue
			}
			slog.Warn("CONFIRM-RECEIPT-CAP-1: the receipt does not fit the node's payload cap; closing the withdrawal on its inclusion proof",
				"txHash", stx.TxHash, "nonce", stx.Nonce, "block", blockNum, "txIndex", txIndex, "payload_size", n)
			payload, byInclusion = short, true
		}

		// Submit confirmSpend via L2 with retry.
		confirmTxID, err := submitter.callWithRetry(ctx, cfg.ContractID, "confirmSpend", payload, 3)
		if err != nil {
			slog.Error("confirmSpend submission failed", "txHash", stx.TxHash, "err", err)
			// Check if nonce already advanced (another instance confirmed it).
			// If so, clear the stale entry to stop perpetual retries.
			state, qErr := gql.fetchContractState(ctx, cfg.ContractID, []string{"n"})
			if qErr == nil {
				confirmedNonce, _ := strconv.ParseUint(state["n"], 10, 64)
				if confirmedNonce > stx.Nonce {
					slog.Info("nonce already advanced past this withdrawal — clearing stale entry",
						"txHash", stx.TxHash, "staleNonce", stx.Nonce, "confirmedNonce", confirmedNonce)
					cp.mu.Lock()
					delete(cp.SentWithdrawals, nonceKey)
					cp.mu.Unlock()
				}
			}
			continue
		}
		if byInclusion {
			noteReceiptSettle(cp, blockNum, uint64(txIndex), stx.Nonce)
		}

		if confirmTxID == "" {
			// No id for the submission (none is expected): the entry goes once
			// the contract's confirmed nonce passes it.
			continue
		}
		stx.ConfirmTxId = confirmTxID
		stx.ConfirmSubmittedAt = time.Now().Unix()
		store(nonceKey, stx)
		nextConfirmable++
		slog.Info("confirmSpend submitted", "txHash", stx.TxHash, "nonce", stx.Nonce, "l2Tx", confirmTxID)
	}
}

// noteLaterWithdrawalHeaders asks for the header of every mined and final
// withdrawal that waits behind an earlier one (I-21, testnet 11-04). The
// bridge confirms withdrawals in nonce order, and only the head's header was
// asked for, so each later withdrawal's header was first wanted once the one
// before it confirmed: one confirm per proof cycle (06:01-08:47, the queue
// grew to 16). Asked for together, one proof (or one EIP-2935 attestation
// run) covers them all, and the confirms still go out in nonce order. A
// withdrawal's final block is kept (MinedBlock), so its receipt is read once.
func noteLaterWithdrawalHeaders(ctx context.Context, rpc *ethRPC, gql *vscGraphQL, cp *Checkpoint, cfg EVMBotConfig, later []string) {
	if len(later) == 0 || ctx.Err() != nil {
		return
	}
	var finalized uint64
	var blocks []uint64
	for _, nonceKey := range later {
		cp.mu.Lock()
		stx, ok := cp.SentWithdrawals[nonceKey]
		cp.mu.Unlock()
		if !ok {
			continue
		}
		if stx.MinedBlock == 0 {
			var block uint64
			for _, h := range append([]string{stx.TxHash}, stx.PrevTxHashes...) {
				data, err := rpc.getReceipt(h)
				if err != nil || data == nil {
					continue
				}
				var r struct {
					BlockNumber string `json:"blockNumber"`
				}
				if json.Unmarshal(data, &r) == nil {
					block = hexToUint64(r.BlockNumber)
				}
				break
			}
			if block == 0 {
				continue // not mined yet
			}
			if finalized == 0 {
				f, err := rpc.getFinalizedBlock()
				if err != nil {
					return
				}
				finalized = f
			}
			if block > finalized {
				continue // not final: it could still move
			}
			cp.mu.Lock()
			if cur, ok := cp.SentWithdrawals[nonceKey]; ok {
				cur.MinedBlock = block
				cp.SentWithdrawals[nonceKey] = cur
			}
			cp.mu.Unlock()
			stx.MinedBlock = block
		}
		blocks = append(blocks, stx.MinedBlock)
	}
	if len(blocks) == 0 {
		return
	}
	stored, err := headersStored(ctx, gql, cfg.ContractID, blocks)
	if err != nil {
		return
	}
	for _, b := range blocks {
		if !stored[b] {
			noteHeaderNeed(cp, b)
		}
	}
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// depositPhaseBudget: how much of a tick (60 s) scanning and mapping deposits
// may take; the rest is left for withdrawals, confirmations and headers
// (TICKSTALL-1).
var depositPhaseBudget = 30 * time.Second

// withdrawConfirmBudget bounds the withdrawal and confirmation steps of a tick
// (HEADERNEED-STARVE): with the deposit phase's 30 s it leaves at least 15 s of
// the 60 s tick to the queue drain, gas refunds and header needs.
var withdrawConfirmBudget = 15 * time.Second

// mapResultTimeout: a submitted map with no on-chain result after this long is
// dead-lettered (the L2 pool dropped it, or the node lost it).
var mapResultTimeout = 30 * time.Minute

// resolvePendingMaps reads the on-chain result of every map submitted on an
// earlier tick (B4: the bot used to advance past a deposit as soon as the L2
// pool accepted its map, so a map that then failed on chain left the deposit
// uncredited with nobody told). CONFIRMED drops the entry; FAILED, or no result
// within mapResultTimeout, dead-letters the deposit.
func resolvePendingMaps(ctx context.Context, gql *vscGraphQL, cp *Checkpoint) {
	cp.mu.Lock()
	pending := make(map[string]PendingMap, len(cp.PendingMaps))
	for id, pm := range cp.PendingMaps {
		pending[id] = pm
	}
	cp.mu.Unlock()
	for txID, pm := range pending {
		status, err := gql.fetchTransactionStatus(ctx, txID)
		switch {
		case err == nil && (status == "CONFIRMED" || status == "PROCESSED"):
			slog.Info("map confirmed on chain", "block", pm.Block, "tx", pm.DepositTx, "mapTx", txID)
			cp.mapDone(pm.DepositTx)
			if pm.Late != nil && !pm.Late.Held { // credited, or held until the sweep: the next dry run tells. A held one's second map pays it
				cp.mapAfterSweep(*pm.Late)
			}
		case err == nil && status == "FAILED":
			// DEADLETTER-DUP: a map that failed because the deposit was already
			// credited (another mapper's map landed first, RP-8, or this bot's
			// own earlier one) is done, not dead. Phase C5: with two bots, every
			// deposit was dead-lettered by the one that lost, and /health stayed
			// unhealthy.
			msg, merr := gql.fetchTransactionError(ctx, txID)
			if merr != nil {
				continue // CG-A3: the failure's reason is not readable; read it again next tick
			}
			if strings.Contains(msg, errAlreadyProcessed) {
				// The retry counters stay: a sibling deposit of the same transaction
				// that still fails is on its backoff.
				slog.Info("map not needed: the deposit was already credited", "block", pm.Block, "tx", pm.DepositTx, "mapTx", txID)
				break
			}
			if pm.Late != nil && strings.Contains(msg, errNotSwept) {
				cp.mapAfterSweep(*pm.Late)
				break
			}
			reason := "map failed on chain"
			if msg != "" {
				reason += ": " + msg
			}
			if strings.Contains(msg, errContractPaused) {
				// B-12: the map ran while the bridge was paused (sent just before
				// the pause landed); nothing is wrong with the deposit. Maps wait
				// while the bridge is paused (I-13), so it is mapped again after
				// the unpause, bounded as a vanished map is.
				cp.mapAgain(pm.Block, pm.DepositTx, txID, pm.Vault, reason, "its map ran while the bridge was paused",
					"B-12: the map ran while the bridge was paused; mapping the deposit again once it is unpaused")
				break
			}
			if strings.Contains(msg, errRcNotMet) {
				cp.mapAgainForRC(pm.Block, pm.DepositTx, txID, pm.Vault, reason, false)
				break
			}
			if strings.Contains(msg, errCostLimit) {
				cp.mapAgainForRC(pm.Block, pm.DepositTx, txID, pm.Vault, reason, true)
				break
			}
			if strings.Contains(msg, errSlotBudget) {
				// BOT-SLOT-BUDGET-1: the map's slot was full. Not counted against
				// mapVanishRetries: each refusal costs the bot 100 RC and whoever
				// filled the slot at least 15,000.
				slog.Warn("BOT-SLOT-BUDGET-1: the map's slot was full; mapping the deposit again", "block", pm.Block, "tx", pm.DepositTx, "mapTx", txID)
				cp.mu.Lock()
				cp.DeadLetters = append(cp.DeadLetters, DeadLetter{Block: pm.Block, DepositTx: pm.DepositTx, MapTxId: txID, Reason: reason, At: time.Now().Unix(), AutoRetry: true, Vault: strings.ToLower(pm.Vault)})
				cp.mu.Unlock()
				break
			}
			if strings.Contains(msg, errTokenNotRegistered) || strings.Contains(msg, errReportedVault) {
				// BOT-DEADLETTER-PURGE-STUCK-1: no retry credits it until the
				// token is registered; the operator's /retry maps it then. Nor
				// does one credit a deposit at a reported vault, ever.
				cp.deadLetterFinal(pm.Block, pm.DepositTx, txID, pm.Vault, reason)
				break
			}
			cp.deadLetter(pm.Block, pm.DepositTx, txID, pm.Vault, reason)
		case err != nil && !errors.Is(err, errTxNotFound):
			// CG-A3: the status could not be read (the node's GraphQL down or
			// erroring), so nothing is known about this map and nothing is
			// decided: it stays pending and is read again next tick; /health
			// reports it once it is older than mapResultTimeout. It used to be
			// dead-lettered for the operator after 30 minutes, landed or not.
			continue
		case time.Since(time.Unix(pm.SubmittedAt, 0)) > mapResultTimeout:
			reason := fmt.Sprintf("no on-chain result after %s (status %q, err %v)", mapResultTimeout, status, err)
			if errors.Is(err, errTxNotFound) {
				cp.mapVanished(pm.Block, pm.DepositTx, txID, pm.Vault, reason)
			} else {
				cp.deadLetter(pm.Block, pm.DepositTx, txID, pm.Vault, reason)
			}
		default:
			continue // not final yet
		}
		cp.mu.Lock()
		delete(cp.PendingMaps, txID)
		cp.mu.Unlock()
	}
}

func fetchContractLastHeight(ctx context.Context, gql *vscGraphQL, contractID string) (uint64, error) {
	// M23-F5 (#31): the account-mapping contract no longer stores "h" in its own
	// state — header height now lives in the ZK verifier contract (the contract's
	// GetLastHeight reads it via VerifierContractIdKey "zkverifier"). Resolve the
	// verifier id from the account-mapping contract, then read "h" from it. Honor
	// a local "h" first for backward-compat with any pre-M23-F5 deployment that
	// still stored it locally. Without this the bot reads an absent "h" → 0 →
	// scanUpTo = min(finalized, 0) = 0 → it never scans / maps zero deposits.
	amState, err := gql.fetchContractState(ctx, contractID, []string{"h", "zkverifier"})
	if err != nil {
		return 0, err
	}
	if h, _ := strconv.ParseUint(amState["h"], 10, 64); h > 0 {
		return h, nil // legacy/local height
	}
	verifierID := amState["zkverifier"]
	if verifierID == "" {
		return 0, nil // no verifier wired — contract refuses bridge ops anyway
	}
	vState, err := gql.fetchContractState(ctx, verifierID, []string{"h", "gapb"})
	if err != nil {
		return 0, err
	}
	h, _ := strconv.ParseUint(vState["h"], 10, 64)
	// E5: while a header gap is open, "h" is the proven tip but the blocks
	// between the stored chain's tip ("gapb") and the backfill have no header
	// yet; a map or confirmSpend for one fails on chain (a failed map is
	// dead-lettered). Every header up to gapb is stored.
	if b, err := strconv.ParseUint(vState["gapb"], 10, 64); err == nil && b < h {
		h = b
	}
	return h, nil
}

func buildMapPayloadFromRPC(ctx context.Context, rpc *ethRPC, dep detectedDeposit, blockHeight uint64) json.RawMessage {
	bp, err := fetchBlockProofs(ctx, rpc, blockHeight, dep.DepositType == "eth")
	if err != nil {
		slog.Error("fetch block for proof", "block", blockHeight, "err", err)
		return nil
	}
	return buildMapPayloadFrom(bp, dep)
}

// buildMapPayloadFrom builds dep's map payload from its block's proof
// material (fetched with raw txs for an ETH deposit).
func buildMapPayloadFrom(bp *blockProofs, dep detectedDeposit) json.RawMessage {
	// An ERC-20 deposit is proven by its receipt (the Transfer log) against
	// header.ReceiptsRoot (contract VerifyERC20Deposit); a native ETH deposit
	// by the transaction against header.TransactionsRoot.
	if dep.DepositType == "contract" { // RP-7
		_, proofNodes, err := bp.receiptProof(dep.TxIndex)
		if err != nil {
			slog.Error("contract deposit receipt proof", "block", dep.BlockHeight, "txIndex", dep.TxIndex, "err", err)
			return nil
		}
		return contractMapPayload(dep, proofNodes)
	}
	if dep.DepositType == "erc20" {
		_, proofNodes, err := bp.receiptProof(dep.TxIndex)
		if err != nil {
			slog.Error("erc20 deposit receipt proof", "block", dep.BlockHeight, "txIndex", dep.TxIndex, "err", err)
			return nil
		}
		// ERC20-PAYLOAD-1: base64, the receipt taken from the proof's leaf
		// (the hex form sent it twice and capped a deposit at ~5 logs).
		return erc20MapPayload(dep, proofNodes)
	}

	targetRLP, proofNodes, err := bp.txProof(dep.TxIndex)
	if err != nil {
		slog.Error("eth deposit tx proof", "block", dep.BlockHeight, "txIndex", dep.TxIndex, "err", err)
		return nil
	}
	// FAILDEP-1: the receipt at the same index proves the transfer succeeded.
	_, rcptNodes, err := bp.receiptProof(dep.TxIndex)
	if err != nil {
		slog.Error("eth deposit receipt proof", "block", dep.BlockHeight, "txIndex", dep.TxIndex, "err", err)
		return nil
	}

	return buildMapPayload(dep, targetRLP, proofNodes, rcptNodes)
}

// txSucceeded reports whether an L1 tx's receipt has status 1.
func txSucceeded(rpc *ethRPC, hash string) (bool, error) {
	data, err := callRetry(shutdownCtx, rpc, "eth_getTransactionReceipt", fmt.Sprintf(`"%s"`, hash))
	if err != nil {
		return false, err
	}
	var r struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(data, &r); err != nil || r.Status == "" {
		return false, fmt.Errorf("no receipt status for %s", hash)
	}
	return hexToUint64(r.Status) == 1, nil
}

// nodePayloadSize is a contract-call payload's size as the node checks it
// against MAX_CONTRACT_PAYLOAD_SIZE. The node keeps the payload as a
// json.RawMessage decoded from the call's CBOR string (transaction-pool
// DecodeTxCbor -> go-ipld-cbor MarshalJSON, encoding/json), so it counts the
// JSON string literal: two quotes more, and one backslash per '"' or '\\'.
// Six real Sepolia headers were 8,187 raw and 8,215 to the node (phase C4).
func nodePayloadSize(payload []byte) int {
	b, err := json.Marshal(string(payload))
	if err != nil {
		return len(payload)
	}
	return len(b)
}

func hexToUint64(s string) uint64 {
	s = strings.TrimPrefix(s, "0x")
	var v uint64
	for _, c := range s {
		v <<= 4
		switch {
		case c >= '0' && c <= '9':
			v |= uint64(c - '0')
		case c >= 'a' && c <= 'f':
			v |= uint64(c - 'a' + 10)
		case c >= 'A' && c <= 'F':
			v |= uint64(c - 'A' + 10)
		}
	}
	return v
}

// hexNonZero reports whether a hex quantity is non-zero at full width. A tx
// value is a uint256; hexToUint64 keeps only the low 64 bits.
func hexNonZero(s string) bool {
	return strings.Trim(strings.TrimPrefix(s, "0x"), "0") != ""
}

func hexToBytes(s string) []byte {
	s = strings.TrimPrefix(s, "0x")
	b, _ := hex.DecodeString(s)
	return b
}

func concatBytes(slices ...[]byte) []byte {
	var total int
	for _, s := range slices {
		total += len(s)
	}
	out := make([]byte, 0, total)
	for _, s := range slices {
		out = append(out, s...)
	}
	return out
}
