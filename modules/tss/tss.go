package tss

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"vsc-node/lib/datalayer"
	"vsc-node/lib/dids"
	"vsc-node/lib/hive"
	"vsc-node/lib/utils"
	"vsc-node/lib/vsclog"
	"vsc-node/modules/common"
	"vsc-node/modules/common/consensusversion"
	systemconfig "vsc-node/modules/common/system-config"
	"vsc-node/modules/db/vsc/contracts"
	"vsc-node/modules/db/vsc/elections"
	tss_db "vsc-node/modules/db/vsc/tss"
	"vsc-node/modules/db/vsc/witnesses"
	blockconsumer "vsc-node/modules/hive/block-consumer"
	libp2p "vsc-node/modules/p2p"
	tss_helpers "vsc-node/modules/tss/helpers"

	stateEngine "vsc-node/modules/state-processing"
	"vsc-node/modules/vaultrotation"

	ecKeyGen "github.com/bnb-chain/tss-lib/v3/ecdsa/keygen"
	btss "github.com/bnb-chain/tss-lib/v3/tss"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multicodec"
	"github.com/vsc-eco/hivego"

	"github.com/chebyrash/promise"
	gorpc "github.com/libp2p/go-libp2p-gorpc"
	blsu "github.com/protolambda/bls12-381-util"

	flatfs "github.com/ipfs/go-ds-flatfs"
	"go.mongodb.org/mongo-driver/mongo"
)

var log = vsclog.Module("tss")

const (
	// Defaults for configurable intervals (overridable via sysconfig TssParams).
	DEFAULT_SIGN_INTERVAL    = 50     // 50 L1 blocks
	DEFAULT_ROTATE_INTERVAL  = 20 * 5 // 5 minutes in L1 blocks
	DEFAULT_READINESS_OFFSET = 30     // blocks before reshare to broadcast readiness

	// MAX_RESHARE_DEFERRALS bounds how many consecutive rotate intervals a key's
	// reshare may be deferred because a sign is in flight (VR2-09). Deferring is
	// right — a sign is one round-trip and starting a reshare on top makes both
	// time out — but it must not be unbounded: ROTATE_INTERVAL is an exact
	// multiple of SIGN_INTERVAL, so every rotate check lands on a sign tick, and
	// keyLocks only blocks a NEW sign while a CEREMONY is running, never while
	// another sign is. A key under continuous signing load could therefore be
	// deferred forever and NEVER reshare. After this many consecutive deferrals
	// the reshare proceeds anyway: one collided ceremony that retries is strictly
	// better than a key that never rotates its shares.
	MAX_RESHARE_DEFERRALS = 3

	// MAX_RESHARES_PER_ROTATE caps how many keys one rotate block reshares
	// (reshareWindow). Every session of a batch starts at the batch block and they
	// run concurrently, so a member's Paillier work for the whole batch lands at
	// once. With 20 keys a member on ~0.6 of a CPU needs more than ReshareTimeout
	// (2 min) to work through one round's messages, and every session of the batch
	// times out on it (devnet, testnet shape, 2026-10-01). A capped batch bounds a
	// member's work per rotate block; the remaining keys reshare at the following
	// rotate blocks.
	MAX_RESHARES_PER_ROTATE = 4

	TSS_MESSAGE_RETRY_COUNT     = 3  // Number of retries for failed messages
	TSS_BAN_THRESHOLD_PERCENT   = 60 // Failure rate threshold for long-term bans
	TSS_BLAME_THRESHOLD_PERCENT = 33 // Failure rate threshold for short-term per-key blame exclusion
	TSS_BAN_GRACE_PERIOD_EPOCHS = 3  // Epochs before new nodes can be banned (as int for comparison)
	// TSS_BAN_MIN_FAMILY_BLAMES is the floor on blames against a node, within
	// one key family, before the percentage threshold may ban it (18an).
	//
	// Needed only on the per-family path: splitting the score by family shrinks
	// each sample, and a percentage over a tiny denominator bans on noise. With
	// a single blame against a single session the rate is 100%. Three is the
	// smallest count that cannot be reached by one bad session plus one retry.
	TSS_BAN_MIN_FAMILY_BLAMES = 3
	BLAME_EXPIRE              = uint64(28800) // 24 hour blame
	// BLAME_WINDOW_MAX_ROWS bounds how many blame commitments a blame-window query
	// returns. It is a memory bound, NOT a policy knob: it must sit far above
	// anything the window can legitimately hold, because the query sorts by height
	// DESCENDING and truncating keeps only the NEWEST rows.
	//
	// M-4: this used to be 100, which silently turned "blames in the last 24 hours"
	// into "the last 100 blames". At the roughly two-minute ceremony cadence a day
	// holds ~720 rounds, so a sustained fault rate above ~14% overflows it. Worse,
	// it is directly attackable: a member who generates 100 fresh blames naming
	// OTHERS evicts every older blame naming THEMSELVES, dropping their own count to
	// zero while the denominator stays full — escaping the ban threshold on demand.
	//
	// The truncation was also a divergence risk. Rows tie on block_height, so two
	// nodes could truncate a different 100 and compute DIFFERENT excluded sets for
	// the same ceremony. A bound no honest window reaches removes that too.
	//
	// Sized against the WORST honest case, not the typical one: every ceremony in
	// the window failing and every member of a large committee blaming — roughly
	// 720 ceremonies x 30 members = 21,600 rows. Blames are rare in a healthy
	// network, but the statistics matter most precisely when they are not, so the
	// bound has to survive sustained failure rather than only normal operation.
	BLAME_WINDOW_MAX_ROWS = 50000
	// reshareStarvationAlarmAfter is how many consecutive starved cycles pass
	// before the condition is treated as persistent rather than transient. At the
	// roughly two-minute cadence this is about ten minutes.
	reshareStarvationAlarmAfter = 5
	TSS_BLAME_EPOCH_COUNT       = (4 * 7) - 1 // Number of past epochs to include in blame scoring
)

// ReadyAttestation is a BLS-signed self-attestation that a node is online and
// ready for TSS operations at a given block height. Attestations are per-height
// (not per-key) because readiness is a node property — if a node is up, it can
// participate in any key's reshare or signing at that height.
type ReadyAttestation struct {
	Account     string `json:"account"`
	TargetBlock uint64 `json:"target_block"`
	// The node's running consensus version, included in (and authenticated by) the signature.
	// Receivers only admit a peer to the ready set if this meets the active consensus floor,
	// keeping TSS sessions version-homogeneous.
	VersionMajor        uint64 `json:"version_major"`
	VersionConsensus    uint64 `json:"version_consensus"`
	VersionNonConsensus uint64 `json:"version_non_consensus"`
	Sig                 string `json:"sig"` // base64 BLS signature over CBOR(account, target_block, version)
}

// Version returns the attested consensus triple.
func (a ReadyAttestation) Version() consensusversion.Version {
	return consensusversion.Version{
		Major:        a.VersionMajor,
		Consensus:    a.VersionConsensus,
		NonConsensus: a.VersionNonConsensus,
	}
}

// DEFAULT_SETTLE_BLOCKS is the number of blocks before reshare during which
// no new attestations are accepted — only re-gossip of existing ones.
const DEFAULT_SETTLE_BLOCKS = 3

// attestationCID computes a deterministic CID for a readiness attestation. The same
// (account, targetBlock, version) always produces the same CID, so the signature
// authenticates the advertised version (re-gossipers cannot tamper with it).
func attestationCID(account string, targetBlock uint64, ver consensusversion.Version) (cid.Cid, error) {
	payload := map[string]interface{}{
		"account":               account,
		"target_block":          targetBlock,
		"version_major":         ver.Major,
		"version_consensus":     ver.Consensus,
		"version_non_consensus": ver.NonConsensus,
	}
	data, err := common.EncodeDagCbor(payload)
	if err != nil {
		return cid.Undef, fmt.Errorf("cbor encode attestation: %w", err)
	}
	return common.HashBytes(data, multicodec.DagCbor)
}

// signReadyAttestation creates a BLS-signed readiness attestation for this node, tagged with
// this binary's running consensus version.
// warnIfBlameWindowSaturated reports when a blame-window query came back at its
// row bound.
//
// M-4: at that point the result is no longer "the blames in the last 24 hours" —
// it is the newest BLAME_WINDOW_MAX_ROWS of them, and every older blame in the
// window has silently vanished from both the numerator and the denominator. The
// bound is set far above any honest window, so reaching it means either a genuine
// fault storm or someone deliberately flushing their own blame history, and both
// are things an operator needs to be told about rather than left to infer.
// noteReshareStarved records that a reshare could not start for want of
// participants, and escalates once that has persisted.
//
// M-3/M-5: the floor below is REACTIVE only. It correctly refuses to start a
// sub-threshold reshare — starting one would compute the VSS degree from a
// filtered subset and corrupt the key — but nothing prevents the degradation,
// nothing recovers from it, and nothing distinguishes "one cycle was unlucky"
// from "this key has been unable to reshare for hours". Every cycle logged the
// same Warn line, so a persistent starvation looked exactly like transient noise.
//
// This is the alarm, not the cure. Prevention (keeping enough of the old
// committee in the new one) and recovery (a path back once overlap is lost) are
// design work that has not been done; what is fixed here is that an operator can
// now SEE the difference.
func (tssMgr *TssManager) noteReshareStarved(keyId, side string, have, need int) {
	tssMgr.starvationMu.Lock()
	tssMgr.reshareStarved[keyId]++
	count := tssMgr.reshareStarved[keyId]
	tssMgr.starvationMu.Unlock()

	// Escalate on a power-of-two ladder so a persistent fault keeps producing a
	// loud line at a decreasing rate, rather than either one lost line or an
	// unbounded flood.
	if count >= reshareStarvationAlarmAfter && (count&(count-1)) == 0 {
		log.Error("reshare has been unable to start for many consecutive cycles",
			"keyId", keyId, "side", side, "have", have, "need", need,
			"consecutiveCycles", count)
	}
}

// clearReshareStarved resets the counter once a reshare gets past the floor.
func (tssMgr *TssManager) clearReshareStarved(keyId string) {
	tssMgr.starvationMu.Lock()
	if _, seen := tssMgr.reshareStarved[keyId]; seen {
		delete(tssMgr.reshareStarved, keyId)
	}
	tssMgr.starvationMu.Unlock()
}

func warnIfBlameWindowSaturated(rows int, ceremony, sessionId string) {
	if rows >= BLAME_WINDOW_MAX_ROWS {
		log.Warn("blame window saturated: statistics no longer cover the full window",
			"ceremony", ceremony, "sessionId", sessionId,
			"rows", rows, "max", BLAME_WINDOW_MAX_ROWS)
	}
}

// legacyBlameWindowRows is the blame-window row limit of the 0.3.0 build.
const legacyBlameWindowRows = 100

// sessionShapeActive reports whether the post-0.3.0 TSS session shapes are in
// force at bh (consensusversion.TssSessionShapeActive). Without a scheduler there
// is no active version to read, so the 0.3.0 shapes apply.
func (tssMgr *TssManager) sessionShapeActive(bh uint64) bool {
	if tssMgr.scheduler == nil {
		return false
	}
	return consensusversion.TssSessionShapeActive(tssMgr.scheduler.TssMinimumConsensusVersion(bh))
}

// perKeyFamilyBanActive reports whether the TSS ban score is scored per key
// family at this height (18an). Nil-guarded like sessionShapeActive: a manager
// with no scheduler (unit tests, and any path that has not wired one) falls back
// to the single network-wide ban set, which is the pre-18an behaviour.
func (tssMgr *TssManager) perKeyFamilyBanActive(bh uint64) bool {
	if tssMgr.scheduler == nil {
		return false
	}
	return consensusversion.TssPerKeyFamilyBanActive(tssMgr.scheduler.TssMinimumConsensusVersion(bh))
}

// blameWindowRows is the row limit of the per-key blame-window reads: the 0.3.0
// build's 100 until the session shapes are in force, BLAME_WINDOW_MAX_ROWS after.
// The limit decides which blames are counted, so it is part of the party list.
func blameWindowRows(shapeActive bool) int {
	if shapeActive {
		return BLAME_WINDOW_MAX_ROWS
	}
	return legacyBlameWindowRows
}

// legacyKeygenBlamed is the 0.3.0 build's keygen-retry exclusion, used until the
// session shapes are in force: every member the key's most recent blame inside
// BLAME_EXPIRE names, decoded against the current election.
func (tssMgr *TssManager) legacyKeygenBlamed(keyId string, bh uint64, currentElection elections.ElectionResult) map[string]bool {
	blamed := make(map[string]bool)
	lastBlame, err := tssMgr.tssCommitments.GetCommitmentByHeight(keyId, bh, "blame")
	if err != nil || int64(lastBlame.BlockHeight) <= int64(bh)-int64(BLAME_EXPIRE) {
		return blamed
	}
	bitBytes, _ := base64.RawURLEncoding.DecodeString(lastBlame.Commitment)
	bits := new(big.Int).SetBytes(bitBytes)
	for idx, member := range currentElection.Members {
		if bits.Bit(idx) == 1 {
			blamed[member.Account] = true
		}
	}
	return blamed
}

func (tssMgr *TssManager) signReadyAttestation(targetBlock uint64) (*ReadyAttestation, error) {
	account := tssMgr.config.Get().HiveUsername
	ver := consensusversion.RunningVersion()

	c, err := attestationCID(account, targetBlock, ver)
	if err != nil {
		return nil, err
	}

	blsPrivKey := blsu.SecretKey{}
	var arr [32]byte
	blsPrivSeed, err := hex.DecodeString(tssMgr.config.Get().BlsPrivKeySeed)
	if err != nil {
		return nil, fmt.Errorf("decode bls seed: %w", err)
	}
	if len(blsPrivSeed) != 32 {
		return nil, fmt.Errorf("bls seed must be 32 bytes")
	}
	copy(arr[:], blsPrivSeed)
	if err = blsPrivKey.Deserialize(&arr); err != nil {
		return nil, fmt.Errorf("deserialize bls key: %w", err)
	}

	sig := blsu.Sign(&blsPrivKey, c.Bytes())
	sigBytes := sig.Serialize()

	return &ReadyAttestation{
		Account:             account,
		TargetBlock:         targetBlock,
		VersionMajor:        ver.Major,
		VersionConsensus:    ver.Consensus,
		VersionNonConsensus: ver.NonConsensus,
		Sig:                 base64.URLEncoding.EncodeToString(sigBytes[:]),
	}, nil
}

// verifyAttestation checks that a readiness attestation has a valid BLS
// signature from the claimed account, using the account's consensus key
// from the given election.
func (tssMgr *TssManager) verifyAttestation(att ReadyAttestation, election elections.ElectionResult) bool {
	// Find the member's BLS public key
	var blsDID dids.BlsDID
	found := false
	for _, m := range election.Members {
		if m.Account == att.Account {
			blsDID = dids.BlsDID(m.Key)
			found = true
			break
		}
	}
	if !found {
		return false
	}

	pubKey := blsDID.Identifier()
	if pubKey == nil {
		return false
	}

	c, err := attestationCID(att.Account, att.TargetBlock, att.Version())
	if err != nil {
		return false
	}

	sigBytes, err := base64.URLEncoding.DecodeString(att.Sig)
	if err != nil {
		return false
	}
	if len(sigBytes) != 96 {
		return false
	}

	sig := new(blsu.Signature)
	sig.Deserialize((*[96]byte)(sigBytes))
	return blsu.Verify(pubKey, c.Bytes(), sig)
}

// broadcastGossipBundle sends all known attestations for a given targetBlock
// as a single pubsub message. Called every block tick during the readiness window
// for gossip amplification.
func (tssMgr *TssManager) broadcastGossipBundle(targetBlock uint64) {
	dedupKey := strconv.FormatUint(targetBlock, 10)
	tssMgr.gossipLock.RLock()
	attMap := tssMgr.gossipAttestations[dedupKey]
	if len(attMap) == 0 {
		tssMgr.gossipLock.RUnlock()
		return
	}
	attestations := make([]interface{}, 0, len(attMap))
	for _, att := range attMap {
		attestations = append(attestations, map[string]interface{}{
			"account":               att.Account,
			"target_block":          att.TargetBlock,
			"version_major":         att.VersionMajor,
			"version_consensus":     att.VersionConsensus,
			"version_non_consensus": att.VersionNonConsensus,
			"sig":                   att.Sig,
		})
	}
	tssMgr.gossipLock.RUnlock()

	tssMgr.pubsub.Send(p2pMessage{
		Type:    "ready_gossip",
		Account: tssMgr.config.Get().HiveUsername,
		Data: map[string]interface{}{
			"target_block": float64(targetBlock),
			"attestations": attestations,
		},
	})
}

// cleanupGossipState evicts gossip state for target blocks that have passed.
func (tssMgr *TssManager) cleanupGossipState(bh uint64) {
	tssMgr.gossipLock.Lock()
	defer tssMgr.gossipLock.Unlock()
	for k := range tssMgr.gossipAttestations {
		if block, err := strconv.ParseUint(k, 10, 64); err == nil && block+5 < bh {
			delete(tssMgr.gossipAttestations, k)
		}
	}
}

// getRotateInterval returns the TSS reshare interval from sysconfig, or the default.
func getRotateInterval(sconf systemconfig.SystemConfig) uint64 {
	if v := sconf.TssParams().RotateInterval; v > 0 {
		return v
	}
	return DEFAULT_ROTATE_INTERVAL
}

// getSignInterval returns the TSS signing interval from sysconfig, or the default.
func getSignInterval(sconf systemconfig.SystemConfig) uint64 {
	if v := sconf.TssParams().SignInterval; v > 0 {
		return v
	}
	return DEFAULT_SIGN_INTERVAL
}

// getReadinessOffset returns the readiness window offset from sysconfig, or the default.
// Capped at rotateInterval - 5 to ensure the window fits within the cycle.
func getReadinessOffset(sconf systemconfig.SystemConfig) uint64 {
	offset := uint64(DEFAULT_READINESS_OFFSET)
	if v := sconf.TssParams().ReadinessOffset; v > 0 {
		offset = v
	}
	rotateInterval := getRotateInterval(sconf)
	if offset >= rotateInterval-2 {
		offset = rotateInterval / 2
	}
	return offset
}

type TssManager struct {
	p2p    *libp2p.P2PServer
	pubsub libp2p.PubSubService[p2pMessage]
	server *gorpc.Server
	client *gorpc.Client

	sigChannels map[string]chan sigMsg

	tssRequests    tss_db.TssRequests
	tssKeys        tss_db.TssKeys
	tssCommitments tss_db.TssCommitments

	keyStore *flatfs.Datastore

	// review2 CRITICAL #4: AES-256 key for encrypting TSS key shares at rest,
	// derived once from the node's BLS seed. Cached via keystoreKeyOnce.
	keystoreKeyOnce sync.Once
	keystoreKey     []byte
	keystoreKeyErr  error

	// missingShareLogged: when each missing share was last reported
	// (reportMissingShares), so one stays visible without flooding the log.
	missingShareMu     sync.Mutex
	missingShareLogged map[string]time.Time

	//Pool of fresh local key params (Paillier pre-parameters), one per ECDSA
	//keygen or new-party reshare. Kept filled ahead of each batch (TSS-BATCH-1).
	preParams chan ecKeyGen.LocalPreParams
	// preParamsTarget is the fill level GeneratePreParams works toward; see
	// preParamsFillTarget.
	preParamsTarget atomic.Int64
	// preParamsBatch is whether the batch pool is in force (batchPreParamsActive at
	// the last block seen). Below the 0.7.0 line the pool keeps one set, as the
	// 0.3.0 build does.
	preParamsBatch atomic.Bool
	// genPreParams replaces ecKeyGen.GeneratePreParams in tests; nil in production.
	genPreParams func(timeout time.Duration) (*ecKeyGen.LocalPreParams, error)
	// background counts TSS work that outlives the session's actionMap entry:
	// the Done/Await + commit goroutine, sign-result broadcasts and pre-params
	// generation. Read-only bookkeeping for the devnet block pacemaker.
	background atomic.Int64

	witnessDb  witnesses.Witnesses
	electionDb elections.Elections
	config     common.IdentityConfig
	sconf      systemconfig.SystemConfig
	VStream    *blockconsumer.HiveConsumer
	scheduler  GetScheduler
	hiveClient hive.HiveTransactionCreator

	// contractState + da let the BTC keysign solvency gate (solvency_gate.go)
	// read the mapping contract's Supply and (future) UTXO registry, to compare
	// the contract-claimed supply against the vault's real L1 balance.
	contractState contracts.ContractState
	da            *datalayer.DataLayer

	//Active list of actions occurring
	queuedActions []QueuedAction
	lock          sync.Mutex
	preParamsLock sync.Mutex

	actionMap map[string]Dispatcher

	// reshareStarved counts consecutive cycles a key's reshare could not start for
	// want of participants (M-3/M-5). Node-local observability only — it never
	// feeds a party list, a threshold or a commitment, so it cannot affect
	// consensus.
	reshareStarved map[string]int
	starvationMu   sync.Mutex
	// reshareDeferrals counts consecutive rotate intervals a key's reshare has
	// been skipped because a sign was in flight (VR2-09 starvation bound).
	reshareDeferrals    map[string]int
	reshareDeferralLock sync.Mutex
	sessionMap          map[string]sessionInfo
	sessionResults      map[string]sessionResultEntry

	// Message buffer for early-arriving messages before dispatcher registration.
	// Priority queue keyed by block height for O(1) eviction of stale sessions.
	messageBuffer *sessionBuffer
	bufferLock    sync.RWMutex

	// Last block height seen by BlockTick, used for session admission filtering
	lastBlockHeight atomic.Uint64

	// Metrics for observability
	metrics *Metrics

	// Cancel function for background goroutines (preParams ticker, etc.)
	bgCancel context.CancelFunc

	// In-memory dedup for readiness gossip broadcasts. Key is "targetBlock".
	readinessSent map[string]bool
	// readinessWithheld marks rotate targets this node held its attestation
	// back for (TSS-BATCH-1), so the warning is logged once per target.
	readinessWithheld map[string]bool

	// Off-chain gossip readiness state. Protected by gossipLock.
	gossipLock sync.RWMutex
	// gossipAttestations["targetBlock"][account] = signed attestation.
	// Per-height (not per-key): readiness is a node property.
	// Populated by ready_gossip messages received via pubsub.
	gossipAttestations map[string]map[string]ReadyAttestation

	// retiringSetCache memoizes retiringGenSignerSet per target height so the
	// UNTRUSTED ready_gossip receive path (one call per message from any peer) does
	// the underlying contract-state datalayer read at most once per height, not per
	// message (V-A council A3 — DoS-amplification hardening). Its own mutex (never
	// held across the datalayer read); a bounded, node-local perf cache — it caches
	// a deterministic value, so it does not affect consensus. Empty/unused while
	// VaultRotationV2Enabled is false (the cached accessor short-circuits first).
	retiringSetCacheMu sync.Mutex
	retiringSetCache   map[string]vaultrotation.RetiringSignerSet
}

// ClearQueuedActions clears any pending actions. Used by tests to prevent
// stale actions from previous phases from interfering with later phases.
func (tssMgr *TssManager) ClearQueuedActions() {
	tssMgr.bufferLock.Lock()
	tssMgr.queuedActions = tssMgr.queuedActions[:0]
	tssMgr.bufferLock.Unlock()
}

type bufferedMessage struct {
	Data    []byte
	From    string
	IsBrcst bool
	Cmt     string
	CmtFrom string
	Time    time.Time
}

func (tssMgr *TssManager) Receive() {}

// GeneratePreParams generates Paillier key pairs and safe primes for TSS.
// This is CPU-intensive (finding 1024-bit safe primes) and can take anywhere
// from 15 seconds on a fast machine to several minutes on a loaded server.
// The timeout is configurable via TssParams.PreParamsTimeout (defaults to 1
// minute if unset). In devnet/CI environments with many concurrent nodes,
// a longer timeout (e.g. 10 minutes) is recommended.
// preParamsTimeout is the network's safe-prime generation budget, with the
// documented 1-minute fallback when unset. VR2-18: the generator and the CONSUMER
// must share one value, or a consumer could give up while a legitimate generation
// is still running (or wait far past the point one could still arrive).
//
// NOTE (open, not closed by this change): PreParamsTimeout is currently unset on
// every network, so this returns 1 minute everywhere, while safe-prime generation
// is documented as "15 seconds on a fast machine to several minutes on a loaded
// server" and its concurrency scales down with core count. On a low-core witness
// that budget may be routinely insufficient, which turns the clean-fail below into
// a node that never completes a keygen. Benchmark on representative hardware and
// set PreParamsTimeout per network before relying on this in production.
//
// This is ONE budget, not two: callers kick GeneratePreParams off asynchronously,
// so the caller waits at most this long in total. Calling it inline would have
// blocked for a full budget generating, then waited another full budget here — 2x,
// all with tssMgr.lock held.
// Session-id prefixes. Used both when a session is created and when BlockTick
// inspects actionMap to see what is still running, so the two can never drift.
const (
	sessionPrefixKeygen  = "keygen-"
	sessionPrefixSign    = "sign-"
	sessionPrefixReshare = "reshare-"
)

// deferReshare records one more consecutive deferral for keyId and reports whether
// the reshare should still be skipped. It returns false once MAX_RESHARE_DEFERRALS
// consecutive deferrals have been made, so a key under continuous signing load
// eventually reshares instead of being starved forever (VR2-09).
func (tssMgr *TssManager) deferReshare(keyId string) bool {
	tssMgr.reshareDeferralLock.Lock()
	defer tssMgr.reshareDeferralLock.Unlock()

	if tssMgr.reshareDeferrals == nil {
		tssMgr.reshareDeferrals = make(map[string]int)
	}
	tssMgr.reshareDeferrals[keyId]++
	if tssMgr.reshareDeferrals[keyId] > MAX_RESHARE_DEFERRALS {
		log.Warn("reshare deferral limit reached; proceeding despite an in-flight sign",
			"keyId", keyId, "deferrals", tssMgr.reshareDeferrals[keyId])
		delete(tssMgr.reshareDeferrals, keyId)
		return false
	}
	return true
}

// clearReshareDeferrals resets the streak once a key's reshare actually proceeds.
func (tssMgr *TssManager) clearReshareDeferrals(keyId string) {
	tssMgr.reshareDeferralLock.Lock()
	defer tssMgr.reshareDeferralLock.Unlock()
	delete(tssMgr.reshareDeferrals, keyId)
}

// reshareThresholdFloor is the lowest threshold a reshare may give the new key:
// signing must still need more than half of the current committee
// (threshold+1 > electionSize/2). That keeps a theft out of reach of anything
// short of a committee majority while leaving room for members that are not
// ready: at 18 seats a reshare among 14 still proceeds, among 13 it waits. A
// genuinely smaller committee lowers the floor with it.
func reshareThresholdFloor(electionSize int) int {
	elecT, _ := tss_helpers.GetThreshold(electionSize)
	return min(electionSize/2, elecT)
}

// minPartiesForThreshold is the smallest party count n with GetThreshold(n) >= t.
func minPartiesForThreshold(t int) int {
	n := t + 1
	for {
		if got, _ := tss_helpers.GetThreshold(n); got >= t {
			return n
		}
		n++
	}
}

// readmitBanned adds banned members back to `selected` until it holds `need`
// parties, taking them in banOrder (lowest blame score first) and only those
// that are eligible for this list, ready, not blamed on this key and not
// excluded by a POA-8 accusation. It returns the new list and the accounts it
// let back in.
func readmitBanned(selected []Participant, need int, banOrder []string, eligible, ready, blamed, accused map[string]bool) ([]Participant, []string) {
	if len(selected) >= need {
		return selected, nil
	}
	in := make(map[string]bool, len(selected))
	for _, p := range selected {
		in[p.Account] = true
	}
	var back []string
	for _, acct := range banOrder {
		if len(selected) >= need {
			break
		}
		if in[acct] || !eligible[acct] || !ready[acct] || blamed[acct] || accused[acct] {
			continue
		}
		selected = append(selected, Participant{Account: acct})
		in[acct] = true
		back = append(back, acct)
	}
	return selected, back
}

// participantSetTag is a short, order-independent fingerprint of the OLD and NEW
// participant sets chosen for a reshare.
//
// B9 (GV-H8 family): both sets are filtered by `readyAccounts`, which is built
// from the gossip attestations THIS node happened to receive — it is convergent,
// not consensus. Two nodes can therefore choose different sets for the same
// reshare, and the NEW set's size feeds the VSS polynomial degree
// (GetThreshold(origNewSize)) and the pre-flight quorum floor. Today the session
// id carries no participant information at all, so nodes with divergent views
// join the SAME session and abort mid-protocol.
//
// Binding this tag into the session id makes a divergent view a clean MISS: such a
// node forms a different session id, never joins, and simply retries next
// interval, instead of contributing to a session whose degree it disagrees with.
//
// Accounts are sorted so the tag depends on set MEMBERSHIP, not on iteration or
// registry order.
//
// This does NOT make the chosen set deterministic — that requires an additive,
// per-interval on-chain readiness commitment, which is a larger change (and must
// never be a frozen snapshot: that variant was reverted as GV-H8). It bounds the
// damage of divergence rather than removing divergence.
func participantSetTag(oldSet, newSet []Participant) string {
	accounts := func(ps []Participant) []string {
		out := make([]string, 0, len(ps))
		for _, p := range ps {
			out = append(out, p.Account)
		}
		sort.Strings(out)
		return out
	}
	h := sha256.New()
	for _, a := range accounts(oldSet) {
		h.Write([]byte(a))
		h.Write([]byte{0})
	}
	h.Write([]byte{1}) // domain separator between the old and new sets
	for _, a := range accounts(newSet) {
		h.Write([]byte(a))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// inFlightSessions reports which keys currently have a ceremony running, split by
// kind, from the dispatchers still registered in actionMap.
//
// VR2-09: BlockTick's keyLocks map is rebuilt every block and is populated ONLY
// from actions generated in THAT block, so it never saw a session started in an
// earlier block. A reshare session runs for many blocks (up to ReshareTimeout),
// while sign ticks come far more often — so the next sign tick scheduled a sign
// for a key whose reshare was still running its rounds on the same nodes. The two
// ceremonies then competed and both timed out. With a Pending vault generation
// being reshared every epoch (VR2-10), that collision repeated until activation
// never landed: 6 of 15 devnet rotations stalled.
//
// actionMap entries are removed only when the session's Done() resolves, so
// membership here is exactly "still in flight".
//
// This is per-node scheduling state and MAY differ slightly between nodes (one
// node's dispatcher can finish a moment before another's). That is safe by the
// same argument the reshare-skip and readiness gates already rely on: choosing
// whether to START a ceremony is a participation decision reconciled by the 2/3
// quorum and retried next interval, not a CID-committing consensus output. It can
// cost a retry; it cannot fork.
func (tssMgr *TssManager) inFlightSessions() (ceremony map[string]bool, signing map[string]bool) {
	ceremony = make(map[string]bool)
	signing = make(map[string]bool)

	tssMgr.bufferLock.RLock()
	defer tssMgr.bufferLock.RUnlock()

	for sessionId, dispatcher := range tssMgr.actionMap {
		if dispatcher == nil {
			continue
		}
		keyId := dispatcher.KeyId()
		if keyId == "" {
			continue
		}
		switch {
		case strings.HasPrefix(sessionId, sessionPrefixReshare),
			strings.HasPrefix(sessionId, sessionPrefixKeygen):
			ceremony[keyId] = true
		case strings.HasPrefix(sessionId, sessionPrefixSign):
			signing[keyId] = true
		}
	}
	return ceremony, signing
}

// HeldAttestations lists, per readiness target block, the accounts whose signed
// attestations this node holds (sorted). Read-only; the devnet block pacemaker
// compares it across nodes so a readiness window never closes on fast blocks
// before its gossip has converged.
func (tssMgr *TssManager) HeldAttestations() map[string][]string {
	tssMgr.gossipLock.RLock()
	defer tssMgr.gossipLock.RUnlock()
	out := make(map[string][]string, len(tssMgr.gossipAttestations))
	for target, atts := range tssMgr.gossipAttestations {
		accounts := make([]string, 0, len(atts))
		for account := range atts {
			accounts = append(accounts, account)
		}
		sort.Strings(accounts)
		out[target] = accounts
	}
	return out
}

// InFlightCounts reports how many keygen/reshare ceremonies and signing sessions
// are still running on this node, and how much TSS work is still running after
// its session left actionMap (commit, broadcast, pre-params generation).
// Read-only; used by the devnet block pacemaker.
func (tssMgr *TssManager) InFlightCounts() (ceremony int, signing int, background int64) {
	c, s := tssMgr.inFlightSessions()
	return len(c), len(s), tssMgr.background.Load()
}

func (tssMgr *TssManager) preParamsTimeout() time.Duration {
	if tssMgr.sconf == nil {
		return time.Minute
	}
	if timeout := tssMgr.sconf.TssParams().PreParamsTimeout; timeout != 0 {
		return timeout
	}
	return time.Minute
}

// awaitPreParams waits for a pre-generated Paillier parameter set, BOUNDED.
//
// VR2-18: this used to be a bare `<-tssMgr.preParams` in KeyGenDispatcher.Start.
// GeneratePreParams is best-effort — it TryLocks and, on contention or on a
// generation failure, returns WITHOUT ever writing the channel. The bare receive
// therefore blocked forever, and it runs INSIDE the RunActions dispatcher loop
// while tssMgr.lock is held, which is only released after the loop. Every later
// RunActions call TryLocks, logs "skipped, lock held by previous batch" and
// returns. So a single keygen against an empty/failed pool silently froze that
// node's ENTIRE TSS participation — all signing, resharing and keygen, for every
// chain — until the process was restarted.
//
// Bounding it converts that permanent freeze into a clean failure the caller
// retries on the next interval. The lock is released as soon as Start() returns.
func (tssMgr *TssManager) awaitPreParams(ctx context.Context, sessionId string) (ecKeyGen.LocalPreParams, error) {
	timeout := tssMgr.preParamsTimeout()
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	// Defensive: every production construction site sets msgCtx, but a nil ctx
	// here would panic in the select rather than clean-fail, which is the exact
	// class of failure this change exists to remove.
	if ctx == nil {
		ctx = context.Background()
	}

	select {
	case preParams := <-tssMgr.preParams:
		return preParams, nil
	case <-ctx.Done():
		log.Error("preparams wait cancelled; keygen will retry",
			"sessionId", sessionId, "err", ctx.Err())
		return ecKeyGen.LocalPreParams{}, fmt.Errorf("preparams wait cancelled: %w", ctx.Err())
	case <-timer.C:
		// ERROR, not Warn: on a node whose hardware cannot generate within the
		// budget this recurs every keygen, and the only other symptom is a
		// Verbose "RunActions skipped" line.
		log.Error("timed out waiting for preparams; keygen clean-failed and will retry",
			"sessionId", sessionId, "timeout", timeout)
		return ecKeyGen.LocalPreParams{}, fmt.Errorf("timed out after %s waiting for preparams", timeout)
	}
}

// preParamsPoolCap bounds the pre-parameter pool (TSS-BATCH-1). One set is a few
// KB; the cap only guards against an absurd key count.
const preParamsPoolCap = 64

// DEFAULT_PREPARAMS_POOL is the fill level kept when no ceremony batch is coming.
const DEFAULT_PREPARAMS_POOL = 2

// GeneratePreParams tops the pool up to its fill target, one set at a time.
//
// TSS-BATCH-1: the pool used to hold ONE set and was refilled only when empty,
// while RunActions starts a batch's dispatchers one after another and every
// ECDSA reshare (new party) or keygen takes one set in Start(). A batch of N such
// sessions therefore cost a node N back-to-back generations (seconds on a fast
// machine, minutes on a loaded one), so a slow node started its later sessions
// minutes after the others had given up on them. Every party is required, so
// those sessions failed for everyone, and the retry one interval later repeated
// it. The pool is now filled ahead of the batch (raisePreParamsTarget from the
// readiness window) and topped up after it, so starting a session no longer waits
// on generation.
func (tssMgr *TssManager) GeneratePreParams() {
	if !tssMgr.preParamsLock.TryLock() {
		return
	}
	defer tssMgr.preParamsLock.Unlock()
	tssMgr.background.Add(1)
	defer tssMgr.background.Add(-1)

	gen := tssMgr.genPreParams
	if gen == nil {
		gen = func(timeout time.Duration) (*ecKeyGen.LocalPreParams, error) {
			return ecKeyGen.GeneratePreParams(timeout)
		}
	}
	for target := tssMgr.preParamsFillTarget(); len(tssMgr.preParams) < target; target = tssMgr.preParamsFillTarget() {
		timeout := tssMgr.preParamsTimeout()
		log.Info("need to generate preparams", "have", len(tssMgr.preParams), "target", target, "timeout", timeout)
		preParams, err := gen(timeout)
		if err != nil {
			log.Error("preparams generation failed", "err", err)
			return
		}
		select {
		case tssMgr.preParams <- *preParams:
			log.Info("preparams generated successfully", "have", len(tssMgr.preParams), "target", target)
		default:
			// Full: only a consumer can make room, so stop here.
			return
		}
	}
}

// preParamsFillTarget is how many sets GeneratePreParams keeps ready; see
// preParamsFillLevel.
func (tssMgr *TssManager) preParamsFillTarget() int {
	return preParamsFillLevel(tssMgr.preParamsBatch.Load(), tssMgr.preParamsTarget.Load(), cap(tssMgr.preParams))
}

// preParamsFillLevel is the pool's fill level. With the batch pool in force it is
// the largest batch announced so far (raisePreParamsTarget), at least
// DEFAULT_PREPARAMS_POOL, at most the pool's capacity. Below the 0.7.0 line it is
// one set, refilled when taken, as on the 0.3.0 build.
func preParamsFillLevel(batch bool, announced int64, capacity int) int {
	if !batch {
		return 1
	}
	target := int(announced)
	if target < DEFAULT_PREPARAMS_POOL {
		target = DEFAULT_PREPARAMS_POOL
	}
	if target > capacity {
		target = capacity
	}
	return target
}

// batchPreParamsActive reports whether the TSS-BATCH-1 pool is in force at bh:
// sets kept ready for every ceremony of the coming batch, and a member short of
// them holding back its readiness claim. reshareTakesPooledPreParams goes with it.
// Both wait for the session-shape line (TssSessionShapeActive): with them a member
// starts its reshares without generating in round 2, the 0.3.0 build still
// generates there, and in a committee that mixes the two the 0.3.0 member is the
// one party the others wait on, so it is blamed and banned (devnet B1-FIX: five
// reshares at one rotate block, the 0.3.0 member blamed on one and left out of
// every later session). Below the line every node keeps the 0.3.0 pool.
func (tssMgr *TssManager) batchPreParamsActive(bh uint64) bool {
	return tssMgr.sessionShapeActive(bh)
}

// reshareTakesPooledPreParams reports whether a node joining a reshare's new
// committee takes its Paillier set from the pool (B1) rather than letting tss-lib
// generate it in round 2, as the 0.3.0 build does. Same line as
// batchPreParamsActive.
func (tssMgr *TssManager) reshareTakesPooledPreParams(bh uint64) bool {
	return tssMgr.batchPreParamsActive(bh)
}

// keygenReadinessGateActive reports whether a keygen waits for threshold+1
// participants to be connected before it starts and aborts otherwise (VR2-08).
// The 0.3.0 build starts every keygen; a node that aborts while a 0.3.0 member
// starts fails the session for everyone and is the party it blames. Same line as
// the session shapes.
func (tssMgr *TssManager) keygenReadinessGateActive(bh uint64) bool {
	return tssMgr.sessionShapeActive(bh)
}

// raisePreParamsTarget makes the pool keep at least `need` sets from now on. It
// never lowers the target: a node that needed N sets for one batch will need
// them again at the next epoch's reshares.
func (tssMgr *TssManager) raisePreParamsTarget(need int) {
	for {
		cur := tssMgr.preParamsTarget.Load()
		if int64(need) <= cur || tssMgr.preParamsTarget.CompareAndSwap(cur, int64(need)) {
			return
		}
	}
}

// countPreParamsNeed is how many pre-parameter sets this node's own dispatchers
// will take at a rotate block: one per ECDSA reshare it joins as a new party and
// one per ECDSA keygen (EdDSA takes none, dispatcher.go B1 note). It mirrors the
// action list BlockTick builds at that block, minus the deferral path, which can
// only lower the count; an undercount costs one on-demand generation, the old
// behaviour, for that session only.
func countPreParamsNeed(reshareKeys, newKeys []tss_db.TssKey, skipReshare func(keyId string) bool) int {
	need := 0
	for _, key := range reshareKeys {
		if key.Algo == tss_db.EcdsaType && !skipReshare(key.Id) {
			need++
		}
	}
	for _, key := range newKeys {
		if key.Algo == tss_db.EcdsaType {
			need++
		}
	}
	return need
}

// reshareWindow picks the keys one rotate block reshares. Up to
// MAX_RESHARES_PER_ROTATE keys pass through unchanged, order included, so a
// network with few keys behaves exactly as before. Beyond that the keys are sorted
// by id and a window of MAX_RESHARES_PER_ROTATE is taken, starting at a position
// that advances every rotate block: over consecutive rotate blocks every key gets
// a turn, and a key that keeps failing cannot hold the others back. A pure
// function of the key list and the block height, so every node running this code
// selects the same keys at the same rotate block. The readiness count
// (countPreParamsNeed) must see the same window as the batch it prepares for.
func reshareWindow(keys []tss_db.TssKey, bh, rotateInterval uint64) []tss_db.TssKey {
	if len(keys) <= MAX_RESHARES_PER_ROTATE {
		return keys
	}
	if rotateInterval == 0 {
		rotateInterval = 1
	}
	sorted := slices.Clone(keys)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Id < sorted[j].Id })
	n := uint64(len(sorted))
	start := (bh / rotateInterval) * MAX_RESHARES_PER_ROTATE % n
	out := make([]tss_db.TssKey, 0, MAX_RESHARES_PER_ROTATE)
	for i := uint64(0); i < MAX_RESHARES_PER_ROTATE; i++ {
		out = append(out, sorted[(start+i)%n])
	}
	return out
}

// withholdReadinessForPreParams decides whether this node must hold back its
// readiness attestation for a rotate block because it could not start every
// ceremony at that block on time: it joins them as a new party (member) and has
// fewer sets ready than they take. Holding back the attestation keeps the node
// out of that batch's party lists on every node alike, exactly as if it were
// offline, instead of putting it in every list and making each of its later
// sessions fail for all parties. A retiring-generation signer that is not a
// member joins only as an old party and takes no sets.
func withholdReadinessForPreParams(batch, isMember bool, need, have int) bool {
	return batch && isMember && need > 0 && have < need
}

func (tssMgr *TssManager) BlockTick(bh uint64, headHeight *uint64) {
	tssMgr.lastBlockHeight.Store(bh)
	tssMgr.preParamsBatch.Store(tssMgr.batchPreParamsActive(bh))
	tssMgr.cleanupGossipState(bh)

	if headHeight == nil {
		return
	}
	//First check if we are in sync or not
	if *headHeight > 20 && bh < *headHeight-20 {
		return
	}

	if !tssMgr.sconf.ConsensusParams().TssIndexed(bh) {
		return
	}

	slotInfo := stateEngine.CalculateSlotInfo(bh)

	schedule := tssMgr.scheduler.GetSchedule(slotInfo.StartHeight)

	var witnessSlot *stateEngine.WitnessSlot
	for _, slot := range schedule {
		if slot.SlotHeight == slotInfo.StartHeight {
			witnessSlot = &slot
			break
		}
	}

	// Off-chain gossip readiness: broadcast a per-height BLS-signed attestation
	// before upcoming reshare and signing intervals. All honest nodes converge
	// to the same attestation set, which RunActions uses to build deterministic
	// party lists. Readiness is per-height (not per-key) because if a node is
	// up, it can participate in any key's operations at that height.
	rotateInterval := getRotateInterval(tssMgr.sconf)
	signInterval := getSignInterval(tssMgr.sconf)
	readinessOffset := getReadinessOffset(tssMgr.sconf)

	// Flag any key this node is a listed holder of but cannot load its share
	// for (held_shares.go). Read only, off the tick's path.
	if bh%rotateInterval == 0 {
		go tssMgr.reportMissingShares(bh)
	}
	// Row 46c: erase this node's shares of live keys older than the newest two
	// accepted epochs (prune_shares.go). Local only, off the tick's path, and
	// OFF-PHASE (mainnet-conditions check, owner rule 11-28): reshares start on
	// the rotation block and signs on the sign interval, and every listed party
	// must answer within its RPC deadline, so the pruner's disk I/O runs a
	// quarter interval after the rotation block, when no session starts.
	if rotateInterval >= 4 && bh%rotateInterval == rotateInterval/4 {
		go tssMgr.pruneOldEpochShares(bh)
	}

	// Collect upcoming target blocks that need readiness gossip.
	// Only broadcast if there is actual work scheduled for that height.
	gossipTargets := make(map[uint64]bool)
	// TSS-BATCH-1: pre-parameter sets this node's dispatchers take at each
	// upcoming rotate block when it joins as a new party (countPreParamsNeed).
	preParamsNeed := make(map[uint64]int)
	blocksUntilReshare := rotateInterval - (bh % rotateInterval)
	if blocksUntilReshare <= readinessOffset && bh%rotateInterval != 0 {
		// Check if there are keys that need reshare at the next rotate interval.
		if electionData, err := tssMgr.electionDb.GetElectionByHeight(bh); err == nil {
			// A23: these two reads used to drop their error, so a Mongo blip
			// read as "no keys" and this node silently skipped readiness
			// gossip for a rotation its peers were preparing. Readiness gates
			// participation, so that is not a harmless miss. Say so and leave
			// the targets alone; the next tick re-evaluates.
			reshareKeys, reshareErr := tssMgr.tssKeys.FindEpochKeys(electionData.Epoch)
			newKeys, newErr := tssMgr.tssKeys.FindNewKeys(bh + blocksUntilReshare)
			if reshareErr != nil || newErr != nil {
				log.Error("readiness gossip: key read failed, not scheduling gossip this tick",
					"blockHeight", bh, "reshareErr", reshareErr, "newErr", newErr)
				reshareKeys, newKeys = nil, nil
			}
			// 18j: the ACTION paths filter the allowlist before they act
			// (filterScheduledKeys at the two rotate sites), and readiness did
			// not -- so a contract's non-permitted keys still counted toward
			// every member's preParamsNeed, holding readiness against sessions
			// that can never run. Same gate, and resolved at the same target
			// height the rest of this block already resolves at. Found by
			// lordbutterfly reviewing #289.
			target := bh + blocksUntilReshare
			reshareKeys = tssMgr.filterScheduledKeys(reshareKeys, target, "readiness-reshare")
			newKeys = tssMgr.filterScheduledKeys(newKeys, target, "readiness-keygen")
			if tssMgr.sessionShapeActive(target) {
				reshareKeys = reshareWindow(reshareKeys, target, rotateInterval)
			}
			if len(reshareKeys) > 0 || len(newKeys) > 0 {
				gossipTargets[target] = true
				preParamsNeed[target] = countPreParamsNeed(reshareKeys, newKeys, func(keyId string) bool {
					return tssMgr.shouldSkipReshareForVaultRotation(keyId, target)
				})
			}
		}
	}
	blocksUntilSign := signInterval - (bh % signInterval)
	if blocksUntilSign <= readinessOffset && bh%signInterval != 0 {
		// Check if there are unsigned signing requests pending.
		signingRequests, reqErr := tssMgr.tssRequests.FindUnsignedRequests(bh)
		if reqErr != nil {
			// Readiness gossip, same reasoning as the key reads above: a failed
			// read is not "no work", and not gossiping readiness keeps this node
			// out of a session its peers are preparing.
			log.Error("readiness gossip: sign-request read failed, not scheduling gossip this tick",
				"blockHeight", bh, "err", reqErr)
			signingRequests = nil
		}
		if len(signingRequests) > 0 {
			gossipTargets[bh+blocksUntilSign] = true
		}
	}

	if len(gossipTargets) > 0 {
		selfAccount := tssMgr.config.Get().HiveUsername

		// Check if we're an election member.
		electionData, err := tssMgr.electionDb.GetElectionByHeight(bh)
		isMember := false
		if err == nil && electionData.Members != nil {
			for _, m := range electionData.Members {
				if m.Account == selfAccount {
					isMember = true
					break
				}
			}
		}

		// V-A: a fund-holding retiring/draining-gen committee member must ALSO emit
		// readiness — even when churned OUT of the current election — so the
		// migration sweep of that gen can still reach threshold (else C-A/V-A
		// freeze: >1/3 of the old committee churns out → migration can never sign).
		// Deterministic on-chain set; empty/inert unless VaultRotationV2Enabled AND a
		// retiring/draining BTC gen exists. Widens the convergent gossip set, does
		// NOT replace it (not GV-H8).
		// VR2-10: include a PENDING generation's keygen committee, so skipping its
		// pre-activation reshare cannot strand the signers that must still produce
		// its BRK-2 check-signature after an election churn. HasReadiness (not Has)
		// keeps this out of the bond-lock predicate.
		retiringEligible := tssMgr.retiringGenSignerSet(bh).HasReadiness(selfAccount)

		if isMember || retiringEligible {
			for targetBlock := range gossipTargets {
				blocksUntil := targetBlock - bh
				inSettlePeriod := blocksUntil <= DEFAULT_SETTLE_BLOCKS
				dedupKey := strconv.FormatUint(targetBlock, 10)

				// TSS-BATCH-1: a member attests for a rotate block only once it holds a
				// pre-parameter set for every ceremony it will start there. Until then
				// it keeps filling the pool and retries next block; if the window
				// closes first it sits this batch out, the same as an offline node,
				// instead of joining every party list and starting its later sessions
				// after the others have timed out. Only whether this node sends its own
				// signed claim changes; the claim and the convergence are untouched.
				//
				// Below the 0.7.0 line (batchPreParamsActive) neither: the pool keeps
				// one set and every member attests, as on the 0.3.0 build.
				withhold := false
				batch := tssMgr.batchPreParamsActive(targetBlock)
				if need := preParamsNeed[targetBlock]; batch && need > 0 && isMember && !inSettlePeriod {
					if c := cap(tssMgr.preParams); need > c {
						need = c // beyond the pool's capacity the extra sets are generated on demand, as before
					}
					tssMgr.raisePreParamsTarget(need)
					go tssMgr.GeneratePreParams()
					withhold = withholdReadinessForPreParams(batch, isMember, need, len(tssMgr.preParams))
					if withhold {
						tssMgr.gossipLock.Lock()
						if tssMgr.readinessWithheld == nil {
							tssMgr.readinessWithheld = make(map[string]bool)
						}
						first := !tssMgr.readinessSent[dedupKey] && !tssMgr.readinessWithheld[dedupKey]
						tssMgr.readinessWithheld[dedupKey] = true
						tssMgr.gossipLock.Unlock()
						if first {
							log.Warn("withholding readiness until preparams are ready",
								"targetBlock", targetBlock, "have", len(tssMgr.preParams), "need", need)
						}
					}
				}

				// During the announce phase, sign and store our own attestation.
				// During the settle phase, skip new attestations but still gossip.
				tssMgr.gossipLock.Lock()
				alreadySent := tssMgr.readinessSent[dedupKey]
				if !inSettlePeriod && !alreadySent && !withhold {
					tssMgr.readinessSent[dedupKey] = true
				}
				tssMgr.gossipLock.Unlock()

				// Self-gate: don't attest readiness if this binary's version is below the
				// active consensus floor for the target — it could not participate anyway.
				floor := tssMgr.scheduler.TssMinimumConsensusVersion(targetBlock)
				belowFloor := !consensusversion.RunningVersion().MeetsConsensusMin(floor)
				// V-A / V5-6: a retiring-gen signer is EXEMPT from the current floor —
				// the migration signs the OLD key with the OLD committee's protocol, so
				// a current-network floor bump must not silence it (that would re-freeze
				// the migration). It still emits its running version; each sign type's
				// party filter applies the appropriate floor.
				effectiveBelowFloor := belowFloor && !retiringEligible
				if effectiveBelowFloor && !inSettlePeriod && !alreadySent {
					log.Verbose("skipping readiness attestation; running version below active floor",
						"targetBlock", targetBlock, "floor", floor.Format())
				}

				if !effectiveBelowFloor && !inSettlePeriod && !alreadySent && !withhold {
					att, err := tssMgr.signReadyAttestation(targetBlock)
					if err != nil {
						log.Warn("failed to sign readiness attestation",
							"targetBlock", targetBlock, "err", err)
					} else {
						tssMgr.gossipLock.Lock()
						if tssMgr.gossipAttestations[dedupKey] == nil {
							tssMgr.gossipAttestations[dedupKey] = make(map[string]ReadyAttestation)
						}
						tssMgr.gossipAttestations[dedupKey][selfAccount] = *att
						tssMgr.gossipLock.Unlock()

						log.Info("signed readiness attestation",
							"account", selfAccount, "targetBlock", targetBlock)
					}
				}

				// Gossip amplification: every block tick re-broadcasts the full
				// bundle so late-joining or poorly-connected nodes catch up.
				tssMgr.broadcastGossipBundle(targetBlock)
			}
		}

		// Evict stale readinessSent / readinessWithheld entries from previous cycles.
		tssMgr.gossipLock.Lock()
		for k := range tssMgr.readinessSent {
			if block, err := strconv.ParseUint(k, 10, 64); err == nil && block+5 < bh {
				delete(tssMgr.readinessSent, k)
			}
		}
		for k := range tssMgr.readinessWithheld {
			if block, err := strconv.ParseUint(k, 10, 64); err == nil && block+5 < bh {
				delete(tssMgr.readinessWithheld, k)
			}
		}
		tssMgr.gossipLock.Unlock()
	}

	// tssMgr.activeActions
	if witnessSlot != nil {
		isLeader := witnessSlot.Account == tssMgr.config.Get().HiveUsername

		keyLocks := make(map[string]bool)
		// VR2-09: seed the locks from sessions still IN FLIGHT from earlier blocks,
		// not just from actions generated in THIS block. Without this, a sign was
		// scheduled for a key whose multi-block reshare was still running its
		// rounds, the two ceremonies competed for the same parties, and both timed
		// out — repeatedly, because a Pending generation is reshared every epoch.
		// Both the locks and the deferral change which actions this block runs, and
		// so every later action's session id, so they wait for the session shapes
		// (TssSessionShapeActive); a nil map locks and defers nothing.
		shapeActive := tssMgr.sessionShapeActive(bh)
		var inFlightCeremony, inFlightSign map[string]bool
		if shapeActive {
			inFlightCeremony, inFlightSign = tssMgr.inFlightSessions()
		}
		for keyId := range inFlightCeremony {
			keyLocks[keyId] = true
		}
		generatedActions := make([]QueuedAction, 0)
		if bh%rotateInterval == 0 {

			electionData, err := tssMgr.electionDb.GetElectionByHeight(bh)
			if err != nil || electionData.Members == nil {
				log.Warn("election data missing, skipping rotate", "blockHeight", bh, "err", err)
				return
			}

			epoch := electionData.Epoch
			// A23: fail CLOSED, like the election read just above. This is the
			// rotate SCHEDULER: a dropped error read as "no keys", so a node
			// with a momentary Mongo fault generated no reshare/keygen actions
			// at a rotate block where every healthy peer generated them --
			// diverging on scheduling rather than on one lookup. Skipping the
			// whole tick is correct and cheap: the next rotate interval
			// re-selects the same keys.
			reshareKeys, reshareErr := tssMgr.tssKeys.FindEpochKeys(epoch)
			if reshareErr != nil {
				log.Error("reshare key read failed, skipping rotate", "blockHeight", bh, "epoch", epoch, "err", reshareErr)
				return
			}
			reshareKeys = tssMgr.filterScheduledKeys(reshareKeys, bh, "reshare")
			if shapeActive {
				reshareKeys = reshareWindow(reshareKeys, bh, rotateInterval)
			}

			for _, key := range reshareKeys {
				// M1.3 (Build Map §7 N1, U-1): under vault-rotation-v2 the BTC vault
				// key rotates by fresh keygen, not reshare — skip ONLY that keyId
				// here. PER-KEYID, never a loop-level gate: all other chains share
				// this reshare loop and must keep resharing. Deterministic (pure
				// function of bh + the config BTC-contract prefix), so every node
				// skips the identical keyId at the identical height → no divergent
				// session/party-list. Inert until VaultRotationV2Enabled flips.
				// VR2-12 (0.12.0): a pending gen's skip lifts once its check-sig has
				// verified, a node-local flag (see shouldSkipReshareForVaultRotation).
				if tssMgr.shouldSkipReshareForVaultRotation(key.Id, bh) {
					continue
				}
				// VR2-09: prefer an in-flight SIGN over starting a reshare of the
				// same key. A sign is one round-trip and, for a pending vault
				// generation, it is the BRK-2 check-signature that unblocks
				// activation; starting a reshare on top of it makes both time out.
				// The reshare is re-selected next rotate interval.
				if inFlightSign[key.Id] && tssMgr.deferReshare(key.Id) {
					log.Verbose("deferring reshare: a sign for this key is still in flight",
						"keyId", key.Id, "blockHeight", bh)
					continue
				}
				tssMgr.clearReshareDeferrals(key.Id)
				generatedActions = append(generatedActions, QueuedAction{
					Type:  ReshareAction,
					KeyId: key.Id,
					Algo:  tss_helpers.SigningAlgo(key.Algo),
				})
				keyLocks[key.Id] = true
			}
			// A23: fail closed, as above -- an unread "created" key means this
			// node skips a keygen its peers run.
			newKeys, newErr := tssMgr.tssKeys.FindNewKeys(bh)
			if newErr != nil {
				log.Error("new key read failed, skipping rotate", "blockHeight", bh, "err", newErr)
				return
			}
			newKeys = tssMgr.filterScheduledKeys(newKeys, bh, "keygen")

			for _, key := range newKeys {
				generatedActions = append(generatedActions, QueuedAction{
					Type:  KeyGenAction,
					KeyId: key.Id,
					Algo:  tss_helpers.SigningAlgo(key.Algo),
				})
				keyLocks[key.Id] = true
			}
		}
		if bh%signInterval == 0 {
			signingRequests, reqErr := tssMgr.tssRequests.FindUnsignedRequests(bh)
			if reqErr != nil {
				// Same fail-closed reasoning as the rotate scheduler above: an
				// unread request list is not an empty one, and silently
				// scheduling nothing diverges from peers whose read worked.
				log.Error("unsigned sign-request read failed, skipping sign scheduling this tick",
					"blockHeight", bh, "err", reqErr)
				signingRequests = nil
			}

			for _, signReq := range signingRequests {
				// This read used to drop its error, and the consequence was the
				// worst of the set: a zero-value TssKey has Status "", which is
				// not TssKeyActive, so a transient Mongo blip did not skip the
				// request -- it marked a perfectly good pending signature
				// FAILED, and SignFailed is not retried. One bad read destroyed
				// a signing request.
				// Classified, not blanket-skipped: FindKey returns
				// mongo.ErrNoDocuments for a key that genuinely does not exist,
				// and a request naming a nonexistent key SHOULD be failed --
				// that was the one correct outcome of the old code. Only a
				// TRANSIENT error leaves the request pending for a later tick.
				keyInfo, keyErr := tssMgr.tssKeys.FindKey(signReq.KeyId)
				if keyErr != nil && !errors.Is(keyErr, mongo.ErrNoDocuments) {
					log.Error("sign request key read failed, leaving the request pending",
						"keyId", signReq.KeyId, "blockHeight", bh, "err", keyErr)
					continue
				}
				if keyInfo.Status != tss_db.TssKeyActive {
					log.Warn(
						"marking sign request as failed for non-active key",
						"keyId",
						keyInfo.Id,
						"status",
						keyInfo.Status,
					)
					tssMgr.tssRequests.UpdateRequest(tss_db.TssRequest{
						KeyId:  signReq.KeyId,
						Msg:    signReq.Msg,
						Sig:    signReq.Sig,
						Status: tss_db.SignFailed,
					})
					continue
				}
				if !keyLocks[signReq.KeyId] {
					rawMsg, err := hex.DecodeString(signReq.Msg)
					if err == nil {
						generatedActions = append(generatedActions, QueuedAction{
							Type:  SignAction,
							KeyId: signReq.KeyId,
							Args:  rawMsg,
							Algo:  tss_helpers.SigningAlgo(keyInfo.Algo),
						})
					}
				}
			}
		}
		// Consume any recovery-scheduled actions (e.g., reshare retries after timeouts).
		// Skip queued actions whose key is already locked by a fresh action in this block
		// (the fresh reshare takes priority). Queued reshares that survive filtering also
		// populate keyLocks so they block signing, matching normal reshare/sign precedence.
		tssMgr.bufferLock.Lock()
		if len(tssMgr.queuedActions) > 0 {
			for _, qa := range tssMgr.queuedActions {
				if keyLocks[qa.KeyId] {
					log.Verbose("dropping queued action, key already locked by current block",
						"type", qa.Type, "keyId", qa.KeyId, "blockHeight", bh)
					continue
				}
				generatedActions = append(generatedActions, qa)
				if qa.Type == ReshareAction || qa.Type == KeyGenAction {
					keyLocks[qa.KeyId] = true
				}
			}
			tssMgr.queuedActions = tssMgr.queuedActions[:0]
		}
		tssMgr.bufferLock.Unlock()
		if len(generatedActions) > 0 {
			tssMgr.RunActions(generatedActions, witnessSlot.Account, isLeader, bh)
		}
	}

	// Keystore cleanup: delete flatfs entries for newly retired keys.
	if tss_db.KeyRetirementEnabled {
		if retiredKeys, err := tssMgr.tssKeys.FindNewlyRetired(bh); err == nil {
			for _, key := range retiredKeys {
				dsKey := makeKey("key", key.Id, int(key.Epoch))
				// M1.4 (Build Map §5a): share-zeroization is DELIBERATELY NOT wired to
				// this legacy TIME-gated delete. FindNewlyRetired fires on the grace
				// timer with ZERO fund check, so a stalled-migration key can still be
				// FUNDED here — secure-erasing it would turn a recoverable freeze into
				// PERMANENT loss (pruned-methodology key-lifecycle L1). zeroizeKeystoreEntry
				// (keystore_crypto.go) is written + tested as the primitive that S5's
				// FUND-GATED retire path calls after proving zero L1 balance; until then
				// this stays the pre-existing plain delete.
				if delErr := tssMgr.keyStore.Delete(context.Background(), dsKey); delErr != nil {
					log.Error("keystore delete failed", "keyId", key.Id, "epoch", key.Epoch, "err", delErr)
				} else {
					log.Info("keystore deleted (retired)", "keyId", key.Id, "epoch", key.Epoch)
				}
				// The activating keygen's copy (TSS-KG-1) is the same share; flatfs
				// returns nil for a key that is not there.
				if key.PublicKey != "" {
					if delErr := tssMgr.keyStore.Delete(context.Background(), keygenShareKey(key.PublicKey)); delErr != nil {
						log.Error("keystore delete failed (keygen copy)", "keyId", key.Id, "err", delErr)
					}
				}
			}
		}
	}
}

type score struct {
	Account          string
	Score            int
	Weight           int
	FirstEpoch       uint64
	EpochsSinceFirst uint64
}

type ScoreMap struct {
	BannedNodes map[string]bool
	// BanOrder lists the banned accounts lowest blame score first (ties by
	// account), the order in which readmitBanned lets them back in.
	BanOrder []string

	// ByFamily holds the same decision computed per KEY FAMILY -- the contract
	// that owns the key, as tssKeyOwner resolves it (18an). Always populated;
	// only consulted when PerFamilyActive.
	ByFamily map[string]FamilyBans
	// PerFamilyActive is set by the caller from
	// consensusversion.TssPerKeyFamilyBanActive. False => BannedFor/BanOrderFor
	// return the global set, so behaviour is byte-identical to before 18an.
	PerFamilyActive bool
}

// FamilyBans is one key family's ban decision (18an).
type FamilyBans struct {
	BannedNodes map[string]bool
	BanOrder    []string
}

// BannedFor returns the ban set that applies to keyId.
//
// 18an: before this, there was one global set and an EVM-only fault could ban a
// witness from the BTC vault's committee. The family is the key's owning
// contract, so each bridge's faults are scored against that bridge only.
//
// Two deliberate fallbacks to the global set: when the gate is off (so
// pre-activation behaviour is unchanged), and when the key id has no resolvable
// owner (it was not created through the contract path, so it has no family and
// the conservative answer is the network-wide set). A family that exists but has
// no blames bans nobody.
func (s ScoreMap) BannedFor(keyId string) map[string]bool {
	if !s.PerFamilyActive {
		return s.BannedNodes
	}
	family, ok := tssKeyOwner(keyId)
	if !ok {
		return s.BannedNodes
	}
	if f, present := s.ByFamily[family]; present {
		return f.BannedNodes
	}
	return map[string]bool{}
}

// BanOrderFor is BannedFor's companion for the ban-yield path, which readmits
// banned members lowest-score-first when too few remain to land a session.
func (s ScoreMap) BanOrderFor(keyId string) []string {
	if !s.PerFamilyActive {
		return s.BanOrder
	}
	family, ok := tssKeyOwner(keyId)
	if !ok {
		return s.BanOrder
	}
	if f, present := s.ByFamily[family]; present {
		return f.BanOrder
	}
	return nil
}

// BlameScore computes the banned-node set from on-chain blame data, anchored on the
// election for the PROCESSED height bh (passed in as initialElection). It previously read
// GetElectionByHeight(MaxInt64-1) — "the latest election, right now" — which two nodes
// racing a just-landed election (the async block-consumer race, consumer.go:45-57) could
// resolve differently, yielding divergent BannedNodes, divergent party lists, and an
// SSID-mismatch consensus fork (Constraint 2/3). RunActions passes the SAME currentElection
// it already resolved via GetElectionByHeight(bh) (tss.go), so the ban set is deterministic
// and byte-consistent with the party lists it filters. No behavior change when the latest
// election IS the one at bh (the common, non-race case).
func (tss *TssManager) BlameScore(initialElection elections.ElectionResult) ScoreMap {
	weightMap := make(map[string]int)
	nodeFirstEpoch := make(map[string]uint64) // Track first epoch each node appeared

	if initialElection.Members == nil {
		return ScoreMap{BannedNodes: make(map[string]bool)}
	}

	// Build set of current election members — only these will be scored
	currentMembers := make(map[string]bool, len(initialElection.Members))
	for _, member := range initialElection.Members {
		currentMembers[member.Account] = true
	}

	electionMap := make(map[uint64]elections.ElectionResult, 0)
	electionMap[initialElection.Epoch] = initialElection

	previousElections := tss.electionDb.GetPreviousElections(initialElection.Epoch, TSS_BLAME_EPOCH_COUNT)
	for _, election := range previousElections {
		electionMap[election.Epoch] = election

		// Track earliest appearance of each node (current members only).
		// GetPreviousElections returns descending order, so we must keep
		// the lowest epoch seen, not the first one encountered in iteration.
		for _, member := range election.Members {
			if currentMembers[member.Account] {
				if prev, exists := nodeFirstEpoch[member.Account]; !exists || election.Epoch < prev {
					nodeFirstEpoch[member.Account] = election.Epoch
				}
			}
		}
	}

	currentEpoch := initialElection.Epoch
	blameMap := make(map[string]int)
	timeoutBlameMap := make(map[string]int) // Separate tracking for timeouts vs errors
	errorBlameMap := make(map[string]int)

	// 18an: the same tallies, split by key family (the contract owning the key).
	// Accumulated unconditionally and only CONSULTED behind the version gate, so
	// nothing about the pre-activation decision changes.
	famBlame := make(map[string]map[string]int)
	famWeight := make(map[string]map[string]int)
	famTimeout := make(map[string]map[string]int)
	famError := make(map[string]map[string]int)
	bump := func(m map[string]map[string]int, family, account string) {
		inner, ok := m[family]
		if !ok {
			inner = make(map[string]int)
			m[family] = inner
		}
		inner[account]++
	}

	for _, election := range electionMap {
		blames, _ := tss.tssCommitments.GetBlames(&election.Epoch)

		// Compute threshold for this election's size to detect systemic failures.
		electionThreshold, _ := tss_helpers.GetThreshold(len(election.Members))

		for _, blame := range blames {
			bv := big.NewInt(0)
			blameBytes, _ := base64.RawURLEncoding.DecodeString(blame.Commitment)
			bv = bv.SetBytes(blameBytes)

			// Count how many nodes are blamed in this single commit.
			// A blame is systemic when fewer than threshold+1 nodes remain
			// unblamed — i.e. not enough shares for Lagrange interpolation.
			// For 19 nodes with threshold 12: maxBlamed = 19-13 = 6, so
			// blaming 7+ is systemic. Skip entirely to prevent cascading
			// blame death spirals from protocol-level failures (SSID
			// mismatch, network partition).
			blamedInCommit := 0
			for idx := range election.Members {
				if bv.Bit(idx) == 1 {
					blamedInCommit++
				}
			}
			maxBlamed := len(election.Members) - (electionThreshold + 1)
			if blamedInCommit > maxBlamed {
				log.Verbose("skipping systemic blame commit",
					"epoch", election.Epoch,
					"blamedCount", blamedInCommit,
					"maxBlamed", maxBlamed,
					"blameHeight", blame.BlockHeight)
				continue
			}

			// Weight is counted per non-systemic blame commit so the
			// denominator stays consistent with the filtered numerator.
			//
			// 18an: the per-family denominator is counted the same way, but only
			// over the commits of THAT family, so each bridge's failure rate is
			// measured against its own session count.
			family, hasFamily := tssKeyOwner(blame.KeyId)
			for _, member := range election.Members {
				if currentMembers[member.Account] {
					weightMap[member.Account]++
					if hasFamily {
						bump(famWeight, family, member.Account)
					}
				}
			}

			// Determine if this is a timeout or error based on metadata
			isTimeout := false
			if blame.Metadata != nil && blame.Metadata.Error != nil {
				// Check if error indicates timeout
				errMsg := *blame.Metadata.Error
				isTimeout = len(errMsg) > 0 && (errMsg == "timeout" || errMsg == "TIMEOUT")
			}

			for idx, member := range election.Members {
				if bv.Bit(idx) == 1 && currentMembers[member.Account] {
					blameMap[member.Account] += 1
					tss.metrics.IncrementBlameCount(member.Account)
					if isTimeout {
						timeoutBlameMap[member.Account] += 1
					} else {
						errorBlameMap[member.Account] += 1
					}
					if hasFamily {
						bump(famBlame, family, member.Account)
						if isTimeout {
							bump(famTimeout, family, member.Account)
						} else {
							bump(famError, family, member.Account)
						}
					}
				}
			}
		}
	}

	bannedNodes, banOrder := decideBans(
		blameMap, weightMap, timeoutBlameMap, errorBlameMap,
		nodeFirstEpoch, currentEpoch, len(initialElection.Members), 0, "network",
	)

	// 18an: and once per key family, each against its own denominator and with
	// a minimum blame count, because a per-family sample is small enough that a
	// bare percentage would ban on noise.
	byFamily := make(map[string]FamilyBans, len(famWeight))
	for family, weights := range famWeight {
		fb, fo := decideBans(
			famBlame[family], weights, famTimeout[family], famError[family],
			nodeFirstEpoch, currentEpoch, len(initialElection.Members),
			TSS_BAN_MIN_FAMILY_BLAMES, "family:"+family,
		)
		byFamily[family] = FamilyBans{BannedNodes: fb, BanOrder: fo}
	}

	return ScoreMap{
		BannedNodes: bannedNodes,
		BanOrder:    banOrder,
		ByFamily:    byFamily,
	}
}

// decideBans turns blame tallies into a ban set. Extracted from BlameScore so
// the identical rules -- grace period, the percentage threshold, the ban cap
// that keeps threshold+1 members seated, and the deterministic total order --
// apply to the network-wide score and to each per-key-family score (18an).
//
// minBlames is the floor below which the percentage cannot ban; 0 for the
// network-wide score, which keeps its pre-18an behaviour exactly.
func decideBans(
	blameMap map[string]int,
	weightMap map[string]int,
	timeoutBlameMap map[string]int,
	errorBlameMap map[string]int,
	nodeFirstEpoch map[string]uint64,
	currentEpoch uint64,
	electionSize int,
	minBlames int,
	what string,
) (map[string]bool, []string) {
	sortedArray := make([]score, 0)
	for account, weight := range weightMap {
		firstEpoch, exists := nodeFirstEpoch[account]
		epochsSinceFirst := uint64(0)
		if exists && currentEpoch >= firstEpoch {
			epochsSinceFirst = currentEpoch - firstEpoch
		}

		sortedArray = append(sortedArray, score{
			Account:          account,
			Score:            blameMap[account],
			Weight:           weight,
			FirstEpoch:       firstEpoch,
			EpochsSinceFirst: epochsSinceFirst,
		})
	}

	slices.SortFunc(sortedArray, func(a, b score) int {
		// L2-1 (FULL-PRUNED): total order. Score-only is non-total over the map-range
		// build of sortedArray, so when the ban cap truncates at a Score TIE two nodes
		// could ban DIFFERENT accounts -> divergent BannedNodes -> divergent party list
		// -> SSID/CID fork. Break ties on Account (deterministic, unique) so the truncated
		// set is byte-identical on every node.
		if a.Score != b.Score {
			return b.Score - a.Score
		}
		return strings.Compare(a.Account, b.Account)
	})

	bannedNodes := make(map[string]bool)
	bannedList := make([]string, 0)
	gracePeriodExemptions := make([]string, 0)

	// Ban cap: never ban so many nodes that fewer than threshold+1 remain.
	// This prevents cascading blame from making the network inoperable.
	networkThreshold, _ := tss_helpers.GetThreshold(electionSize)
	maxBans := electionSize - (networkThreshold + 1)
	if maxBans < 0 {
		maxBans = 0
	}

	for _, entry := range sortedArray {
		// Check grace period for new nodes
		gracePeriod := uint64(TSS_BAN_GRACE_PERIOD_EPOCHS)
		if entry.EpochsSinceFirst < gracePeriod {
			gracePeriodExemptions = append(gracePeriodExemptions, entry.Account)
			log.Verbose(
				"node in grace period, exempt from ban",
				"account",
				entry.Account,
				"score",
				entry.Score,
				"weight",
				entry.Weight,
				"epochsSinceFirst",
				entry.EpochsSinceFirst,
				"gracePeriod",
				gracePeriod,
			)
			continue
		}

		// Use configurable threshold instead of hardcoded 25%
		thresholdPercent := TSS_BAN_THRESHOLD_PERCENT
		failureRate := float64(entry.Score) / float64(entry.Weight) * 100.0

		// 18an: a per-family sample is small, so the percentage alone bans on
		// noise -- one blame against one session is a 100% rate. minBlames is 0
		// for the network-wide score, which therefore behaves exactly as before.
		if entry.Score < minBlames {
			log.Verbose("below the minimum blame count, not banning",
				"scope", what, "account", entry.Account, "score", entry.Score, "minBlames", minBlames)
			continue
		}
		if entry.Weight > 0 && entry.Score > entry.Weight*thresholdPercent/100 {
			if len(bannedList) >= maxBans {
				log.Verbose("ban cap reached, not banning further nodes",
					"account", entry.Account,
					"failureRate", failureRate,
					"bannedSoFar", len(bannedList),
					"maxBans", maxBans,
					"electionSize", electionSize)
				continue
			}
			bannedNodes[entry.Account] = true
			bannedList = append(bannedList, entry.Account)

			timeoutCount := timeoutBlameMap[entry.Account]
			errorCount := errorBlameMap[entry.Account]

			log.Verbose(
				"node banned",
				"account",
				entry.Account,
				"score",
				entry.Score,
				"weight",
				entry.Weight,
				"failureRate",
				failureRate,
				"threshold",
				thresholdPercent,
				"timeoutBlames",
				timeoutCount,
				"errorBlames",
				errorCount,
				"epochsSinceFirst",
				entry.EpochsSinceFirst,
			)
		} else {
			log.Verbose("node not banned", "account", entry.Account, "score", entry.Score, "weight", entry.Weight, "failureRate", failureRate, "threshold", thresholdPercent)
		}
	}

	if len(bannedList) > 0 {
		log.Verbose(
			"ban summary",
			"totalBanned",
			len(bannedList),
			"maxBans",
			maxBans,
			"electionSize",
			electionSize,
			"bannedNodes",
			bannedList,
			"gracePeriodExemptions",
			len(gracePeriodExemptions),
		)
	} else {
		log.Verbose("ban summary, no nodes banned", "maxBans", maxBans, "gracePeriodExemptions", len(gracePeriodExemptions))
	}

	banOrder := slices.Clone(bannedList)
	slices.Reverse(banOrder)
	return bannedNodes, banOrder
}

//Call process
// - Action is added to the queued list
// - Block Tick interval is triggered on 40 block (2 minute) intervals
// - Top 10-15 actions in the queue is executed via RunActions
// - Dispatcher instance is created; Handling p2p translation and others
// - Application specific instance is created (i.e ed25519, secp256k1, etc)

// hiveBlockInterval is one Hive L1 block (3s). N1-1: used to space tss_sign
// chunks so an account never exceeds hived's HIVE_CUSTOM_OP_BLOCK_LIMIT (5
// custom ops per account per pending block).
const hiveBlockInterval = 3 * time.Second

// signedSignResult pairs a completed sign result with whether the slot leader was a
// participant in that session's party. When the leader is absent (a fully churned-out
// retiring/drain committee) its completers publish the signature instead of it being
// stranded by a leader-only publish (NT-3).
type signedSignResult struct {
	res           KeySignResult
	leaderInParty bool
}

// selectSignBroadcasts picks the sign results THIS node should broadcast: the leader
// broadcasts all it holds; a non-leader broadcasts only results whose session party
// does not contain the leader (NT-3 never-brick). A leader-only policy (dropping the
// `|| !sr.leaderInParty`) would strand a sign whose party has no leader - that
// mutation fails TestSelectSignBroadcasts. Pure and unit-tested.
func selectSignBroadcasts(signedResults []signedSignResult, isLeader bool) []KeySignResult {
	out := make([]KeySignResult, 0, len(signedResults))
	for _, sr := range signedResults {
		if isLeader || !sr.leaderInParty {
			out = append(out, sr.res)
		}
	}
	return out
}

// broadcastSignResults posts the given completed sign results to Hive as
// vsc.tss_sign ops. NT-3: callable by any node that holds the results, not only
// the slot leader. The vsc.tss_sign ingest (state_engine.go) verifies each
// entry's signature against the key and applies UpdateRequest->SignComplete
// idempotently on (KeyId, Msg) with no submitter check, so duplicate broadcasts
// from multiple completers collapse to one SignComplete and one spend.
// Fire-and-forget; the Hive client has its own HTTP timeout.
func (tssMgr *TssManager) broadcastSignResults(signedResults []KeySignResult) {
	if len(signedResults) == 0 {
		return
	}

	//Signed Results submission
	sigPacket := make([]map[string]any, 0)
	for _, signResult := range signedResults {
		sigPacket = append(sigPacket, map[string]any{
			"key_id": signResult.KeyId,
			"msg":    hex.EncodeToString(signResult.Msg),
			"sig":    hex.EncodeToString(signResult.Signature),
		})
	}

	// NT-1: one vsc.tss_sign op per size-bounded chunk so no op exceeds Hive's
	// 8192-byte custom_json limit. The state engine marks each packet entry
	// signed independently, so N ops produce the same on-chain result as one op.
	chunks := chunkSigPacket(sigPacket, maxTssSignPacketBytes)
	for ci, chunk := range chunks {
		if ci > 0 {
			// N1-1: hived refuses an account's 6th and later custom op in one
			// pending block (HIVE_CUSTOM_OP_BLOCK_LIMIT = 5, database.cpp
			// limit_custom_op_count). Broadcasting every chunk back to back
			// meant ops 6+ (above ~130 signatures) were dropped for that block,
			// so "N ops produce the same result as one op" held only up to 5
			// chunks and the node's other custom_json ops shared the budget.
			// Space the chunks one Hive block apart so at most one tss_sign op
			// per block comes from this account, leaving the other four slots
			// free. The goroutine is fire-and-forget, so the wait costs no
			// liveness: a large batch lands over a few blocks and the next sign
			// interval re-signs anything still missing.
			time.Sleep(hiveBlockInterval)
		}
		rawJson, _ := json.Marshal(map[string]any{
			"packet": chunk,
		})
		deployOp := hivego.CustomJsonOperation{
			RequiredAuths:        []string{tssMgr.config.Get().HiveUsername},
			RequiredPostingAuths: []string{},
			Id:                   "vsc.tss_sign",
			Json:                 string(rawJson),
		}
		hiveTx := tssMgr.hiveClient.MakeTransaction([]hivego.HiveOperation{
			deployOp,
		})
		if err := tssMgr.hiveClient.PopulateSigningProps(&hiveTx, nil); err != nil {
			log.Error("tss_sign: hive tx signing props unavailable; not broadcasting", "chunk", ci, "of", len(chunks), "err", err)
			return
		}
		sig, signErr := tssMgr.hiveClient.Sign(hiveTx)
		if signErr != nil {
			// M-8: do NOT AddSig+Broadcast an unsigned tx - Hive rejects it and the
			// tss_sign silently never lands, stalling the request. Surface and skip.
			log.Error("tss_sign: hive tx signing failed; not broadcasting", "chunk", ci, "of", len(chunks), "err", signErr)
			return
		}
		hiveTx.AddSig(sig)
		txId, err := tssMgr.hiveClient.Broadcast(hiveTx)
		if err != nil {
			// NT-1: surface a broadcast failure at Error (was Trace/invisible); the
			// chunk's signatures simply retry at the next sign interval.
			log.Error("tss_sign: signature broadcast failed", "chunk", ci, "of", len(chunks), "sigs", len(chunk), "err", err)
			continue
		}
		log.Debug("tss_sign: signatures broadcast", "chunk", ci, "of", len(chunks), "sigs", len(chunk), "txId", txId)
	}
}

func (tssMgr *TssManager) RunActions(actions []QueuedAction, leader string, isLeader bool, bh uint64) {
	locked := tssMgr.lock.TryLock()

	log.Trace(
		"RunActions called",
		"account",
		tssMgr.config.Get().HiveUsername,
		"blockHeight",
		bh,
		"isLeader",
		isLeader,
		"locked",
		locked,
	)
	if !locked {
		log.Verbose("RunActions skipped, lock held by previous batch", "blockHeight", bh)
		return
	}

	currentElection, err := tssMgr.electionDb.GetElectionByHeight(uint64(bh))
	log.Trace("election lookup result", "election", currentElection, "err", err)
	if err != nil || currentElection.Members == nil {
		if err != nil {
			log.Trace("election lookup error", "err", err)
		} else {
			log.Warn("election data missing, skipping actions", "blockHeight", bh)
		}
		tssMgr.lock.Unlock()
		return
	}

	blameMap := tssMgr.BlameScore(currentElection)
	// 18an: from 0.14.0 the ban that excludes a node is the one scored against
	// THAT key's family, so an EVM-only fault cannot evict a witness from the
	// BTC vault's committee. Off => BannedFor returns the global set and every
	// decision below is byte-identical to before.
	blameMap.PerFamilyActive = tssMgr.perKeyFamilyBanActive(bh)
	shapeActive := tssMgr.sessionShapeActive(bh)

	log.Info(
		"running actions",
		"blockHeight",
		bh,
		"isLeader",
		isLeader,
		"actionCount",
		len(actions),
		"bannedNodes",
		len(blameMap.BannedNodes),
	)

	dispatchers := make([]Dispatcher, 0)
	// TSS-SESSION-IDX-SHIFT-1 (0.17.0): content-named sessions, and an action
	// that names a session already started this tick runs once.
	contentIds := tssMgr.contentSessionIds(bh)
	startedSessions := make(map[string]bool, len(actions))
	for idx, action := range actions {

		var sessionId string
		if action.Type == KeyGenAction {
			participants := make([]Participant, 0)

			sessionId = tssSessionId(sessionPrefixKeygen, bh, idx, action, contentIds)
			if contentIds && startedSessions[sessionId] {
				continue
			}
			startedSessions[sessionId] = true

			// Blame exclusion for a keygen RETRY: decode each blame in the BLAME_EXPIRE
			// window against the blame's OWN epoch election — setToCommitment encodes bit
			// positions via GetElection(epoch).Members, so a blame must be decoded against
			// GetElection(blame.Epoch), NOT currentElection. Decoding against currentElection
			// (the prior behavior) is "Known Bug on Main #1": wrong members are excluded once
			// the election membership drifts between the blame's epoch and now. This mirrors
			// the already-shipped reshare/sign fix (CHANGE 4/4b): >33%
			// (TSS_BLAME_THRESHOLD_PERCENT) of the window's blame commitments must name an
			// account to exclude it, so a single manufactured blame can't drop a healthy node.
			// A fresh keyId has no blames in the window → blamedAccounts empty → inert.
			// Until the session shapes are in force the 0.3.0 rule applies instead
			// (legacyKeygenBlamed), so a node on that build builds the same list.
			var blamedAccounts map[string]bool
			blameOpportunities := 0 // blame commitments in the window (denominator)
			if shapeActive {
				keyIdStr := action.KeyId
				var blameExpireBlock uint64
				if bh > BLAME_EXPIRE {
					blameExpireBlock = bh - BLAME_EXPIRE
				}
				allBlames, blameErr := tssMgr.tssCommitments.FindCommitmentsSimple(
					&keyIdStr, []string{"blame"}, nil, &blameExpireBlock, &bh, BLAME_WINDOW_MAX_ROWS,
				)
				if blameErr != nil {
					log.Warn("failed to fetch keygen blame commitments", "sessionId", sessionId, "err", blameErr)
				}
				warnIfBlameWindowSaturated(len(allBlames), "keygen", sessionId)
				blameCount := make(map[string]int) // account → number of blames naming this account
				for _, blame := range allBlames {
					blameElection := tssMgr.electionDb.GetElection(blame.Epoch)
					if blameElection == nil || blameElection.Members == nil {
						log.Warn("keygen blame election missing, skipping blame entry",
							"blameEpoch", blame.Epoch, "sessionId", sessionId)
						continue
					}
					blameOpportunities++
					blameBytes, _ := base64.RawURLEncoding.DecodeString(blame.Commitment)
					bBits := new(big.Int).SetBytes(blameBytes)
					for bidx, member := range blameElection.Members {
						if bBits.Bit(bidx) == 1 {
							blameCount[member.Account]++
						}
					}
				}
				blamedAccounts = make(map[string]bool)
				if blameOpportunities > 0 {
					for account, count := range blameCount {
						if count*100 > blameOpportunities*TSS_BLAME_THRESHOLD_PERCENT {
							blamedAccounts[account] = true
						}
					}
				}
			} else {
				blamedAccounts = tssMgr.legacyKeygenBlamed(action.KeyId, bh, currentElection)
			}

			excludedAccounts := make([]string, 0)
			for _, member := range currentElection.Members {
				if blamedAccounts[member.Account] {
					excludedAccounts = append(excludedAccounts, member.Account+" (blamed)")
					continue
				}
				//if node is banned (18an: for THIS key's family)
				if blameMap.BannedFor(action.KeyId)[member.Account] {
					excludedAccounts = append(excludedAccounts, member.Account+" (banned)")
					continue
				}
				participants = append(participants, Participant{
					Account: member.Account,
				})
			}

			participantAccounts := make([]string, 0)
			for _, p := range participants {
				participantAccounts = append(participantAccounts, p.Account)
			}
			log.Verbose(
				"creating keygen session",
				"sessionId",
				sessionId,
				"keyId",
				action.KeyId,
				"epoch",
				currentElection.Epoch,
				"blockHeight",
				bh,
				"participants",
				participantAccounts,
				"excluded",
				excludedAccounts,
				"blamedCount",
				len(blamedAccounts),
				"blameCommitments",
				blameOpportunities,
			)

			if len(participants) < 2 {
				log.Warn(
					"insufficient participants for keygen, minimum 2 required",
					"sessionId",
					sessionId,
					"participants",
					len(participants),
				)
				continue
			}

			dispatcher := &KeyGenDispatcher{
				BaseDispatcher: BaseDispatcher{
					startLock:    sync.Mutex{},
					tssMgr:       tssMgr,
					participants: participants,
					p2pMsg:       make(chan btss.Message, 2*len(participants)),
					sessionId:    sessionId,
					done:         make(chan struct{}),

					keyId: action.KeyId,
					algo:  action.Algo,

					epoch:       currentElection.Epoch,
					blockHeight: bh,

					dropUnattributableCulprits: consensusversion.TssUnattributableCulpritsDroppedActive(tssMgr.scheduler.TssMinimumConsensusVersion(bh)),
					keygenShareCheck:           consensusversion.KeygenOnceActive(tssMgr.scheduler.TssMinimumConsensusVersion(bh)),
				},
			}
			dispatcher.msgCtx, dispatcher.cancelMsgs = context.WithCancel(context.Background())
			dispatcher.startLock.TryLock()

			dispatchers = append(dispatchers, dispatcher)
			tssMgr.bufferLock.Lock()
			tssMgr.actionMap[sessionId] = dispatcher
			tssMgr.bufferLock.Unlock()

		} else if action.Type == SignAction {
			// Build Map §5b + §6 NN#1 — BTC keysign pre-issuance gate.
			// A pure LOCAL, deterministic issuance gate (skip-or-issue) covering
			// (a) S3 output scoping: a retiring/draining vault generation's key
			// may sign ONLY a migration sweep whose outputs pay the committed
			// successor P2WSH (else theft oracle); and (b) the M1.1a solvency
			// halt FLAG (vsc.tss_halt) with the V-8 evacuation exemption.
			// Placed before any sessionId/commitment/dispatcher work, so it can
			// never affect party lists or commitment CIDs (repo CLAUDE.md TSS
			// Constraints 1-3). btcSignRefused logs the specific reason.
			// A01: an EVM bridge's rotating vault is scoped the same way
			// (evm_output_scoping.go); evmSignRefused passes every other key.
			btcRefused := tssMgr.btcSignRefused(action.KeyId, action.Args, bh)
			if btcRefused || tssMgr.evmSignRefused(action.KeyId, action.Args, bh) {
				// B16: leave a trace. This skip used to `continue` with no database
				// status update at all, so a signing request refused by policy sat
				// unsigned forever with nothing recording why — an infinite SILENT
				// skip, strictly worse observability than an ordinary failure, and
				// invisible to anyone looking for stuck withdrawals.
				//
				// The refusal itself is unchanged and still the correct outcome: a
				// retiring generation's key may only sign a sweep paying its committed
				// successor. What changes is that an operator can now find these.
				// FindUnsignedRequests revives a failed request once its key is active
				// again, so marking it does not consume the request or foreclose a
				// legitimate later signature — it records the current verdict.
				tssMgr.tssRequests.UpdateRequest(tss_db.TssRequest{
					KeyId:  action.KeyId,
					Msg:    hex.EncodeToString(action.Args),
					Status: tss_db.SignFailed,
				})
				// I-12: this said "BTC" for an EVM key's refusal too.
				refusedBy := "EVM"
				if btcRefused {
					refusedBy = "BTC"
				}
				if policyRefusalLogDue(policyRefusalKey("request", action.KeyId, action.Args)) {
					log.Warn(refusedBy+" sign refused by policy; request marked failed for visibility (repeats of this request are logged at most every "+policyRefusalLogEvery.String()+")",
						"keyId", action.KeyId, "blockHeight", bh)
				}
				continue
			}

			sessionId = tssSessionId(sessionPrefixSign, bh, idx, action, contentIds)
			if contentIds && startedSessions[sessionId] {
				continue
			}
			startedSessions[sessionId] = true

			commitment, err := tssMgr.tssCommitments.GetCommitmentByHeight(action.KeyId, bh, "reshare", "keygen")

			bv := big.NewInt(0)

			if err == nil {
				commitmentBytes, _ := base64.RawURLEncoding.DecodeString(commitment.Commitment)
				bv = bv.SetBytes(commitmentBytes)
			}

			// keyInfo.Epoch below is the dispatcher's epoch, which selects the
			// election the commitment bitset is decoded against. A dropped error
			// left it 0, so a blip here started a sign session against the wrong
			// epoch instead of not starting one.
			keyInfo, keyErr := tssMgr.tssKeys.FindKey(action.KeyId)
			if keyErr != nil {
				log.Error("sign action key read failed, skipping this action",
					"keyId", action.KeyId, "blockHeight", bh, "err", keyErr)
				continue
			}

			participants := make([]Participant, 0)

			// Fix 4: Use the commitment's epoch election for bitset mapping,
			// not currentElection which may have different members/order.
			commitElection := tssMgr.electionDb.GetElection(commitment.Epoch)
			if commitElection == nil || commitElection.Members == nil {
				log.Warn("cannot find commit election", "epoch", commitment.Epoch)
				continue
			}
			for midx, member := range commitElection.Members {
				if bv.Bit(midx) == 1 {
					participants = append(participants, Participant{
						Account: member.Account,
					})
				}
			}

			// Record the full committee size before any exclusion — threshold
			// is computed from this so the cryptographic parameters match the
			// original keygen/reshare.
			origSignCommitteeSize := len(participants)

			// Exclude blamed and banned nodes deterministically (on-chain data
			// only). DO NOT filter by connectivity — that is non-deterministic.
			// BuildLocalSaveDataSubset remaps indices for the remaining subset.
			//
			// Uses the same accumulated-threshold approach as reshare: collect
			// ALL blame commits in the BLAME_EXPIRE window, decode each against
			// its own epoch election, and exclude nodes appearing in >33% of
			// blame commits.
			var signBlameExpireBlock uint64
			if bh > BLAME_EXPIRE {
				signBlameExpireBlock = bh - BLAME_EXPIRE
			}
			signKeyId := action.KeyId
			signBlames, signBlameErr := tssMgr.tssCommitments.FindCommitmentsSimple(
				&signKeyId,
				[]string{"blame"},
				nil,
				&signBlameExpireBlock,
				&bh,
				blameWindowRows(shapeActive),
			)
			warnIfBlameWindowSaturated(len(signBlames), "sign", sessionId)
			if signBlameErr != nil {
				log.Warn("failed to fetch blame commitments for signing", "sessionId", sessionId, "err", signBlameErr)
			}

			signBlameCount := make(map[string]int)
			signBlameOpportunities := 0
			for _, blame := range signBlames {
				if blame.BlockHeight <= commitment.BlockHeight {
					continue
				}
				blameElection := tssMgr.electionDb.GetElection(blame.Epoch)
				if blameElection == nil || blameElection.Members == nil {
					log.Warn("blame election missing, skipping blame entry",
						"blameEpoch", blame.Epoch, "sessionId", sessionId)
					continue
				}
				signBlameOpportunities++
				blameBytes, _ := base64.RawURLEncoding.DecodeString(blame.Commitment)
				bBits := new(big.Int).SetBytes(blameBytes)
				for bidx, member := range blameElection.Members {
					if bBits.Bit(bidx) == 1 {
						signBlameCount[member.Account]++
					}
				}
			}
			signBlamedAccounts := make(map[string]bool)
			if signBlameOpportunities > 0 {
				for account, count := range signBlameCount {
					if count*100 > signBlameOpportunities*TSS_BLAME_THRESHOLD_PERCENT {
						signBlamedAccounts[account] = true
					}
				}
			}
			if len(signBlamedAccounts) > 0 {
				log.Verbose("signing blame threshold exclusions",
					"sessionId", sessionId, "blamedCount", len(signBlamedAccounts),
					"blameCommitments", signBlameOpportunities,
					"threshold", TSS_BLAME_THRESHOLD_PERCENT)
			}

			// Build gossip readiness set — same mechanism as reshare.
			// Per-height key: readiness is a node property, not per-key. Only peers whose
			// signed attestation advertises a version meeting the active consensus floor are
			// included, keeping the signing party set version-homogeneous (live, not the stale
			// election snapshot). The floor is the deterministic election-active version at bh.
			minSignVer := tssMgr.scheduler.TssMinimumConsensusVersion(bh)
			// V-A / V5-6: for a migration sign of a fund-holding retiring/draining
			// gen, its committee is EXEMPT from the CURRENT version floor — the OLD
			// key's protocol is fixed at its keygen epoch, so a current-network floor
			// bump must not silence the old committee. Scoped to retiring-gen signs
			// (action.KeyId in the retiring set) so an active-key sign still enforces
			// the current floor. Deterministic on-chain set; inert unless v2 + a
			// retiring gen exists.
			signRetiringSet := tssMgr.retiringGenSignerSet(bh)
			// NOTE: PendingKeyIds is deliberately NOT included here. The waiver below
			// exempts a signer from the CURRENT consensus-version floor, and the
			// retiring-gen rationale is that an OLD key's protocol was fixed at its
			// keygen epoch, so a later floor bump must not silence its committee. A
			// PENDING generation is the opposite case: the newest, about-to-become-
			// ACTIVE, fund-controlling key. Granting it the same waiver would let a
			// node below the new floor help produce the BRK-2 signature that
			// activates the fleet's next vault key — reintroducing whatever the floor
			// bump was meant to fix, at exactly the moment a new active key is born.
			isRetiringSign := signRetiringSet.KeyIds[action.KeyId]
			signHeightKey := strconv.FormatUint(bh, 10)
			tssMgr.gossipLock.RLock()
			signAttMap := tssMgr.gossipAttestations[signHeightKey]
			signReadyAccounts := make(map[string]bool, len(signAttMap))
			for account, att := range signAttMap {
				if att.Version().MeetsConsensusMin(minSignVer) {
					signReadyAccounts[account] = true
				} else if isRetiringSign && signRetiringSet.Has(account) {
					signReadyAccounts[account] = true
				}
			}
			tssMgr.gossipLock.RUnlock()
			log.Verbose("signing gossip readiness set",
				"sessionId", sessionId, "readyCount", len(signReadyAccounts))

			signHolders := make(map[string]bool, len(participants))
			for _, p := range participants {
				signHolders[p.Account] = true
			}
			filtered := make([]Participant, 0, len(participants))
			for _, p := range participants {
				if signBlamedAccounts[p.Account] {
					log.Verbose("excluding blamed node from signing", "sessionId", sessionId, "account", p.Account)
					continue
				}
				if blameMap.BannedFor(action.KeyId)[p.Account] {
					log.Verbose("excluding banned node from signing", "sessionId", sessionId, "account", p.Account)
					continue
				}
				if !signReadyAccounts[p.Account] {
					log.Verbose("excluding non-ready or version-mismatched node from signing", "sessionId", sessionId, "account", p.Account)
					continue
				}
				filtered = append(filtered, p)
			}
			participants = filtered

			// Pre-flight gate (audit R1 — LOAD-BEARING, do NOT weaken): need
			// threshold+1 participants after all deterministic exclusions (blame,
			// ban, gossip readiness). This floor + the dispatcher recover() — NOT
			// any "the library realigns Ks by construction" assumption — are what
			// keep the btss signing party count valid and bar the
			// PrepareForSigning `len(ks) != pax` crash (see .claude/CLAUDE.md
			// Example C). origThreshold uses origSignCommitteeSize (the FULL
			// pre-filter committee) so the floor matches the key's polynomial
			// degree. Weakening this gate re-introduces the panic.
			origThreshold, _ := tss_helpers.GetThreshold(origSignCommitteeSize)
			// Ban stall (0.9.0): let ready banned holders back in when bans plus
			// non-ready holders leave fewer than threshold+1 (see the reshare
			// path and TssBanYieldsToQuorumActive).
			if consensusversion.TssBanYieldsToQuorumActive(minSignVer) && len(blameMap.BanOrderFor(action.KeyId)) > 0 {
				var back []string
				participants, back = readmitBanned(participants, origThreshold+1, blameMap.BanOrderFor(action.KeyId), signHolders, signReadyAccounts, signBlamedAccounts, nil)
				if len(back) > 0 {
					log.Warn("readmitting banned holders: too few left to sign", "sessionId", sessionId,
						"readmitted", back, "needed", origThreshold+1)
				}
			}
			if len(participants) < origThreshold+1 {
				log.Warn("insufficient participants for signing", "sessionId", sessionId, "ready", len(participants), "needed", origThreshold+1, "total", origSignCommitteeSize)
				continue
			}

			prevCommitType := ""
			if err == nil {
				prevCommitType = commitment.Type
			}

			dispatcher := &SignDispatcher{
				BaseDispatcher: BaseDispatcher{
					startLock:    sync.Mutex{},
					algo:         action.Algo,
					tssMgr:       tssMgr,
					participants: participants,
					p2pMsg:       make(chan btss.Message, 2*len(participants)),
					sessionId:    sessionId,
					done:         make(chan struct{}),
					keyId:        action.KeyId,

					keystore: tssMgr.keyStore,

					epoch: keyInfo.Epoch,

					dropUnattributableCulprits: consensusversion.TssUnattributableCulpritsDroppedActive(minSignVer),
					keygenShareCheck:           consensusversion.KeygenOnceActive(minSignVer),
				},
				msg:                action.Args,
				prevCommitmentType: prevCommitType,
				origCommitteeSize:  origSignCommitteeSize,
			}
			dispatcher.msgCtx, dispatcher.cancelMsgs = context.WithCancel(context.Background())
			dispatcher.startLock.TryLock()

			dispatchers = append(dispatchers, dispatcher)
			tssMgr.bufferLock.Lock()
			tssMgr.actionMap[sessionId] = dispatcher
			tssMgr.bufferLock.Unlock()
		} else if action.Type == ReshareAction {

			sessionId = tssSessionId(sessionPrefixReshare, bh, idx, action, contentIds)
			if contentIds && startedSessions[sessionId] {
				continue
			}
			startedSessions[sessionId] = true

			log.Verbose("creating reshare session", "sessionId", sessionId, "keyId", action.KeyId, "blockHeight", bh)
			commitment, err := tssMgr.tssCommitments.GetCommitmentByHeight(action.KeyId, bh, "keygen", "reshare")

			if commitment.Epoch >= currentElection.Epoch || err != nil {
				log.Verbose("skipping reshare, commitment epoch meets or exceeds current", "sessionId", sessionId, "keyId", action.KeyId, "commitmentEpoch", commitment.Epoch, "currentEpoch", currentElection.Epoch, "err", err)
				continue
			}

			// ═══════════════════════════════════════════════════════════
			// CHANGE 5: Accumulate ALL blame commitments in the BLAME_EXPIRE
			// window, not just the most recent one. Repeat offenders now
			// accumulate blame across multiple reshare cycles.
			// ═══════════════════════════════════════════════════════════
			var blameExpireBlock uint64
			if bh > BLAME_EXPIRE {
				blameExpireBlock = bh - BLAME_EXPIRE
			}
			keyIdStr := action.KeyId
			allBlames, blameErr := tssMgr.tssCommitments.FindCommitmentsSimple(
				&keyIdStr,
				[]string{"blame"},
				nil,
				&blameExpireBlock,
				&bh,
				blameWindowRows(shapeActive),
			)
			warnIfBlameWindowSaturated(len(allBlames), "reshare", sessionId)
			if blameErr != nil {
				log.Warn("failed to fetch blame commitments", "sessionId", sessionId, "err", blameErr)
			}

			// ═══════════════════════════════════════════════════════════
			// CHANGE 4: Decode each blame bitset against the blame's OWN
			// epoch election, not currentElection. The blame was encoded
			// via setToCommitment(culprits, epoch) which uses
			// GetElection(epoch).Members for bit positions.
			//
			// CHANGE 4b: Use threshold-based exclusion (TSS_BLAME_THRESHOLD_PERCENT)
			// instead of absolute exclusion. A node must appear in >33% of
			// blame commitments within the BLAME_EXPIRE window to be excluded.
			// This prevents a malicious coalition from excluding healthy nodes
			// with a single manufactured blame.
			// ═══════════════════════════════════════════════════════════
			blameCount := make(map[string]int) // account → number of blames naming this account
			blameOpportunities := 0            // total blame commitments in window (denominator)
			for _, blame := range allBlames {
				if blame.BlockHeight <= commitment.BlockHeight {
					continue
				}
				blameElection := tssMgr.electionDb.GetElection(blame.Epoch)
				if blameElection == nil || blameElection.Members == nil {
					log.Warn("blame election missing, skipping blame entry",
						"blameEpoch", blame.Epoch, "sessionId", sessionId)
					continue
				}
				blameOpportunities++
				blameBytes, _ := base64.RawURLEncoding.DecodeString(blame.Commitment)
				bBits := new(big.Int).SetBytes(blameBytes)
				for bidx, member := range blameElection.Members {
					if bBits.Bit(bidx) == 1 {
						blameCount[member.Account]++
					}
				}
			}
			blamedAccounts := make(map[string]bool)
			if blameOpportunities > 0 {
				for account, count := range blameCount {
					if count*100 > blameOpportunities*TSS_BLAME_THRESHOLD_PERCENT {
						blamedAccounts[account] = true
					}
				}
			}
			if len(blamedAccounts) > 0 {
				log.Verbose("blame threshold exclusions",
					"sessionId", sessionId, "blamedCount", len(blamedAccounts),
					"blameCommitments", blameOpportunities,
					"threshold", TSS_BLAME_THRESHOLD_PERCENT)
			}

			commitmentElection := tssMgr.electionDb.GetElection(commitment.Epoch)
			if commitmentElection == nil || commitmentElection.Members == nil {
				log.Warn("commitment election missing, skipping reshare", "epoch", commitment.Epoch, "sessionId", sessionId)
				continue
			}

			// Build party lists from gossip attestations. Each node independently computes
			// the ready set from BLS-signed self-attestations collected via pubsub gossip.
			// Per-height key: readiness is a node property, not per-key. Only peers whose
			// attestation advertises a version meeting the active consensus floor are admitted,
			// keeping the reshare session version-homogeneous (live, not stale snapshot).
			minReshareVer := tssMgr.scheduler.TssMinimumConsensusVersion(bh)
			heightKey := strconv.FormatUint(bh, 10)
			tssMgr.gossipLock.RLock()
			attMap := tssMgr.gossipAttestations[heightKey]
			readyAccounts := make(map[string]bool, len(attMap))
			for account, att := range attMap {
				if att.Version().MeetsConsensusMin(minReshareVer) {
					readyAccounts[account] = true
				}
			}
			tssMgr.gossipLock.RUnlock()
			log.Verbose("gossip readiness set",
				"sessionId", sessionId, "readyCount", len(readyAccounts))

			// Decode commitment bitset for old committee membership
			commitmentBytes, err := base64.RawURLEncoding.DecodeString(commitment.Commitment)
			bitset := new(big.Int).SetBytes(commitmentBytes)

			commitedMembers := make([]Participant, 0)
			fullOldCommitteeSize := 0
			oldHolders := make(map[string]bool)

			for idx, member := range commitmentElection.Members {
				if idx < bitset.BitLen() && bitset.Bit(idx) == 1 {
					fullOldCommitteeSize++
					oldHolders[member.Account] = true
					if blamedAccounts[member.Account] {
						log.Verbose("excluding blamed node from old committee", "sessionId", sessionId, "account", member.Account)
						continue
					}
					if blameMap.BannedFor(action.KeyId)[member.Account] {
						log.Verbose("excluding banned node from old committee", "sessionId", sessionId, "account", member.Account)
						continue
					}
					// Gossip readiness gate (version-filtered): only include if the node
					// broadcast readiness with a version meeting the active floor.
					if !readyAccounts[member.Account] {
						log.Verbose("excluding non-ready or version-mismatched node from old committee", "sessionId", sessionId, "account", member.Account)
						continue
					}
					commitedMembers = append(commitedMembers, Participant{
						Account: member.Account,
					})
				}
			}

			newParticipants := make([]Participant, 0)
			excludedNodes := make([]string, 0)

			for _, member := range currentElection.Members {
				if blamedAccounts[member.Account] {
					excludedNodes = append(excludedNodes, member.Account)
					log.Verbose("excluding blamed node from new committee", "sessionId", sessionId, "account", member.Account)
					continue
				}
				if blameMap.BannedFor(action.KeyId)[member.Account] {
					excludedNodes = append(excludedNodes, member.Account)
					log.Verbose("excluding banned node from new committee", "sessionId", sessionId, "account", member.Account)
					continue
				}
				// Gossip readiness gate (version-filtered): only include if the node
				// broadcast readiness with a version meeting the active floor.
				if !readyAccounts[member.Account] {
					excludedNodes = append(excludedNodes, member.Account)
					log.Verbose("excluding non-ready or version-mismatched node from new committee", "sessionId", sessionId, "account", member.Account)
					continue
				}
				newParticipants = append(newParticipants, Participant{
					Account: member.Account,
				})
			}

			// POA-8 (0.9.0): leave out the party that more than 2/3 of the
			// committee could not get messages from in an earlier failed
			// attempt at this key since its last rotation (accuse.go). Inputs
			// are on-chain statements plus the lists above; at most one party
			// (two from 0.12.0, TssAccuseStackActive), and never below
			// threshold+1 of the old committee that would run.
			var accusedOut map[string]bool
			if consensusversion.TssPerAccusedBlameActive(tssMgr.scheduler.TssMinimumConsensusVersion(bh)) {
				// H13: fail CLOSED. An incomplete accusation read would
				// under-accuse whoever sits in the rows that did not arrive, so
				// on a transient read error this key gets NO exclusion this
				// tick rather than a partial one. The session may simply fail
				// and retry; a wrong exclusion blocks the key for the whole
				// blame window, since only a SUCCESSFUL reshare clears it.
				counts, countsErr := tssMgr.reshareAccusedCounts(action.KeyId, bh, commitment.BlockHeight, blameExpireBlock)
				if countsErr != nil {
					log.Error("POA-8: accusation counts unavailable, making NO exclusions for this key this tick",
						"sessionId", sessionId, "keyId", action.KeyId, "err", countsErr)
				}
				if countsErr == nil && len(counts) > 0 {
					alreadyOut := 0
					for _, member := range currentElection.Members {
						if blamedAccounts[member.Account] || blameMap.BannedFor(action.KeyId)[member.Account] {
							alreadyOut++
						}
					}
					// P8 (0.12.0): never let an exclusion starve the new side below
					// what the reshare needs; the ban-yield below uses the same minimum.
					newMin := accuseNewMin(minReshareVer, len(currentElection.Members))
					stack := consensusversion.TssAccuseStackActive(minReshareVer)
					commitedMembers, newParticipants, accusedOut = applyAccusedExclusions(commitedMembers, newParticipants, counts, fullOldCommitteeSize, alreadyOut, newMin, stack)
					for a := range accusedOut {
						excludedNodes = append(excludedNodes, a)
					}
					log.Verbose("reshare accusation exclusions", "sessionId", sessionId,
						"accused", counts, "excluded", accusedOut)
				}
			}

			// Ban stall (0.9.0): bans are capped so threshold+1 members remain,
			// but one more member not ready left too few to land the reshare,
			// and every attempt failed until the ban aged out of the blame
			// window. Let ready banned members back in, only as many as needed:
			// threshold+1 old holders, and on the new side the commit quorum
			// (non-parties do not sign the commitment) or the threshold floor,
			// whichever is higher.
			if consensusversion.TssBanYieldsToQuorumActive(minReshareVer) && len(blameMap.BanOrderFor(action.KeyId)) > 0 {
				oldThr, _ := tss_helpers.GetThreshold(fullOldCommitteeSize)
				electionSize := len(currentElection.Members)
				elecThr, _ := tss_helpers.GetThreshold(electionSize)
				needNew := elecThr + 1
				if consensusversion.TssReshareKeepsThresholdActive(minReshareVer) {
					needNew = max(needNew, minPartiesForThreshold(reshareThresholdFloor(electionSize)))
				}
				members := make(map[string]bool, electionSize)
				for _, m := range currentElection.Members {
					members[m.Account] = true
				}
				var backOld, backNew []string
				commitedMembers, backOld = readmitBanned(commitedMembers, oldThr+1, blameMap.BanOrderFor(action.KeyId), oldHolders, readyAccounts, blamedAccounts, accusedOut)
				newParticipants, backNew = readmitBanned(newParticipants, needNew, blameMap.BanOrderFor(action.KeyId), members, readyAccounts, blamedAccounts, accusedOut)
				if len(backOld)+len(backNew) > 0 {
					log.Warn("readmitting banned members: too few parties left to complete the reshare", "sessionId", sessionId,
						"old", backOld, "new", backNew, "needOld", oldThr+1, "needNew", needNew)
				}
			}

			log.Verbose("reshare participant selection", "sessionId", sessionId,
				"oldParticipants", len(commitedMembers), "newParticipants", len(newParticipants),
				"excluded", len(excludedNodes), "excludedNodes", excludedNodes,
				"readyCount", len(readyAccounts))

			// Threshold from FULL commitment size (pre-filter). Party lists are
			// already filtered deterministically by on-chain readiness + blame + ban.
			origOldSize := fullOldCommitteeSize
			origNewSize := len(newParticipants) // post-filter: threshold for the NEW key is based on actual participants, not full election
			origOldThreshold, _ := tss_helpers.GetThreshold(origOldSize)
			origNewThreshold, _ := tss_helpers.GetThreshold(origNewSize)

			// Pre-flight checks — lists are already on-chain-readiness-filtered
			minNewRequired := origNewThreshold + 1
			if minNewRequired < 2 {
				minNewRequired = 2
			}
			if len(newParticipants) < minNewRequired {
				log.Warn("insufficient new participants for reshare", "sessionId", sessionId, "newParticipants", len(newParticipants), "required", minNewRequired, "readyCount", len(readyAccounts))
				tssMgr.noteReshareStarved(commitment.KeyId, "new", len(newParticipants), minNewRequired)
				continue
			}
			if len(commitedMembers) < origOldThreshold+1 {
				log.Warn("insufficient old participants for reshare", "sessionId", sessionId, "oldParticipants", len(commitedMembers), "required", origOldThreshold+1, "readyCount", len(readyAccounts))
				tssMgr.noteReshareStarved(commitment.KeyId, "old", len(commitedMembers), origOldThreshold+1)
				continue
			}
			// Item 4 (0.9.0): the new key's threshold follows the parties that
			// take part, so a reshare among fewer parties lowers how many shares
			// it takes to sign this key, permanently. Below a committee majority
			// is refused. Parties drop out for
			// readiness, blame, bans and POA-8, all of which an attacker can push
			// honest members into. Refuse the reshare instead: the old key keeps
			// signing and the rotation retries once enough members are back.
			if consensusversion.TssReshareKeepsThresholdActive(minReshareVer) {
				floor := reshareThresholdFloor(len(currentElection.Members))
				if origNewThreshold < floor {
					need := minPartiesForThreshold(floor)
					log.Warn("reshare would lower the key threshold; waiting for more parties", "sessionId", sessionId,
						"newParticipants", len(newParticipants), "newThreshold", origNewThreshold,
						"thresholdFloor", floor, "required", need, "excludedNodes", excludedNodes)
					tssMgr.noteReshareStarved(commitment.KeyId, "threshold", len(newParticipants), need)
					continue
				}
			}
			tssMgr.clearReshareStarved(commitment.KeyId)

			// B9: bind the chosen participant sets into the session id, so a node
			// whose gossip view differs forms a DIFFERENT session and cleanly misses
			// rather than joining one whose VSS degree it disagrees with. A node on the
			// 0.3.0 build sends no tag, so the tag waits for the session shapes.
			if shapeActive {
				sessionId += "-" + participantSetTag(commitedMembers, newParticipants)
			}

			log.Verbose("reshare pre-flight checks passed", "sessionId", sessionId, "oldParticipants", len(commitedMembers), "newParticipants", len(newParticipants), "readyCount", len(readyAccounts))

			dispatcher := &ReshareDispatcher{
				BaseDispatcher: BaseDispatcher{
					startLock:    sync.Mutex{},
					algo:         tss_helpers.SigningAlgo(action.Algo),
					tssMgr:       tssMgr,
					participants: commitedMembers,
					p2pMsg:       make(chan btss.Message, 4*(len(commitedMembers)+len(newParticipants))),
					sessionId:    sessionId,
					done:         make(chan struct{}),
					keyId:        action.KeyId,
					epoch:        commitment.Epoch,

					keystore:    tssMgr.keyStore,
					blockHeight: bh,
					isReshare:   true,

					dropUnattributableCulprits: consensusversion.TssUnattributableCulpritsDroppedActive(minReshareVer),
					keygenShareCheck:           consensusversion.KeygenOnceActive(minReshareVer),
				},
				newParticipants:    newParticipants,
				newEpoch:           currentElection.Epoch,
				origOldSize:        origOldSize,
				origNewSize:        origNewSize,
				prevCommitmentType: commitment.Type,
			}
			dispatcher.msgCtx, dispatcher.cancelMsgs = context.WithCancel(context.Background())
			dispatcher.startLock.TryLock()

			dispatchers = append(dispatchers, dispatcher)
			tssMgr.bufferLock.Lock()
			tssMgr.actionMap[sessionId] = dispatcher
			bufferSize := tssMgr.messageBuffer.MsgCount(sessionId)
			tssMgr.bufferLock.Unlock()

			// Trigger replay of any buffered messages for this session
			if bufferSize > 0 {
				log.Verbose("dispatcher registered, will replay buffered messages", "sessionId", sessionId, "bufferSize", bufferSize)
			}
		}
		// Determine action type from the action
		var actionType ActionType
		switch action.Type {
		case KeyGenAction:
			actionType = ActionTypeKeyGen
		case SignAction:
			actionType = ActionTypeSign
		case ReshareAction:
			actionType = ActionTypeReshare
		default:
			actionType = ""
		}

		tssMgr.bufferLock.Lock()
		tssMgr.sessionMap[sessionId] = sessionInfo{
			leader: leader,
			bh:     bh,
			action: actionType,
		}
		tssMgr.bufferLock.Unlock()
	}

	startedDispatcher := make([]Dispatcher, 0)
	for _, dispatcher := range dispatchers {
		log.Trace("dispatcher started")
		//If start fails then done is never possible
		//todo: handle this better
		var err error
		func() {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("panic in dispatcher Start: %v", r)
					log.Error("panic recovered in dispatcher.Start", "sessionId", dispatcher.SessionId(), "panic", r)
				}
			}()
			err = dispatcher.Start()
		}()

		if err == nil {
			startedDispatcher = append(startedDispatcher, dispatcher)
		} else {
			// Start() failed before baseStart() could release startLock and
			// cancel msgCtx. Clean up so HandleP2P callers don't deadlock on
			// startWait() and reshareMsgs/handleMsgs goroutines don't leak.
			dispatcher.Cleanup()

			sessionId := dispatcher.SessionId()
			tssMgr.bufferLock.Lock()
			delete(tssMgr.sigChannels, sessionId)
			delete(tssMgr.actionMap, sessionId)
			tssMgr.messageBuffer.Delete(sessionId)
			delete(tssMgr.sessionMap, sessionId)
			tssMgr.bufferLock.Unlock()
		}
		log.Trace("dispatcher Start result", "err", err)
	}

	// Release the lock immediately after starting dispatchers.
	// The Done/Await goroutine below only reads from dispatchers and writes
	// to shared maps protected by bufferLock. Holding tssMgr.lock through
	// the entire await (including timeouts) blocks subsequent RunActions calls,
	// causing cascading signing failures when reshare retries overlap with
	// the next sign interval.
	tssMgr.lock.Unlock()

	tssMgr.background.Add(1)
	go func() {
		defer tssMgr.background.Add(-1)
		defer func() {
			if r := recover(); r != nil {
				log.Error("panic recovered in Done/Await goroutine", "panic", r)
			}
		}()

		// NT-3: carry, per completed sign result, whether the slot leader is a
		// participant in that session's party - so a result whose party has no
		// leader (a fully-churned-out retiring/drain committee) can be published
		// by its completers instead of being stranded by a leader-only publish.
		signedResults := make([]signedSignResult, 0)
		commitableResults := make([]tss_helpers.BaseCommitment, 0)
		// POA-8: per-accused statements for this node's failed reshares
		// (accuse.go), one per party of the session. Collected on their own
		// quorum, apart from the session's blame commitment.
		accuseResults := make([]accuseCommit, 0)
		accuseActive := tssMgr.scheduler.TssMinimumConsensusVersion(bh)

		// Await all dispatchers concurrently so that each dispatcher's
		// sessionResults entry is stored as soon as IT finishes, rather than
		// being blocked behind slower dispatchers in a sequential loop.
		// This prevents a race where fast nodes clean up sessionResults
		// before slow nodes (delayed by an earlier timeout) send ask_sigs.
		var resultsMu sync.Mutex
		var awaitWg sync.WaitGroup
		for _, dsc := range startedDispatcher {
			awaitWg.Add(1)
			go func(dsc Dispatcher) {
				defer awaitWg.Done()

				resultPtr, err := dsc.Done().Await(context.Background())

				sessionId := dsc.SessionId()
				tssMgr.bufferLock.Lock()
				delete(tssMgr.sigChannels, sessionId)
				delete(tssMgr.actionMap, sessionId)
				tssMgr.messageBuffer.Delete(sessionId)
				delete(tssMgr.sessionMap, sessionId)
				tssMgr.bufferLock.Unlock()
				if err != nil {
					log.Warn("session dispatch rejected", "sessionId", dsc.SessionId(), "err", err)
					return
				}

				result := *resultPtr
				if result.Type() == KeyGenResultType {
					res := result.(KeyGenResult)

					res.BlockHeight = bh
					tssMgr.bufferLock.Lock()
					tssMgr.sessionResults[dsc.SessionId()] = sessionResultEntry{result: res, blockHeight: bh}
					tssMgr.bufferLock.Unlock()

					log.Info(
						"keygen success",
						"sessionId",
						res.SessionId,
						"keyId",
						res.KeyId,
						"blockHeight",
						res.BlockHeight,
						"epoch",
						res.Epoch,
						"pubKey",
						fmt.Sprintf("%x", res.PublicKey),
						"commitment",
						res.Commitment,
					)

					commitment, sErr := result.Serialize()
					if sErr != nil {
						// 18h: do not publish a commitment the node could not
						// compute. Never fires for a keygen (its commitment is
						// already computed and stored), handled for the
						// interface's sake.
						log.Error("not publishing keygen commitment", "sessionId", dsc.SessionId(), "err", sErr)
					} else {
						resultsMu.Lock()
						commitableResults = append(commitableResults, commitment)
						resultsMu.Unlock()
					}
				} else if result.Type() == KeySignResultType {
					res := result.(KeySignResult)

					res.BlockHeight = bh
					tssMgr.bufferLock.Lock()
					tssMgr.sessionResults[dsc.SessionId()] = sessionResultEntry{result: res, blockHeight: bh}
					tssMgr.bufferLock.Unlock()

					// NT-3: is the on-chain slot leader a participant in THIS
					// sign session's party? Computed from this dispatcher's own
					// participant list - the same readiness/commitment-derived
					// party every node holds at this bh - and the deterministic
					// witness `leader`, so the answer is identical across nodes.
					// When it is false the leader holds no result to publish, so
					// the completers publish instead (see the selection below).
					leaderInParty := false
					if sd, ok := dsc.(*SignDispatcher); ok {
						leaderInParty = sd.leaderInParty(leader)
					}

					resultsMu.Lock()
					signedResults = append(signedResults, signedSignResult{res: res, leaderInParty: leaderInParty})
					resultsMu.Unlock()
				} else if result.Type() == ReshareResultType {
					res := result.(ReshareResult)

					res.BlockHeight = bh
					tssMgr.bufferLock.Lock()
					tssMgr.sessionResults[dsc.SessionId()] = sessionResultEntry{result: res, blockHeight: bh}
					tssMgr.bufferLock.Unlock()

					log.Info("reshare success", "sessionId", res.SessionId, "keyId", res.KeyId, "blockHeight", res.BlockHeight, "epoch", res.NewEpoch, "commitment", res.Commitment)

					commitment, sErr := result.Serialize()
					if sErr != nil {
						log.Error("not publishing reshare commitment", "sessionId", res.SessionId, "keyId", res.KeyId, "err", sErr)
					} else {
						commitment.BlockHeight = bh
						resultsMu.Lock()
						commitableResults = append(commitableResults, commitment)
						resultsMu.Unlock()
					}

				} else if result.Type() == ErrorType {
					res := result.(ErrorResult)
					res.BlockHeight = bh

					if res.tssErr != nil {
						culprits := make([]string, 0)
						for _, n := range res.tssErr.Culprits() {
							culprits = append(culprits, string(n.GetId()))
						}
						log.Verbose("TSS error result with culprits", "sessionId", res.SessionId, "keyId", res.KeyId, "blockHeight", res.BlockHeight, "epoch", res.Epoch, "culprits", culprits, "err", res.tssErr.Error())
					} else if res.err != nil {
						log.Verbose("internal error result", "sessionId", res.SessionId, "keyId", res.KeyId, "blockHeight", res.BlockHeight, "epoch", res.Epoch, "err", res.err)
					}

					tssMgr.bufferLock.Lock()
					tssMgr.sessionResults[dsc.SessionId()] = sessionResultEntry{result: res, blockHeight: bh}
					tssMgr.bufferLock.Unlock()
					if acc := tssMgr.leaderAccuseAsks(isLeader, accuseActive, res, dsc); len(acc) > 0 {
						resultsMu.Lock()
						accuseResults = append(accuseResults, acc...)
						resultsMu.Unlock()
					}

					// Don't record systemic blames: if fewer than
					// threshold+1 nodes remain unblamed, the protocol
					// could not have succeeded — this is a systemic
					// failure, not individual misbehavior.
					//
					// Count from res.Culprits, which is what Serialize()
					// commits to the bitset. Falls back to tssErr.Culprits()
					// only when Culprits is empty, mirroring Serialize's
					// fallback so the suppression gate measures the same
					// set the bitset will encode.
					errorCulpritCount := len(res.Culprits)
					if errorCulpritCount == 0 && res.tssErr != nil {
						errorCulpritCount = len(res.tssErr.Culprits())
					}
					blameThreshold, _ := tss_helpers.GetThreshold(len(currentElection.Members))
					maxBlamed := len(currentElection.Members) - (blameThreshold + 1)
					if errorCulpritCount > maxBlamed {
						log.Info("suppressing systemic error blame",
							"sessionId", res.SessionId,
							"culprits", errorCulpritCount,
							"maxBlamed", maxBlamed)
					} else if commitment, sErr := result.Serialize(); sErr != nil {
						// 18h: the blame bitset is computed from the epoch's
						// election, and if that election cannot be read the
						// commitment would accuse the WRONG nodes (or nobody)
						// while still being BLS-signed as this node's word.
						// Publish nothing; the session is retried.
						log.Error("not publishing blame commitment", "err", sErr)
					} else {
						commitment.BlockHeight = bh
						resultsMu.Lock()
						commitableResults = append(commitableResults, commitment)
						resultsMu.Unlock()
					}
				} else if result.Type() == TimeoutType {
					res := result.(TimeoutResult)

					res.BlockHeight = bh
					tssMgr.bufferLock.Lock()
					tssMgr.sessionResults[dsc.SessionId()] = sessionResultEntry{result: res, blockHeight: bh}
					tssMgr.bufferLock.Unlock()

					log.Warn("timeout result", "sessionId", res.SessionId, "keyId", res.KeyId, "blockHeight", res.BlockHeight, "epoch", res.Epoch, "culprits", res.Culprits)
					if acc := tssMgr.leaderAccuseAsks(isLeader, accuseActive, res, dsc); len(acc) > 0 {
						log.Warn("reshare accusations", "sessionId", res.SessionId, "keyId", res.KeyId, "accused", res.Accused, "asking", len(acc))
						resultsMu.Lock()
						accuseResults = append(accuseResults, acc...)
						resultsMu.Unlock()
					}

					// Don't record systemic blames: see error blame
					// comment above for the threshold rationale.
					blameThreshold, _ := tss_helpers.GetThreshold(len(currentElection.Members))
					maxBlamed := len(currentElection.Members) - (blameThreshold + 1)
					if len(res.Culprits) > maxBlamed {
						log.Info("suppressing systemic timeout blame",
							"sessionId", res.SessionId,
							"culprits", len(res.Culprits),
							"maxBlamed", maxBlamed)
					} else if commitment, sErr := result.Serialize(); sErr != nil {
						// 18h: the blame bitset is computed from the epoch's
						// election, and if that election cannot be read the
						// commitment would accuse the WRONG nodes (or nobody)
						// while still being BLS-signed as this node's word.
						// Publish nothing; the session is retried.
						log.Error("not publishing blame commitment", "err", sErr)
					} else {
						commitment.BlockHeight = bh
						resultsMu.Lock()
						commitableResults = append(commitableResults, commitment)
						resultsMu.Unlock()
					}

					// Do NOT schedule custom retries for reshare/keygen timeouts.
					// Custom retries use the node's current block height for the session
					// ID, which differs per node → nodes create incompatible sessions and
					// messages never match. Instead, rely on the natural rotate interval
					// cycle. The next bh%rotateInterval==0 boundary will trigger a fresh
					// reshare with a deterministic session ID that all nodes agree on.
					// FindEpochKeys() will return the key again because no commitment
					// was recorded for the failed attempt.
					ri := getRotateInterval(tssMgr.sconf)
					if dsc.KeyId() != "" {
						log.Warn("reshare/keygen timeout, will retry at next rotate interval",
							"sessionId", dsc.SessionId(), "keyId", dsc.KeyId(),
							"nextRetryIn", fmt.Sprintf("~%d blocks", ri-(bh%ri)))
					}
				}
			}(dsc)
		}
		awaitWg.Wait()

		// Lock was already released before this goroutine started.

		// NT-3: publish completed sign results from the slot leader, OR from any
		// completer for a session whose party does not contain the leader. A
		// retiring/drain key whose committee has fully churned out of the current
		// election has no leader in its signing party, so a leader-only publish
		// would strand the threshold signature forever (NEVER-BRICK). The
		// vsc.tss_sign ingest (state_engine.go) verifies each entry's signature
		// against the key and applies UpdateRequest->SignComplete idempotently on
		// (KeyId, Msg) with no submitter/leader/member check, so duplicate
		// broadcasts from several completers collapse to one SignComplete and one
		// spend - node-side only, no consensus-version gate. This leaves the
		// leader-present case exactly as before (only the leader is selected) and
		// only adds completer-publish when the leader is absent from the party.
		toBroadcast := selectSignBroadcasts(signedResults, isLeader)
		if len(toBroadcast) > 0 {
			// Fire-and-forget but bounded: the Hive RPC client has its own
			// HTTP timeout so Broadcast won't block forever.
			tssMgr.background.Add(1)
			go func() {
				defer tssMgr.background.Add(-1)
				tssMgr.broadcastSignResults(toBroadcast)
			}()
		}

		if isLeader {
			if len(commitableResults) > 0 || len(accuseResults) > 0 {
				time.Sleep(tssMgr.sconf.TssParams().CommitDelay)

				// Each pending commitment with its routing: "" for a
				// session's own commitment, the accused party for a POA-8
				// statement (its own quorum, its own sig channel).
				pending := make([]accuseCommit, 0, len(commitableResults)+len(accuseResults))
				for _, c := range commitableResults {
					pending = append(pending, accuseCommit{commitment: c})
				}
				pending = append(pending, accuseResults...)

				log.Info("starting multi-sig collection", "blockHeight", bh, "count", len(commitableResults))

				commitedResults := make(map[string]struct {
					err        error
					circuit    *dids.SerializedCircuit
					commitment tss_helpers.BaseCommitment
				})
				var commitedMu sync.Mutex
				var wg sync.WaitGroup
				for _, p := range pending {
					commitResult := p.commitment
					wg.Add(1)
					go func() {
						commitResult.BlockHeight = bh

						log.Verbose(
							"collecting sigs",
							"sessionId",
							commitResult.SessionId,
							"keyId",
							commitResult.KeyId,
							"type",
							commitResult.Type,
							"epoch",
							commitResult.Epoch,
						)

						bytes, _ := common.EncodeDagCbor(commitResult)
						signableCid, _ := common.HashBytes(bytes, multicodec.DagCbor)

						ctx, cancel := context.WithTimeout(
							context.Background(),
							tssMgr.sconf.TssParams().WaitForSigsTimeout,
						)
						defer cancel()

						serializedCircuit, err := tssMgr.waitForSigs(
							ctx,
							signableCid,
							commitResult.SessionId,
							p.accused,
							&currentElection,
						)

						if err != nil {
							log.Warn(
								"waitForSigs failed",
								"sessionId",
								commitResult.SessionId,
								"keyId",
								commitResult.KeyId,
								"type",
								commitResult.Type,
								"err",
								err,
							)
						} else {
							log.Verbose("waitForSigs OK", "sessionId", commitResult.SessionId, "keyId", commitResult.KeyId, "type", commitResult.Type)
							commitedMu.Lock()
							commitedResults[accuseSigKey(commitResult.SessionId, p.accused)] = struct {
								err        error
								circuit    *dids.SerializedCircuit
								commitment tss_helpers.BaseCommitment
							}{
								err:        err,
								circuit:    serializedCircuit,
								commitment: commitResult,
							}
							commitedMu.Unlock()
						}

						wg.Done()
					}()
				}
				wg.Wait()

				// A commitment row is keyed (key, height, type), so a second
				// accusation for the same session in one bundle would overwrite
				// the first. Publish one per session: the most signed, ties by
				// the smaller key.
				accuseSession := make(map[string]string)
				accuseWeight := make(map[string]uint64)
				for key, r := range commitedResults {
					if r.err != nil || r.commitment.Type != accuseTypeReshare || r.circuit == nil {
						continue
					}
					accuseSession[key] = r.commitment.SessionId
					accuseWeight[key] = circuitWeight(r.circuit.BitVector, currentElection.Weights)
				}
				firstAccuse := bestAccusePerSession(accuseSession, accuseWeight)

				var canCommit bool = false
				sigPacket := make([]map[string]any, 0)
				// POA-8 statements travel in their own custom_json op(s), so they
				// never grow the session-commitment op toward Hive's size cap.
				accusePacket := make([]map[string]any, 0)
				for key, signResult := range commitedResults {
					if signResult.commitment.Type == accuseTypeReshare && firstAccuse[signResult.commitment.SessionId] != key {
						continue
					}
					if signResult.err == nil {
						canCommit = true
						packet := &sigPacket
						if signResult.commitment.Type == accuseTypeReshare {
							packet = &accusePacket
						}
						*packet = append(*packet, map[string]any{
							"type":         signResult.commitment.Type,
							"session_id":   signResult.commitment.SessionId,
							"key_id":       signResult.commitment.KeyId,
							"commitment":   signResult.commitment.Commitment,
							"epoch":        signResult.commitment.Epoch,
							"pub_key":      signResult.commitment.PublicKey,
							"block_height": signResult.commitment.BlockHeight,

							"signature": signResult.circuit.Signature,
							"bv":        signResult.circuit.BitVector,
						})
					}
				}

				if !canCommit {
					log.Warn(
						"no results reached threshold",
						"blockHeight",
						bh,
						"total",
						len(commitableResults),
						"committed",
						len(commitedResults),
					)
				}

				if canCommit {
					log.Info("broadcasting commitment to Hive", "blockHeight", bh, "sessions", len(commitedResults))
					// One transaction per packet, session commitments first: a
					// transaction is all or nothing, so an accusation op that
					// Hive refuses (for example the account's custom_json limit
					// per block) can never take the session commitments with it.
					for _, packet := range commitmentOpPackets(sigPacket, accusePacket) {
						rawJson, _ := json.Marshal(packet)
						hiveTx := tssMgr.hiveClient.MakeTransaction([]hivego.HiveOperation{
							hivego.CustomJsonOperation{
								RequiredAuths:        []string{tssMgr.config.Get().HiveUsername},
								RequiredPostingAuths: []string{},
								Id:                   "vsc.tss_commitment",
								Json:                 string(rawJson),
							},
						})
						if err := tssMgr.hiveClient.PopulateSigningProps(&hiveTx, nil); err != nil {
							log.Error("tss_commitment: hive tx signing props unavailable; not broadcasting", "blockHeight", bh, "err", err)
							continue
						}
						sig, signErr := tssMgr.hiveClient.Sign(hiveTx)
						if signErr != nil {
							// M-8: skip the broadcast on a signing failure rather than
							// AddSig+Broadcast an unsigned tx — Hive rejects it and the
							// tss_commitment silently never lands, stalling the epoch.
							log.Error("tss_commitment: hive tx signing failed; not broadcasting", "blockHeight", bh, "err", signErr)
							continue
						}
						hiveTx.AddSig(sig)
						_, err := tssMgr.hiveClient.Broadcast(hiveTx)
						if err != nil {
							log.Error("Hive broadcast failed", "blockHeight", bh, "err", err)
						} else {
							log.Info("Hive broadcast OK", "blockHeight", bh)
						}
					}
				}
			}
		}

		// Clean up stale sessionResults entries. Keep them for 40 blocks (~2 min)
		// so that slower nodes (delayed by a timed-out action in their batch)
		// can still respond to ask_sigs from faster nodes.
		const sessionResultMaxAge uint64 = 100
		tssMgr.bufferLock.Lock()
		for id, entry := range tssMgr.sessionResults {
			if bh > entry.blockHeight+sessionResultMaxAge {
				delete(tssMgr.sessionResults, id)
			}
		}
		tssMgr.bufferLock.Unlock()
	}()
}

// setToCommitment encodes `participants` as a bitset over the epoch's election
// members.
//
// 18h: this used to call GetElection, which swallows ANY read error -- including
// a transient Mongo blip -- to a nil *ElectionResult, and then dereference it
// as electionData.Members. A nil deref here is unusually expensive: two of the
// callers run on bare goroutines, so the panic is unrecovered and takes the
// whole process down rather than failing one session.
//
// It now uses GetElectionStrict and surfaces the error, for two reasons. The
// panic is the lesser one: a commitment computed against a MISSING election is
// silently wrong (an empty or under-populated bitset) and is consensus-visible
// data, so callers must be able to decline to publish it rather than vouch for
// garbage. The nil check is kept alongside the error check deliberately -- the
// interface permits (nil, nil) and this is a consensus input.
// tssKeyOwner returns the contract that owns a TSS key id, and false when the
// id is not contract-owned.
//
// TssCreateKey builds every contract key as "<contractId>-<keyName>", and both
// halves are constrained: contract ids carry no dash and key names are
// validated against ^[a-zA-Z0-9]+$, so the FIRST dash is an unambiguous
// separator. An id with no dash was not created through the contract path at
// all and has no owner to check.
func tssKeyOwner(keyId string) (string, bool) {
	i := strings.IndexByte(keyId, '-')
	if i <= 0 || i == len(keyId)-1 {
		return "", false
	}
	return keyId[:i], true
}

// filterScheduledKeys drops keys whose owning contract is not permitted to hold
// them (KEY-SPAM-1 / 18j, second half).
//
// The create_key allowlist stops NEW junk keys. This stops ones that already
// exist from being scheduled, which matters because a "created" key is picked
// up at every rotate block forever -- no cap, no expiry -- and each keygen
// holds tssMgr.lock while it waits for pre-parameters. Without this, keys minted
// before the allowlist existed would keep costing a lock-hold per rotation.
//
// Unattributable ids are KEPT. An id with no owner cannot have come from the
// contract spam path (which always prefixes the contract id), so dropping it
// would risk stranding a legitimately-provisioned key for no benefit.
//
// Gated with the same version as the creation check: this changes which actions
// the scheduler generates, which is consensus-visible, so every node must start
// filtering at the same height. An empty allowlist filters nothing.
func (tssMgr *TssManager) filterScheduledKeys(keys []tss_db.TssKey, bh uint64, what string) []tss_db.TssKey {
	if tssMgr.sconf == nil {
		return keys
	}
	if tssMgr.scheduler == nil ||
		!consensusversion.TssKeyAllowlistActive(tssMgr.scheduler.TssMinimumConsensusVersion(bh)) {
		return keys
	}
	allowed := tssMgr.sconf.TssKeyContractAllowlistAt(bh)
	if len(allowed) == 0 {
		return keys
	}
	permitted := make(map[string]struct{}, len(allowed))
	for _, id := range allowed {
		permitted[id] = struct{}{}
	}

	out := make([]tss_db.TssKey, 0, len(keys))
	for _, k := range keys {
		owner, ok := tssKeyOwner(k.Id)
		if ok {
			if _, allow := permitted[owner]; !allow {
				log.Warn("skipping key whose contract is not permitted to hold TSS keys",
					"keyId", k.Id, "owner", owner, "stage", what, "blockHeight", bh)
				continue
			}
		}
		out = append(out, k)
	}
	return out
}

func (tssMgr *TssManager) setToCommitment(participants []Participant, epoch uint64) (string, error) {
	electionData, err := tssMgr.electionDb.GetElectionStrict(epoch)
	if err != nil {
		return "", fmt.Errorf("commitment for epoch %d: election unavailable: %w", epoch, err)
	}
	if electionData == nil {
		return "", fmt.Errorf("commitment for epoch %d: election unavailable: nil result", epoch)
	}

	bitset := &big.Int{}
	for _, p := range participants {
		for nIdx, mbr := range electionData.Members {
			if mbr.Account == p.Account {
				bitset = bitset.SetBit(bitset, nIdx, 1)
				break
			}
		}
	}

	return base64.RawURLEncoding.EncodeToString(bitset.Bytes()), nil
}

func (tssMgr *TssManager) waitForSigs(
	ctx context.Context,
	cid cid.Cid,
	sessionId string,
	accused string,
	election *elections.ElectionResult,
) (*dids.SerializedCircuit, error) {
	// accused != "" collects a POA-8 statement (accuse.go) on its own channel.
	sigKey := accuseSigKey(sessionId, accused)
	weightTotal := uint64(0)
	for _, weight := range election.Weights {
		weightTotal += weight
	}

	members := make([]dids.Member, 0)

	for _, member := range election.Members {
		members = append(members, dids.BlsDID(member.Key))
	}
	log.Trace("waitForSigs members", "members", members)
	blsCircuit := dids.NewBlsCircuitGenerator(members)

	tssMgr.bufferLock.Lock()
	tssMgr.sigChannels[sigKey] = make(chan sigMsg, len(election.Members))
	tssMgr.bufferLock.Unlock()

	// Without this, the channel stays in the map forever after waitForSigs
	// returns — late res_sig messages then accumulate in the buffer and the
	// 17th late send blocks indefinitely, leaking a pubsub semaphore slot.
	// The earlier deletes in RunActions fire BEFORE waitForSigs is called.
	defer func() {
		tssMgr.bufferLock.Lock()
		delete(tssMgr.sigChannels, sigKey)
		tssMgr.bufferLock.Unlock()
	}()

	askData := map[string]interface{}{
		"session_id": sessionId,
	}
	if accused != "" {
		askData["accused"] = accused
	}
	tssMgr.pubsub.Send(p2pMessage{
		Type:    "ask_sigs",
		Account: tssMgr.config.Get().HiveUsername,
		Data:    askData,
	})

	log.Trace("waiting for sigs", "commitedCid", cid)
	circuit, _ := blsCircuit.Generate(cid)

	var errRes error
	var res *dids.SerializedCircuit

	// POA-8: a statement about a party (accused != "") keeps collecting
	// after quorum, until 4/5 of the time left, so its weight counts every
	// node that names the party: the leader publishes the most signed one per
	// session. Asks about parties nobody names already run to the deadline in
	// parallel, so this adds no delay. A session commitment still stops at
	// quorum.
	var settle <-chan time.Time
	if accused != "" {
		if dl, ok := ctx.Deadline(); ok {
			timer := time.NewTimer(time.Until(dl) * 4 / 5)
			defer timer.Stop()
			settle = timer.C
		}
	}

	proc1 := make(chan struct{}, 1)
	go func() {
		// common.has
		tssMgr.bufferLock.RLock()
		sigChan := tssMgr.sigChannels[sigKey]
		tssMgr.bufferLock.RUnlock()

		if !collectSigs(ctx, sigChan, circuit, election, weightTotal, settle) {
			return
		}
		finalizedCiruit, err := circuit.Finalize()

		log.Trace("finalized circuit result", "circuit", finalizedCiruit, "err", err)

		serialized, err := finalizedCiruit.Serialize()

		if err != nil {
			errRes = err
		}

		res = serialized
		proc1 <- struct{}{}
	}()

	select {
	case <-ctx.Done():
		log.Trace("context expired waiting for sigs")
		return nil, ctx.Err() // Return error if canceled
	case <-proc1:
		return res, errRes
	}
}

// collectSigs adds verified BLS signatures from sigChan to circuit. It stops
// at the 2/3 quorum, or, when settle is set, at every member or at settle
// (whichever comes first), and reports whether the caller may finalize: false
// when ctx ends first or settle passes below quorum.
func collectSigs(ctx context.Context, sigChan <-chan sigMsg, circuit dids.PartialBlsCircuit, election *elections.ElectionResult, weightTotal uint64, settle <-chan time.Time) bool {
	signedWeight := uint64(0)
	signedAccounts := make(map[string]bool)

	// GV-L9: overflow-safe 2/3 quorum threshold. `signedWeight*3 < weightTotal*2`
	// wraps mod 2^64 once weightTotal > MaxUint64/2 (weightTotal*2 wraps to a
	// small value), making the condition `0 < 0` → false so the loop exits
	// immediately with signedWeight=0 and Finalize() runs on a zero-weight
	// circuit. The identity ceil(2N/3) == N - floor(N/3) computes the same
	// threshold with only a subtraction and a division — no product to overflow.
	// Byte-identical to the original on the entire non-overflow domain.
	quorumThreshold := weightTotal - weightTotal/3
	for signedWeight < weightTotal && (settle != nil || signedWeight < quorumThreshold) {
		var msg sigMsg
		select {
		case <-ctx.Done():
			return false
		case <-settle:
			if signedWeight < quorumThreshold {
				return false
			}
			return true
		case msg = <-sigChan:
		}

		if signedAccounts[msg.Account] {
			continue
		}

		var member dids.Member
		var index int = -1
		for i, data := range election.Members {
			if data.Account == msg.Account {
				member = dids.BlsDID(data.Key)
				index = i
				break
			}
		}

		if index == -1 {
			continue
		}

		added, err := circuit.AddAndVerify(member, msg.Sig)

		log.Trace("sig add and verify result", "added", added, "err", err)

		if added {
			signedAccounts[msg.Account] = true
			signedWeight += election.Weights[index]
		}
	}
	return true
}

func (tssMgr *TssManager) Init() error {
	tssMgr.VStream.RegisterBlockTick("tss-mgr", tssMgr.BlockTick, true)
	return nil
}

func (tssMgr *TssManager) KeyGen(keyId string, algo tss_helpers.SigningAlgo) int {
	tssMgr.bufferLock.Lock()
	tssMgr.queuedActions = append(tssMgr.queuedActions, QueuedAction{
		Type:  KeyGenAction,
		KeyId: keyId,
		Algo:  algo,
		Args:  nil,
	})
	n := len(tssMgr.queuedActions)
	tssMgr.bufferLock.Unlock()

	return n
}

func (tssMgr *TssManager) KeySign(msgs []byte, keyId string) (int, error) {
	keyInfo, err := tssMgr.tssKeys.FindKey(keyId)

	if err != nil {
		return 0, err
	}
	tssMgr.bufferLock.Lock()
	tssMgr.queuedActions = append(tssMgr.queuedActions, QueuedAction{
		Type:  SignAction,
		KeyId: keyId,
		Algo:  tss_helpers.SigningAlgo(keyInfo.Algo),
		Args:  msgs,
	})
	n := len(tssMgr.queuedActions)
	tssMgr.bufferLock.Unlock()
	return n, nil
}

func (tssMgr *TssManager) KeyReshare(keyId string) (int, error) {
	keyInfo, err := tssMgr.tssKeys.FindKey(keyId)

	if err != nil {
		return 0, err
	}
	// M1.3 (U-1): under vault-rotation-v2 the BTC vault key rotates by keygen, not
	// reshare — refuse a manual reshare enqueue for it (this RPC/manual path is not
	// covered by the per-keyId skip in the FindEpochKeys loop, and an enqueued
	// reshare here would create a session no other node schedules → divergent).
	// Manual entry has no block height, so gate on the last block height seen.
	// Fail CLOSED before the first BlockTick (lastBlockHeight==0): if v2 is even
	// CONFIGURED (activation height set) we can't be sure we're pre-activation, so
	// refuse a BTC-vault reshare rather than risk enqueuing a session no other node
	// schedules (pruned-methodology F3: the height-0 read otherwise fails OPEN). If
	// v2 is unconfigured (height 0) it can never activate → allow.
	// The gate is the shared in-force form (height pin OR attested 0.8.0 floor —
	// vault_rotation_gate.go): on a floor-only network (pin 0) a runtime keygen
	// cutover must refuse manual reshare exactly like a pinned one does, or this
	// manual path would diverge from the per-tick loop after activation. The
	// height-0 fail-closed clause stays pin-only (no election is stored at 0, so
	// the floor cannot be resolved there); a floor-only network merely accepts a
	// manual enqueue during that startup window, retried cleanly after the first
	// BlockTick.
	bh := tssMgr.lastBlockHeight.Load()
	if tssMgr.isBtcVaultKey(keyId) &&
		(tssMgr.vaultRotationV2InForce(bh) ||
			(bh == 0 && tssMgr.sconf.ConsensusParams().VaultRotationV2ActivationHeight != 0)) {
		return 0, fmt.Errorf("reshare disabled for BTC vault key %q under vault-rotation-v2; it rotates by keygen", keyId)
	}
	// A01: the same for an EVM bridge's vault generations from 0.13.0.
	if _, evmKey := tssMgr.evmRotatingKey(keyId, bh); evmKey {
		return 0, fmt.Errorf("reshare disabled for EVM vault key %q under vault rotation; it rotates by keygen", keyId)
	}
	tssMgr.bufferLock.Lock()
	tssMgr.queuedActions = append(tssMgr.queuedActions, QueuedAction{
		Type:  ReshareAction,
		KeyId: keyId,
		Algo:  tss_helpers.SigningAlgo(keyInfo.Algo),
		Args:  nil,
	})
	n := len(tssMgr.queuedActions)
	tssMgr.bufferLock.Unlock()
	return n, nil
}

func (tssMgr *TssManager) Start() *promise.Promise[any] {
	tssRpc := TssRpc{
		mgr: tssMgr,
	}
	server := gorpc.NewServer(tssMgr.p2p.Host(), protocolId)
	err := server.RegisterName("vsc.tss", &tssRpc)

	if err != nil {
		return utils.PromiseReject[any](err)
	}

	client := gorpc.NewClientWithServer(tssMgr.p2p.Host(), protocolId, server)

	tssMgr.client = client
	tssMgr.server = server

	tssMgr.startP2P()

	go tssMgr.GeneratePreParams()

	bgCtx, bgCancel := context.WithCancel(context.Background())
	tssMgr.bgCancel = bgCancel

	// Keep direct TSS connections to committee peers warm so reshare round
	// messages are not lost over idle-killed connections (see
	// runConnectionKeepalive in p2p.go).
	go tssMgr.runConnectionKeepalive(bgCtx)

	go func() {
		//Every one minute
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-bgCtx.Done():
				return
			case <-ticker.C:
				tssMgr.GeneratePreParams()
			}
		}
	}()
	return utils.PromiseResolve[any](nil)
}

func (tssMgr *TssManager) Stop() error {
	if tssMgr.bgCancel != nil {
		tssMgr.bgCancel()
	}
	tssMgr.stopP2P()
	return nil
}

func New(
	p2p *libp2p.P2PServer,
	tssKeys tss_db.TssKeys,
	tssRequests tss_db.TssRequests,
	tssCommitments tss_db.TssCommitments,
	witnessDb witnesses.Witnesses,
	electionDb elections.Elections,
	vstream *blockconsumer.HiveConsumer,
	se GetScheduler,
	config common.IdentityConfig,
	sconf systemconfig.SystemConfig,
	keystore *flatfs.Datastore,
	hiveClient hive.HiveTransactionCreator,
	contractState contracts.ContractState,
	da *datalayer.DataLayer,
) *TssManager {
	preParams := make(chan ecKeyGen.LocalPreParams, preParamsPoolCap)

	return &TssManager{
		preParamsLock: sync.Mutex{},
		sigChannels:   make(map[string]chan sigMsg),

		keyStore: keystore,

		config:     config,
		sconf:      sconf,
		scheduler:  se,
		preParams:  preParams,
		p2p:        p2p,
		hiveClient: hiveClient,

		// nil (live generation) unless vsc-devnet with a pre-params pool configured.
		genPreParams: devnetPreParamsSource(sconf),

		contractState: contractState,
		da:            da,

		tssKeys:        tssKeys,
		metrics:        GetMetrics(),
		tssRequests:    tssRequests,
		tssCommitments: tssCommitments,

		witnessDb:  witnessDb,
		electionDb: electionDb,
		VStream:    vstream,

		queuedActions:      make([]QueuedAction, 0),
		actionMap:          make(map[string]Dispatcher),
		reshareStarved:     make(map[string]int),
		reshareDeferrals:   make(map[string]int),
		messageBuffer:      newSessionBuffer(),
		sessionMap:         make(map[string]sessionInfo),
		sessionResults:     make(map[string]sessionResultEntry),
		readinessSent:      make(map[string]bool),
		readinessWithheld:  make(map[string]bool),
		gossipAttestations: make(map[string]map[string]ReadyAttestation),
	}
}

//Processes:
//
// # Key Generate
// - Generate action is queued
// - Node developes a list of candidate nodes: this can be sourced from witness list, witness list filtered by blamed nodes or a set of sharded pools for a v2 or v3 model
// - All nodes wait until sync time period, which can be between 5-10 minutes
// - Nodes then start relevant P2P channels and TSS parties in "start" mode
// - Nodes then start the process of generating a TSS key, sourcing pre-generated preparams
// - Once all nodes have confirmed the creation of the TSS key, a 2/3 majority signed confirmation will be created and posted
// - If TSS keygen fails, then blame manager will record misbehaving nodes to exclude from future keygen events
// - Actively bonded nodes will be recorded within every reshare & generation event (for use within smart contracts or others)
// ## interface structure laid out
// - Actions are general purpose interfaces that define the following: Start function, optional blame function, update party list, and finish output.
// - This can be keygen, sign, or reshare
// - It also contains some minimal message resharing logic

// # Key Sign
// - Similar process to the above. However, the submitting node will submit the signature to chain. If the submitting node fails to submit, then a round robin submission process will occur to prevent redundancy failures.
//
// # Key reshare

// contentSessionIds reports whether TssContentSessionIdsActive is in force at
// bh (false without a scheduler: the legacy position-based names).
func (tssMgr *TssManager) contentSessionIds(bh uint64) bool {
	if tssMgr == nil || tssMgr.scheduler == nil {
		return false
	}
	return consensusversion.TssContentSessionIdsActive(tssMgr.scheduler.TssMinimumConsensusVersion(bh))
}

// tssSessionId names a TSS session. Legacy (below 0.17.0): prefix + bh + "-" +
// the action's POSITION in this node's list + "-" + keyId. Content-named
// (0.17.0, TSS-SESSION-IDX-SHIFT-1): prefix + bh + "-" + keyId for keygen /
// reshare (one per key per tick), and for a sign also the first 8 bytes of
// sha256(message), so two different messages of one key are two sessions and
// the same message requested twice is one. Every input is the action's own
// content, identical on every node that runs it, so a node-local skip of some
// OTHER action no longer renames this one.
func tssSessionId(prefix string, bh uint64, idx int, action QueuedAction, contentIds bool) string {
	if !contentIds {
		return prefix + strconv.Itoa(int(bh)) + "-" + strconv.Itoa(idx) + "-" + action.KeyId
	}
	if prefix == sessionPrefixSign {
		sum := sha256.Sum256(action.Args)
		return prefix + strconv.Itoa(int(bh)) + "-m" + hex.EncodeToString(sum[:8]) + "-" + action.KeyId
	}
	return prefix + strconv.Itoa(int(bh)) + "-" + action.KeyId
}
