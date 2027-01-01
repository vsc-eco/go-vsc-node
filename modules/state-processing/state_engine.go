package state_engine

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/vsc-eco/hivego"
	"math"
	"os"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"vsc-node/lib/btcvault"
	DataLayer "vsc-node/lib/datalayer"
	"vsc-node/lib/dids"
	"vsc-node/lib/peerpop"
	"vsc-node/lib/vsclog"
	"vsc-node/modules/common"
	"vsc-node/modules/common/common_types"
	"vsc-node/modules/common/consensusversion"
	"vsc-node/modules/common/params"
	systemconfig "vsc-node/modules/common/system-config"
	contract_session "vsc-node/modules/contract/session"
	"vsc-node/modules/db"
	"vsc-node/modules/db/vsc/consensus_state"
	"vsc-node/modules/db/vsc/contracts"
	"vsc-node/modules/db/vsc/elections"
	governance_db "vsc-node/modules/db/vsc/governance"
	"vsc-node/modules/db/vsc/hive_blocks"
	ledgerDb "vsc-node/modules/db/vsc/ledger"
	"vsc-node/modules/db/vsc/nonces"
	"vsc-node/modules/db/vsc/pendulum_settlements"
	"vsc-node/modules/db/vsc/poaseats"
	rcDb "vsc-node/modules/db/vsc/rcs"
	"vsc-node/modules/db/vsc/transactions"
	tss_db "vsc-node/modules/db/vsc/tss"
	vscBlocks "vsc-node/modules/db/vsc/vsc_blocks"
	"vsc-node/modules/db/vsc/witnesses"
	pendulumoracle "vsc-node/modules/incentive-pendulum/oracle"
	"vsc-node/modules/incentive-pendulum/rewards"
	safetyslash "vsc-node/modules/incentive-pendulum/safety_slash"
	pendulumwasm "vsc-node/modules/incentive-pendulum/wasm"
	ledgerSystem "vsc-node/modules/ledger-system"
	rcSystem "vsc-node/modules/rc-system"
	tss_helpers "vsc-node/modules/tss/helpers"
	wasm_context "vsc-node/modules/wasm/context"
	wasm_runtime "vsc-node/modules/wasm/runtime_ipc"

	"github.com/btcsuite/btcd/btcec/v2"
	btcecdsa "github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/chebyrash/promise"
	"github.com/multiformats/go-multicodec"
	"go.mongodb.org/mongo-driver/mongo"
)

var tssLog = vsclog.Module("tss")
var log = vsclog.Module("se")

type ProcessExtraInfo struct {
	BlockHeight int
	BlockId     string
	Timestamp   string
}

type StateEngine struct {
	sconf systemconfig.SystemConfig
	da    *DataLayer.DataLayer

	//db access
	witnessDb  witnesses.Witnesses
	electionDb elections.Elections
	// electionStoredEpoch: epoch+1 of the last election stored (atomic, read
	// by the p2p flood guards; see ElectionsStoredMark).
	electionStoredEpoch atomic.Uint64
	contractDb          contracts.Contracts
	contractState       contracts.ContractState
	txDb                transactions.Transactions
	hiveBlocks          hive_blocks.HiveBlocks
	vscBlocks           vscBlocks.VscBlocks
	claimDb             ledgerDb.InterestClaims
	rcDb                rcDb.RcDb
	nonceDb             nonces.Nonces
	tssRequests         tss_db.TssRequests
	tssKeys             tss_db.TssKeys
	tssCommitments      tss_db.TssCommitments
	// heldShareCheck overrides heldShareOfFundedVault (POA-1) in tests; nil in
	// production.
	heldShareCheck func(account string, height uint64) (bool, error)
	// POA-1 read caches (poa_share_hold.go). tssCommitWrites counts stored
	// tss commitments, so the per-height party memo is dropped when a row lands.
	poaCacheMu      sync.Mutex
	poaElecMembers  map[uint64]*elections.ElectionResult
	poaPartyMemo    poaPartyMemo
	tssCommitWrites atomic.Uint64
	// governanceDb persists witness-vote governance proposals + votes
	// (vsc.slash_restore / vsc.reserve_payout). Nil on paths that don't process
	// governance (the handlers no-op when nil).
	governanceDb governance_db.Governance

	// poaSeats is the POA seat registry (the on-chain allowlist of vetted
	// operator accounts eligible for election). Nil on paths that do not
	// process POA — every POA code path checks for nil and no-ops, exactly like
	// governanceDb above, so a harness that does not wire it keeps pre-POA
	// behaviour rather than panicking.
	poaSeats poaseats.PoaSeats

	consensusState      consensus_state.ConsensusState
	chainConsensusCache consensus_state.ChainConsensusState
	chainConsensusMu    sync.RWMutex
	consensusRuntime    ConsensusRuntime

	wasm *wasm_runtime.Wasm

	//Nonce map similar to what we use before
	NonceMap map[string]int
	RcMap    map[string]int64
	RcSystem *rcSystem.RcSystem

	// VirtualRoot    []byte
	// VirtualState   []byte

	// LedgerExecutor *LedgerExecutor
	LedgerState  *ledgerSystem.LedgerState
	LedgerSystem ledgerSystem.LedgerSystem

	//Atomic packet; aka -> array of transactions with ops in each
	TxBatch  []TxPacket
	TxOutIds []string

	//Map of txId --> output
	TxOutput map[string]TxOutput

	//Temporary output state as things are being processed.
	TempOutputs     map[string]*contract_session.TempOutput
	ContractResults map[string][]ContractResult
	// contractOutputBytes is contractResultBytes summed over ContractResults
	// per contract (slot_object_bounds.go). Kept by AppendOutput, emptied
	// with ContractResults by Flush.
	contractOutputBytes map[string]int

	//First Tx of batch
	firstTxHeight uint64

	// slotCallRc is the RC user contract calls have used in slot
	// slotCallRcSlot (0.20.0 slot call budget, slot_call_budget.go).
	slotCallRcSlot uint64
	slotCallRc     int64

	slotStatus *SlotStatus

	BlockHeight int

	// pendulumFeed tracks sole-HIVE witness feed + HBD APR (Magi pendulum oracle); updated from Hive blocks.
	pendulumFeed *pendulumoracle.FeedTracker
	// pendulumSettlementsDb stores the per-epoch settlement marker written
	// when applyPendulumSettlement processes a BlockTypePendulumSettlement
	// record. Drives the proposer's `canHold` guard and the
	// `vsc.election_result` handler's "prior epoch must be settled" check.
	pendulumSettlementsDb pendulum_settlements.PendulumSettlements
	// pendulumApplier is the swap-time SDK method's executor.
	pendulumApplier wasm_context.PendulumApplier
	// pendulumGeometry recomputes (V, P, E, T, s) on demand from contract
	// state and committee bond. Read by the applier per swap and by
	// settlement composition; no snapshot persistence layer.
	pendulumGeometry *pendulumoracle.GeometryComputer
	// balanceDb is held so settlement composition can read HIVE_CONSENSUS
	// bonds via BalanceRecord directly, bypassing the op-type-filter trap
	// on LedgerSystem.GetBalance.
	balanceDb ledgerDb.Balances
	// selfHiveUsername is the local node's Hive account name. Currently
	// unused outside of tests now that settlement is leader-agnostic.
	selfHiveUsername string

	// lastProcessedHeight is the height of the most recent Hive block whose
	// ProcessBlock call ran to completion (set via defer so a panic in
	// processing still records the height). It exists so the block producer
	// can synchronise compose-time reads — concretely, MakePendulumSettlement
	// and the signer-side HandleBlockMsg re-derive — with the state engine's
	// slot-boundary ExecuteBatch flush. Without it, an async producer tick
	// or a p2p signing request that arrives before this node's state engine
	// has flushed slot S-1 reads stale ledger/balance state and produces a
	// divergent CID. See WaitForProcessedHeight for the consumer API.
	lastProcessedHeight atomic.Uint64

	// safetyEvidenceSeen deduplicates evidence events per account+kind+evidenceID.
	// Backstop only — the underlying ledger ids in SafetySlashConsensusBond are
	// deterministic and Mongo upserts on (id), so replay never double-debits even
	// when this in-memory map is empty (post-restart).
	safetyEvidenceSeen map[string]uint64
	// slashReverseSink receives governance-submitted wrongful-slash cancellation
	// requests (vsc.safety_slash_reverse) that this node observes on L1, queuing
	// them for inclusion in a future block this node leads. The witness-local
	// governance pool (block-producer) implements it and is wired in via
	// SetSlashReverseSink at construction. Nil on non-producer paths (indexers,
	// tests) — the L1 handler no-ops when nil. This is the production on-ramp for
	// the Polkadot-style slash cancellation: governance posts an L1 op, every
	// node that sees it enqueues the same record, whichever node next leads
	// includes it, and the carrying block's 2/3 BLS aggregate is the authority
	// (applySafetySlashReverse re-validates against ledger state at apply).
	slashReverseSink SlashReverseSink
	// seenProposalBySlotProposer tracks first observed block content per (slot, proposer)
	// to detect conflicting proposals in the same slot deterministically.
	//
	// First-seen-wins: whichever block ref the replaying node observes first
	// for a given (slot, account) becomes the reference; any later op from the
	// same account with a different block CID at the same slot triggers
	// vsc_double_block_sign. The producer signed both refs, so the choice of
	// reference is irrelevant to correctness — the map only needs to record
	// "this account already proposed something at this slot".
	seenProposalBySlotProposer map[string]string
	// slashIncidentBpsBySlotAccount accumulates the bps already slashed in the
	// current (slot, account) incident so a producer who hits two block-
	// production kinds at the same slot is correlated under
	// CorrelatedSlashCapBps instead of being slashed independently per kind.
	slashIncidentBpsBySlotAccount map[string]int
	// doubleSignRehydrated guards the one-shot rehydrateDoubleSignMap so it runs
	// only on the first block processed after (re)start.
	doubleSignRehydrated bool

	// Block-status getter for live-sync detection. Wired from main.go after
	// the block consumer is constructed; nil in tests, in which case
	// IsLiveSynced returns true.
	blockStatus common_types.BlockStatusGetter

	// L1 height at which the last per-Magi-block log was emitted. Used to
	// throttle the log to once per 10k L1 blocks during catchup.
	lastMagiLogHeight uint64

	// --- reindex hot-path read caching ---
	// electionCache memoizes GetElectionByHeight for the exact query height.
	// Mutex'd because gql/tss tickers reach ActiveConsensusVersion off the
	// ProcessBlock goroutine. Correctness: elections only become active at
	// heights strictly above their stored block_height, and onElectionStored
	// clears the entry, so a hit at the same height equals a fresh read.
	electionCacheMu     sync.Mutex
	electionCacheHeight uint64
	electionCacheResult elections.ElectionResult
	electionCacheHit    bool
	// scheduleCache memoizes the witness schedule for the produce_block path
	// (getScheduleForSlot), keyed by the (round, election) pair the schedule
	// is a pure function of: the seed derives from the round start and the
	// membership from the election active at the slot (GetElectionByHeight's
	// latest block_height strictly below the slot height). Keying by round
	// alone was unsound: a mid-round election changes the schedule for slots
	// above its block_height, and a produce_block op for a slot at or below
	// that height validated AFTER the election op (e.g. both landing in the
	// same 10-block slot, election first) re-seeded the dropped memo with the
	// OLD schedule under the same round key — every later slot of the round
	// then hit the stale schedule while producers (uncached GetSchedule)
	// used the new committee, so blocks were skipped until the round ended.
	// scheduleElectionEpoch/Bh record the election the memo was computed from;
	// memoElectionIsCurrent refuses the hit once that election is no longer
	// the latest stored one (the election later slots resolve then differs).
	// Only touched from ProcessBlock (serial), so unsynchronized.
	scheduleRoundStart    uint64
	scheduleCached        []WitnessSlot
	scheduleElectionEpoch uint64
	scheduleElectionBh    uint64
	// latestElection* mirrors the most recently STORED election, which
	// memoElectionIsCurrent compares the memo's election against. Stored
	// block_heights strictly increase with replay order (a stored bh is the
	// block height of the storing op), so if the memo's election is still the
	// latest stored one, no election can exist with a bh in [the memo's slot,
	// the current slot) — every later slot of the round resolves the same
	// election the memo was built from. Seeded lazily from the DB on first
	// use (GetElectionByHeight(MaxInt64-1), the existing "latest overall"
	// read) so a restart mid-round never compares against a mirror older
	// than the DB, and maintained by onElectionStored thereafter — ProcessBlock
	// is the only election-storing path. On a failed StoreElection the mirror
	// may describe a phantom latest (the election is not in the DB); that only
	// degrades memo hits into recomputes (the pre-memo cost, still correct)
	// until the next successful store. Only touched from ProcessBlock
	// (serial), so unsynchronized.
	latestElectionSeeded bool
	latestElectionEpoch  uint64
	latestElectionBh     uint64

	// profiler times each indexing phase so operators can see where block
	// processing spends its time via the periodic "indexing profile" log
	// summary (modules/state-processing/profiling.go). Always-on; overhead
	// is one monotonic-clock read per sample. Constructed in New.
	profiler *Profiler
}

// SetBlockStatus wires the block-status getter so the state engine can
// distinguish live-sync from catchup. Must be called after the block consumer
// is constructed; safe to leave unset in tests.
func (se *StateEngine) SetBlockStatus(bs common_types.BlockStatusGetter) {
	se.blockStatus = bs
}

// IsLiveSynced returns true if the given L1 block height is within 20 blocks of
// the chain head. Mirrors the threshold used in tss.BlockTick. Returns true if
// no block status has been wired (tests, devnet) so log behavior is unaffected.
func (se *StateEngine) IsLiveSynced(bh int) bool {
	if se.blockStatus == nil {
		return true
	}
	hh := se.blockStatus.HeadHeight()
	if hh == nil {
		return true
	}
	return *hh <= 20 || uint64(bh) >= *hh-20
}

// tssLogSync logs at Info level during live sync and Debug level during catchup
// to reduce noise when indexing historical blocks.
func (se *StateEngine) tssLogSync(bh uint64, msg string, args ...any) {
	if se.IsLiveSynced(int(bh)) {
		tssLog.Info(msg, args...)
	} else {
		tssLog.Debug(msg, args...)
	}
}

// warnSync logs at Warn level during live sync and Debug level during catchup
// to reduce noise when indexing historical blocks.
func (se *StateEngine) warnSync(bh uint64, msg string, args ...any) {
	if se.IsLiveSynced(int(bh)) {
		tssLog.Warn(msg, args...)
	} else {
		tssLog.Debug(msg, args...)
	}
}

// vaultCheckSigDigest recomputes the BRK-2 canonical check-signature message M
// for a BTC-vault keyId, using the generation encoded in the keyId and the
// key's OWN pubkey. It is the single derivation shared by the enqueue (N-c) and
// the verify/mark (N-d) so both sites bind identical bytes. Returns (nil, false)
// unless vault-rotation-v2 is active at bh AND keyId is a BTC-vault key with a
// valid 33-byte pubkey — the caller then does nothing (fail-safe: no enqueue /
// no flag, never a wrong one). Deterministic: every input is on-chain
// (consensus flag, config-derived BTC contract id, committed pubkey), so all
// honest nodes compute the same M or all skip.
func (se *StateEngine) vaultCheckSigDigest(keyId, pubKeyHex string, bh uint64) ([]byte, bool) {
	if se.sconf == nil {
		return nil, false
	}
	// Cheap, purely local checks FIRST: resolving the chain-active consensus
	// version costs an election read, and the overwhelming majority of calls here
	// are for keys that are not BTC vault keys at all.
	btcContract := se.sconf.OracleParams().ContractId("BTC")
	var gen uint32
	if btcContract != "" && strings.HasPrefix(keyId, btcContract+"-") {
		if !se.vaultRotationV2InForce(bh) {
			return nil, false
		}
		g, ok := btcvault.VaultGenFromKeyId(btcContract, keyId)
		if !ok {
			return nil, false
		}
		gen = g
	} else {
		// A01: an EVM bridge's vault generation (0.13.0) proves its key the same way.
		g, ok := se.evmVaultGenOfKey(keyId, bh)
		if !ok {
			return nil, false
		}
		gen = g
	}
	pub, err := hex.DecodeString(pubKeyHex)
	if err != nil || len(pub) != 33 {
		return nil, false
	}
	return btcvault.CheckSigMessage(keyId, gen, pub), true
}

// maybeEnqueueVaultCheckSig (BRK-2 / brick council FS3-1) enqueues the canonical
// check-signature request the moment a v2 BTC-vault key flips created->active.
// The fresh committee must PRODUCE and on-chain-verify a signature with the new
// key before the contract's attestPrimaryKey will activate the vault generation
// — otherwise funds could route into an agreed-but-UNSIGNABLE vault and custody
// collapses to the single CSV backup key. Deterministic in-ProcessBlock write
// (all nodes emit the identical tss_requests row at this block); the sign then
// flows through the EXISTING FindUnsignedRequests -> SignDispatcher ->
// vsc.tss_sign path, admitted by the S3 scopeCheckSig verdict. No-op
// (byte-identical) when the rotation flag is off. Fail-safe: a missing enqueue
// only means the vault never activates (a clean, recoverable freeze), never a
// wrong activation.
func (se *StateEngine) maybeEnqueueVaultCheckSig(keyInfo tss_db.TssKey, bh uint64) {
	m, ok := se.vaultCheckSigDigest(keyInfo.Id, keyInfo.PublicKey, bh)
	if !ok {
		return
	}
	if err := se.tssRequests.SetSignedRequest(tss_db.TssRequest{
		KeyId: keyInfo.Id,
		Msg:   hex.EncodeToString(m),
	}); err != nil {
		tssLog.Warn("BRK-2: failed to enqueue vault check-signature", "keyId", keyInfo.Id, "err", err)
	} else {
		se.tssLogSync(bh, "BRK-2 vault check-signature enqueued", "keyId", keyInfo.Id)
	}
}

// maybeMarkVaultCheckSig (BRK-2) sets SignatureVerified on a BTC-vault key when
// the just-verified signature is over the canonical check-message M for that key
// (recomputed from keyId + the key's OWN committed pubkey). Because M is
// domain-separated it can never equal a real BTC sighash, so a genuine
// withdrawal/migration signature never trips this — only the deliberate
// check-sign does. Deterministic (on-chain inputs, recomputed identically on all
// nodes). No-op when the rotation flag is off or the message is not M.
func (se *StateEngine) maybeMarkVaultCheckSig(keyId string, key tss_db.TssKey, msg []byte, bh uint64) {
	m, ok := se.vaultCheckSigDigest(keyId, key.PublicKey, bh)
	if !ok {
		return
	}
	if bytes.Equal(msg, m) {
		// TSSKEY-WRITE-1 (row 47): fail-stop. A lost BRK-2 check-sig flag made
		// this node withhold its co-signature at activation.
		blockingRetry("tssKeys.SetSignatureVerified("+keyId+")", func() error {
			err := se.tssKeys.SetSignatureVerified(keyId)
			if isDeterministicReadMiss(err) {
				return nil
			}
			return err
		})
	}
}

//Transaction
// InputArgs string -->
// // - Entrypoint
// // - Args
// // - Contract ID
// // - Account auths
// Intents []interface -->

// //Pass yes or no
// Output interface <--
// // - error
// // - logs
// // - ok: bool

// //State changes
// StateMerkle string <--
// BalanceMapUpdates []interface <-- //Ledger ops
// SideEffects []interface <-- //Placeholder for future

// Finalizes state into pseudo block

// lastClaimOrBlock is GetLastClaim for consensus paths
// (INTEREST-CLAIM-READERR-1, row 43): a transient read error blocks and retries
// (it used to read as "no claim", so that node distributed interest over a
// different window), a genuine absence is nil, an undecodable record nil as
// before (the same on every node).
func (se *StateEngine) lastClaimOrBlock(height uint64, what string) *ledgerDb.ClaimRecord {
	var out *ledgerDb.ClaimRecord
	blockingRetry(fmt.Sprintf("claimDb.GetLastClaim(%d) [%s]", height, what), func() error {
		r, err := se.claimDb.GetLastClaimStrict(height)
		if err != nil && !isDeterministicReadMiss(err) {
			return err
		}
		out = r
		return nil
	})
	return out
}

// contractFeeMemo names who gets the fee of a new contract or of a code update.
func (se *StateEngine) contractFeeMemo(blockHeight uint64) string {
	if consensusversion.ContractFeeToMagiDaoActive(se.ActiveConsensusVersion(blockHeight)) {
		return "to=magi.dao"
	}
	return "to=vsc.dao"
}

func (se *StateEngine) claimHBDInterest(blockHeight uint64, amount int64, txId string) {
	lastClaim := se.lastClaimOrBlock(blockHeight-1, "interest claim")

	claimHeight := uint64(0)
	if lastClaim != nil {
		claimHeight = lastClaim.BlockHeight
	}

	se.LedgerSystem.ClaimHBDInterest(claimHeight, blockHeight, amount, txId)
}

// GetSchedule returns the randomized witness schedule for the round containing
// slotHeight. Async callers (block ticks, gql) read the DB directly.
func (se *StateEngine) GetSchedule(slotHeight uint64) []WitnessSlot {
	schedule, _ := se.computeSchedule(slotHeight)
	return schedule
}

// getScheduleForSlot is the ProcessBlock-side memoized variant of GetSchedule:
// the schedule is a pure function of (round, election), so the produce_block
// hot path (once per slot) reuses the last computed round instead of re-reading
// the election + hive block — but only while the memo's election is still the
// latest stored one (memoElectionIsCurrent), which is exactly the condition
// under which every later slot of the round resolves the same election.
// onElectionStored drops the memo AND refreshes the latest-election mirror, so
// a mid-round election recomputes for later slots — including the re-seed case
// where a produce_block op for a slot at or below the election's block height,
// validated after the election, would otherwise re-cache the old committee's
// schedule under the same round key. Must only be called from ProcessBlock —
// the cache fields are unsynchronized.
func (se *StateEngine) getScheduleForSlot(slotHeight uint64) []WitnessSlot {
	roundStart := vscBlocks.CalculateRoundInfo(slotHeight).StartHeight
	if se.scheduleRoundStart == roundStart && se.scheduleCached != nil && se.memoElectionIsCurrent() {
		return se.scheduleCached
	}
	schedule, election := se.computeSchedule(slotHeight)
	se.scheduleRoundStart = roundStart
	se.scheduleCached = schedule
	se.scheduleElectionEpoch = election.Epoch
	se.scheduleElectionBh = election.BlockHeight
	return schedule
}

// memoElectionIsCurrent reports whether the election the schedule memo was
// computed from is still the latest stored election — the condition under which
// the memo can serve later slots of the same round. Seeds the latest-election
// mirror once per process from the DB so a restart mid-round never compares
// against a mirror older than the DB; on a read error it stays unseeded and
// reports false, which only costs a recompute (never a wrong hit). Election
// identity is the (epoch, block_height) pair — epoch alone could alias
// same-epoch duplicate stores from pre-ElectionDupeFix replay.
func (se *StateEngine) memoElectionIsCurrent() bool {
	if !se.latestElectionSeeded {
		if latest, err := se.electionDb.GetElectionByHeight(math.MaxInt64 - 1); err == nil {
			se.latestElectionEpoch = latest.Epoch
			se.latestElectionBh = latest.BlockHeight
			se.latestElectionSeeded = true
		}
	}
	return se.latestElectionSeeded &&
		se.scheduleElectionEpoch == se.latestElectionEpoch &&
		se.scheduleElectionBh == se.latestElectionBh
}

func (se *StateEngine) computeSchedule(slotHeight uint64) ([]WitnessSlot, elections.ElectionResult) {
	// SCHEDULE-READERR-1 (row 41): a transient election read used to give an
	// EMPTY schedule, and the node dropped that L2 block for good. Fail-stop;
	// "no election yet" (deterministic) still returns no schedule.
	lastElection, ok := se.electionByHeightOrBlock(slotHeight, "computeSchedule")
	if !ok {
		return nil, elections.ElectionResult{}
	}

	witnessList := make([]Witness, 0)

	for _, v := range lastElection.Members {
		witnessList = append(witnessList, Witness{
			Key:     v.Key,
			Account: v.Account,
		})
	}

	//Use the slot height to calculate round start and finish.
	//Slot height is consistent.
	roundInfo := vscBlocks.CalculateRoundInfo(slotHeight)

	randBlock := roundInfo.StartHeight - 1

	// SCHEDULE-SEED-READERR-1 (row 27, executed: 105 of 120 slots differ): a
	// transient read of the round-start block used to fall back to the fixed
	// genesis seed on this node only. Fail-stop on it; a block that is not
	// stored (ErrNoDocuments: a chain younger than one round, as the comment
	// below says) keeps the default seed. The other source of a missing block,
	// a provider hole, is closed in the streamer (H18 contiguity check).
	var hiveBlock hive_blocks.HiveBlock
	var err error
	if roundInfo.StartHeight == 0 {
		// The first round has no block before it: StartHeight-1 underflows to
		// MaxUint64, which the store cannot even encode (the same error on
		// every node, not a transient one), so it never reached the fail-stop
		// retry before. Default seed, as before (devnet 11-28: every node
		// halted at genesis retrying GetBlock(18446744073709551615)).
		err = mongo.ErrNoDocuments
	} else {
		blockingRetry(fmt.Sprintf("hiveBlocks.GetBlock(%d) [schedule seed]", randBlock), func() error {
			hiveBlock, err = se.hiveBlocks.GetBlock(randBlock)
			if err != nil && !isDeterministicReadMiss(err) {
				return err
			}
			return nil
		})
	}

	hash := crypto.SHA256.New()
	if err != nil {
		//Defualt seed
		//This will only happen if the network is very new within the first 1 hour of creation
		hash.Write([]byte("VSC.NETWORK"))
	} else {
		hash.Write([]byte(hiveBlock.BlockID))
	}
	hash.Write([]byte(strconv.Itoa(int(roundInfo.StartHeight))))

	seed := hash.Sum(nil)

	var seed32 [32]byte
	// var seed2 [32]byte
	copy(seed32[:], seed)
	witnessSchedule := GenerateSchedule(slotHeight, witnessList, seed32)

	return witnessSchedule, lastElection
}

// Implementation note:
// You might be wondering why there is a side batch of TXs which awaits new block processing
// This is done to prevent needing to scan the transaction pool upon node restart
// Instead, this scans the blocks that have been indexed to get the correct state
// However, if we did the original approach of constant execution of hive transactions...
// ...even if no VSC block, that would result in needing scan blocks before the last VSC block to get the correct state
// Even in that scenario, we would still need to scan backwards to get the "wet" state of the stateEngine
// In other words, it adds complexity to the state engine while being less efficient.
// This model is more efficient and best yet, it prevents MEV potential by locking the block execution time to the witness slot.
func (se *StateEngine) ProcessBlock(block hive_blocks.HiveBlock) {
	// Record completion via defer so compose-time waiters
	// (MakePendulumSettlement, HandleBlockMsg) unblock once this block's
	// processing — including any slot-boundary ExecuteBatch flush — is
	// fully done. Survives panics mid-processing.
	defer func() {
		for {
			prev := se.lastProcessedHeight.Load()
			if block.BlockNumber <= prev {
				return
			}
			if se.lastProcessedHeight.CompareAndSwap(prev, block.BlockNumber) {
				return
			}
		}
	}()
	stopProcessBlock := se.profiler.Start(PhaseProcessBlock)
	defer stopProcessBlock()

	se.BlockHeight = int(block.BlockNumber)
	se.refreshChainConsensusCache()
	// M1.1b: mirror the BTC mapping contract's SPV-proven theft-halt flag ("th") into the
	// consensus cache, so the TSS keysign gate freezes on a detected drain as cheaply +
	// robustly as it does on the governance vsc.tss_halt flag. Deterministic + fail-safe;
	// inert on networks with no BTC contract configured.
	se.refreshBtcTheftHalt(block.BlockNumber)

	// --- Key lifecycle: deprecation and retirement ---
	// BRK-5 (brick council FS-1/FS-2): FREEZE the deprecation/retirement clock
	// while the chain is processing-suspended. A suspend blocks renewKey (a
	// non-recovery contract op), so deprecating a key it cannot renew forces an
	// un-curable freeze (a fund-holding gen's key stops signing with no in-suspend
	// cure); the chain is halted anyway. Deterministic (on-chain suspend flag,
	// refreshed just above). Resumes normally when the suspend lifts. The 0.3.0
	// build keeps the clock running, so the freeze waits for TssKeyLifecycleActive.
	keyLifecycleActive := consensusversion.TssKeyLifecycleActive(se.ActiveConsensusVersion(block.BlockNumber))
	if !keyLifecycleActive || !se.chainProcessingSuspended() {
		keyLifecycleStart := time.Now()
		// KEY-DEPRECATE-HEIGHT-DRIFT-1 (H12, row 48): every read here was
		// raw, so a transient error skipped this block's deprecation /
		// retirement on that node only: its key's DeprecatedHeight (and so its
		// retirement and share deletion) drifted from its peers'. Fail-stop
		// reads; a deterministic miss behaves as before.
		if electionData, elecErr := se.electionAtHeightOrBlock(block.BlockNumber, "key lifecycle"); elecErr == nil {
			currentEpoch := electionData.Epoch

			// Phase 1: deprecate active keys that have reached their expiry epoch.
			var deprecating []tss_db.TssKey
			var err error
			blockingRetry(fmt.Sprintf("tssKeys.FindDeprecatingKeys(%d)", currentEpoch), func() error {
				deprecating, err = se.tssKeys.FindDeprecatingKeys(currentEpoch)
				if err != nil && !isDeterministicReadMiss(err) {
					return err
				}
				return nil
			})
			if err == nil {
				for _, k := range deprecating {
					k.Status = tss_db.TssKeyDeprecated
					if tss_db.KeyRetirementEnabled {
						k.DeprecatedHeight = int64(block.BlockNumber)
					}
					se.setKeyOrBlock(k, "deprecate/retire")
					tssLog.Info(
						"key deprecated",
						"keyId",
						k.Id,
						"expiryEpoch",
						k.ExpiryEpoch,
						"blockHeight",
						block.BlockNumber,
					)
				}
			}
		}

		// Phase 2: retire deprecated keys whose grace period has elapsed (block-height based).
		if tss_db.KeyRetirementEnabled {
			var retiring []tss_db.TssKey
			var err error
			blockingRetry(fmt.Sprintf("tssKeys.FindNewlyRetired(%d)", block.BlockNumber), func() error {
				retiring, err = se.tssKeys.FindNewlyRetired(block.BlockNumber)
				if err != nil && !isDeterministicReadMiss(err) {
					return err
				}
				return nil
			})
			if err == nil {
				for _, k := range retiring {
					k.Status = tss_db.TssKeyRetired
					se.setKeyOrBlock(k, "deprecate/retire")
					tssLog.Info(
						"key retired",
						"keyId",
						k.Id,
						"deprecatedHeight",
						k.DeprecatedHeight,
						"blockHeight",
						block.BlockNumber,
					)
				}
			}
		}
		se.profiler.Record(PhaseKeyLifecycle, time.Since(keyLifecycleStart))
	} // BRK-5: close the processing-suspended key-lifecycle-freeze guard

	blockInfo := struct {
		BlockHeight uint64
		BlockId     string
		Timestamp   string
	}{
		BlockHeight: block.BlockNumber,
		BlockId:     block.BlockID,
		Timestamp:   block.Timestamp,
	}

	if se.pendulumFeed != nil && block.Witness != "" {
		se.pendulumFeed.RecordWitnessBlock(block.Witness)
	}

	//What is active slot?
	// bh = 5
	// 0 - 10
	// prev blk = 1,
	slotInfo := CalculateSlotInfo(block.BlockNumber)
	if se.slotStatus == nil {
		se.slotStatus = &SlotStatus{
			SlotHeight: slotInfo.StartHeight,
			Done:       false,
		}

	}

	// On the first block after (re)start, rebuild the double-sign detector's
	// in-memory map for the slot already in progress. The resume height is this
	// block's height; blocks below it were processed pre-restart and are never
	// replayed, so a first proposal they carried would otherwise be lost and a
	// later competing proposal in the same slot would escape detection.
	if !se.doubleSignRehydrated {
		se.doubleSignRehydrated = true
		se.rehydrateDoubleSignMap(block.BlockNumber)
	}

	for i, virtualOp := range block.VirtualOps {
		virtualOpStart := time.Now()
		if virtualOp.Op.Type == "interest_operation" {
			owner, ok := virtualOp.Op.Value["owner"].(string)
			if !ok {
				se.profiler.Record(PhaseVirtualOps, time.Since(virtualOpStart))
				continue
			}
			if owner == se.sconf.GatewayWallet() {
				interest, ok := virtualOp.Op.Value["interest"].(map[string]any)
				if !ok {
					log.Warn("interest_operation: unexpected interest field type", "block", block.BlockNumber)
					se.profiler.Record(PhaseVirtualOps, time.Since(virtualOpStart))
					continue
				}
				amountStr, ok := interest["amount"].(string)
				if !ok {
					log.Warn("interest_operation: unexpected amount field type", "block", block.BlockNumber)
					se.profiler.Record(PhaseVirtualOps, time.Since(virtualOpStart))
					continue
				}
				vInt1, err := strconv.ParseInt(amountStr, 10, 64)
				if err != nil {
					log.Warn("interest_operation: failed to parse amount",
						"block", block.BlockNumber,
						"amount", amountStr,
						"err", err,
					)
					se.profiler.Record(PhaseVirtualOps, time.Since(virtualOpStart))
					continue
				}
				// Disambiguator for the interest ledger-record id. A Hive
				// VIRTUAL op (interest_operation is one) carries an all-zero
				// trx_id, so virtualOp.TrxId cannot tell two interest ops in
				// one block apart. Use the vop's block-local index instead:
				// deterministic (Hive fixes vop order), unique per op, and
				// replay-stable — so it is a safe id component. See
				// ClaimHBDInterest.
				se.claimHBDInterest(blockInfo.BlockHeight, vInt1, strconv.Itoa(i))
			}
		}
		se.profiler.Record(PhaseVirtualOps, time.Since(virtualOpStart))
	}

	for blkIdx, tx := range block.Transactions {
		parseStart := time.Now()
		if se.pendulumFeed != nil {
			se.pendulumFeed.IngestTransactionOps(block.BlockNumber, tx)
		}

		if tx.Operations[0].Type == "custom_json" {
			headerOp := tx.Operations[0]
			opVal := headerOp.Value
			// review2 MED #86/#88 (sweep): id/json come from an
			// untrusted L1 custom_json payload. A bare type assertion
			// panicked block processing on a malformed op. Comma-ok
			// and skip just this system-header handling — the rest of
			// the tx (transfers, user ops) still processes. Hive
			// validates these as strings server-side so this is
			// defense-in-depth, but the assertion no longer crashes
			// the node if the L1 ever diverges.
			Id, idOk := opVal["id"].(string)
			headerJson, jsonOk := opVal["json"].(string)
			RequiredAuths := common.ArrayToStringArray(opVal["required_auths"])

			// Only process system header operations (vsc.fr_sync, vsc.actions)
			// when active auth is present. User operations with posting-only
			// auth are handled in the user operations section below.
			if idOk && jsonOk && len(RequiredAuths) > 0 {
				cj := CustomJson{
					Id:                   Id,
					RequiredAuths:        RequiredAuths,
					RequiredPostingAuths: common.ArrayToStringArray(opVal["required_posting_auths"]),
					Json:                 []byte(headerJson),
				}

				if Id == "vsc.fr_sync" && RequiredAuths[0] == se.sconf.GatewayWallet() {
					log.Debug("vsc.fr_sync", "opVal", opVal)

					frSync := struct {
						StakedAmount   int64 `json:"stake_amt"`
						UnstakedAmount int64 `json:"unstake_amt"`
					}{}
					json.Unmarshal(cj.Json, &frSync)

					log.Verbose("frSync", "stakeAmt", frSync.StakedAmount, "unstakeAmt", frSync.UnstakedAmount)

					amt, ok := frSyncLedgerAmount(frSync.StakedAmount, frSync.UnstakedAmount)
					if !ok {
						// GV-H9: a malformed/replayed fr_sync carrying a negative
						// amount is rejected, not applied — see frSyncLedgerAmount.
						log.Warn(
							"fr_sync: rejecting op with negative amount(s)",
							"txId",
							tx.TransactionID,
							"stake_amt",
							frSync.StakedAmount,
							"unstake_amt",
							frSync.UnstakedAmount,
						)
					} else {
						// H12 family: fail-stop (upsert by id). A lost write left
						// this node's fractional-reserve balance off its peers'.
						frRec := ledgerDb.LedgerRecord{
							Id:          MakeTxId(tx.TransactionID, 0),
							Amount:      amt,
							BlockHeight: blockInfo.BlockHeight + 1,
							Owner:       params.FR_VIRTUAL_ACCOUNT,
							//Fractional reserve update
							Asset: "hbd_savings",
							Type:  "fr_sync",
						}
						blockingRetry("fr_sync.StoreLedger("+tx.TransactionID+")", func() error {
							return se.LedgerState.LedgerDb.StoreLedger(frRec)
						})
					}
				}

				// SETTLEMENT. This is where a mined gateway payout stops being
				// re-payable: IndexActions flips each listed action to
				// "complete", and GetPendingActions selects purely on
				// status == "pending". Every way of NOT reaching IndexActions
				// here costs settlement for the WHOLE FLEET -- all nodes agree,
				// so all nodes re-select the paid actions on the next action
				// tick and pay them again, every ~60 s, indefinitely. Two such
				// ways existed and are gated off below
				// (params.GatewaySettlementParityHeight documents all three).
				if Id == "vsc.actions" && RequiredAuths[0] == se.sconf.GatewayWallet() {
					settlementParity := se.gatewaySettlementParity(block.BlockNumber)

					// B: a processing suspension must stop new user intent, not
					// the bookkeeping that records payouts the gateway is still
					// making -- and it IS still making them, nothing in
					// modules/gateway checks suspension. vsc.fr_sync directly
					// above has no such gate either. Pre-parity behaviour is
					// preserved exactly.
					if !settlementParity && se.chainProcessingSuspended() {
						log.Error("vsc.actions: settlement SKIPPED because chain processing is suspended; these payouts stay pending and the gateway will re-pay them",
							"txId", tx.TransactionID, "bh", block.BlockNumber)
					} else {
						actionUpdate, settle, err := SettleActionHeader(cj.Json, settlementParity)
						if err != nil {
							if settle {
								log.Error("vsc.actions: header decode failed but the ops list survived; settling from it (parity)",
									"txId", tx.TransactionID, "bh", block.BlockNumber,
									"ops", len(actionUpdate.Ops), "err", err)
							} else {
								// Not recoverable here. Logged loudly because
								// the consequence is a repeated payout, and
								// reconcilePendingActions will report every
								// action this stranded in "pending".
								log.Error("vsc.actions: UNDECODABLE header -- settlement LOST for every action in it; the gateway will re-pay them each tick",
									"txId", tx.TransactionID, "bh", block.BlockNumber,
									"parity", settlementParity, "err", err)
							}
						}

						if settle {
							se.LedgerSystem.IndexActions(actionUpdate, ledgerSystem.ExtraInfo{
								BlockHeight: block.BlockNumber,
								ActionId:    tx.TransactionID,
								ReplayGuard: consensusversion.ActionReportReplayGuardActive(se.ActiveConsensusVersion(block.BlockNumber)),
								// row 11 / #329 C (0.17.0): refunded_ops are credited back.
								WithdrawRefund: consensusversion.WithdrawRefundActive(se.ActiveConsensusVersion(block.BlockNumber)),
							})
						}
					}
				}

				// vsc.safety_slash_reverse: the production on-ramp for the
				// Polkadot-style wrongful-slash cancellation, voted by governance.
				// Magi has no separate DAO; its protocol-governance authority is the
				// gateway multisig (se.sconf.GatewayWallet()), the same account that
				// authorizes vsc.fr_sync / vsc.actions above — so a governance vote
				// to reverse a wrongful slash is a gateway-multisig-signed custom_json
				// carrying a SafetySlashReverseRecord (the multisig threshold IS the
				// vote). This handler only QUEUES it: an L1 op is REQUIRED because
				// signers re-derive each block from their own pool and reject on CID
				// mismatch (blockProducer.go HandleBlockMsg), so the reverse must be a
				// shared signal every witness observes on L1 — they all enqueue the
				// identical record, whichever node next leads includes it, and that
				// block's 2/3 BLS aggregate ratifies it. The actual ledger effect
				// (cancel pending burn + re-credit bond, bounded so it cannot mint;
				// only a wrongly-slashed bond is RESTORED — funds cannot be moved
				// elsewhere, the reserve has no extraction) happens later in
				// applySafetySlashReverse, which independently re-validates against
				// canonical ledger state. If governance does not reverse within the
				// challenge window (DefaultSafetySlashBurnDelayBlocks ~3 days), the
				// residual matures into the keyless insurance reserve and is no longer
				// reversible. No-op on indexer/test paths where no producer pool is
				// wired (sink == nil). (RequiredAuths[0] and GatewayWallet() are both
				// bare L1 account names — no prefix normalization needed, matching the
				// fr_sync/actions gates above.)
				if Id == "vsc.safety_slash_reverse" && RequiredAuths[0] == se.sconf.GatewayWallet() &&
					se.slashReverseSink != nil {
					var rec safetyslash.SafetySlashReverseRecord
					if err := json.Unmarshal(cj.Json, &rec); err != nil {
						log.Warn("vsc.safety_slash_reverse: malformed payload; ignoring",
							"tx", tx.TransactionID, "err", err)
					} else if !se.slashReverseSink.EnqueueSlashReverse(rec.Normalize()) {
						log.Warn("vsc.safety_slash_reverse: rejected by pool (bad shape); ignoring",
							"tx", tx.TransactionID, "slash_tx_id", rec.SlashTxID, "action", rec.Action)
					} else {
						log.Info("vsc.safety_slash_reverse: queued governance cancellation request",
							"tx", tx.TransactionID, "slash_tx_id", rec.SlashTxID,
							"action", rec.Action, "slashed", rec.SlashedAccount)
					}
				}

				// vsc.tss_halt: the governance multisig freezes/unfreezes BTC TSS
				// keysign issuance (emergency solvency containment, Build Map §5b).
				// Chain-global deterministic flag — every node converges by processing
				// this same op. The BTC solvency gate (modules/tss/solvency_gate.go)
				// reads it before issuing a SignAction. Authority = the gateway/
				// governance multisig (same gate as safety_slash_reverse / reserve_*).
				if Id == "vsc.tss_halt" && RequiredAuths[0] == se.sconf.GatewayWallet() &&
					se.btcKeysignHaltActive(blockInfo.BlockHeight) {
					var h struct {
						Active *bool  `json:"active"`
						KeyId  string `json:"keyId"` // "evm" from 0.13.0 (N2); otherwise BTC-global
					}
					strictHalt := consensusversion.TssHaltStrictActive(se.ActiveConsensusVersion(blockInfo.BlockHeight))
					decodeErr := json.Unmarshal(cj.Json, &h)
					haltOn := h.Active != nil && *h.Active // below 0.17.0 a missing field reads as false, as before
					if decodeErr == nil && strictHalt {
						// C-13 (0.17.0): refuse an op that does not say what it does.
						k := strings.ToLower(strings.TrimSpace(h.KeyId))
						switch {
						case h.Active == nil:
							decodeErr = fmt.Errorf("missing \"active\" (refusing rather than reading it as an un-halt)")
						case k != "" && k != "btc" && k != "evm" && k != "btc_solvency":
							decodeErr = fmt.Errorf("unknown keyId %q", h.KeyId)
						default:
							if k == "btc" {
								k = ""
							}
							h.KeyId = k
						}
					}
					if decodeErr != nil {
						log.Warn("vsc.tss_halt: malformed payload; ignoring", "tx", tx.TransactionID, "err", decodeErr)
					} else if se.consensusState == nil {
						log.Warn("vsc.tss_halt: no consensus state; ignoring", "tx", tx.TransactionID)
					} else if h.KeyId == "btc_solvency" && se.btcSolvencyWatchActive(blockInfo.BlockHeight) {
						// N4 escape hatch (THORChain StopSolvencyCheck): active:false turns
						// the BTC solvency watch off and lifts its halt; active:true turns it
						// back on. Before 0.13.0 the op is the BTC halt below, as on 0.12.
						se.setBtcSolvencyWatch(haltOn, tx.TransactionID)
					} else if h.KeyId == "evm" && consensusversion.EvmVaultRotationActive(se.ActiveConsensusVersion(blockInfo.BlockHeight)) {
						// N2: the EVM bridges' vault keysign halt (modules/tss/evm_halt.go).
						// Only from 0.13.0, the line whose sign gate reads it; before it
						// the op keeps its old meaning (the BTC halt below), exactly as
						// the 0.12 build applies it, so every node agrees on both flags.
						height := uint64(0)
						if haltOn {
							height = blockInfo.BlockHeight
						}
						// HALT-FLAG-WRITE-1 (row 46): fail-stop instead of "re-broadcast
						// the op" (the failed node kept the OLD flag until someone did).
						// A whole-value set, safe to repeat.
						blockingRetry("consensusState.SetEvmKeysignHalt", func() error {
							return se.consensusState.SetEvmKeysignHalt(context.Background(), haltOn, height)
						})
						se.refreshChainConsensusCache()
						log.Info("vsc.tss_halt applied to the EVM bridges", "active", haltOn,
							"height", blockInfo.BlockHeight, "tx", tx.TransactionID)
					} else {
						height := uint64(0)
						if haltOn {
							height = blockInfo.BlockHeight
						}
						// HALT-FLAG-WRITE-1: fail-stop (see above).
						blockingRetry("consensusState.SetBtcKeysignHalt", func() error {
							return se.consensusState.SetBtcKeysignHalt(context.Background(), haltOn, height)
						})
						se.refreshChainConsensusCache()
						log.Info("vsc.tss_halt applied", "active", haltOn, "keyId", h.KeyId,
							"height", blockInfo.BlockHeight, "tx", tx.TransactionID)
					}
				}

				// vsc.btc_solvency: a witness's BTC solvency vote (N4, from 0.13.0;
				// btc_solvency.go). The voter is the account whose active authority
				// signed the op; the tally checks it is a member of the election at
				// the vote's checkpoint.
				if Id == "vsc.btc_solvency" {
					se.processBtcSolvencyVote(RequiredAuths[0], cj.Json, blockInfo.BlockHeight, tx.TransactionID)
				}

				// The witness-vote governance batch (vsc.slash_restore /
				// vsc.reserve_payout / vsc.reserve_vote) is gated on the CHAIN-ACTIVE
				// consensus version reaching 0.3.0, resolved from the election active
				// at this block (deterministic, replay-correct). Below the line the
				// ops are inert on EVERY node, so old and new binaries interoperate
				// and a laggard is excluded from the committee rather than applying
				// these ledger effects over a chain that didn't (see feature_gates.go).
				if consensusversion.GovernanceActionsActive(se.ActiveConsensusVersion(blockInfo.BlockHeight)) {
					// vsc.slash_restore: a witness votes (from its own witness
					// account) to restore a wrongful safety slash while it is still in
					// its pending window. Propose==vote; on crossing 2/3 of the
					// beneficiary-excluded electorate the bond is restored. The
					// authority is the deterministic on-chain vote tally — no gateway
					// key is materialized (restoration is pure L2 ledger state).
					if Id == "vsc.slash_restore" {
						se.handleSlashRestoreVote(cj.Json, RequiredAuths[0], tx.TransactionID, blockInfo.BlockHeight)
					}

					// vsc.reserve_payout: a witness PROPOSES a disbursement from the
					// keyless insurance reserve {recipient, amount, reason}. The proposal
					// id is derived from the content + this tx id, and the create counts
					// as the proposer's first vote.
					if Id == "vsc.reserve_payout" {
						se.handleReservePayoutCreate(cj.Json, RequiredAuths[0], tx.TransactionID, blockInfo.BlockHeight)
					}

					// vsc.reserve_vote: a witness approves an existing reserve-payout
					// proposal by id {id}. On crossing 2/3 of the recipient-excluded
					// electorate, the reserve disburses (capped at its balance).
					if Id == "vsc.reserve_vote" {
						se.handleReservePayoutVote(cj.Json, RequiredAuths[0], tx.TransactionID, blockInfo.BlockHeight)
					}

					// vsc.admit_vote (POA): a SEATED operator votes a vetted
					// candidate into the seat registry. Deliberately not
					// gateway-gated — the electorate is the seated operators
					// themselves, so any account may broadcast and the handler
					// decides whether it holds a seat. The extra 0.7.0 check is
					// what makes this inert until the POA batch activates; the
					// enclosing 0.3.0 gate is implied by it (consensus 7 >= 3)
					// and is kept only because this op shares the governance
					// store and vote engine with the trio above.
					if Id == "vsc.admit_vote" && se.PoaAdmitVoteActive(blockInfo.BlockHeight) {
						se.handleAdmitVote(cj.Json, RequiredAuths[0], tx.TransactionID, blockInfo.BlockHeight)
					}
				}
			}
		}

		//Start by looking for block production
		singleOp := tx.Operations[0]

		//Main pipeline
		if singleOp.Type == "account_update" {
			accountUpdateStart := time.Now()
			opValue := singleOp.Value

			// review2 MED #86/#88 (sweep): json_metadata / account from
			// an untrusted L1 account_update payload — comma-ok and
			// skip the witness-update path instead of a bare assertion
			// that panicked block processing.
			jsonMeta, jsonMetaOk := opValue["json_metadata"].(string)
			acct, acctOk := singleOp.Value["account"].(string)
			if jsonMetaOk && acctOk {
				bbytes := []byte(jsonMeta)

				rawJson := witnesses.PostingJsonMetadata{}
				json.Unmarshal(bbytes, &rawJson)

				if slices.Contains(rawJson.Services, "vsc.network") {
					// review7 C9: reject a witness announce whose consensus BLS key
					// fails proof-of-possession — a rogue-key aggregate-forgery vector
					// (the consensus BLS scheme aggregates over a common message with a
					// plain pubkey sum, lib/dids/bls.go BlsCircuit.Verify, so an
					// unverified key is a forgery primitive once it lands in the election
					// keyset built from witness records via witness.ConsensusKey()). An
					// announce with NO consensus BLS key is still accepted — it carries
					// no forgeable key, the witness simply cannot sign.
					//
					// Consensus-safe: the check is a pure, deterministic function of the
					// announce payload (every node reaches the identical verdict), and
					// election RESULT ingestion (system_txs.go TxElectionResult.ExecuteTx)
					// verifies against the prior on-chain election's keys and the on-chain
					// DA payload — never the witness DB — so a divergent witness record
					// cannot split state ingestion; the only residual effect is on what a
					// node would propose/sign.
					//
					// PoP is only enforced once the chain-active consensus version
					// reaches 0.2.0. Before that line, witnesses were not required to
					// include PoPs — retroactively rejecting pre-0.2.0 announces during
					// reindex would drop valid historical witnesses from the set.
					if consensusversion.Version0_2_0Active(se.ActiveConsensusVersion(blockInfo.BlockHeight)) {
						if witnessAnnounceHasRogueBlsKey(rawJson, acct) {
							se.warnSync(
								blockInfo.BlockHeight,
								"witness announce REJECTED: consensus BLS key failed proof-of-possession (rogue-key guard)",
								"account",
								acct,
								"txId",
								tx.TransactionID,
							)
							se.profiler.Record(PhaseTxParseAccountUpdate, time.Since(accountUpdateStart))
							se.profiler.Record(PhaseTxParse, time.Since(parseStart))
							continue
						}
					}
					// B1 (0.12.0): an announced peer_id must come with proof that the
					// announcer holds its libp2p key, or any account could claim a
					// member's peer id and make TSS attribute the member's messages to
					// itself. Pure function of the announce payload, like the BLS guard
					// above, and gated so a reindex below the line stores what it did.
					peerIdPoPOk, peerIdErr := witnessAnnouncePeerIdProof(se.ActiveConsensusVersion(blockInfo.BlockHeight), rawJson, acct)
					if peerIdErr != nil {
						se.warnSync(
							blockInfo.BlockHeight,
							"witness announce REJECTED: peer_id proof of possession failed (B1)",
							"account", acct, "peerId", rawJson.VscNode.PeerId, "err", peerIdErr, "txId", tx.TransactionID,
						)
						se.profiler.Record(PhaseTxParseAccountUpdate, time.Since(accountUpdateStart))
						se.profiler.Record(PhaseTxParse, time.Since(parseStart))
						continue
					}
					inputData := witnesses.SetWitnessUpdateType{
						Account:     acct,
						Height:      blockInfo.BlockHeight,
						TxId:        tx.TransactionID,
						BlockId:     blockInfo.BlockId,
						Metadata:    rawJson,
						PeerIdPoPOk: peerIdPoPOk,
					}
					// Delegation-mode downgrade timelock (consensus 0.5.0+): resolve
					// the effective mode + maturity for this announcement from the
					// prior row and the election at this height, so an adverse
					// (leaving-Share) change is deferred a full unbond window. Returns
					// zero-values below 0.5.0, keeping historical rows byte-identical.
					inputData.DelegationModeEffective, inputData.DelegationModeMaturityEpoch =
						se.computeDelegationTimelock(acct, blockInfo.BlockHeight, rawJson.VscNode.DelegationMode)
					// WITNESS-UPSERT-ERR-1 (H40, row 68): the error was
					// swallowed, so a failed write left this node's witness
					// table (peer ids, gateway keys, delegation mode, the
					// inputs of schedules / elections / TSS readiness) behind
					// its peers'. Fail-stop it like every consensus write.
					blockingRetry("witnessDb.SetWitnessUpdate("+inputData.Account+")", func() error {
						err := se.witnessDb.SetWitnessUpdate(inputData)
						if errors.Is(err, witnesses.ErrNoConsensusKey) || isDeterministicReadMiss(err) {
							// Same on every node for the same op: not stored
							// anywhere, as before. Never retried (a retry on a
							// user's malformed announcement would halt the chain).
							log.Warn("witness announcement not stored", "account", inputData.Account, "err", err)
							return nil
						}
						return err
					})
				}
			}
			se.profiler.Record(PhaseTxParseAccountUpdate, time.Since(accountUpdateStart))
			se.depositTransfersBehindOp0(tx, block, blockInfo, false)
			se.profiler.Record(PhaseTxParse, time.Since(parseStart))
			continue
		}

		if singleOp.Type == "custom_json" {
			opVal := singleOp.Value
			// review2 MED #86/#88 (sweep): comma-ok the untrusted L1
			// id/json instead of a bare assertion that crashed block
			// processing on a malformed system op.
			cjId, cjIdOk := opVal["id"].(string)
			cjJson, cjJsonOk := opVal["json"].(string)
			cj := CustomJson{
				Id:                   cjId,
				RequiredAuths:        common.ArrayToStringArray(opVal["required_auths"]),
				RequiredPostingAuths: common.ArrayToStringArray(opVal["required_posting_auths"]),
				Json:                 []byte(cjJson),
			}

			// Only process system transactions when active auth is present.
			// User operations with posting-only auth are handled below.
			if cjIdOk && cjJsonOk && len(cj.RequiredAuths) > 0 {
				txSelf := TxSelf{
					BlockHeight:          blockInfo.BlockHeight,
					BlockId:              blockInfo.BlockId,
					Timestamp:            blockInfo.Timestamp,
					Index:                blkIdx,
					OpIndex:              0,
					TxId:                 tx.TransactionID,
					RequiredAuths:        cj.RequiredAuths,
					RequiredPostingAuths: cj.RequiredPostingAuths,
				}
				if se.chainProcessingSuspended() && !isRecoveryAllowlistedCustomJSON(cj.Id) {
					se.profiler.Record(PhaseTxParse, time.Since(parseStart))
					continue
				}
				//Start parsing block
				if cj.Id == "vsc.produce_block" {
					produceBlockStart := time.Now()
					//Process block production
					schedule := se.getScheduleForSlot(slotInfo.StartHeight)

					var scheduleSlot WitnessSlot

					for _, slot := range schedule {
						if slot.SlotHeight == slotInfo.StartHeight {
							scheduleSlot = slot
							break
						}
					}

					if cj.RequiredAuths[0] == scheduleSlot.Account {
						parsedBlock := TxProposeBlock{
							Self: txSelf,
							SignedBlock: SignedBlockHeader{
								UnsignedBlockHeader: UnsignedBlockHeader{},
								Signature:           dids.SerializedCircuit{},
							},
						}
						trustedSelf := cloneTxSelf(txSelf) // SELF-INJECTION-1: pristine snapshot before decode
						json.Unmarshal(cj.Json, &parsedBlock)
						if se.trustedSelfActive(txSelf.BlockHeight) {
							parsedBlock.Self = trustedSelf
						} // SELF-INJECTION-1
						// First-seen-wins: whichever block ref this replaying node
						// observes first for (slot, account) becomes the reference;
						// any later op from the same account with a different block
						// CID at the same slot proves equivocation. Either way the
						// account signed two distinct refs — choice of reference is
						// irrelevant to correctness. recordFirstSeenProposal seeds on
						// first sight and returns the prior ref so we can detect the
						// conflict. The identical key + first-seen seeding is replayed
						// at startup by rehydrateDoubleSignMap, so a warm restart that
						// lands mid-slot cannot lose the first ref (see its doc).
						slotKey := slotProposerKey(slotInfo.StartHeight, cj.RequiredAuths[0])
						prevBlockRef, exists := se.recordFirstSeenProposal(
							slotInfo.StartHeight,
							cj.RequiredAuths[0],
							parsedBlock.SignedBlock.Block,
						)
						doubleSign := false
						if exists && prevBlockRef != parsedBlock.SignedBlock.Block {
							doubleSign = true
							slashRes := se.slashForEvidenceIfPolicyAllows(
								cj.RequiredAuths[0],
								safetyslash.EvidenceVSCDoubleBlockSign,
								"double-block|"+slotKey+"|"+prevBlockRef+"|"+parsedBlock.SignedBlock.Block,
								tx.TransactionID,
								block.BlockNumber,
								slotKey,
							)
							if slashRes.Ok {
								log.Warn(
									"principal slash applied for double block proposal",
									"account",
									cj.RequiredAuths[0],
									"slot_height",
									slotInfo.StartHeight,
									"tx_id",
									tx.TransactionID,
								)
							}
						}

						outcome := parsedBlock.ValidateDetailed(se)

						switch outcome.Kind {
						case BlockSkip:
							// Transient validation failure (e.g. missing election).
							// Do NOT slash — the producer signed a block we cannot
							// even attempt to verify. A replay with a healthy view
							// will reach a deterministic decision.
							log.Warn("block validation skipped (no slash)",
								"account", cj.RequiredAuths[0], "tx_id", tx.TransactionID,
								"slot_height", slotInfo.StartHeight, "reason", outcome.Reason)
						case BlockStale:
							// Deterministically late: the op confirmed past the
							// producer's slot window. Every node computes this
							// identically from Br[1]/SlotLength/BlockHeight, but a
							// correct-but-slow producer can hit it under network
							// conditions outside its control, so it is a liveness
							// fault, not a safety fault. Reject (not applied)
							// without slashing.
							log.Warn("stale block proposal rejected (no slash)",
								"account", cj.RequiredAuths[0], "tx_id", tx.TransactionID,
								"slot_height", slotInfo.StartHeight, "reason", outcome.Reason)
						case BlockValid:
							se.slotStatus.Done = true
							se.slotStatus.Producer = cj.RequiredAuths[0]
							parsedBlock.ExecuteTx(se)
						case BlockInvalid:
							// Proven-invalid (deterministic). Correlate with any
							// double-sign that already fired in this same incident
							// so we don't stack two independent 10% slashes against
							// CorrelatedSlashCapBps without acknowledging it.
							// Reason logged symmetrically with the Skip/Stale cases
							// above so the deterministic rejection is observable
							// (e.g. "malformed BLS signature") instead of silent.
							log.Warn("invalid block proposal rejected",
								"account", cj.RequiredAuths[0], "tx_id", tx.TransactionID,
								"slot_height", slotInfo.StartHeight, "reason", outcome.Reason)
							_ = doubleSign
							slashRes := se.slashForEvidenceIfPolicyAllows(
								cj.RequiredAuths[0],
								safetyslash.EvidenceVSCInvalidBlockProposal,
								"invalid-block|"+tx.TransactionID,
								tx.TransactionID,
								block.BlockNumber,
								slotKey,
							)
							if slashRes.Ok {
								log.Warn(
									"principal slash applied for invalid block proposal",
									"account",
									cj.RequiredAuths[0],
									"tx_id",
									tx.TransactionID,
									"slot_height",
									slotInfo.StartHeight,
								)
							}
						}
					}
					se.profiler.Record(PhaseTxParseProduceBlock, time.Since(produceBlockStart))
					se.profiler.Record(PhaseTxParse, time.Since(parseStart))
					continue
				}
				//# End parsing block

				//# Start parsing system transactions
				if cj.Id == "vsc.create_contract" {
					createContractStart := time.Now()
					for idx, auth := range txSelf.RequiredAuths {
						txSelf.RequiredAuths[idx] = "hive:" + auth
					}

					for idx, auth := range txSelf.RequiredPostingAuths {
						txSelf.RequiredPostingAuths[idx] = "hive:" + auth
					}

					parsedTx := TxCreateContract{
						Self: txSelf,
					}
					trustedSelf := cloneTxSelf(txSelf) // SELF-INJECTION-1: pristine snapshot before decode
					json.Unmarshal(cj.Json, &parsedTx)
					if se.trustedSelfActive(txSelf.BlockHeight) {
						parsedTx.Self = trustedSelf
					} // SELF-INJECTION-1

					if !se.sconf.OnMainnet() || txSelf.BlockHeight >= params.CONTRACT_DEPLOYMENT_FEE_START_HEIGHT {
						hasFee, feeAmt, feePayer := hasFeePaymentOp(
							tx.Operations,
							params.CONTRACT_DEPLOYMENT_FEE,
							"hbd",
						)
						if !hasFee {
							se.depositTransfersBehindOp0(tx, block, blockInfo, false)
							se.profiler.Record(PhaseTxParseCreateContract, time.Since(createContractStart))
							se.profiler.Record(PhaseTxParse, time.Since(parseStart))
							continue
						}

						var txResult TxResult
						runSystemOpSafely(cj.Id, txSelf, func() {
							txResult = parsedTx.ExecuteTx(se)
						})

						if txResult.Success {
							se.LedgerSystem.Deposit(ledgerSystem.Deposit{
								Id:          MakeTxId(tx.TransactionID, 1),
								Asset:       "hbd",
								Amount:      feeAmt,
								Account:     se.sconf.GatewayWallet(),
								From:        "hive:" + feePayer,
								Memo:        se.contractFeeMemo(blockInfo.BlockHeight),
								BlockHeight: blockInfo.BlockHeight,
								BIdx:        int64(tx.Index),
								OpIdx:       int64(1),
							})
						} else {
							se.LedgerSystem.Deposit(ledgerSystem.Deposit{
								Id:          MakeTxId(tx.TransactionID, 1),
								Asset:       "hbd",
								Amount:      feeAmt,
								Account:     "hive:" + feePayer,
								From:        "hive:" + feePayer,
								Memo:        "to=" + feePayer,
								BlockHeight: blockInfo.BlockHeight,
								BIdx:        int64(tx.Index),
								OpIdx:       int64(1),
							})
						}
						// H17: the fee op (op 1) is booked above; any other
						// gateway transfer of this tx is an ordinary deposit.
						se.depositTransfersBehindOp0(tx, block, blockInfo, true)

					} else {
						runSystemOpSafely(cj.Id, txSelf, func() {
							parsedTx.ExecuteTx(se)
						})
						se.depositTransfersBehindOp0(tx, block, blockInfo, false)
					}
					se.profiler.Record(PhaseTxParseCreateContract, time.Since(createContractStart))
					se.profiler.Record(PhaseTxParse, time.Since(parseStart))
					continue
				} else if cj.Id == "vsc.update_contract" {
					updateContractStart := time.Now()
					if !se.sconf.OnMainnet() || txSelf.BlockHeight >= params.CONTRACT_UPDATE_HEIGHT {
						for idx, auth := range txSelf.RequiredAuths {
							txSelf.RequiredAuths[idx] = "hive:" + auth
						}

						for idx, auth := range txSelf.RequiredPostingAuths {
							txSelf.RequiredPostingAuths[idx] = "hive:" + auth
						}

						parsedTx := TxUpdateContract{
							Self: txSelf,
						}
						trustedSelf := cloneTxSelf(txSelf) // SELF-INJECTION-1: pristine snapshot before decode
						json.Unmarshal(cj.Json, &parsedTx)
						if se.trustedSelfActive(txSelf.BlockHeight) {
							parsedTx.Self = trustedSelf
						} // SELF-INJECTION-1

						hasFee, feeAmt, feePayer := hasFeePaymentOp(tx.Operations, params.CONTRACT_DEPLOYMENT_FEE, "hbd")
						var txResult UpdateContractResult
						runSystemOpSafely(cj.Id, txSelf, func() {
							txResult = parsedTx.ExecuteTx(se, hasFee)
						})
						if !txResult.Success {
							// A rejected contract update was silent, which made
							// a refused update indistinguishable from one that
							// was never seen -- both for an operator and for a
							// test. Says WHY, which for the SC-08 guards is the
							// only evidence that the malformed op reached the
							// handler at all rather than being filtered earlier.
							log.Warn("vsc.update_contract rejected",
								"txId", tx.TransactionID,
								"contractId", parsedTx.Id,
								"hasFee", hasFee,
								"reason", txResult.Err)
						}

						if hasFee {
							if txResult.Success && txResult.CodeUpdated {
								se.LedgerSystem.Deposit(ledgerSystem.Deposit{
									Id:          MakeTxId(tx.TransactionID, 1),
									Asset:       "hbd",
									Amount:      feeAmt,
									Account:     se.sconf.GatewayWallet(),
									From:        "hive:" + feePayer,
									Memo:        se.contractFeeMemo(blockInfo.BlockHeight),
									BlockHeight: blockInfo.BlockHeight,
									BIdx:        int64(tx.Index),
									OpIdx:       int64(1),
								})
							} else {
								se.LedgerSystem.Deposit(ledgerSystem.Deposit{
									Id:          MakeTxId(tx.TransactionID, 1),
									Asset:       "hbd",
									Amount:      feeAmt,
									Account:     "hive:" + feePayer,
									From:        "hive:" + feePayer,
									Memo:        "to=" + feePayer,
									BlockHeight: blockInfo.BlockHeight,
									BIdx:        int64(tx.Index),
									OpIdx:       int64(1),
								})
							}
						}
						// H17: an accepted fee (op 1) is booked above; an
						// underpaid / HIVE fee and any other gateway transfer
						// of this tx are ordinary deposits.
						se.depositTransfersBehindOp0(tx, block, blockInfo, hasFee)
					}
					se.profiler.Record(PhaseTxParseUpdateContract, time.Since(updateContractStart))
					se.profiler.Record(PhaseTxParse, time.Since(parseStart))
					continue
				} else if cj.Id == "vsc.cancel_contract_update" {
					cancelContractUpdateStart := time.Now()
					// Cancel a contract update still inside its timelock window.
					// Gated like the timelock itself: a no-op before rollout (no
					// pending updates exist), and historical replay sees no such
					// op, so reindex stays byte-identical. No fee.
					if !se.sconf.OnMainnet() || consensusversion.ContractUpdateTimelockActive(se.ActiveConsensusVersion(txSelf.BlockHeight)) {
						for idx, auth := range txSelf.RequiredAuths {
							txSelf.RequiredAuths[idx] = "hive:" + auth
						}

						for idx, auth := range txSelf.RequiredPostingAuths {
							txSelf.RequiredPostingAuths[idx] = "hive:" + auth
						}

						parsedTx := TxCancelContractUpdate{
							Self: txSelf,
						}
						trustedSelf := cloneTxSelf(txSelf) // SELF-INJECTION-1: pristine snapshot before decode
						json.Unmarshal(cj.Json, &parsedTx)
						if se.trustedSelfActive(txSelf.BlockHeight) {
							parsedTx.Self = trustedSelf
						} // SELF-INJECTION-1
						runSystemOpSafely(cj.Id, txSelf, func() {
							parsedTx.ExecuteTx(se)
						})
					}
					se.profiler.Record(PhaseTxParseCancelContractUpdate, time.Since(cancelContractUpdateStart))
					se.profiler.Record(PhaseTxParse, time.Since(parseStart))
					continue
				} else if cj.Id == "vsc.election_result" {
					electionResultStart := time.Now()
					parsedTx := &TxElectionResult{
						Self: txSelf,
					}
					// Pass parsedTx (a *TxElectionResult), not &parsedTx
					// (**TxElectionResult). With the double pointer, a JSON
					// payload of `null` would set the inner pointer to nil
					// and the subsequent ExecuteTx call would panic with a
					// nil receiver.
					trustedSelf := cloneTxSelf(txSelf) // SELF-INJECTION-1: pristine snapshot before decode
					json.Unmarshal(cj.Json, parsedTx)
					if se.trustedSelfActive(txSelf.BlockHeight) {
						parsedTx.Self = trustedSelf
					} // SELF-INJECTION-1
					runSystemOpSafely(cj.Id, txSelf, func() {
						parsedTx.ExecuteTx(se)
					})
					se.profiler.Record(PhaseTxParseElectionResult, time.Since(electionResultStart))
					se.profiler.Record(PhaseTxParse, time.Since(parseStart))
					continue
				} else if cj.Id == "vsc.propose_consensus_version" {
					proposeConsensusVersionStart := time.Now()
					parsedTx := &TxProposeConsensusVersion{Self: txSelf}
					trustedSelf := cloneTxSelf(txSelf) // SELF-INJECTION-1: pristine snapshot before decode
					json.Unmarshal(cj.Json, parsedTx)
					if se.trustedSelfActive(txSelf.BlockHeight) {
						parsedTx.Self = trustedSelf
					} // SELF-INJECTION-1
					runSystemOpSafely(cj.Id, txSelf, func() {
						parsedTx.ExecuteTx(se)
					})
					se.profiler.Record(PhaseTxParseProposeConsensusVersion, time.Since(proposeConsensusVersionStart))
					se.profiler.Record(PhaseTxParse, time.Since(parseStart))
					continue
				} else if cj.Id == "vsc.recovery_suspend" {
					recoverySuspendStart := time.Now()
					parsedTx := &TxRecoverySuspend{Self: txSelf}
					trustedSelf := cloneTxSelf(txSelf) // SELF-INJECTION-1: pristine snapshot before decode
					json.Unmarshal(cj.Json, parsedTx)
					if se.trustedSelfActive(txSelf.BlockHeight) {
						parsedTx.Self = trustedSelf
					} // SELF-INJECTION-1
					runSystemOpSafely(cj.Id, txSelf, func() {
						parsedTx.ExecuteTx(se)
					})
					se.profiler.Record(PhaseTxParseRecoverySuspend, time.Since(recoverySuspendStart))
					se.profiler.Record(PhaseTxParse, time.Since(parseStart))
					continue
				} else if cj.Id == "vsc.recovery_require_version" {
					recoveryRequireVersionStart := time.Now()
					parsedTx := &TxRecoveryRequireVersion{Self: txSelf}
					trustedSelf := cloneTxSelf(txSelf) // SELF-INJECTION-1: pristine snapshot before decode
					json.Unmarshal(cj.Json, parsedTx)
					if se.trustedSelfActive(txSelf.BlockHeight) {
						parsedTx.Self = trustedSelf
					} // SELF-INJECTION-1
					runSystemOpSafely(cj.Id, txSelf, func() {
						parsedTx.ExecuteTx(se)
					})
					se.profiler.Record(PhaseTxParseRecoveryRequireVersion, time.Since(recoveryRequireVersionStart))
					se.profiler.Record(PhaseTxParse, time.Since(parseStart))
					continue
				}
			} //# End parsing system transactions
		}

		opList := make([]VSCTransaction, 0)

		for opIndex, op := range tx.Operations {

			fromStr, _ := op.Value["from"].(string)
			toStr, _ := op.Value["to"].(string)
			if isUnsupportedGatewaySavingsDeposit(op.Type, fromStr, toStr) {
				// ignore deposit to savings, perhaps could support deposit and stake here in the future and issue sHBD
				continue
			}

			//# Start parsing gateway transfer operations
			if dep, ok := se.parseGatewayDeposit(tx, opIndex, op, blockInfo); ok {
				opList = append(opList, dep)
			}
			//# End parsing gateway transfer operations

			//# Start parsing onchain user operations
			if op.Type == "custom_json" {
				opVal := op.Value
				// review2 MED #86/#88 (sweep): untrusted L1 user op —
				// comma-ok id/json and skip just this op instead of a
				// bare assertion that crashed the whole block.
				uId, uIdOk := opVal["id"].(string)
				uJson, uJsonOk := opVal["json"].(string)
				if !uIdOk || !uJsonOk {
					log.Warn("skipping malformed user custom_json op", "tx", tx.TransactionID, "op", opIndex)
					continue
				}
				cj := CustomJson{
					Id:                   uId,
					RequiredAuths:        common.ArrayToStringArray(opVal["required_auths"]),
					RequiredPostingAuths: common.ArrayToStringArray(opVal["required_posting_auths"]),
					Json:                 []byte(uJson),
				}

				for idx, auth := range cj.RequiredAuths {
					cj.RequiredAuths[idx] = "hive:" + auth
				}

				for idx, auth := range cj.RequiredPostingAuths {
					cj.RequiredPostingAuths[idx] = "hive:" + auth
				}

				txSelf := TxSelf{
					TxId:                 tx.TransactionID,
					BlockHeight:          blockInfo.BlockHeight,
					BlockId:              blockInfo.BlockId,
					Timestamp:            blockInfo.Timestamp,
					Index:                tx.Index,
					OpIndex:              opIndex,
					RequiredAuths:        cj.RequiredAuths,
					RequiredPostingAuths: cj.RequiredPostingAuths,
				}

				var vscTx VSCTransaction
				if cj.Id == "vsc.withdraw" {
					parsedTx := TxVSCWithdraw{
						Self: txSelf,
					}
					trustedSelf := cloneTxSelf(txSelf) // SELF-INJECTION-1: pristine snapshot before decode
					json.Unmarshal(cj.Json, &parsedTx)
					if se.trustedSelfActive(txSelf.BlockHeight) {
						parsedTx.Self = trustedSelf
					} // SELF-INJECTION-1

					// log.Debug("parsedTx vsc.withdraw", parsedTx)

					vscTx = &parsedTx
				} else if cj.Id == "vsc.call" {
					parsedTx := TxVscCallContract{
						Self: txSelf,
					}
					trustedSelf := cloneTxSelf(txSelf) // SELF-INJECTION-1: pristine snapshot before decode
					json.Unmarshal(cj.Json, &parsedTx)
					if se.trustedSelfActive(txSelf.BlockHeight) {
						parsedTx.Self = trustedSelf
					} // SELF-INJECTION-1

					vscTx = parsedTx
				} else if cj.Id == "vsc.transfer" {
					parsedTx := TxVSCTransfer{
						Self: txSelf,
					}
					trustedSelf := cloneTxSelf(txSelf) // SELF-INJECTION-1: pristine snapshot before decode
					json.Unmarshal(cj.Json, &parsedTx)
					if se.trustedSelfActive(txSelf.BlockHeight) {
						parsedTx.Self = trustedSelf
					} // SELF-INJECTION-1

					vscTx = &parsedTx
				} else if cj.Id == "vsc.stake_hbd" {
					//Fill this in
					parsedTx := TxStakeHbd{
						Self: txSelf,
					}
					trustedSelf := cloneTxSelf(txSelf) // SELF-INJECTION-1: pristine snapshot before decode
					json.Unmarshal(cj.Json, &parsedTx)
					if se.trustedSelfActive(txSelf.BlockHeight) {
						parsedTx.Self = trustedSelf
					} // SELF-INJECTION-1

					vscTx = &parsedTx
				} else if cj.Id == "vsc.unstake_hbd" {
					// log.Debug("vsc.unstake_hbd", cj.Json)
					parsedTx := TxUnstakeHbd{
						Self: txSelf,
					}
					trustedSelf := cloneTxSelf(txSelf) // SELF-INJECTION-1: pristine snapshot before decode
					json.Unmarshal(cj.Json, &parsedTx)
					if se.trustedSelfActive(txSelf.BlockHeight) {
						parsedTx.Self = trustedSelf
					} // SELF-INJECTION-1

					vscTx = &parsedTx
				} else if cj.Id == "vsc.consensus_stake" {
					parsedTx := TxConsensusStake{
						Self: txSelf,
					}

					trustedSelf := cloneTxSelf(txSelf) // SELF-INJECTION-1: pristine snapshot before decode
					json.Unmarshal(cj.Json, &parsedTx)
					if se.trustedSelfActive(txSelf.BlockHeight) {
						parsedTx.Self = trustedSelf
					} // SELF-INJECTION-1

					vscTx = &parsedTx
				} else if cj.Id == "vsc.consensus_unstake" {
					parsedTx := TxConsensusUnstake{
						Self: txSelf,
					}

					trustedSelf := cloneTxSelf(txSelf) // SELF-INJECTION-1: pristine snapshot before decode
					json.Unmarshal(cj.Json, &parsedTx)
					if se.trustedSelfActive(txSelf.BlockHeight) {
						parsedTx.Self = trustedSelf
					} // SELF-INJECTION-1

					vscTx = &parsedTx
				} else if cj.Id == "vsc.tss_sign" {
					if (se.sconf.OnTestnet() || se.sconf.OnDevnet()) && !se.sconf.ConsensusParams().TssIndexed(txSelf.BlockHeight) {
						continue
					}

					signedData := struct {
						Packet []struct {
							KeyId string `json:"key_id"`
							Msg   string `json:"msg"`
							Sig   string `json:"sig"`
						} `json:"packet"`
					}{}

					err := json.Unmarshal(cj.Json, &signedData)

					keyCache := make(map[string]*tss_db.TssKey)
					if err == nil {
						for _, sigPack := range signedData.Packet {
							if keyCache[sigPack.KeyId] == nil {
								tssKey, found := se.findKeyBlocking(sigPack.KeyId)
								if !found {
									log.Debug("failed to find key", "keyId", sigPack.KeyId)
									continue
								}
								if tssKey.Status != tss_db.TssKeyActive {
									log.Debug(
										"signing attempted for non-active key, skipping",
										"keyId",
										tssKey.Id,
										"status",
										tssKey.Status,
									)
									continue
								}
								keyCache[sigPack.KeyId] = &tssKey
							}
							if keyCache[sigPack.KeyId] != nil {
								tssSignStart := time.Now()
								publicKey, err := hex.DecodeString(keyCache[sigPack.KeyId].PublicKey)
								sigBytes, err1 := hex.DecodeString(sigPack.Sig)
								msgBytes, _ := hex.DecodeString(sigPack.Msg)
								if err == nil && err1 == nil {
									if keyCache[sigPack.KeyId].Algo == tss_db.EcdsaType {
										pubKey, err := btcec.ParsePubKey(publicKey)
										if err != nil {
											log.Warn("invalid TSS public key, skipping", "keyId", sigPack.KeyId, "err", err)
											se.profiler.Record(PhaseTxParseTssSign, time.Since(tssSignStart))
											continue
										}

										signature, err := btcecdsa.ParseDERSignature(sigBytes)
										if err != nil {
											log.Warn("invalid TSS DER signature, skipping", "keyId", sigPack.KeyId, "err", err)
											se.profiler.Record(PhaseTxParseTssSign, time.Since(tssSignStart))
											continue
										}

										sigS := signature.S()
										if sigS.IsOverHalfOrder() {
											log.Warn("TSS signature has high-S (BIP-62 non-canonical), rejecting", "keyId", sigPack.KeyId)
											se.profiler.Record(PhaseTxParseTssSign, time.Since(tssSignStart))
											continue
										}

										verified := signature.Verify(msgBytes, pubKey)

										if verified {
											// The checked signature is stored in its plain form, the one Bitcoin takes.
											// repeated until it is stored, as the other writes here
											blockingRetry("tssRequests.UpdateRequest(signature)", func() error {
												return se.tssRequests.UpdateRequest(tss_db.TssRequest{
													KeyId:  sigPack.KeyId,
													Msg:    sigPack.Msg,
													Sig:    hex.EncodeToString(signature.Serialize()),
													Status: tss_db.SignComplete,
												})
											})
											se.tssLogSync(txSelf.BlockHeight, "indexing TSS signature", "keyId", sigPack.KeyId, "algo", "ecdsa")
											// BRK-2: if this verified sig is over the canonical
											// check-message M for this key, mark it signature-verified
											// (the contract's attestPrimaryKey gate). Domain-separated
											// M can never equal a real BTC sighash, so a genuine
											// withdrawal/migration sig never trips this.
											se.maybeMarkVaultCheckSig(sigPack.KeyId, *keyCache[sigPack.KeyId], msgBytes, txSelf.BlockHeight)
										}
									} else if keyCache[sigPack.KeyId].Algo == tss_db.EddsaType {
										pk := ed25519.PublicKey(publicKey)

										edVerify := ed25519.Verify(pk, msgBytes, sigBytes)

										if edVerify {
											// repeated until it is stored, as the other writes here
											blockingRetry("tssRequests.UpdateRequest(signature)", func() error {
												return se.tssRequests.UpdateRequest(tss_db.TssRequest{
													KeyId:  sigPack.KeyId,
													Msg:    sigPack.Msg,
													Sig:    sigPack.Sig,
													Status: tss_db.SignComplete,
												})
											})
											se.tssLogSync(txSelf.BlockHeight, "indexing TSS signature", "keyId", sigPack.KeyId, "algo", "eddsa")
										}
									}
								}
								se.profiler.Record(PhaseTxParseTssSign, time.Since(tssSignStart))
							}
						}
					}
				} else if cj.Id == "vsc.tss_commitment" {

					var commitments []tss_helpers.SignedCommitment

					// Try new array format first, fall back to legacy map format
					if err := json.Unmarshal(cj.Json, &commitments); err != nil {
						commitmentMap := make(map[string]tss_helpers.SignedCommitment)
						if err := json.Unmarshal(cj.Json, &commitmentMap); err != nil {
							tssLog.Debug("vsc.tss_commitment parse error", "txId", tx.TransactionID, "err", err)
							continue
						}
						// In key order, not Go map order: map order is random per
						// node, and two commitments for one key (e.g. two keygens
						// that both finished before either landed) activate
						// whichever is read first.
						keys := make([]string, 0, len(commitmentMap))
						for k := range commitmentMap {
							keys = append(keys, k)
						}
						slices.Sort(keys)
						for _, k := range keys {
							commitments = append(commitments, commitmentMap[k])
						}
					}

					// M-1: bound the bundle before iterating it.
					//
					// Everything below runs PER ELEMENT and none of it is cheap: a
					// staleness check, a database lookup, a CID hash, a BLS circuit
					// deserialisation and a pairing verification. The array came
					// straight off an unauthenticated custom_json payload with no
					// length check at all, so a single transaction carrying a few
					// hundred thousand entries made every node on the network do that
					// work — a denial of service against the whole fleet from one
					// cheap transaction.
					//
					// Rejected wholesale rather than truncated: a legitimate bundle
					// carries at most one commitment per committee member per ceremony,
					// which is orders of magnitude below this cap, so an oversized one
					// is not a large honest bundle to be salvaged. Truncating would
					// also make WHICH commitments survive depend on payload ordering.
					//
					// Version-gated because dropping a transaction's commitments
					// changes indexed state: flipping this ungated would make a reindex
					// of any historical oversized bundle diverge.
					if len(commitments) > params.MAX_TSS_COMMITMENTS_PER_TX &&
						consensusversion.TssCommitmentBundleCapActive(se.ActiveConsensusVersion(block.BlockNumber)) {
						tssLog.Warn("vsc.tss_commitment bundle rejected: too many entries",
							"txId", tx.TransactionID, "count", len(commitments),
							"max", params.MAX_TSS_COMMITMENTS_PER_TX)
						continue
					}

					se.tssLogSync(block.BlockNumber, "processing vsc.tss_commitment", "txId", tx.TransactionID, "blockHeight", block.BlockNumber, "count", len(commitments))

					for _, commitment := range commitments {
						se.tssLogSync(block.BlockNumber, "commitment entry", "sessionId", commitment.SessionId, "keyId", commitment.KeyId, "type", commitment.Type, "epoch", commitment.Epoch, "blockHeight", commitment.BlockHeight)

						members := make([]dids.BlsDID, 0)

						// Use the election active at the commitment's block height,
						// not the commitment's epoch. The leader collects BLS signatures
						// from GetElectionByHeight(bh) where bh = commitment.BlockHeight.
						// Using GetElection(commitment.Epoch) returns a different election
						// when the epoch has advanced, causing BLS verification to fail
						// because the member lists (and BLS keys) differ.
						if commitment.BlockHeight+params.TSS_COMMITMENT_MAX_STALENESS <= block.BlockNumber {
							tssLog.Warn("stale commitment rejected", "keyId", commitment.KeyId, "commitmentHeight", commitment.BlockHeight, "blockNumber", block.BlockNumber)
							continue
						}

						electionData, elOk := se.electionByHeightOrBlock(commitment.BlockHeight, "tss_commitment")

						if !elOk || electionData.Members == nil {
							tssLog.Debug("election lookup failed", "keyId", commitment.KeyId, "epoch", commitment.Epoch, "blockHeight", commitment.BlockHeight)
							continue
						}
						if consensusversion.CommitteePosterActive(se.ActiveConsensusVersion(block.BlockNumber)) && !postedByMember(cj.RequiredAuths, electionData.Members) {
							tssLog.Warn("commitment ignored: not posted by a member of its committee", "keyId", commitment.KeyId, "auths", cj.RequiredAuths)
							continue
						}
						// Vote keys apply once the committee in office lists them.
						if len(electionData.VoteKeys()) == 0 {
							if office, err := se.electionAtHeightOrBlock(block.BlockNumber, "tss_commitment"); err == nil && len(office.VoteKeys()) > 0 {
								tssLog.Warn("commitment ignored: committee without vote keys", "keyId", commitment.KeyId, "blockHeight", commitment.BlockHeight)
								continue
							}
						}
						for _, mbr := range electionData.Members {
							members = append(members, dids.BlsDID(mbr.Key))
						}

						baseComment := tss_helpers.BaseCommitment{
							Type:       commitment.Type,
							SessionId:  commitment.SessionId,
							KeyId:      commitment.KeyId,
							Commitment: commitment.Commitment,
							PublicKey:  commitment.PublicKey,
							// Metadata:    commitment.Metadata,
							BlockHeight: commitment.BlockHeight,
							Epoch:       commitment.Epoch,
						}

						// Run like the other system ops.
						var data []byte
						runSystemOpSafely(cj.Id, txSelf, func() { data, _ = common.EncodeDagCbor(baseComment) })
						if data == nil {
							continue
						}

						commitmentCid, err := common.HashBytes(data, multicodec.DagCbor)
						if err != nil {
							tssLog.Debug("CID hash error", "keyId", commitment.KeyId, "err", err)
							continue
						}

						// The BLS aggregate verify is the dominant cost of indexing a
						// tss_commitment op; time it (and the deserialize + quorum
						// check that accompany it) as the tssCommitment phase.
						tssCommitmentStart := time.Now()
						circuit, derr := dids.DeserializeBlsCircuit(dids.SerializedCircuit{
							Signature: commitment.Signature,
							BitVector: commitment.BitSet,
						}, members, commitmentCid, electionData.VoteKeys())
						if derr != nil || circuit == nil {
							tssLog.Debug("BLS deserialize failed", "keyId", commitment.KeyId, "sessionId", commitment.SessionId, "err", derr)
							se.profiler.Record(PhaseTxParseTssCommitment, time.Since(tssCommitmentStart))
							continue
						}

						verified, includedDIDs, _ := circuit.Verify()
						tssIndexHeight := se.SystemConfig().ConsensusParams().TssIndexHeight

						if !verified {
							tssLog.Debug("BLS verification failed", "keyId", commitment.KeyId, "sessionId", commitment.SessionId, "type", commitment.Type, "epoch", commitment.Epoch, "cid", commitmentCid)
							se.profiler.Record(PhaseTxParseTssCommitment, time.Since(tssCommitmentStart))
							continue
						}
						// review2 CRITICAL #6: a valid aggregate is not enough —
						// it must carry >= 2/3 of the election weight, the same
						// rule the leader enforces in waitForSigs. Without this,
						// a sub-quorum commitment (e.g. 3/6) was accepted and
						// could activate a TSS key.
						if !BlsQuorumMet(includedDIDs, electionData.Members, electionData.Weights,
							consensusversion.BlsWeightDedupActive(se.ActiveConsensusVersion(block.BlockNumber))) {
							tssLog.Warn("BLS sub-quorum commitment rejected", "keyId", commitment.KeyId, "sessionId", commitment.SessionId, "type", commitment.Type, "epoch", commitment.Epoch, "blockHeight", commitment.BlockHeight, "signers", len(includedDIDs), "members", len(electionData.Members))
							se.profiler.Record(PhaseTxParseTssCommitment, time.Since(tssCommitmentStart))
							continue
						}
						se.profiler.Record(PhaseTxParseTssCommitment, time.Since(tssCommitmentStart))
						if block.BlockNumber <= tssIndexHeight {
							se.tssLogSync(block.BlockNumber, "skipped (before TssIndexHeight)", "keyId", commitment.KeyId, "blockHeight", block.BlockNumber, "tssIndexHeight", tssIndexHeight)
							continue
						}

						// TSS-KG-1 (0.13.0): a keygen for a key an earlier keygen
						// already activated is dropped before it is stored. Its row
						// would become the key's newest keygen commitment, and
						// reshares and signs would then use that keygen's shares
						// for a key whose on-chain pubkey is the first keygen's.
						// The status read decides consensus state, so a read that
						// failed on this node alone (a Mongo blip) blocks and
						// retries instead of deciding differently from its peers;
						// only a key that does not exist falls through.
						if commitment.Type == "keygen" && consensusversion.KeygenOnceActive(se.ActiveConsensusVersion(block.BlockNumber)) {
							k, found := se.findKeyBlocking(commitment.KeyId)
							if found && k.Status != tss_db.TssKeyCreated {
								tssLog.Warn("dropping keygen commitment for a key already activated by an earlier keygen", "keyId", commitment.KeyId, "sessionId", commitment.SessionId, "epoch", commitment.Epoch, "keyEpoch", k.Epoch, "status", k.Status)
								continue
							}
						}
						se.tssLogSync(block.BlockNumber, "writing commitment to DB", "keyId", commitment.KeyId, "sessionId", commitment.SessionId, "type", commitment.Type, "epoch", commitment.Epoch, "txId", tx.TransactionID)
						blockingRetry("tssCommitments.SetCommitmentData", func() error {
							return se.tssCommitments.SetCommitmentData(tss_db.TssCommitment{
								Type:        commitment.Type,
								BlockHeight: commitment.BlockHeight,
								Epoch:       commitment.Epoch,
								Commitment:  commitment.Commitment,
								KeyId:       commitment.KeyId,
								PublicKey:   commitment.PublicKey,
								TxId:        tx.TransactionID,
								BitSet:      commitment.BitSet,
							})
						})
						se.tssCommitWrites.Add(1)
						if commitment.Type == "blame" {
							// Blame events stay on-chain for liveness analysis (and future
							// reward-reduction wiring), but are NOT principal-slashed: a
							// missing/late share looks identical to malicious silence from
							// the chain's perspective, and the only true safety violations
							// (divergent shares to different peers) live entirely on the
							// p2p layer where we have no on-chain proof. See
							// modules/incentive-pendulum/safety_slash/policy.go.
							blamedAccounts := blamedAccountsFromBitSet(commitment.BitSet, electionData.Members)
							for _, acct := range blamedAccounts {
								tssLog.Verbose("tss blame recorded (liveness only, no slash)",
									"account", acct, "txId", tx.TransactionID, "sessionId", commitment.SessionId)
							}
						}

						// C-R6: one fail-stop read; a missing key reads as the zero
						// key, as before.
						savedKeyInfo, _ := se.findKeyBlocking(commitment.KeyId)
						newKey := savedKeyInfo.Status == "created"

						if commitment.Type == "keygen" || commitment.Type == "reshare" {
							keyInfo := savedKeyInfo
							if newKey && commitment.PublicKey != nil {
								keyInfo.PublicKey = *commitment.PublicKey
								keyInfo.CreatedHeight = int64(block.BlockNumber)
								keyInfo.Status = "active"
								keyInfo.Epoch = commitment.Epoch
								if keyInfo.Epochs > 0 {
									keyInfo.ExpiryEpoch = commitment.Epoch + keyInfo.Epochs
								}
								se.tssLogSync(block.BlockNumber, "key activated", "keyId", keyInfo.Id, "epoch", keyInfo.Epoch, "expiryEpoch", keyInfo.ExpiryEpoch, "blockHeight", block.BlockNumber, "pubKey", keyInfo.PublicKey)
								se.setKeyOrBlock(keyInfo, "commitment")
								// BRK-2 (check-SIGNATURE-before-activate, deploy
								// precondition g): the instant a v2 BTC-vault key becomes
								// node-active, enqueue its canonical check-signature so the
								// fresh committee must PROVE signability before the contract
								// activates the vault generation. Inert (no enqueue) until
								// the rotation flag is pinned. See the helper.
								se.maybeEnqueueVaultCheckSig(keyInfo, block.BlockNumber)
							} else if newKey {
								se.tssLogSync(block.BlockNumber, "keygen/reshare acknowledged (no pubKey)", "keyId", commitment.KeyId, "epoch", commitment.Epoch)
							} else {
								// corr-F1 (M1.3 council; rule-zero — don't grant the trust
								// assumption): a "keygen" commitment must NEVER land on an
								// already-active keyId. Under vault-rotation-v2 every rotation
								// mints a FRESH keyId (always status "created" → the newKey
								// branch above), so a keygen for an ALREADY-active key means
								// the contract reused a keyId. Taking this else-branch would
								// bump the epoch while keeping the stale on-chain PublicKey
								// (old d) — but the DKG has written NEW shares (d') to the
								// keystore at the bumped epoch. On-chain key and shares then
								// disagree and the committee can no longer sign the vault's own
								// funds (split-brain FREEZE). Reject it. A RESHARE legitimately
								// re-keys an active key WITHOUT changing the pubkey → unaffected.
								// Gated on the flag → byte-identical when inert (flag 0 default).
								if commitment.Type == "keygen" && se.vaultRotationV2InForce(block.BlockNumber) {
									tssLog.Warn("rejecting keygen commitment for an already-active keyId (v2 rotation must use a fresh keyId; contract keyId-reuse would split-brain the vault)", "keyId", commitment.KeyId, "activeEpoch", keyInfo.Epoch, "commitmentEpoch", commitment.Epoch, "blockHeight", commitment.BlockHeight)
									continue
								}
								// S8: never rewind an active key's Epoch.
								// keyInfo.Epoch drives the on-disk keystore-path
								// derivation (tss.go: makeKey("key", id, epoch)),
								// so accepting an older commitment's epoch here
								// orphans the live share past retirement.
								if commitment.Epoch <= keyInfo.Epoch {
									tssLog.Warn("rejecting stale keygen/reshare commitment (epoch would not advance)", "keyId", commitment.KeyId, "currentEpoch", keyInfo.Epoch, "commitmentEpoch", commitment.Epoch, "blockHeight", commitment.BlockHeight)
									continue
								}
								keyInfo.Epoch = commitment.Epoch
								// BRK-8 (brick council FS3-2 / L-1): a RESHARE re-keys an
								// IN-USE active key — extend its expiry too (like activation
								// does), so an actively-reshared key does NOT deprecate mid-
								// life on the fixed epoch clock (the manual-renew time-bomb).
								// A key that STOPS resharing still deprecates at its last-
								// reshare expiry. Deterministic (commitment.Epoch + Epochs are
								// on-chain). reshare only (a v2 keygen for an already-active
								// keyId is rejected above; a legacy no-expiry key has Epochs==0
								// → unchanged). The 0.3.0 build does not extend, so this
								// waits for TssKeyLifecycleActive.
								if keyLifecycleActive && commitment.Type == "reshare" && keyInfo.Epochs > 0 {
									keyInfo.ExpiryEpoch = commitment.Epoch + keyInfo.Epochs
								}
								se.tssLogSync(block.BlockNumber, "key epoch updated", "keyId", keyInfo.Id, "epoch", keyInfo.Epoch, "expiryEpoch", keyInfo.ExpiryEpoch)
								se.setKeyOrBlock(keyInfo, "commitment")
							}
						}
					}
				}
				// NOTE: vsc.tss_ready was removed — readiness is now handled
				// off-chain via BLS-signed gossip attestations in the TSS module.
				// NOTE: vsc.pendulum_settlement (L1 Hive op) was removed —
				// settlement now rides as a BlockTypePendulumSettlement L2 op
				// inside a VSC block, signed by the closing committee's 2/3 BLS
				// aggregate. See modules/incentive-pendulum/settlement/compose.go
				// and applyPendulumSettlement.

				if vscTx != nil {
					opList = append(opList, vscTx)
				}
			}
		}

		//Do not push empty tx packets
		se.queueTxPacket(tx, opList, block)
		se.profiler.Record(PhaseTxParse, time.Since(parseStart))
	}

	//Detects new slot and executes batch if so
	if se.slotStatus.SlotHeight != slotInfo.StartHeight {
		//Updates balances index before next batch can execute
		startBlock := uint64(0)
		if se.slotStatus.SlotHeight > 0 {
			vscBlock, err := se.vscBlocks.GetBlockByHeight(se.slotStatus.SlotHeight - 1)
			if err != nil && err != mongo.ErrNoDocuments {
				log.Error("GetBlockByHeight failed, falling back to full-range balance scan",
					"slotHeight", se.slotStatus.SlotHeight, "err", err)
			}
			if vscBlock != nil {
				startBlock = uint64(vscBlock.EndBlock)
			}
		}

		// One-time write-off of the legacy negative balances, emitted BEFORE the
		// fold below so the corrected values land in this slot's snapshot.
		se.ApplyLedgerRemediation(se.slotStatus.SlotHeight)

		se.UpdateBalances(startBlock, se.slotStatus.SlotHeight)

		se.UpdateRcMap(se.slotStatus.SlotHeight)

		// Observability only — read-only, never fail-stop. Nothing halts on a
		// negative balance any more, so without this a new one would go
		// unnoticed exactly the way the ten legacy ones did.
		// Skipped during a reindex / catch-up replay.
		if se.IsLiveSynced(int(block.BlockNumber)) {
			se.scanNegativeBalances(se.slotStatus.SlotHeight)
			se.reconcileCompletedActions(se.slotStatus.SlotHeight)
			se.reconcilePendingActions(se.slotStatus.SlotHeight)
		}

		se.RcMap = make(map[string]int64)

		// The slot we just rolled past is finalized: its block
		// (or absence thereof) has been applied, double-sign and
		// correlated-cap state for that slot is no longer reachable
		// by any in-flight detector. Prune slot-keyed maps before
		// they accumulate one entry per (slot, proposer) for the
		// process lifetime.
		se.pruneSafetySlotMaps(se.slotStatus.SlotHeight)
		se.pruneSafetyEvidenceSeen(slotInfo.StartHeight)

		se.slotStatus = &SlotStatus{
			SlotHeight: slotInfo.StartHeight,
			Done:       false,
		}
		se.ExecuteBatch()
	}

	//Executes user action when the slot has been completed
	if se.slotStatus.Done {
		// vscBlock, _ := se.vscBlocks.GetBlockByHeight(se.slotStatus.SlotHeight - 1)

		// startBlock := uint64(0)
		// if vscBlock != nil {
		// 	startBlock = uint64(vscBlock.EndBlock)
		// }

		// se.UpdateBalances(startBlock, se.slotStatus.SlotHeight)

		se.ExecuteBatch()
		//Balances must be updated after the current slot has been fully executed
	}

	if se.pendulumFeed != nil {
		se.pendulumFeed.TickIfDue(block.BlockNumber)
	}

	// CG-1: mirror each EVM bridge's theft and custody flags once this block's
	// outputs are in, so the next block's TSS tick reads them from the cache.
	se.refreshEvmBridgeHalts(block.BlockNumber)

	// Emit the periodic indexing-performance summary for the window since
	// the last emission (once per 1000 blocks live-synced / 100000 during
	// catch-up), then reset. Runs last so every phase above is counted.
	se.profiler.MaybeEmit(block.BlockNumber, se.IsLiveSynced(int(block.BlockNumber)))
}

// verifyAnnouncedBlsPoP locates the consensus BLS DID key in a witness announce
// payload and verifies its proof-of-possession, bound to the announcing
// account. Returns an error if the consensus key is missing/malformed or the
// PoP is absent or invalid. Pure function of the announce payload, so every
// node reaches the same verdict.
// errNoConsensusBlsKey distinguishes "announce carries no consensus BLS key"
// (harmless — the witness simply cannot sign) from "announce carries a
// consensus BLS key whose proof-of-possession does not verify" (a rogue-key
// aggregate-forgery vector that must be rejected). See witnessAnnounceHasRogueBlsKey.
var errNoConsensusBlsKey = errors.New("no consensus BLS key in announce")

func verifyAnnouncedBlsPoP(meta witnesses.PostingJsonMetadata, account string) error {
	// Select the SAME key the election will elect + PoP-verify: the first
	// Type=="consensus" DidKey, ct-agnostic (matches Witness.ConsensusKey /
	// VerifyConsensusPoP, audit H-6 NIT). Inspecting a different key here than
	// the election elects could warn-OK a witness whose elected key actually
	// fails PoP. VerifyBlsPoP rejects any non-BLS key string, so a non-BLS
	// consensus key fails here exactly as it would at election time.
	for _, k := range meta.DidKeys {
		if k.Type == "consensus" {
			return dids.VerifyBlsPoP(dids.BlsDID(k.Key), account, k.PoP)
		}
	}
	return errNoConsensusBlsKey
}

// witnessAnnounceHasRogueBlsKey reports whether a witness announce carries a
// consensus BLS key whose proof-of-possession fails verification.
//
// review7 C9: such a key must NOT be stored. A BLS key accepted without a valid
// PoP enables rogue-key aggregate-signature forgery — at consensus time only
// the aggregate signature is available, so possession must be proven once, here,
// at registration. The check is a pure function of the announce + account, so
// every node reaches the same verdict and rejecting is consensus-safe. An
// announce with no consensus BLS key at all carries no forgeable key and is
// allowed (the witness just cannot sign).
//
// Operational note: this enforces the PoP cutover the earlier verify+warn
// rollout anticipated — every witness must (re-)announce a consensus BLS key
// with a valid PoP, or it is dropped from the witness set on its next announce.
func witnessAnnounceHasRogueBlsKey(meta witnesses.PostingJsonMetadata, account string) bool {
	err := verifyAnnouncedBlsPoP(meta, account)
	return err != nil && !errors.Is(err, errNoConsensusBlsKey)
}

// witnessAnnouncePeerIdProof checks an announce's peer_id proof of possession (B1).
// Below 0.12.0, or for an announce without a peer_id, it accepts and reports
// verified=false (the row is stored exactly as before). From 0.12.0 an announced
// peer_id must carry a proof that verifies for this account (lib/peerpop), else the
// announce is rejected. Pure function of the payload: every node reaches the same verdict.
func witnessAnnouncePeerIdProof(active consensusversion.Version, meta witnesses.PostingJsonMetadata, account string) (verified bool, err error) {
	if !consensusversion.PeerIdPoPActive(active) || meta.VscNode.PeerId == "" {
		return false, nil
	}
	if err := peerpop.Verify(account, meta.VscNode.PeerId, meta.VscNode.PeerIdPoP); err != nil {
		return false, err
	}
	return true, nil
}

// isUnsupportedGatewaySavingsDeposit reports whether an L1 op is a
// transfer_to_savings directed at the gateway.
//
// review7 C7-a: such an op lands in the gateway's L1 SAVINGS balance (3-day
// Hive unstake delay), not its liquid balance, so it is NOT a supported deposit
// path — crediting it on L2 would back the liability with illiquid funds. The
// previous handler was dead code (nested inside the `op.Type == "transfer"`
// branch, so unreachable for a transfer_to_savings op), which silently stranded
// the funds with no L2 credit and no audit trail. The caller flags these for
// manual refund instead of dropping them silently.
func isUnsupportedGatewaySavingsDeposit(opType, from, to string) bool {
	return opType == "transfer_to_savings" && from != params.GATEWAY_WALLET && to == params.GATEWAY_WALLET
}

// runSystemOpSafely runs an L1 custom_json system-op handler with panic
// recovery, and is the L1-path counterpart to executeTxSafely.
//
// The L2 batch path routes every op through executeTxSafely, so a panic there
// becomes one failed op. The L1 system-op handlers in ProcessBlock are called
// directly, and nothing on that path recovers: a panic unwinds out of
// ProcessBlock and kills the process. Worse, it kills it again on every
// restart, because the streamer only advances its saved checkpoint after a
// block finishes, so the node re-ingests the same block and re-panics. A
// single malformed op therefore halts every node that reaches that block,
// permanently and without an operator-side remedy (SC-08).
//
// Recovering here downgrades that from "the network stops" to "this op did
// nothing". Shipping it ungated does not risk a fork: an un-patched node
// produces no state for the block at all -- it dies -- so there is no
// divergent-but-valid history for a patched node to disagree with, and
// un-patched nodes converge on upgrade. Among patched nodes the outcome is
// deterministic: same op, same panic, same skip.
//
// Note the handler may already have mutated state before panicking, so the op
// can be left half-applied. That is deterministic across patched nodes, and
// strictly preferable to a chain halt, but it is a backstop and not a licence
// to skip input validation in the handlers themselves.
func runSystemOpSafely(opId string, self TxSelf, run func()) {
	defer func() {
		if r := recover(); r != nil {
			log.Error(
				"PANIC during L1 system op execution",
				"opId", opId,
				"txId", self.TxId,
				"blockHeight", self.BlockHeight,
				"panic", fmt.Sprint(r),
				"stack", string(debug.Stack()),
			)
		}
	}()
	run()
}

// executeTxSafely runs a transaction handler with panic recovery so that a
// malformed or attacker-crafted op cannot halt block processing. A panic in
// the handler is converted to a failed TxResult; the failure is recorded
// through the normal oplog flow (TxOutput{Ok:false}) and ExecuteBatch
// continues with the next op in the batch.
func executeTxSafely(
	vscTx VSCTransaction,
	se common_types.StateEngine,
	ledgerSession ledgerSystem.LedgerSession,
	rcSession rcSystem.RcSession,
	callSession *contract_session.CallSession,
	payer string,
) (result TxResult) {
	defer func() {
		if r := recover(); r != nil {
			self := vscTx.TxSelf()
			log.Error(
				"PANIC during transaction execution",
				"txId", self.TxId,
				"type", vscTx.Type(),
				"blockHeight", self.BlockHeight,
				"panic", fmt.Sprint(r),
				"stack", string(debug.Stack()),
			)
			result = TxResult{
				Success: false,
				Ret:     "internal error: panic during execution",
				RcUsed:  100,
			}
		}
	}()
	return vscTx.ExecuteTx(se, ledgerSession, rcSession, callSession, payer)
}

// tickSlotRange returns the slots whose block production a pendulum tick scores.
//
// The block for slot S covers L1 blocks S-SlotLength+1 .. S and is produced after
// L1 block S, landing a block or two later. Counting the slot that ends AT the
// tick therefore scores a block that cannot exist yet when the election proposer
// composes the settlement at that height, but does exist when the other nodes
// re-derive it a few blocks later: the record charges its leader a missed block,
// every node refuses it, and the election is re-proposed 50 blocks later
// (ELECT-50, every testnet epoch; on mainnet the first attempt fails to gather
// signatures). It also scored the boundary slot in two consecutive ticks.
//
// closedOnly (from 0.9.0) counts only slots that closed at least one slot before
// the tick, so every node reads the same blocks whenever it runs, and each slot
// lands in exactly one tick: this tick takes (tick-window-SlotLength, tick-SlotLength].
// Below 0.9.0 the old window is kept byte for byte, so replayed settlements
// re-derive unchanged.
func tickSlotRange(fromBlock, tickHeight, slotLen uint64, closedOnly bool) (first, last uint64) {
	first = fromBlock - (fromBlock % slotLen)
	if first < fromBlock {
		first += slotLen
	}
	last = tickHeight - (tickHeight % slotLen)
	if closedOnly {
		if tickHeight < slotLen {
			return 1, 0 // empty
		}
		end := tickHeight - slotLen
		last = end - (end % slotLen)
	}
	return first, last
}

// attestationQuorumFor projects an election's weight onto ACCOUNT names, folded
// the way dids.FoldSignedWeight folds it (a key seated twice counts once, the
// first seat keeping the weight), because that is the shape a block header
// records its signers in: TxProposeBlock.ValidateDetailed maps each included
// BLS DID back to the member account that holds it. rewards then sums the map
// over a header's Signers and asks dids.LeaderSigsComplete whether the block
// had already closed.
//
// Pure function of the stored election, so every node building this tick reaches
// the identical map — which it must, since the result decides settlement money.
//
// Returns nil when the weight cannot be folded, which leaves attestation
// scoring on the pre-0.14.0 strict rule rather than silently treating every
// block as closed: wrongly docking is recoverable, wrongly paying is not.
func attestationQuorumFor(election elections.ElectionResult) *rewards.AttestationQuorum {
	if len(election.Members) == 0 {
		return nil
	}
	weights := election.Weights
	if len(weights) != len(election.Members) {
		if weights != nil {
			// A weight vector that exists but does not line up with the members
			// is corrupt, not legacy. Do not guess at it.
			return nil
		}
		// Legacy elections carry no weights and every member counts one —
		// the same reading elections.CalculateSigningScore and
		// StoreElection's TotalWeight give them.
		weights = make([]uint64, len(election.Members))
		for i := range weights {
			weights[i] = 1
		}
	}
	memberKeys := make([]string, len(election.Members))
	for i, m := range election.Members {
		memberKeys[i] = m.Key
	}
	_, foldedTotal, ok := dids.FoldSignedWeight(memberKeys, weights, nil)
	if !ok || foldedTotal == 0 {
		return nil
	}
	byAccount := make(map[string]uint64, len(election.Members))
	seenKey := make(map[string]struct{}, len(election.Members))
	for i, m := range election.Members {
		w := weights[i]
		if _, dupKey := seenKey[m.Key]; dupKey {
			// A seat whose BLS key another seat already holds cannot sign
			// independently of it, so it carries no weight — the collapse
			// FoldSignedWeight applies, for the same reason: left in, a
			// duplicated key would make a block look closed when the distinct
			// signers behind it never reached the bar.
			w = 0
		} else {
			seenKey[m.Key] = struct{}{}
		}
		if _, exists := byAccount[m.Account]; exists {
			// One account at two seats appears ONCE in a header's Signers list
			// however many of its seats signed, so keep the first seat's weight
			// and drop the rest. Undercounting signed weight can only make this
			// scorer dock more, never less — the safe direction for a rule whose
			// job is to decide when to STOP docking.
			continue
		}
		byAccount[m.Account] = w
	}
	// ElectionTotal is the raw stored total, deliberately not defaulted: it is
	// the same value the leader compares against (blockProducer.waitForSigs),
	// and StoreElection always writes it as >= len(Members).
	return &rewards.AttestationQuorum{
		WeightByAccount: byAccount,
		FoldedTotal:     foldedTotal,
		ElectionTotal:   election.TotalWeight,
	}
}

// buildTickInputs assembles the per-tick L2 evidence bundle the rewards
// aggregator scores. Pure read on on-chain caches; deterministic across
// nodes given identical chain state. Returns a zero-Committee TickInputs
// when the tick can't be scored (no election, no committee, etc.).
func (se *StateEngine) buildTickInputs(tickHeight uint64) rewards.TickInputs {
	if se == nil || se.electionDb == nil || tickHeight == 0 {
		return rewards.TickInputs{}
	}
	// TICK-EVIDENCE-SKIP-1 (row 40): fail-stop on a transient read. A skipped
	// tick gave this node different reductions from its peers, so its
	// re-derivation of the settlement mismatched, the settlement was refused
	// and the election deferred (the H9 wedge). Absent / undecodable records
	// are deterministic (identical on every node) and keep today's result.
	election, ok := se.electionByHeightOrBlock(tickHeight, "buildTickInputs")
	if !ok {
		return rewards.TickInputs{}
	}
	if len(election.Members) == 0 {
		return rewards.TickInputs{}
	}
	committee := make([]string, 0, len(election.Members))
	for _, m := range election.Members {
		committee = append(committee, m.Account)
	}

	const tickWindow = uint64(pendulumoracle.DefaultTickIntervalBlocks)
	var fromBlock uint64
	if tickHeight > tickWindow {
		fromBlock = tickHeight - tickWindow
	}

	in := rewards.TickInputs{Committee: committee}

	// REWARD-ATTEST-1 (0.14.0): carry the signature bar the block leader
	// actually waits for, so attestation scoring can skip the blocks that
	// closed AT it — the leader never waits for every member (at 16 seats it
	// stops at 14), so two seats are absent from every healthy block and were
	// being docked 25 bps each for it. Nil below the line, which keeps the
	// epochs already settled under the strict rule re-deriving to the same
	// bytes. Resolved at the TICK height, exactly like the committee above, so
	// the proposer, every signer and every later re-derivation read the same
	// election and the same gate.
	if consensusversion.SettlementAttestationQuorumActive(se.ActiveConsensusVersion(tickHeight)) {
		in.AttestationQuorum = attestationQuorumFor(election)
	}

	// Block production + attestation: iterate slots in the tick window.
	if se.vscBlocks != nil {
		slotLen := common.CONSENSUS_SPECS.SlotLength
		if slotLen >= 1 {
			closedOnly := consensusversion.SettlementClosedSlotsActive(se.ActiveConsensusVersion(tickHeight))
			firstSlot, lastSlot := tickSlotRange(fromBlock, tickHeight, slotLen, closedOnly)
			if lastSlot >= firstSlot {
				var blocks []vscBlocks.VscHeaderRecord
				var err error
				blockingRetry(fmt.Sprintf("vsc_blocks.GetBlocksInSlotRange(%d..%d)", firstSlot, lastSlot), func() error {
					blocks, err = se.vscBlocks.GetBlocksInSlotRange(firstSlot, lastSlot)
					return err
				})
				if err != nil {
					log.Warn(
						"pendulum reductions: vsc_blocks slot-range lookup failed; block production/attestation skipped this tick",
						"tick_height",
						tickHeight,
						"from_slot",
						firstSlot,
						"to_slot",
						lastSlot,
						"err",
						err,
					)
				} else {
					produced := make(map[uint64]struct{}, len(blocks))
					in.BlocksInWindow = make([]rewards.TickBlockHeader, 0, len(blocks))
					for _, b := range blocks {
						produced[uint64(b.SlotHeight)] = struct{}{}
						in.BlocksInWindow = append(in.BlocksInWindow, rewards.TickBlockHeader{
							Signers: append([]string(nil), b.Signers...),
						})
					}
					in.ProducedSlotHeights = produced
					for s := firstSlot; s <= lastSlot; s += slotLen {
						sched := se.GetSchedule(s)
						leader := ""
						for _, slot := range sched {
							if slot.SlotHeight == s {
								leader = slot.Account
								break
							}
						}
						if leader != "" {
							in.Slots = append(in.Slots, rewards.SlotProposer{
								SlotHeight: s,
								Account:    leader,
							})
						}
					}
				}
			}
		}
	}

	// Oracle quote divergence (replaces the retired EvidenceOraclePayloadFraud
	// principal slash). Trusted-group witnesses whose latest published quote
	// drifted >= rewards.OracleQuoteDivergenceThresholdBps from the trusted
	// mean at this tick each accumulate one OracleQuoteDivergenceBps charge.
	// Identical evidence on every replaying node because FeedTracker quotes
	// are sourced deterministically from feed_publish.
	if se.pendulumFeed != nil {
		in.DivergingOracleWitnesses = se.pendulumFeed.DivergingTrustedWitnesses(
			rewards.OracleQuoteDivergenceThresholdBps,
		)
	}

	// TSS commitments: pull all reshare/blame/sign_result types in the window.
	if se.tssCommitments != nil {
		from := fromBlock
		to := tickHeight
		// G15: keygen-exclusion scoring is GATED on VaultRotationV2Enabled.
		// When inert (flag 0 — the default on every network today), "keygen"
		// is NOT added to the query type list, so `commits` is byte-identical
		// to base and no keygen commitment can enter the reward pipeline. When
		// active, the BTC vault key rotates by fresh keygen-per-generation
		// instead of reshare, so skipping the security-critical new-vault DKG
		// must cost the same as skipping a reshare. Nil-guard sconf so a
		// minimal (test) engine keeps base behavior.
		keygenScoringEnabled := se.vaultRotationV2InForce(tickHeight)
		commitTypes := []string{"reshare", "blame", "sign_result"}
		if keygenScoringEnabled {
			commitTypes = append(commitTypes, "keygen")
		}
		var commits []tss_db.TssCommitment
		var err error
		blockingRetry(fmt.Sprintf("tss_commitments.FindCommitments(%d..%d)", from, to), func() error {
			commits, err = se.tssCommitments.FindCommitments(
				nil,
				commitTypes,
				nil,
				&from,
				&to,
				0,
				0,
			)
			return err
		})
		if err != nil {
			log.Warn("pendulum reductions: tss_commitments lookup failed; TSS reductions skipped this tick",
				"tick_height", tickHeight, "from_block", from, "to_block", to, "err", err)
		} else {
			for _, c := range commits {
				memberAccounts := se.committeeAccountsForEpoch(c.Epoch)
				if len(memberAccounts) == 0 {
					continue
				}
				switch c.Type {
				case "reshare":
					in.Reshares = append(in.Reshares, rewards.ReshareWithCommittee{
						Commitment:   c,
						NewCommittee: memberAccounts,
					})
				case "keygen":
					// G15: only reachable when VaultRotationV2Enabled — "keygen"
					// is absent from commitTypes otherwise, so this case never
					// fires while the flag is inert (double gate: query + here).
					// Keygen carries the same participant bitset as reshare
					// (KeyGenResult.Serialize → setToCommitment, identical
					// semantics), so a member absent from the bitset was
					// excluded from the new-vault DKG and scores like a reshare
					// exclusion. Same committee source as reshare: the election
					// elected for the commitment's own epoch.
					in.Keygens = append(in.Keygens, rewards.KeygenWithCommittee{
						Commitment:   c,
						NewCommittee: memberAccounts,
					})
				case "blame":
					in.Blames = append(in.Blames, rewards.BlameWithCommittee{
						Commitment:     c,
						BlameCommittee: memberAccounts,
					})
				case "sign_result":
					// Sign committee is the election active at the
					// commitment's BlockHeight (the leader collected BLS sigs
					// from that election — same convention as the verifier
					// path at state_engine.go:895).
					signCommittee := se.committeeAccountsAtHeight(c.BlockHeight)
					if len(signCommittee) == 0 {
						continue
					}
					in.Signs = append(in.Signs, rewards.SignResultWithCommittee{
						Commitment:    c,
						SignCommittee: signCommittee,
					})
				}
			}
		}
	}

	return in
}

func (se *StateEngine) committeeAccountsForEpoch(epoch uint64) []string {
	if se == nil || se.electionDb == nil {
		return nil
	}
	var res *elections.ElectionResult
	blockingRetry(fmt.Sprintf("elections.GetElectionStrict(%d)", epoch), func() error {
		r, err := se.electionDb.GetElectionStrict(epoch)
		if isDeterministicReadMiss(err) {
			res = nil
			return nil
		}
		res = r
		return err
	})
	if res == nil || len(res.Members) == 0 {
		return nil
	}
	out := make([]string, 0, len(res.Members))
	for _, m := range res.Members {
		out = append(out, m.Account)
	}
	return out
}

func (se *StateEngine) committeeAccountsAtHeight(height uint64) []string {
	if se == nil || se.electionDb == nil {
		return nil
	}
	res, ok := se.electionByHeightOrBlock(height, "committeeAccountsAtHeight")
	if !ok || len(res.Members) == 0 {
		return nil
	}
	out := make([]string, 0, len(res.Members))
	for _, m := range res.Members {
		out = append(out, m.Account)
	}
	return out
}

func (se *StateEngine) ExecuteBatch() {

	stopExecuteBatch := se.profiler.Start(PhaseExecuteBatch)
	defer stopExecuteBatch()

	lastBlock, err := se.vscBlocks.GetBlockByHeight(se.slotStatus.SlotHeight)
	if err != nil && err != mongo.ErrNoDocuments {
		log.Error("GetBlockByHeight failed in ExecuteBatch, falling back to lastBlockBh=0",
			"slotHeight", se.slotStatus.SlotHeight, "err", err)
	}

	var lastBlockBh uint64
	if lastBlock == nil {
		lastBlockBh = 0
	} else {
		lastBlockBh = uint64(lastBlock.EndBlock)
	}

	// if len(se.TxOutput) > 0 {
	// 	log.Debug("TxOutput pending", se.TxOutput, len(se.TxBatch))
	// }

	// instead of recreating the ledger session for every Hive transaction,
	// we reuse one session for the whole slot so balance checks see prior ops
	se.LedgerState.BlockHeight = lastBlockBh

	// Consensus 0.5.0: the first slot whose chain-active version is >= 0.5.0
	// backfills per-delegator stake edges from history, exactly once (idempotent
	// via a persisted marker). Runs BEFORE the session/txs below so a delegated
	// consensus_unstake in this very slot already sees its edge. Stamped at
	// lastBlockBh so the edge rows are visible to every tx in the slot
	// (tx.BlockHeight > lastBlockBh). No-op (single indexed lookup) once migrated.
	//
	// The gate uses the FAIL-STOP election read (same as the consensus_stake/
	// unstake handlers) — NOT delegatedStakeActive/ActiveConsensusVersion, which
	// returns a zero version on a transient election-DB error. A non-fail-stop
	// gate could let one node skip the migration for a slot while peers run it,
	// then reject a delegated unstake the peers accept → fork. Fail-stop blocks
	// until the DB recovers so every node decides identically.
	if se.LedgerSystem != nil {
		if elec, found := se.GetElectionInfoOrBlock(se.slotStatus.SlotHeight); found &&
			DelegatedStakeActiveForElection(elec) {
			se.LedgerSystem.MigrateDelegationEdgesOnce(lastBlockBh)
		}
	}

	ledgerSession := ledgerSystem.NewSession(se.LedgerState)

	// The chain-active version by the transaction's block height, read once
	// per height in this batch (ActiveConsensusVersion reads the election).
	versionByHeight := make(map[uint64]consensusversion.Version)
	versionAt := func(h uint64) consensusversion.Version {
		v, seen := versionByHeight[h]
		if !seen {
			v = se.ActiveConsensusVersion(h)
			versionByHeight[h] = v
		}
		return v
	}

	for idx, tx := range se.TxBatch {
		// Invalid tx (unknown op type / undecodable payload): execute NO op and
		// mark it FAILED. This is the explicit second failure location for txs
		// that can't even be resolved — distinct from the per-op ExecuteTx
		// failure path below. It rides the same oplog finalization as every other
		// tx (TxOutIds → MakeOplog → SetOutput FAILED). A fixed RC is charged so
		// the tx isn't free. Deterministic: Invalid/Payer are set identically on
		// every node from the content-addressed resolve error.
		if tx.Invalid {
			if tx.Payer != "" {
				// An invalid tx has no block height of its own (it never
				// resolved into ops), so the 0.18.0 gate resolves at the
				// closing slot's height — the same height UpdateRcMap folds
				// this charge in at, and one every node agrees on.
				se.ChargeRc(se.RcSystem.NewSession(ledgerSession), tx.Payer, se.slotStatus.SlotHeight, 50)
			}
			se.TxOutput[tx.TxId] = TxOutput{Ok: false}
			se.TxOutIds = append(se.TxOutIds, tx.TxId)
			se.recordTxFailure(tx.TxId, "transaction could not be decoded: unknown operation type or invalid payload")
			continue
		}

		var opTypes map[string]bool = make(map[string]bool)
		for _, vscTx := range tx.Ops {
			opTypes[vscTx.Type()] = true
		}

		opTypesList := make([]string, 0)
		for k := range opTypes {
			opTypesList = append(opTypesList, k)
		}
		if len(opTypesList) == 1 && opTypesList[0] == "deposit" {
			continue
		}

		log.Verbose("executing batch item", "idx", idx, "total", len(se.TxBatch))
		// ledgerSession := se.LedgerSystem.NewSession(lastBlockBh)
		rcSession := se.RcSystem.NewSession(ledgerSession)
		// Call session is created lazily on the first call op — the vast
		// majority of batch items execute non-call ops and never touch it.
		// Pass the current temp outputs so calls within this slot see the
		// latest in-memory state instead of the latest contract state.
		var callSession *contract_session.CallSession

		outputs := make([]ContractIdResult, 0)
		ok := true
		// The first call op of the transaction: the contract a size-bound
		// failure is recorded under (slot_object_bounds.go), with the output
		// it had before the transaction.
		var boundCall struct {
			set        bool
			contractId string
			txId       string
			meta       contracts.ContractMetadata
			stateCid   string
		}
		for idx, vscTx := range tx.Ops {
			log.Verbose("executing tx", "bh", vscTx.TxSelf().BlockHeight)

			if vscTx.Type() == "deposit" {
				continue
			}
			if vscTx.Type() == "call" && callSession == nil {
				callSession = contract_session.NewCallSession(
					se.da,
					se.contractDb,
					se.contractState,
					se.tssKeys,
					se.tssCommitments,
					lastBlockBh,
					se.TempOutputs,
				)
			}
			if se.firstTxHeight == 0 {
				se.firstTxHeight = vscTx.TxSelf().BlockHeight - 1
			}
			if len(vscTx.TxSelf().RequiredAuths) == 0 && len(vscTx.TxSelf().RequiredPostingAuths) == 0 {
				log.Debug("TRANSACTION REVERTING - no required auths")
				ok = false
				ledgerSession.Revert()
				se.recordTxFailure(tx.TxId, opFailure(idx, len(tx.Ops), vscTx.Type(), "no required auths"))
				break
			}

			var payer string
			if len(vscTx.TxSelf().RequiredAuths) == 0 {
				payer = vscTx.TxSelf().RequiredPostingAuths[0]
			} else {
				payer = vscTx.TxSelf().RequiredAuths[0]
			}

			// 0.18.0 (RC-UNGATED-OPS-1): an operation that is not a contract
			// call charges a fixed RC when it is done and nothing asked first
			// whether the payer had it. A call is gated (its 100 RC minimum, in
			// TxVscCallContract.ExecuteTx, which also needs the figure for its
			// gas budget); a transfer, withdraw, stake or unstake was not, so
			// an account with no RC left kept making them — the charge landed
			// on a frozen total the clamp had already pinned at the account's
			// ceiling, where it changed nothing. RC is the only thing rationing
			// these operations.
			//
			// Refused before it runs and charged nothing for the refusal: a
			// charge for a refusal is RC-TREADMILL-1. Deposits never reach here
			// (skipped above): a deposit is money arriving, and it is what
			// gives an account RC to spend.
			if vscTx.Type() != "call" &&
				consensusversion.OpsGatedOnRcActive(se.ActiveConsensusVersion(vscTx.TxSelf().BlockHeight)) {
				want := OpRcCost(vscTx.Type())
				if !se.RcAffordable(rcSession, payer, vscTx.TxSelf().BlockHeight, want) {
					left := se.RcRemainingInSlot(rcSession, payer, vscTx.TxSelf().BlockHeight)
					log.Debug("TRANSACTION REVERTING - payer cannot pay the op's RC",
						"payer", payer, "type", vscTx.Type(), "want", want, "left", left)
					ok = false
					ledgerSession.Revert()
					se.recordTxFailure(tx.TxId, opFailure(idx, len(tx.Ops), vscTx.Type(),
						fmt.Sprintf("not enough RCs available: %s costs %d RC, %d available", vscTx.Type(), want, left)))
					break
				}
			}

			var contractId string
			lastContractMeta := contracts.ContractMetadata{}
			lastStateCid := ""
			if vscTx.Type() == "call" {
				contractCall, ok := vscTx.(TxVscCallContract)
				if ok {
					contractId = contractCall.ContractId
					if lastTmpOut, exist := se.TempOutputs[contractId]; !exist {
						// STATE-READERR-1: strict read, fail-stop on a transient error
						// (see contract_session.go GetContractSession).
						var contractOutput contracts.ContractOutput
						var err error
						blockingRetry("contractState.GetLastOutputStrict("+contractCall.ContractId+")", func() error {
							contractOutput, err = se.contractState.GetLastOutputStrict(contractCall.ContractId, lastBlockBh)
							if err != nil && !isDeterministicReadMiss(err) {
								return err
							}
							return nil
						})
						if err == nil {
							lastContractMeta = contractOutput.Metadata
							lastStateCid = contractOutput.StateMerkle
						}
					} else {
						lastContractMeta = lastTmpOut.Metadata
						lastStateCid = lastTmpOut.Cid
					}
				}
			}
			if vscTx.Type() == "call" && !boundCall.set {
				boundCall.set = true
				boundCall.contractId = contractId
				boundCall.txId = MakeTxId(tx.TxId, idx)
				boundCall.meta = lastContractMeta
				boundCall.stateCid = lastStateCid
			}
			// 0.20.0 (COMPUTE-PER-BLOCK-UNBOUNDED-1): a slot's user calls share
			// params.MAX_SLOT_CALL_RC (slot_call_budget.go). A call that finds
			// it used fails before it runs, charged the 100 RC minimum; it
			// takes the failed-call path below, so its output carries the
			// reason.
			slotBudgeted := vscTx.Type() == "call" && slotCallBudgetCounts(payer) &&
				consensusversion.SlotCallBudgetActive(versionAt(vscTx.TxSelf().BlockHeight))
			execOpStart := time.Now()
			var result TxResult
			if slotBudgeted && slotCallBudgetFull(se.slotCallRcUsed(se.slotStatus.SlotHeight)) {
				result = slotCallBudgetUsedResult()
			} else {
				result = executeTxSafely(vscTx, se, ledgerSession, rcSession, callSession, payer)
				if slotBudgeted {
					se.addSlotCallRc(se.slotStatus.SlotHeight, result.RcUsed)
				}
			}
			se.profiler.Record(PhaseExecuteBatchOp(vscTx.Type()), time.Since(execOpStart))

			log.Debug(
				"TRANSACTION STATUS",
				"result",
				result,
				"idx",
				idx,
				"type",
				vscTx.Type(),
				"rc payer",
				payer,
				"rc used",
				result.RcUsed,
			)

			// ChargeRc tolerates a payer that is not in the RC map yet, and
			// from 0.18.0 charges only RC the payer has (RC-TREADMILL-1).
			se.ChargeRc(rcSession, payer, vscTx.TxSelf().BlockHeight, result.RcUsed)

			if vscTx.Type() == "call" {
				txId := MakeTxId(tx.TxId, idx)
				if !result.Success {
					// If failed, output the error message only
					outputs = []ContractIdResult{{
						ContractId: contractId,
						Output: ContractResult{
							TxId:    txId,
							Ret:     "",
							Success: result.Success,
							Err:     result.Err,
							ErrMsg:  result.Ret,
						},
					}}
					// Append previous output here if not already to make sure the error symbol and message is included in contract output
					se.ensureTempOutput(contractId, lastContractMeta, lastStateCid)
				} else {
					outputs = append(outputs, CallOutputs(txId, contractId, result.Ret, result.Success, callSession.PopLogs())...)
				}
			}
			if !result.Success {
				log.Debug("TRANSACTION REVERTING")
				ok = false
				ledgerSession.Revert()
				if result.Ret != "" {
					se.recordTxFailure(tx.TxId, opFailure(idx, len(tx.Ops), vscTx.Type(), result.Ret))
				}
				break
			}
		}
		bounded := false
		if len(tx.Ops) > 0 {
			active := versionAt(tx.Ops[0].TxSelf().BlockHeight)
			// Consensus 0.16.0: a failed transaction publishes none of its
			// calls' successful results. A call that ran before the operation
			// that failed otherwise leaves its result here (only a failing call
			// replaced the set), so a reverted transaction's output and side
			// effects are all dropped together.
			if !ok && consensusversion.FailedTxPublishesNoResultsActive(active) {
				outputs = failedResultsOnly(outputs)
			}
			// Consensus 0.16.0: a transaction that would take a
			// contract's output for this block, or the block's ledger record,
			// over its bound fails like any failed call: state and ledger
			// reverted, the RC it used still charged, the reason recorded under
			// its first call. appendOutput keeps failed results inside the bound.
			bounded = consensusversion.SlotObjectSizeBoundActive(active)
			if bounded && ok {
				if reason := se.slotObjectsOverBound(outputs, ledgerSession.PendingOpBytes()); reason != "" {
					log.Debug("TRANSACTION REVERTING - size bound", "tx", tx.TxId, "reason", reason)
					ok = false
					ledgerSession.Revert()
					outputs = outputs[:0]
					if boundCall.set {
						outputs = append(outputs, ContractIdResult{ContractId: boundCall.contractId, Output: outputTooLarge(boundCall.txId, reason)})
						se.ensureTempOutput(boundCall.contractId, boundCall.meta, boundCall.stateCid)
					}
					se.recordTxFailure(tx.TxId, reason)
				}
			}
		}
		if !ok {
			// DEPOSIT-REFUND-1: after every revert above (a failed op, or the 0.16.0 size bound), so the refund is kept.
			se.refundFailedTxDeposits(ledgerSession, tx)
		}
		for _, out := range outputs {
			se.appendOutput(out.ContractId, out.Output, bounded)
		}
		if ok && callSession != nil {
			callSession.Commit()
			callOutputs := callSession.ToOutputs()
			for k, v := range callOutputs {
				vv := v
				se.TempOutputs[k] = &vv
			}
		}
		ledgerIds := ledgerSession.Done()

		se.TxOutput[tx.TxId] = TxOutput{
			Ok:        ok,
			LedgerIds: ledgerIds,
		}
		se.TxOutIds = append(se.TxOutIds, tx.TxId)
	}

	se.TxBatch = make([]TxPacket, 0)
}

// refundFailedTxDeposits (DEPOSIT-REFUND-1, owner 11-21/22: a failure goes back
// to its sender; THORChain refunds a failed inbound to its sender): a Hive
// transaction that deposits to the gateway and whose Magi operations then fail
// (a contract call that aborts: out of RC, an allowance below the amount, a
// malformed call) left the deposit on Magi. A deposit is credited when the
// block is read, outside the transaction's ledger session, so the failure's
// revert never touched it. From 0.17.0 each of the transaction's Hive deposits
// goes back to its sender's Hive account as a withdrawal, recorded with the
// failed transaction (the block's oplog carries every ledger op whatever the
// transaction's status, so every node applies the same refund). A deposit whose
// credited account no longer holds it (another transaction of the batch spent
// it first) is left as it is. Deterministic: tx.Ops order, the deposit's own
// height for the gate, the session's balances.
func (se *StateEngine) refundFailedTxDeposits(session ledgerSystem.LedgerSession, tx TxPacket) {
	for _, op := range tx.Ops {
		dep, isDeposit := op.(TxDeposit)
		if !isDeposit || dep.Amount <= 0 || !strings.HasPrefix(dep.From, "hive:") || dep.To == "" {
			continue
		}
		if !consensusversion.FailedTxDepositRefundActive(se.ActiveConsensusVersion(dep.Self.BlockHeight)) {
			continue
		}
		res := session.Withdraw(ledgerSystem.WithdrawParams{
			Id:          MakeTxId(dep.Self.TxId, dep.Self.OpIndex) + "-refund",
			From:        dep.To,
			To:          dep.From,
			Asset:       dep.Asset,
			Amount:      dep.Amount,
			Memo:        "refund: the transaction's Magi operation failed",
			BIdx:        int64(dep.Self.Index),
			OpIdx:       int64(dep.Self.OpIndex),
			BlockHeight: dep.Self.BlockHeight,
		})
		if !res.Ok {
			log.Warn("DEPOSIT-REFUND-1: a failed transaction's deposit could not be refunded",
				"tx", tx.TxId, "from", dep.From, "credited", dep.To, "asset", dep.Asset, "amount", dep.Amount, "reason", res.Msg)
		}
	}
}

// recordTxFailure stores why a transaction failed in this node's transaction index,
// returned by findTransaction (UNSTAKE-REASON-1). A refused op used to leave only
// status FAILED, so an operator whose consensus_unstake was refused for a bond lock
// could not see why. Every node executes the batch itself and records the same text.
// Index only: the oplog, and so the block, still carries just {id, ok}.
func (se *StateEngine) recordTxFailure(txId, reason string) {
	if se.txDb == nil {
		return // harnesses that build a state engine without a transaction index
	}
	se.txDb.SetOutput(transactions.SetResultUpdate{Id: txId, Error: &reason})
}

// opFailure names the failing op when a transaction carries more than one.
func opFailure(opIdx, opCount int, opType, reason string) string {
	if opCount > 1 {
		return fmt.Sprintf("op %d (%s): %s", opIdx, opType, reason)
	}
	return reason
}

// guardedSpendableAssets are the L1-backed balances that must never be
// negative on a real Hive account. HBD_AVG is intentionally NOT included — it
// is a cumulative TWAB accumulator, not a spendable balance.

// negativeSpendableBalance reports the first guarded spendable asset on `rec`
// whose materialized balance is negative, or negative=false if all are >= 0.
// Used by the ledger-corruption fail-stop in UpdateBalances; kept as a pure
// function so the guard logic is unit-testable without a state engine.
func negativeSpendableBalance(rec ledgerDb.BalanceRecord) (asset string, amount int64, negative bool) {
	switch {
	case rec.HBD < 0:
		return "hbd", rec.HBD, true
	case rec.HBD_SAVINGS < 0:
		return "hbd_savings", rec.HBD_SAVINGS, true
	case rec.Hive < 0:
		return "hive", rec.Hive, true
	case rec.HIVE_CONSENSUS < 0:
		return "hive_consensus", rec.HIVE_CONSENSUS, true
	}
	return "", 0, false
}

// isGuardedAccount reports whether `account` is a real Hive-backed user account
// whose spendable balances must never be negative. Scoped to the "hive:" prefix
// so the corruption fail-stop can never trip on the special bookkeeping of
// system:/protocol/did: accounts (which carry meta ledger rows that are
// excluded from the spendable balance fold — see IsProtocolMetaLedgerType).
func isGuardedAccount(account string) bool {
	return strings.HasPrefix(account, "hive:")
}

// unstakeBondedAccount is the account whose bond a matured consensus_unstake
// draws on, for the release-time holds below: the legacy record's "from" (the
// signer unstaking its own bond) or, from 0.17.0 (delegatedHold), a
// delegated-era record's "node" (the node whose bond the delegator's stake is
// part of; delegated records carry no "from"). "" = nothing to check.
func unstakeBondedAccount(record ledgerDb.ActionRecord, delegatedHold bool) string {
	if from, ok := record.Params["from"].(string); ok && from != "" {
		return from
	}
	if delegatedHold {
		if node, ok := record.Params["node"].(string); ok && node != "" {
			return node
		}
	}
	return ""
}

func (se *StateEngine) UpdateBalances(startBlock, endBlock uint64) {
	stopUpdateBalances := se.profiler.Start(PhaseUpdateBalances)
	defer stopUpdateBalances()

	//Sets a default start block of 0 if near block 0
	//E2E testing starts at block 0
	var stBlock uint64
	if startBlock == 0 {
		stBlock = 0
	} else {
		stBlock = endBlock - 9
	}

	// review4 HIGH #94 (fail-stop): the consensus_unstake release epoch comes
	// from an election read, and the matured set from a pending-actions read.
	// Swallowing a transient error on either and deferring would diverge this
	// node from peers that read successfully and released — different ledger
	// writes, different payout heights, a fork. Both reads are therefore
	// fail-stop (block until the DB recovers), so a node either releases the
	// same set as everyone else or makes no progress. A deterministic "no
	// election yet" (pre-genesis) is identical across nodes and releases
	// nothing; a genuine epoch-0 election queries normally (nothing is due
	// before epoch 5, so the result is empty either way).
	var epoch uint64
	var records []ledgerDb.ActionRecord
	if se.electionDb != nil {
		if election, found := se.GetElectionInfoOrBlock(endBlock); found {
			epoch = election.Epoch
			records = se.getPendingActionsByEpochOrBlock(election.Epoch, "consensus_unstake")
		}
	}

	completeIds := make([]string, 0)
	ledgerRecords := make([]ledgerDb.LedgerRecord, 0)
	// SC-09 / DELEG-HOLD-1 (0.17.0): resolve the bonded account of a
	// delegated-era record too (see unstakeBondedAccount).
	delegatedHold := len(records) > 0 &&
		consensusversion.DelegatedUnstakeHoldActive(se.ActiveConsensusVersion(endBlock))
	for _, record := range records {
		// #11 F4 (front-run hold-release): a matured consensus_unstake whose BONDED
		// account is still a bond-locked retiring committee member is HELD — not paid
		// out and not marked complete, so it stays pending and is re-attempted next
		// slot; it releases automatically once the member's generation drains (it
		// leaves the fund-holding set). The funds are DEFERRED, never lost — this
		// closes the front-run where a member unstakes just before its gen goes
		// retiring (its bond is already debited, but it still holds the key's TSS
		// share via V-A eligibility, so holding the payout keeps the pull to finish
		// the migration). Consensus-safe: IsBondLockedRetiringMember is the SAME
		// fail-stop predicate this slot already uses (council F2), so every node holds
		// or releases the identical set. INERT when vault-rotation-v2 is off (returns
		// false → normal release). The bonded account is From (carried in Params by
		// the unstake action); the record's To is only the payout destination. A
		// pre-this-change record has no "from" → treated as not-locked (inert).
		bonded := unstakeBondedAccount(record, delegatedHold)
		if bonded != "" && se.IsBondLockedRetiringMember(bonded, endBlock) {
			continue
		}

		// POA collateral exit-halt (B1), same hold-don't-lose shape as the
		// retiring-member lock directly above.
		//
		// THIS SITE IS WHAT MAKES THE HALT REAL. The submission-time check alone
		// is bypassable by ordering: submit the unstake while still comfortably
		// seated, then leave the set and let the 5-epoch maturity elapse — the
		// bond would pay out on schedule with no halt ever applied, because the
		// halt did not exist at submission time. Re-evaluating at RELEASE time
		// closes that, and it is why the two enforcement points are not
		// redundant.
		//
		// The payout is HELD (stays pending, retried next slot), never dropped,
		// and releases automatically once the exit-halt expires. INERT below
		// consensus 0.7.0 and for accounts with no seat.
		// POA-10: blocking reads, so a read error cannot hold the payout on one
		// node while its peers pay it.
		if bonded != "" {
			if halted, _, _ := se.PoaExitHaltOrBlock(bonded, endBlock); halted {
				continue
			}
		}

		completeIds = append(completeIds, record.Id)

		ledgerRecords = append(ledgerRecords, ledgerDb.LedgerRecord{
			Id:          record.Id + "#out",
			Amount:      record.Amount,
			Asset:       "hive",
			BlockHeight: endBlock,
			Owner:       record.To,
			Type:        "consensus_unstake",
		})
	}
	// Only mark the unstake actions complete if their payout records actually
	// landed. If the write failed, leaving the actions pending lets the next
	// pass re-attempt them — record IDs are deterministic (record.Id+"#out"),
	// so the retry is idempotent and cannot double-pay. Completing them on a
	// failed write would strand the HIVE permanently.
	//
	// CONSENSUS-UNSTAKE-RETRY-REDATE-1 (row 26): the write is retried HERE, at
	// this endBlock, until it lands (fail-stop). Deferring a failed write to
	// a later pass re-wrote the same "#out" ids with that later endBlock, so
	// rows of a partial write that had already landed were re-dated into a
	// later block and counted a second time by the incremental balance pass
	// (an unbacked unstake credit). An upsert by id at the SAME height is
	// idempotent.
	blockingRetry(fmt.Sprintf("consensus_unstake.StoreLedger(epoch %d, %d record(s))", epoch, len(ledgerRecords)), func() error {
		return se.LedgerState.LedgerDb.StoreLedger(ledgerRecords...)
	})
	// Fail-stop on the completion write for the same reason: these actions
	// are now PAID (their consensus_unstake ledger records landed), and the
	// status flip is the only thing that stops GetPendingActionsByEpoch
	// re-selecting them. Losing it re-pays the bond.
	blockingRetry(fmt.Sprintf("consensus_unstake.ExecuteComplete(epoch %d, %d action(s))", epoch, len(completeIds)), func() error {
		return se.LedgerState.ActionDb.ExecuteComplete(nil, completeIds...)
	})
	// se.LedgerExecutor.Ls.LedgerDb.StoreLedger(ledgerRecords...)
	// se.LedgerExecutor.Ls.ActionsDb.ExecuteComplete(nil, completeIds...)

	if se.LedgerSystem != nil {
		se.LedgerSystem.FinalizeMaturedSafetySlashBurns(endBlock)
	}

	//log.Debug("stBlock, endBlock", stBlock, endBlock)
	distinctAccounts, err := se.LedgerState.LedgerDb.GetDistinctAccountsRange(stBlock, endBlock)
	if err != nil {
		log.Error("GetDistinctAccountsRange failed, balance snapshots may be incomplete this slot",
			"stBlock", stBlock, "endBlock", endBlock, "err", err)
	}

	//Ensure system:fr_balance is always processed so its hbd_claim stays current.
	//Its interest goes to hive:vsc.dao, so it never appears in distinctAccounts via
	//interest ledger records, but it still needs claim-height updates for correct TWAB.
	hasFr := false
	for _, a := range distinctAccounts {
		if a == params.FR_VIRTUAL_ACCOUNT {
			hasFr = true
			break
		}
	}
	if !hasFr {
		var frBal *ledgerDb.BalanceRecord
		blockingRetry(fmt.Sprintf("GetBalanceRecord(%s @%d)", params.FR_VIRTUAL_ACCOUNT, endBlock), func() error {
			var err error
			frBal, err = se.LedgerState.BalanceDb.GetBalanceRecord(params.FR_VIRTUAL_ACCOUNT, endBlock)
			return err
		})
		if frBal != nil {
			distinctAccounts = append(distinctAccounts, params.FR_VIRTUAL_ACCOUNT)
		}
	}

	assets := []string{"hbd", "hive", "hbd_savings", "hive_consensus"}

	// The last-claim record is slot-constant (depends only on endBlock) —
	// read it once instead of once per account (previously a full
	// ledger_claims scan per account).
	claimRecord := se.lastClaimOrBlock(endBlock, "balance snapshot")
	exists := claimRecord != nil
	var claimRecordC ledgerDb.ClaimRecord
	if exists {
		claimRecordC = *claimRecord
	}

	//Cleanup!
	pendingBalanceRecords := make([]ledgerDb.BalanceRecord, 0, len(distinctAccounts))
	for _, k := range distinctAccounts {
		accountStart := time.Now()
		ledgerBalances := map[string]int64{}
		// Fail-stop (GV-H1): a read error taken as "no previous snapshot" would
		// rebuild this account from zero and reset its path-dependent HBD_AVG /
		// modify / claim heights on this node only.
		var prevBalRecord *ledgerDb.BalanceRecord
		blockingRetry(fmt.Sprintf("GetBalanceRecord(%s @%d)", k, endBlock), func() error {
			var err error
			prevBalRecord, err = se.LedgerState.BalanceDb.GetBalanceRecord(k, endBlock)
			return err
		})
		var balanceR ledgerDb.BalanceRecord
		var stHeight uint64
		if prevBalRecord != nil {
			balanceR = *prevBalRecord
			stHeight = prevBalRecord.BlockHeight + 1 //Must add one to prevent querying ledger results from same bal record
		}
		for _, asset := range assets {
			if asset == "hbd" {
				ledgerBalances[asset] = balanceR.HBD
			} else if asset == "hive" {
				ledgerBalances[asset] = balanceR.Hive
			} else if asset == "hbd_savings" {
				ledgerBalances[asset] = balanceR.HBD_SAVINGS
			} else if asset == "hive_consensus" {
				ledgerBalances[asset] = balanceR.HIVE_CONSENSUS
			} else {
				ledgerBalances[asset] = 0
			}
		}
		//As of block X or below
		// se.LedgerExecutor.Ls.log.Debug("GetBalance for account", stBlock, stHeight, endBlock)

		// review4 HIGH #118: GetLedgerRange returns `(nil, err)` on Mongo
		// failure. The original form discarded the error and derefed the nil
		// pointer at `len(*ledgerUpdates)`, panicking the slot. Skipping the
		// account on error is also unsafe: HBD_AVG is a path-dependent
		// cumulative sum kept only in the balance snapshot and is never
		// rebuilt from the authoritative ledger (unlike spendable balances,
		// which GetBalance reconstructs from any checkpoint). A single
		// skipped slot would mistime this account's TWAB accumulation and
		// permanently diverge its snapshot — and thus its share of the next
		// HBD-interest distribution — from peers whose DB stayed healthy.
		// Fail-stop instead: block the slot until the read succeeds. See
		// getLedgerRangeOrBlock.
		ledgerUpdates := se.getLedgerRangeOrBlock(k, stHeight, endBlock, "")

		hasLedgerUpdates := ledgerUpdates != nil && len(*ledgerUpdates) > 0

		var hbdAvg = int64(0)
		var modifyHeight = uint64(0)
		var claimHeight = uint64(0)

		if exists {
			modifyHeight = endBlock
		}

		needsClaimUpdate := claimRecordC.BlockHeight != balanceR.HBD_CLAIM_HEIGHT

		//Skip accounts that have no new ledger records AND no pending claim update
		if !hasLedgerUpdates && !needsClaimUpdate {
			se.profiler.Record(PhaseUpdateBalancesAccount, time.Since(accountStart))
			continue
		}

		for _, v := range *ledgerUpdates {
			// Protocol meta rows (burn / pending-burn / finalize-cursor rows on
			// protocol-owned accounts, and restitution-claim queue rows on
			// ProtocolSlashRestitutionClaimsAccount) represent bookkeeping state,
			// never spendable funds on the victim's own account (the victim is
			// credited via a separate LedgerTypeSafetySlashRestitution row).
			// Shared with LedgerState.GetBalance via IsProtocolMetaLedgerType so
			// the snapshot fold and the incremental delta exclude the identical
			// set — drift between the two was the CRIT-1 double-spend.
			if ledgerSystem.IsProtocolMetaLedgerType(v.Type) {
				continue
			}
			ledgerBalances[v.Asset] += v.Amount
		}

		if needsClaimUpdate {
			// NIL-DEREF FIX: needsClaimUpdate is computed from claimRecordC, a
			// VALUE that stays zero when GetLastClaim returns nil (no claim has
			// ever happened). So an account whose snapshot carries a non-zero
			// HBD_CLAIM_HEIGHT makes this branch true with claimRecord == nil,
			// and the deref below panicked the whole slot.
			//
			// Masked until now because MockInterestClaimsDb.GetLastClaim always
			// returned a pointer to a zero value while the real implementation
			// returns nil — one of the mock/production divergences from the
			// PR #244 review. Aligning the mock surfaced it immediately.
			//
			// With no claim on record there is nothing to recalculate against,
			// so carry the previous claim height forward rather than inventing
			// one; the account is re-evaluated on the next slot.
			if claimRecord != nil {
				// A genuine new claim: the TWAB window restarts.
				hbdAvg = 0
				claimHeight = claimRecord.BlockHeight
			} else {
				// claimRecord == nil with needsClaimUpdate true is ALWAYS an
				// error condition: it requires HBD_CLAIM_HEIGHT != 0, i.e. this
				// account has claimed before, so a record must exist.
				// (Row 43: the read is now GetLastClaimStrict via
				// lastClaimOrBlock, so a transient failure blocks instead of
				// reaching here; nil now means no record at all, the
				// inconsistent-state case below, never a read blip.)
				//
				// Carry the accrual forward; do NOT reset hbdAvg and do NOT
				// invent a claim height.
				//
				// A fail-stop retry was tried here and REVERTED: GetLastClaim
				// legitimately returns nil when no claim record exists, so an
				// account with HBD_CLAIM_HEIGHT != 0 against an empty claims
				// collection spins forever. A guaranteed hang is strictly worse
				// than the residual below, and the read gives no way to tell a
				// transient fault from a genuine absence.
				//
				// KNOWN RESIDUAL (review pass 6): this snapshot differs from what
				// a peer with a healthy read writes — it sets hbdAvg=0 and a new
				// claim height, this carries the accrual forward and keeps the
				// old one. HBD_AVG is never rebuilt from the ledger, so the
				// account stays one slot's accrual out of step on this node, and
				// ClaimHBDInterest normalises across the sum of all HBD_AVG, so
				// the next distribution splits slightly differently here.
				// Carrying forward is chosen over zeroing because zeroing
				// discards the whole accumulated window rather than one slot of
				// it. The real fix is giving GetLastClaim an error return so a
				// fault is distinguishable from an absence — an interface change,
				// tracked separately.
				if prevBalRecord != nil {
					A := endBlock - prevBalRecord.HBD_MODIFY_HEIGHT
					hbdAvg = prevBalRecord.HBD_AVG + prevBalRecord.HBD_SAVINGS*int64(A)
				}
				claimHeight = balanceR.HBD_CLAIM_HEIGHT
			}
			// modifyHeight is only set above inside `if exists`, so on the nil
			// path it stays 0 and HBD_MODIFY_HEIGHT persists as 0. The next slot
			// then computes A = endBlock - 0 and inflates HBD_AVG by ~5 orders of
			// magnitude — permanently, since HBD_AVG is never rebuilt from the
			// ledger. Because ClaimHBDInterest normalises across the sum of every
			// account's HBD_AVG, that one account changes the split for ALL of
			// them: a transient GetLastClaim error (it returns nil on ANY Mongo
			// failure) would turn a loud panic into silent cross-node divergence.
			modifyHeight = endBlock
		} else if prevBalRecord != nil {
			//There is a previous balance record
			//HBD_AVG stores an unnormalized cumulative sum (balance * blocks) since the last claim.
			//Accumulate the previous balance's contribution for blocks since last modification.
			A := endBlock - prevBalRecord.HBD_MODIFY_HEIGHT
			hbdAvg = prevBalRecord.HBD_AVG + prevBalRecord.HBD_SAVINGS*int64(A)
			modifyHeight = endBlock
			claimHeight = prevBalRecord.HBD_CLAIM_HEIGHT
		} else {
			modifyHeight = endBlock
			hbdAvg = 0
		}

		newRecord := ledgerDb.BalanceRecord{
			Account:        k,
			BlockHeight:    endBlock,
			Hive:           ledgerBalances["hive"],
			HIVE_CONSENSUS: ledgerBalances["hive_consensus"],
			HBD:            ledgerBalances["hbd"],
			HBD_SAVINGS:    ledgerBalances["hbd_savings"],
			HBD_AVG:        hbdAvg,
		}

		newRecord.HBD_MODIFY_HEIGHT = modifyHeight

		newRecord.HBD_CLAIM_HEIGHT = claimHeight

		// review4 HIGH #95 (B6): a balance write that is silently dropped leaves the
		// next slot's TWAB reading a stale snapshot — and HBD_AVG, HBD_MODIFY_HEIGHT
		// and HBD_CLAIM_HEIGHT are path-dependent accumulators kept ONLY in this
		// snapshot and never rebuilt from the ledger. One lost write therefore
		// permanently mistimes this account's interval, and because ClaimHBDInterest
		// divides by the sum of every account's HBD_AVG, it skews the payout for ALL
		// of them. Records are collected per slot and flushed in a single round trip
		// (UpdateBalanceRecords) under a blocking retry below, so a Mongo failure
		// stalls the slot instead of being swallowed — retries converge because the
		// upserts are deterministic and idempotent.
		pendingBalanceRecords = append(pendingBalanceRecords, newRecord)
		se.LedgerState.DropVirtual(k, func(v ledgerSystem.LedgerUpdate) bool {
			return v.Type == "deposit"
		})
		se.profiler.Record(PhaseUpdateBalancesAccount, time.Since(accountStart))
	}
	// Fail-stop flush of the slot's balance records (see the loop above). A
	// swallowed write here is exactly the failure the 2026-08 halt class was;
	// the batch is deterministic upserts, so a partial write + retry converges.
	blockingRetry(fmt.Sprintf("UpdateBalanceRecords(%d records @%d)", len(pendingBalanceRecords), endBlock), func() error {
		return se.LedgerState.BalanceDb.UpdateBalanceRecords(pendingBalanceRecords)
	})
}

// blockingRetry runs `read` until it returns a nil error, sleeping with
// capped exponential backoff between attempts. It never gives up.
//
// This is the fail-stop primitive for the deterministic state path. A DB
// read that one node completes but another swallows lets the two nodes
// decide a slot/tx outcome differently — a consensus fork. Rather than
// advance on a swallowed error (or panic on a nil result), a node whose DB
// is unavailable simply makes no progress until it recovers (or an operator
// restarts it). Every honest node computes the identical result once its DB
// is reachable. `read` returns nil to stop (success OR a deterministic
// not-found the caller will handle) and a non-nil infra error to keep
// blocking. `what` labels the operation in logs.
//
// (Operator visibility is via logs for now; a health-endpoint surface for
// the stalled state is deferred to the in-flight health PR.)
// frSyncLedgerAmount converts an L1 vsc.fr_sync report into the signed
// hbd_savings delta applied to the fractional-reserve virtual account. A stake
// credits the reserve (+), an unstake debits it (-). stake_amt and unstake_amt
// are magnitudes reported by the gateway and MUST be non-negative; a negative
// field is malformed/malicious and is rejected (ok=false).
//
// GV-H9: the prior inline form `amt = -frSync.UnstakedAmount` silently flipped a
// negative unstake_amt into a positive credit (e.g. {stake_amt:0,
// unstake_amt:-1000} -> +1000), inflating the FR balance with no L1 backing.
func frSyncLedgerAmount(stakedAmount, unstakedAmount int64) (amt int64, ok bool) {
	if stakedAmount < 0 || unstakedAmount < 0 {
		return 0, false
	}
	if stakedAmount > 0 {
		return stakedAmount, true
	}
	// Zero stake -> this is an unstake report; debit the reserve.
	return -unstakedAmount, true
}

// findKeyBlocking reads a TSS key row for a consensus decision (C-R6): a read
// that failed on this node alone (a Mongo blip) blocks and retries, so the
// node does not decide differently from its peers; found=false only when the
// key does not exist. The vsc.tss_commitment and vsc.tss_sign handlers used
// to treat any error as an absent key.
func (se *StateEngine) findKeyBlocking(keyId string) (tss_db.TssKey, bool) {
	var k tss_db.TssKey
	found := false
	blockingRetry("FindKey "+keyId, func() error {
		got, err := se.tssKeys.FindKey(keyId)
		if err != nil {
			if isTransientReadErr(err) {
				return err
			}
			return nil
		}
		k, found = got, true
		return nil
	})
	return k, found
}

func blockingRetry(what string, read func() error, stallHook ...func(time.Duration)) {
	const (
		baseDelay = 100 * time.Millisecond
		maxDelay  = 30 * time.Second
	)
	delay := baseDelay
	stall := time.Duration(0)
	for attempt := 1; ; attempt++ {
		if err := read(); err == nil || isEncodeError(err) {
			if err != nil {
				// Deterministic (see isEncodeError): the same on every node,
				// so giving up keeps them identical; retrying would halt all.
				log.Error("DB op cannot be encoded (same on every node); not retrying", "op", what, "err", err)
				return
			}
			if attempt > 1 {
				log.Error("DB read recovered; resuming slot", "op", what, "attempts", attempt)
				if len(stallHook) > 0 && stall > 0 {
					stallHook[0](stall)
				}
			}
			return
		} else {
			log.Error("DB read failed; halting slot until DB recovers (fail-stop)",
				"op", what, "attempt", attempt, "retryIn", delay.String(), "err", err)
		}
		time.Sleep(delay)
		stall += delay
		if delay < maxDelay {
			if delay *= 2; delay > maxDelay {
				delay = maxDelay
			}
		}
	}
}

// getLedgerRangeOrBlock fail-stops on a GetLedgerRange error. HBD_AVG is a
// path-dependent cumulative sum that lives only in the balance snapshot and
// is never reconstructed from the authoritative ledger, so any slot a node
// skips on a swallowed error is unrecoverable — its TWAB, and therefore its
// slice of the next HBD-interest distribution, drifts permanently from peers
// whose DB was healthy. Blocking until the read succeeds keeps the snapshot
// either correct or unwritten.
func (se *StateEngine) getLedgerRangeOrBlock(account string, start, end uint64, asset string) *[]ledgerDb.LedgerRecord {
	var out *[]ledgerDb.LedgerRecord
	blockingRetry(fmt.Sprintf("GetLedgerRange(%s @%d)", account, end), func() error {
		var err error
		out, err = se.LedgerState.LedgerDb.GetLedgerRange(account, start, end, asset)
		return err
	}, func(d time.Duration) {
		se.profiler.Record(PhaseDbStall, d)
	})
	return out
}

// GetElectionInfoOrBlock is the fail-stop election read. It blocks on an
// infra-level election read error but distinguishes the deterministic "no
// election covers this height yet" (mongo.ErrNoDocuments) — which every honest
// node sees identically and the caller handles via found=false — from a
// transient DB failure, which blocks. This closes the partial-fork in the
// consensus_unstake create/release paths where the prior swallow-the-error
// read returned a zero-value epoch. Exported because the unstake tx handler
// reaches it through the common_types.StateEngine interface.
func (se *StateEngine) GetElectionInfoOrBlock(height uint64) (elections.ElectionResult, bool) {
	var out elections.ElectionResult
	var found bool
	blockingRetry(fmt.Sprintf("GetElectionByHeight(%d)", height), func() error {
		election, err := se.electionDb.GetElectionByHeight(height)
		if err == nil {
			out, found = election, true
			return nil
		}
		if errors.Is(err, mongo.ErrNoDocuments) {
			// Deterministic absence (pre-genesis / no election below height):
			// not an infra failure. Stop retrying; report not-found.
			out, found = elections.ElectionResult{}, false
			return nil
		}
		return err // infra failure → keep blocking
	}, func(d time.Duration) {
		se.profiler.Record(PhaseDbStall, d)
	})
	return out, found
}

// getPendingActionsByEpochOrBlock fail-stops on the pending-actions read used
// to release matured consensus_unstakes. Companion to getElectionByHeightOrBlock
// so the whole release decision is all-or-nothing per slot.
func (se *StateEngine) getPendingActionsByEpochOrBlock(epoch uint64, t ...string) []ledgerDb.ActionRecord {
	var out []ledgerDb.ActionRecord
	blockingRetry(fmt.Sprintf("GetPendingActionsByEpoch(%d)", epoch), func() error {
		var err error
		out, err = se.LedgerState.ActionDb.GetPendingActionsByEpoch(epoch, t...)
		return err
	}, func(d time.Duration) {
		se.profiler.Record(PhaseDbStall, d)
	})
	return out
}

func (se *StateEngine) UpdateRcMap(blockHeight uint64) {
	stopUpdateRcMap := se.profiler.Start(PhaseUpdateRcMap)
	defer stopUpdateRcMap()
	records := make([]rcDb.RcRecord, 0, len(se.RcMap))
	// 0.18.0 (RC-TREADMILL-1): a slot that charged an account nothing does not
	// touch its RC record. Re-stamping the record here re-anchors the return
	// schedule for the account's whole frozen total, and for a total small
	// enough that CalculateFrozenBal's (total * elapsed / RC_RETURN_PERIOD)
	// truncates to zero, that throws away every RC it would have regained.
	// From 0.18.0 ChargeRc no longer records an uncharged payer, so this is
	// also the belt on any other path that leaves a zero in the map.
	active := se.ActiveConsensusVersion(blockHeight)
	skipUncharged := consensusversion.UnaffordableRcNotChargedActive(active)
	// RC-CEILING-OVERHANG-1 (0.18.0): the return is applied to the stored
	// amount capped at the account's ceiling, the same view every reader of its
	// RC now takes (rcSystem.EffectiveFrozenBal). Without it the write would
	// carry forward a total the reads have already stopped charging it for.
	capFrozen := consensusversion.FrozenRcCappedAtCeilingActive(active)
	for k, v := range se.RcMap {
		if skipUncharged && v == 0 {
			continue
		}
		rcAccountStart := time.Now()
		//Get the last rc record
		// RC-GETRECORD-ERR-1: fail-stop on a transient read (a read error
		// used to read as "no prior record", dropping the frozen RC carried
		// from earlier blocks from this node's checkpoint for good).
		var rcRecord rcDb.RcRecord
		blockingRetry("rcDb.GetRecord("+k+")", func() error {
			r, err := se.rcDb.GetRecord(k, blockHeight-1)
			if err != nil && !isDeterministicReadMiss(err) {
				return err
			}
			rcRecord = r
			if err != nil {
				rcRecord = rcDb.RcRecord{}
			}
			return nil
		})

		// The account's ceiling: its balance (+ free amount for Hive accounts).
		// Read before the frozen total is carried forward, because from 0.18.0
		// it is also what that total is capped at.
		// VR2-17: read the network-resolved allowance, NOT the params global.
		// This site is a per-slot consensus path (it clamps the persisted RC
		// checkpoint), so a stale value here would silently disagree with the
		// budget CanConsume computed in the same block.
		balAmt := se.LedgerSystem.GetBalance(k, blockHeight, "hbd")
		if strings.HasPrefix(k, "hive:") {
			balAmt = balAmt + se.RcSystem.HiveFreeAmount
		}

		var rcBal int64
		if rcRecord.BlockHeight == 0 {
			rcBal = v
		} else {
			frozeAmt := rcSystem.EffectiveFrozenBal(rcRecord.BlockHeight, rcRecord.Amount, balAmt, blockHeight, capFrozen)

			rcBal = frozeAmt + v
		}

		// Cap rcBal to the user's actual balance (+ free amount for Hive accounts)
		// to prevent frozen RC from accumulating beyond what the user owns.
		if rcBal > balAmt {
			rcBal = balAmt
		}
		if rcBal < 0 {
			rcBal = 0
		}

		records = append(records, rcDb.RcRecord{Account: k, BlockHeight: blockHeight, Amount: rcBal})
		se.profiler.Record(PhaseUpdateRcMapAccount, time.Since(rcAccountStart))
	}
	// Single round trip for the whole slot's RC map, under a fail-stop retry:
	// the caller clears this slot's in-memory consumption right after, so a
	// dropped write loses the accounting with nothing to rebuild it from
	// (unlike balances, RCs are not a fold of an append-only log). RC gates
	// transaction admission, so a node that under-counts admits transactions
	// its peers reject. Retries converge — the upserts are deterministic.
	blockingRetry(fmt.Sprintf("rcDb.SetRecords(%d records @%d)", len(records), blockHeight), func() error {
		return se.rcDb.SetRecords(records)
	})
}

// Append a contract output to the output map
func (se *StateEngine) AppendOutput(contractId string, out ContractResult) {
	se.appendOutput(contractId, out, false)
}

// appendOutput appends one result to its contract's output for the block.
// With bounded (consensus 0.16.0) a failed result is kept
// inside params.MAX_CONTRACT_OUTPUT_BYTES (boundFailedResult); one that no
// longer fits at all is not added: the transaction's failure stays in the
// block's ledger record and the node's transaction index. A successful result
// was checked before its state was committed (slotObjectsOverBound).
func (se *StateEngine) appendOutput(contractId string, out ContractResult, bounded bool) {
	if se.contractOutputBytes == nil {
		se.contractOutputBytes = make(map[string]int)
	}
	if bounded && !out.Success {
		var fits bool
		out, fits = boundFailedResult(out, se.contractOutputBytes[contractId])
		if !fits {
			return
		}
	}
	if se.ContractResults[contractId] == nil {
		se.ContractResults[contractId] = make([]ContractResult, 0)
	}
	se.ContractResults[contractId] = append(se.ContractResults[contractId], out)
	se.contractOutputBytes[contractId] += contractResultBytes(out)
}

// ensureTempOutput gives contractId a temporary output when it has none in
// this block yet, at the metadata and state it had before the transaction,
// so MakeOutputs records a failed call's result for a contract whose state
// did not change.
func (se *StateEngine) ensureTempOutput(contractId string, meta contracts.ContractMetadata, stateCid string) {
	if _, exist := se.TempOutputs[contractId]; !exist {
		se.TempOutputs[contractId] = &contract_session.TempOutput{
			Metadata:  meta,
			Cid:       stateCid,
			Deletions: make(map[string]bool),
			Cache:     make(map[string][]byte),
		}
	}
}

func (se *StateEngine) Flush() {
	stopFlush := se.profiler.Start(PhaseFlush)
	defer stopFlush()
	se.ContractResults = make(map[string][]ContractResult)
	se.contractOutputBytes = make(map[string]int)
	se.TempOutputs = make(map[string]*contract_session.TempOutput)
	se.TxOutput = make(map[string]TxOutput)
	se.TxOutIds = make([]string, 0)
	se.firstTxHeight = 0
}

// If there is transactions in the queue, use the last vsc block height to resume
// If not continue parsing from lastBlk
// Need to test
func (se *StateEngine) SaveBlockHeight(lastBlk uint64, lastSavedBlk uint64) uint64 {
	stopSaveBlockHeight := se.profiler.Start(PhaseSaveBlockHeight)
	defer stopSaveBlockHeight()

	if lastBlk == 0 || lastSavedBlk == 0 {
		return lastSavedBlk
	}
	var outputExists bool
	for _, _ = range se.TxOutput {
		outputExists = true
		break
	}
	if outputExists {
		vscRecord, _ := se.vscBlocks.GetBlockByHeight(lastBlk)
		if vscRecord != nil {
			if lastSavedBlk != uint64(vscRecord.SlotHeight) {
				return uint64(vscRecord.SlotHeight) + 1
			} else {
				return lastSavedBlk
			}
		} else {
			if se.firstTxHeight == 0 {
				return lastSavedBlk
			}
			return se.firstTxHeight - 1
		}
	} else {
		return lastBlk
	}

	// if len(se.TxBatch) > 0 {
	// } else {
	// 	return lastBlk
	// }
}

func (se *StateEngine) DataLayer() common_types.DataLayer {
	return se.da
}

func (se *StateEngine) GetContractInfo(id string, height uint64) (contracts.Contract, bool) {
	contractInfo, err := se.contractDb.ContractById(id, height)

	if err == mongo.ErrNoDocuments {
		return contracts.Contract{}, false
	} else if err != nil {
		return contracts.Contract{}, false
	}

	return contractInfo, true
}

func (se *StateEngine) Commit() {

}

func (se *StateEngine) Init() error {
	initStart := time.Now()
	defer func() {
		se.profiler.Record(PhaseInit, time.Since(initStart))
		seprofLog.Info("state engine init", "duration", time.Since(initStart).String())
	}()

	// One-time migration: deprecate any active keys that pre-date the expiry system.
	// These keys have no ExpiryEpoch and would otherwise reshare forever.
	// deprecated_height=0 means no retirement clock — they stay deprecated until renewed.
	if err := se.tssKeys.DeprecateLegacyKeys(); err != nil {
		tssLog.Warn("DeprecateLegacyKeys failed during init", "err", err)
	}

	// Warm the pendulum FeedTracker before the block consumer starts so the
	// in-memory rolling state (signature window + MA ring + per-witness
	// quotes) matches long-running peers. Without warmup, the first ~300
	// blocks after a restart expose a partial MA to the swap applier and
	// contract env keys — different across nodes that started at different
	// heights, which forks any contract that consumes those values.
	//
	// Failure here is non-fatal: the tracker stays unwarmed, callers see
	// Warmed()=false and degrade gracefully (applier rejects swaps with
	// errSnapshotUnavailable; env returns nil) until natural ingest fills
	// both rings ~400 blocks later.
	if se.pendulumFeed != nil && se.hiveBlocks != nil {
		if err := se.pendulumFeed.Warmup(se.hiveBlocks); err != nil {
			log.Warn("pendulum feed warmup failed; tracker will warm organically", "err", err)
		}
	}

	// One-time bootstrap: seed latestSettledEpoch on networks that pre-date
	// inlined settlement, so an in-place upgrade doesn't deadlock the election
	// proposer's canHold gate. No-op on fresh chains and after the first seed.
	se.seedPendulumSettlement()

	return nil
}

func (se *StateEngine) Start() *promise.Promise[any] {

	return nil
}

func (se *StateEngine) Stop() error {
	return nil
}

func (se *StateEngine) SystemConfig() systemconfig.SystemConfig {
	return se.sconf
}

// LastProcessedHeight returns the height of the most recent Hive block this
// state engine has fully processed. Returns 0 before the first ProcessBlock.
//
// Block producer compose paths use this — through WaitForProcessedHeight —
// to ensure consensus-critical reads (settlement bonds, bucket balance,
// epoch reductions) see all writes flushed by ProcessBlock(slotHeight).
// Without this barrier, an async producer tick or an early-arriving p2p
// signing request can read mid-flush state and produce a divergent CID.
func (se *StateEngine) LastProcessedHeight() uint64 {
	if se == nil {
		return 0
	}
	return se.lastProcessedHeight.Load()
}

// SetLastProcessedHeightForTest sets the processed height (tests only).
func (se *StateEngine) SetLastProcessedHeightForTest(h uint64) { se.lastProcessedHeight.Store(h) }

// WaitForProcessedHeight blocks until LastProcessedHeight >= height, the
// context is canceled, or the deadline elapses. Polls every 25ms; the
// caller's context bounds the overall wait.
//
// Returns nil on success or the context's error on cancel/deadline. The
// poll interval is short enough (Hive blocks every 3s, slot ~30s) that
// catch-up is observed near-immediately under healthy operation; the
// timeout exists only to protect against a stuck state engine.
func (se *StateEngine) WaitForProcessedHeight(ctx context.Context, height uint64) error {
	if se == nil {
		return nil
	}
	if se.lastProcessedHeight.Load() >= height {
		return nil
	}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if se.lastProcessedHeight.Load() >= height {
				return nil
			}
		}
	}
}

// PendulumFeedTracker returns the Magi pendulum sole-HIVE / HBD-APR oracle tracker (may be nil in tests).
func (se *StateEngine) PendulumFeedTracker() *pendulumoracle.FeedTracker {
	if se == nil {
		return nil
	}
	return se.pendulumFeed
}

// PendulumApplier implements common_types.StateEngine. Returns the swap-time
// applier wired during construction; nil-safe.
func (se *StateEngine) PendulumApplier() wasm_context.PendulumApplier {
	if se == nil {
		return nil
	}
	return se.pendulumApplier
}

// PendulumOracleEnv implements common_types.StateEngine: values merged into wasm contract env (system.get_env).
func (se *StateEngine) PendulumOracleEnv() map[string]interface{} {
	if se == nil || se.pendulumFeed == nil {
		return nil
	}
	// Withhold env keys until the tracker is warm. The exposed values
	// include the moving average and trusted-witness group, both of which
	// diverge across nodes during the warmup window — any contract that
	// reads them and writes derived state would fork the chain.
	if !se.pendulumFeed.Warmed() {
		return nil
	}
	s := se.pendulumFeed.LastTick()
	// All numeric values are integer-typed: HBD-per-HIVE prices in basis
	// points (BpsScale = 1.0); the wasm host serializer renders them as
	// integer strings.
	m := map[string]interface{}{
		"pendulum.hbd_interest_rate_bps":  s.HBDInterestRateBps,
		"pendulum.hbd_interest_rate_ok":   s.HBDInterestRateOK,
		"pendulum.trusted_hive_price_bps": s.TrustedHivePriceBps,
		"pendulum.trusted_hive_mean_ok":   s.TrustedHiveOK,
		"pendulum.hive_moving_avg_bps":    s.HiveMovingAvgBps,
		"pendulum.hive_ma_ok":             s.HiveMovingAvgOK,
		"pendulum.tick_block_height":      s.TickBlockHeight,
	}
	if len(s.TrustedWitnessGroup) > 0 {
		m["pendulum.trusted_witness_group"] = append([]string(nil), s.TrustedWitnessGroup...)
	}
	return m
}

// PendulumEnvAt returns the pendulum oracle env a contract sees at the given
// chain-active consensus version. From 0.20.0 (PendulumAprWithheldActive) the
// HBD APR keys read 0 / false on every node: the tracker keeps a witness's APR
// in memory from its last properties publish, so a restarted node and a
// long-running node disagreed and a contract reading the key split the block.
// The other keys are unchanged. The chain's call and the dry run both use it.
func PendulumEnvAt(env map[string]interface{}, active consensusversion.Version) map[string]interface{} {
	if env == nil || !consensusversion.PendulumAprWithheldActive(active) {
		return env
	}
	out := make(map[string]interface{}, len(env))
	for k, v := range env {
		out[k] = v
	}
	out["pendulum.hbd_interest_rate_bps"] = 0
	out["pendulum.hbd_interest_rate_ok"] = false
	return out
}

// resolveRcHiveFreeAmount returns the network's free-RC allowance from SystemConfig,
// falling back to the production default when sconf is absent (tests construct a
// StateEngine without one). VR2-17: this is the single place the value enters the
// RC subsystem, so every reader downstream shares one network-derived number.
func resolveRcHiveFreeAmount(sconf systemconfig.SystemConfig) int64 {
	if sconf == nil {
		return params.RC_HIVE_FREE_AMOUNT
	}
	return sconf.RcHiveFreeAmount()
}

func New(sconf systemconfig.SystemConfig, da *DataLayer.DataLayer,
	witnessesDb witnesses.Witnesses,
	electionsDb elections.Elections,
	contractDb contracts.Contracts,
	contractStateDb contracts.ContractState,
	txDb transactions.Transactions,
	ledgerDb ledgerDb.Ledger,
	balanceDb ledgerDb.Balances,
	hiveBlocks hive_blocks.HiveBlocks,
	interestClaims ledgerDb.InterestClaims,
	vscBlocks vscBlocks.VscBlocks,
	actionDb ledgerDb.BridgeActions,
	rcDb rcDb.RcDb,
	nonceDb nonces.Nonces,
	tssKeys tss_db.TssKeys,
	tssCommitments tss_db.TssCommitments,
	tssRequests tss_db.TssRequests,
	governanceDb governance_db.Governance,
	poaSeatsDb poaseats.PoaSeats,
	pendulumSettlementsDb pendulum_settlements.PendulumSettlements,
	consensusStateDb consensus_state.ConsensusState,
	wasm *wasm_runtime.Wasm,
	identityConfig common.IdentityConfig,
) *StateEngine {

	ls := ledgerSystem.New(balanceDb, ledgerDb, interestClaims, actionDb, sconf)

	// {
	// 	BalanceDb: balanceDb,
	// 	LedgerDb:  ledgerDb,
	// 	ClaimDb:   interestClaims,
	// 	ActionsDb: actionDb,
	// 	log:       logger,
	// }

	ledgerState := &ledgerSystem.LedgerState{
		Oplog:           make([]ledgerSystem.OpLogEvent, 0),
		VirtualLedger:   make(map[string][]ledgerSystem.LedgerUpdate),
		GatewayBalances: make(map[string]uint64),
		BlockHeight:     0,
		LedgerDb:        ledgerDb,
		ActionDb:        actionDb,
		BalanceDb:       balanceDb,
	}

	se := &StateEngine{
		sconf:                         sconf,
		TxOutput:                      make(map[string]TxOutput),
		ContractResults:               make(map[string][]ContractResult),
		TempOutputs:                   make(map[string]*contract_session.TempOutput),
		TxOutIds:                      make([]string, 0),
		safetyEvidenceSeen:            make(map[string]uint64),
		seenProposalBySlotProposer:    make(map[string]string),
		slashIncidentBpsBySlotAccount: make(map[string]int),

		da: da,
		// db: db,

		witnessDb:      witnessesDb,
		electionDb:     electionsDb,
		contractDb:     contractDb,
		contractState:  contractStateDb,
		hiveBlocks:     hiveBlocks,
		vscBlocks:      vscBlocks,
		claimDb:        interestClaims,
		txDb:           txDb,
		rcDb:           rcDb,
		nonceDb:        nonceDb,
		RcSystem:       rcSystem.New(rcDb, ls, resolveRcHiveFreeAmount(sconf)),
		RcMap:          make(map[string]int64),
		tssRequests:    tssRequests,
		tssCommitments: tssCommitments,
		tssKeys:        tssKeys,
		governanceDb:   governanceDb,
		poaSeats:       poaSeatsDb,

		consensusState:   consensusStateDb,
		consensusRuntime: NewConsensusRuntime(),

		wasm: wasm,

		// LedgerExecutor: &ledgerSystem.LedgerExecutor{
		// 	VirtualLedger: make(map[string][]ledgerSystem.LedgerUpdate),
		// 	Ls:            ls,
		// },
		LedgerSystem: ls,
		LedgerState:  ledgerState,

		pendulumFeed:          pendulumoracle.NewFeedTracker(sconf.OnMainnet()),
		pendulumSettlementsDb: pendulumSettlementsDb,
		balanceDb:             balanceDb,
		profiler:              newProfiler(),
	}
	if identityConfig != nil {
		se.selfHiveUsername = identityConfig.Get().HiveUsername
	}

	// RC-CEILING-OVERHANG-1 (0.18.0): the RC system decides whether an
	// account's frozen total is capped at its ceiling before the return is
	// applied to it, and that is a consensus rule, so it reads the version the
	// same way every other rule does — through the engine's fail-stop election
	// read. Wired here rather than passed to rcSystem.New because the resolver
	// is a method on the engine being built. The transaction pool and the block
	// producer are handed this same RcSystem (cmd/vsc-node/main.go), so they
	// price an account exactly as the engine does.
	se.RcSystem.ConsensusAt = se.ActiveConsensusVersion

	se.pendulumGeometry = pendulumoracle.NewGeometryComputer(
		&pendulumPoolReserveReader{
			states: &liveContractStateKeyReader{
				contractState: se.contractState,
				da:            se.da,
			},
		},
		&pendulumCommitteeBondReader{se: se},
	)
	// On mainnet the 2026-06 swap-fee overcharge fix is gated to a coordinated
	// activation height so witnesses can upgrade across the rollout window
	// without diverging; testnet/devnet run the fix immediately (height 0).
	pendulumCfg := pendulumwasm.DefaultConfig()
	if sconf.OnMainnet() {
		pendulumCfg.ActivationHeight = params.PENDULUM_FEE_FIX_HEIGHT
	}
	// THORChain-rule swap fee (full slip fee, protocol tier as the floor): inert
	// (0) on every network until a height is pinned in the consensus params.
	pendulumCfg.SlipParityHeight = sconf.ConsensusParams().PendulumSlipParityHeight
	// The StableSwap listings (0.13.0): only these pools price on the stable
	// curve, and only for their listed pair, amplification and decimals.
	pendulumCfg.StablePoolAt = func(contractID string, h uint64) (pendulumwasm.StableListing, bool) {
		p, ok := sconf.StablePoolAt(contractID, h)
		if !ok {
			return pendulumwasm.StableListing{}, false
		}
		return pendulumwasm.StableListing{
			Amp: p.Amp, Asset0: p.Asset0, Decimals0: p.Decimals0, Asset1: p.Asset1, Decimals1: p.Decimals1,
		}, true
	}
	// The approved pool builds (0.21.0): a pool running one may swap whatever its
	// id. Only the swap gate reads them; the geometry below keeps to the
	// collateral id list.
	pendulumCfg.PoolBuildsAt = func(h uint64) []wasm_context.ContractBuild {
		var out []wasm_context.ContractBuild
		for _, b := range sconf.PendulumPoolBuildsAt(h) {
			out = append(out, wasm_context.ContractBuild{Runtime: b.Runtime, Code: b.Code})
		}
		return out
	}
	se.pendulumApplier = pendulumwasm.New(
		&liveGeometryReader{
			computer: se.pendulumGeometry,
			feed:     se.pendulumFeed,
			// Geometry takes the COLLATERAL list, not the swap gate: P trusts
			// each pool's self-reported reserve, so only DAO-owned pools
			// running reviewed code belong here. A community pool may trade
			// (next closure) without its reserve backing the fee split.
			whitelist:         func(h uint64) []string { return sconf.PendulumCollateralPoolsAt(h) },
			effectiveStakeNum: 2,
			effectiveStakeDen: 3,
		},
		func(h uint64) []string { return sconf.PendulumPoolWhitelistAt(h) },
		se.ActiveConsensusVersion, // gates the LP minimum-floor on consensus 0.2.0
		pendulumCfg,
	)

	return se
}

// SlashReverseSink receives governance-submitted wrongful-slash cancellation
// requests observed on L1 and queues them for inclusion in a future block. The
// witness-local governance pool (block-producer's PendingGovernanceOps)
// satisfies this. Kept as a narrow interface so the state engine does not
// import the block-producer (avoids an import cycle) and so non-producer paths
// can leave it nil.
type SlashReverseSink interface {
	EnqueueSlashReverse(rec safetyslash.SafetySlashReverseRecord) bool
}

// SetSlashReverseSink wires the governance pool that L1-observed
// vsc.safety_slash_reverse requests are enqueued into. Called once at
// construction by the block producer (which owns the pool). Idempotent;
// safe to leave unset on indexer/test paths (the L1 handler no-ops on nil).
func (se *StateEngine) SetSlashReverseSink(sink SlashReverseSink) {
	if se == nil {
		return
	}
	se.slashReverseSink = sink
}

// applyPrincipalSlashForProvableEvidence debits HIVE_CONSENSUS for a single
// evidence line. Currently invoked only by block-production safety detectors
// (double-block-sign and invalid-block-proposal); other on-chain signals like
// TSS blame and oracle quote divergence are routed to the liveness path
// instead — see modules/incentive-pendulum/safety_slash/policy.go.
// Uses the shared delayed-burn policy so behaviour stays uniform if
// additional provable detectors are added later.
func (se *StateEngine) applyPrincipalSlashForProvableEvidence(
	accountHive string,
	slashBps int,
	txID string,
	blockHeight uint64,
	evidenceKind string,
) ledgerSystem.LedgerResult {
	if se == nil || se.LedgerSystem == nil {
		return ledgerSystem.LedgerResult{Ok: false, Msg: "state engine or ledger not configured"}
	}
	return se.LedgerSystem.SafetySlashConsensusBond(ledgerSystem.SafetySlashConsensusParams{
		Account:         accountHive,
		SlashBps:        slashBps,
		TxID:            txID,
		BlockHeight:     blockHeight,
		EvidenceKind:    evidenceKind,
		BurnDelayBlocks: se.safetySlashBurnDelayBlocks(blockHeight),
	})
}

// safetySlashBurnDelayBlocks returns the pending-burn challenge-window length for
// a new safety slash occurring at slashHeight. On mainnet it is the version-gated
// production window: 3 days, or 7 days once the CHAIN-ACTIVE consensus version
// reaches 0.3.0 (consensusversion.SafetySlashBurnDelay7dActive) — there is NO env
// override on mainnet. Off mainnet ONLY (devnet/testnet), the integration-test
// harness may override the window via the VSC_SLASH_BURN_DELAY env var (parsed as
// a uint64 number of blocks), clamped to params.MaxSafetySlashBurnDelayBlocks, so
// tests can either mature the residual fast (reserve-destination proof) or hold it
// pending long enough to post a wrongful-slash reversal (governance-reverse
// proof). A missing/blank/unparseable value falls back to the version-gated
// production window.
//
// The 7-day window is gated on the consensus version (NOT a raw height) so it
// flips in lockstep with the v0.3.0 governance slash_restore op it backs and a
// laggard is excluded from the committee rather than forking across a height. The
// version is resolved at the slash's OWN height so the stored maturity
// (slashHeight + delay) recomputes identically on replay.
func (se *StateEngine) safetySlashBurnDelayBlocks(slashHeight uint64) uint64 {
	if se != nil && se.sconf != nil && !se.sconf.OnMainnet() {
		if raw := strings.TrimSpace(os.Getenv("VSC_SLASH_BURN_DELAY")); raw != "" {
			if parsed, err := strconv.ParseUint(raw, 10, 64); err == nil {
				if parsed > params.MaxSafetySlashBurnDelayBlocks {
					parsed = params.MaxSafetySlashBurnDelayBlocks
				}
				return parsed
			}
		}
	}
	// electionDb is required to resolve the chain-active version; on the rare test
	// paths without it, fall back to the 3-day default (safe, matches pre-0.3.0).
	if se != nil && se.electionDb != nil {
		if consensusversion.SafetySlashBurnDelay7dActive(se.ActiveConsensusVersion(slashHeight)) {
			return params.SafetySlashBurnDelay7dBlocks
		}
		return params.SafetySlashBurnDelay3dBlocks
	}
	return safetyslash.DefaultSafetySlashBurnDelayBlocks
}

func (se *StateEngine) evidenceKey(accountHive, kind string) string {
	return normalizeHiveAccount(accountHive) + "|" + kind
}

func (se *StateEngine) evidenceSeenKey(accountHive, kind, evidenceID string) string {
	return se.evidenceKey(accountHive, kind) + "|" + evidenceID
}

// slotProposerKey builds the in-memory map / incident key for a
// (slot, proposer) pair as "slotHeightDecimal|normalizedAccount". This is the
// single source of truth for the format consumed by slashForEvidenceIfPolicyAllows
// (incident cap) and inverted by slotHeightFromSlotKey (prune). The double-sign
// detector and rehydrateDoubleSignMap MUST use it so a restarted node and a
// continuously-running node produce byte-identical keys.
func slotProposerKey(slotHeight uint64, account string) string {
	return strconv.FormatUint(slotHeight, 10) + "|" + normalizeHiveAccount(account)
}

// recordFirstSeenProposal records blockCID as the first proposal observed for
// (slotHeight, account) when none is recorded yet (first-seen-wins). It returns
// the previously-recorded CID and whether one already existed, letting the
// caller detect equivocation (existed && prev != blockCID). It never overwrites
// an existing entry, so a duplicate or conflicting later proposal leaves the
// reference unchanged. Shared by the live detector and the startup rehydrate so
// both seed identically.
func (se *StateEngine) recordFirstSeenProposal(
	slotHeight uint64,
	account, blockCID string,
) (prev string, existed bool) {
	if se.seenProposalBySlotProposer == nil {
		se.seenProposalBySlotProposer = make(map[string]string)
	}
	key := slotProposerKey(slotHeight, account)
	prev, existed = se.seenProposalBySlotProposer[key]
	if !existed {
		se.seenProposalBySlotProposer[key] = blockCID
	}
	return prev, existed
}

// rehydrateDoubleSignMap re-seeds seenProposalBySlotProposer for the slot in
// progress at resumeHeight. On a warm restart the node resumes from a persisted
// checkpoint that is NOT guaranteed to sit on a slot boundary (SaveBlockHeight
// returns the raw block height whenever the last produced block carried no
// executable txs), so it can land past a producer's first proposal but before a
// competing second one in the same slot. Blocks below resumeHeight are never
// replayed, so without this the first ref is lost and the later equivocation
// escapes detection — diverging this replica's ledger from peers that never
// restarted. We replay ONLY the first-seen-wins seeding over the already-
// processed portion of the current slot, [slotStart, resumeHeight-1]: no
// validation, no slashing, no ledger writes — purely reconstructing the
// in-memory map a continuously-running node would already hold. Idempotent: a
// later normal ExecuteTx of those same ops only re-confirms the existing ref.
func (se *StateEngine) rehydrateDoubleSignMap(resumeHeight uint64) {
	if se == nil || se.hiveBlocks == nil || resumeHeight == 0 {
		return
	}
	slotStart := CalculateSlotInfo(resumeHeight).StartHeight
	if slotStart >= resumeHeight {
		// Resuming exactly at a slot boundary: the whole slot is replayed
		// normally, so there is nothing already-processed to recover.
		return
	}
	// All blocks in [slotStart, resumeHeight-1] belong to the same slot, so the
	// scheduled producer is resolved once. Empty means no schedule is known for
	// this slot yet (e.g. fresh sync) — nothing to seed.
	scheduled := se.scheduledProducer(slotStart)
	if scheduled == "" {
		return
	}
	blocks, err := se.hiveBlocks.FetchStoredBlocks(slotStart, resumeHeight-1)
	if err != nil {
		log.Warn("double-sign map rehydrate: fetch failed (continuing without it)",
			"slot", slotStart, "resume", resumeHeight, "err", err)
		return
	}
	seeded := 0
	for _, blk := range blocks {
		seeded += se.seedProposalsFromStoredBlock(blk, scheduled)
	}
	if seeded > 0 {
		log.Info("double-sign map rehydrated after restart",
			"slot", slotStart, "fromHeight", slotStart, "toHeight", resumeHeight-1, "entries", seeded)
	}
}

// scheduledProducer returns the account scheduled to produce the slot starting
// at slotHeight, or "" if none is found. Mirrors the schedule lookup the
// produce_block handler uses for its auth gate.
func (se *StateEngine) scheduledProducer(slotHeight uint64) string {
	for _, slot := range se.GetSchedule(slotHeight) {
		if slot.SlotHeight == slotHeight {
			return slot.Account
		}
	}
	return ""
}

// seedProposalsFromStoredBlock replays ONLY the double-sign detector's
// first-seen seeding for one stored Hive block: it mirrors the produce_block
// parse + scheduled-producer auth gate + slot key in ProcessBlock and must stay
// in sync with that handler. scheduledAccount is the producer scheduled for the
// block's slot (passed in so the caller resolves the schedule once). Returns the
// number of newly-seeded map entries.
func (se *StateEngine) seedProposalsFromStoredBlock(block hive_blocks.HiveBlock, scheduledAccount string) int {
	slotHeight := CalculateSlotInfo(block.BlockNumber).StartHeight
	seeded := 0
	for _, tx := range block.Transactions {
		if len(tx.Operations) == 0 {
			continue
		}
		op := tx.Operations[0]
		if op.Type != "custom_json" {
			continue
		}
		cjId, _ := op.Value["id"].(string)
		cjJson, cjJsonOk := op.Value["json"].(string)
		if cjId != "vsc.produce_block" || !cjJsonOk {
			continue
		}
		requiredAuths := common.ArrayToStringArray(op.Value["required_auths"])
		if len(requiredAuths) == 0 || requiredAuths[0] != scheduledAccount {
			continue
		}
		parsedBlock := TxProposeBlock{}
		if err := json.Unmarshal([]byte(cjJson), &parsedBlock); err != nil {
			continue
		}
		if _, existed := se.recordFirstSeenProposal(slotHeight, requiredAuths[0], parsedBlock.SignedBlock.Block); !existed {
			seeded++
		}
	}
	return seeded
}

// slotHeightFromSlotKey extracts the slot height encoded as the decimal
// prefix of a slot-keyed in-memory map entry. Slot keys produced by the
// detector and slashForEvidenceIfPolicyAllows use the format
// "slotHeightDecimal|account"; this helper inverts that for prune logic.
// Returns 0 if the key is malformed (which trips the pruner into deleting
// the entry, since 0 is always <= the finalized slot threshold).
func slotHeightFromSlotKey(k string) uint64 {
	sep := strings.IndexByte(k, '|')
	if sep < 0 {
		return 0
	}
	h, err := strconv.ParseUint(k[:sep], 10, 64)
	if err != nil {
		return 0
	}
	return h
}

// pruneSafetySlotMaps drops entries from the per-slot in-memory maps
// whose slot is at or before finalizedSlotHeight. Called from the slot
// transition path so the maps stay bounded by the active slot horizon
// instead of growing for the lifetime of the validator process.
//
// Replay safety: nothing on the consensus path depends on a stale slot
// remaining in either map. seenProposalBySlotProposer is a first-seen-
// wins record of "did this account already propose for this slot?" and
// is irrelevant once the slot has finalized; slashIncidentBpsBySlotAccount
// is a correlated-cap accumulator scoped to a single incident. Re-entering
// either map for a finalized slot would only happen if we replayed an
// already-applied slash, in which case the deterministic ledger ids in
// SafetySlashConsensusBond upsert and converge regardless.
func (se *StateEngine) pruneSafetySlotMaps(finalizedSlotHeight uint64) {
	if se == nil {
		return
	}
	for k := range se.seenProposalBySlotProposer {
		if slotHeightFromSlotKey(k) <= finalizedSlotHeight {
			delete(se.seenProposalBySlotProposer, k)
		}
	}
	for k := range se.slashIncidentBpsBySlotAccount {
		if slotHeightFromSlotKey(k) <= finalizedSlotHeight {
			delete(se.slashIncidentBpsBySlotAccount, k)
		}
	}
}

// pruneSafetyEvidenceSeen drops entries from the dedup map that were
// recorded more than (2 * MaxSafetySlashBurnDelayBlocks) blocks before
// currentHeight. The window is intentionally conservative: a reversed
// slash plus a re-slash for the same evidence at the burn-delay boundary
// must remain dedup-protected, but anything beyond twice the maximum
// configurable delay cannot still be in flight.
//
// safetyEvidenceSeen is documented as a backstop; replay safety is
// guaranteed by deterministic ledger ids in SafetySlashConsensusBond +
// Mongo upsert semantics, so even a fully-empty map cannot cause a double
// debit. The prune is a memory hygiene measure.
func (se *StateEngine) pruneSafetyEvidenceSeen(currentHeight uint64) {
	if se == nil || se.safetyEvidenceSeen == nil {
		return
	}
	keepWindow := 2 * params.MaxSafetySlashBurnDelayBlocks
	if currentHeight <= keepWindow {
		return
	}
	threshold := currentHeight - keepWindow
	for k, h := range se.safetyEvidenceSeen {
		if h < threshold {
			delete(se.safetyEvidenceSeen, k)
		}
	}
}

// recordEvidenceAndShouldSlash returns true when this is the first time we
// have observed this (account, kind, evidenceID) tuple in the current process
// lifetime. Replay-safe even when this map is empty (e.g. after restart):
// SafetySlashConsensusBond derives deterministic ledger ids from the same
// inputs, and the underlying Mongo store upserts by id, so a redundant call
// rewrites the same row instead of double-debiting.
func (se *StateEngine) recordEvidenceAndShouldSlash(accountHive, kind, evidenceID string, blockHeight uint64) bool {
	if se == nil {
		return false
	}
	if se.safetyEvidenceSeen == nil {
		se.safetyEvidenceSeen = make(map[string]uint64)
	}
	acct := normalizeHiveAccount(accountHive)
	id := strings.TrimSpace(evidenceID)
	if acct == "" || strings.TrimSpace(kind) == "" || id == "" {
		// Reject blank account/kind/evidence id. Every detector passes a
		// non-empty, deterministic evidence id; a blank id is a programming
		// error, and falling back to the block height (the previous behavior)
		// would collapse distinct evidence at the same height into one dedup
		// entry. Refuse to slash rather than mask the bug.
		return false
	}
	seenKey := se.evidenceSeenKey(acct, kind, id)
	if seenH, ok := se.safetyEvidenceSeen[seenKey]; ok && seenH <= blockHeight {
		return false
	}
	se.safetyEvidenceSeen[seenKey] = blockHeight
	return true
}

// slashForEvidenceIfPolicyAllows is the single policy-enforcing entrypoint
// every detector calls. incidentKey, when non-empty, correlates multiple
// evidence kinds that arose from the same on-chain incident (today: the
// (slot, account) tuple for block-production faults). When the running total
// for an incident already exceeds CorrelatedSlashCapBps, the additional
// evidence is recorded but does not produce a further ledger debit.
func (se *StateEngine) slashForEvidenceIfPolicyAllows(
	accountHive, kind, evidenceID, txID string,
	blockHeight uint64,
	incidentKey string,
) ledgerSystem.LedgerResult {
	if se == nil {
		return ledgerSystem.LedgerResult{Ok: false, Msg: "state engine not configured"}
	}
	if se.sconf == nil || !se.sconf.ConsensusParams().SafetySlashActive(blockHeight) {
		// Principal slashing inert until the per-network activation height is
		// reached (params.SafetySlashActive / SafetySlashActivationHeight).
		// Detectors still run and log; they just don't debit the consensus bond.
		return ledgerSystem.LedgerResult{Ok: false, Msg: "safety slashing disabled"}
	}
	if !se.recordEvidenceAndShouldSlash(accountHive, kind, evidenceID, blockHeight) {
		return ledgerSystem.LedgerResult{Ok: false, Msg: "duplicate evidence"}
	}
	rawBps := safetyslash.SlashBpsForEvidenceKind(kind)
	if rawBps <= 0 {
		return ledgerSystem.LedgerResult{Ok: false, Msg: "unsupported evidence kind"}
	}
	bps := rawBps
	if incidentKey != "" {
		if se.slashIncidentBpsBySlotAccount == nil {
			se.slashIncidentBpsBySlotAccount = make(map[string]int)
		}
		already := se.slashIncidentBpsBySlotAccount[incidentKey]
		// Effective bps after correlation: cap minus what's already been
		// applied for this incident, never exceeding the kind's own bps.
		room := safetyslash.CorrelatedSlashCapBps - already
		if room <= 0 {
			return ledgerSystem.LedgerResult{Ok: false, Msg: "incident already at correlated cap"}
		}
		if rawBps < room {
			bps = rawBps
		} else {
			bps = room
		}
		se.slashIncidentBpsBySlotAccount[incidentKey] = already + bps
	} else {
		// No incident grouping: still apply the per-evidence cap so a single
		// kind cannot exceed CorrelatedSlashCapBps on its own (defensive;
		// today both kinds' bps are well under the cap).
		bps = safetyslash.EffectiveCorrelatedBps(
			[]int{rawBps},
			safetyslash.CorrelatedSlashCapBps,
		)
	}
	if bps <= 0 {
		return ledgerSystem.LedgerResult{Ok: false, Msg: "no headroom under correlated cap"}
	}
	return se.applyPrincipalSlashForProvableEvidence(accountHive, bps, txID, blockHeight, kind)
}

func blamedAccountsFromBitSet(bitsetHex string, members []elections.ElectionMember) []string {
	bs := strings.TrimSpace(strings.TrimPrefix(bitsetHex, "0x"))
	if bs == "" || len(members) == 0 {
		return nil
	}
	raw, err := hex.DecodeString(bs)
	if err != nil || len(raw) == 0 {
		return nil
	}
	out := make([]string, 0)
	seen := make(map[string]struct{})
	for memberIdx, m := range members {
		byteIdx := memberIdx / 8
		bitIdx := uint(memberIdx % 8)
		if byteIdx >= len(raw) {
			break
		}
		if (raw[byteIdx] & (1 << bitIdx)) == 0 {
			continue
		}
		acct := normalizeHiveAccount(m.Account)
		if acct == "" {
			continue
		}
		if _, ok := seen[acct]; ok {
			continue
		}
		seen[acct] = struct{}{}
		out = append(out, acct)
	}
	return out
}

// evmVaultGenOfKey parses keyId as a rotating EVM vault's generation key at bh
// ("<contract>-primary" or "-primaryv<N>"). The contract list is checked first
// (local and cheap), the consensus version only for a matching key.
func (se *StateEngine) evmVaultGenOfKey(keyId string, bh uint64) (uint32, bool) {
	if se.sconf == nil {
		return 0, false
	}
	for _, c := range se.sconf.OracleParams().EvmBridgeContractIds(bh) {
		if g, ok := btcvault.VaultGenFromKeyIdFor(c, btcvault.EvmVaultKeyBase, keyId); ok {
			if !consensusversion.EvmVaultRotationActive(se.ActiveConsensusVersion(bh)) {
				return 0, false
			}
			return g, true
		}
	}
	return 0, false
}

// isDeterministicReadMiss reports a read result that is the same on every
// node with the same chain state: the record is absent, or it is there but
// does not decode. Anything else (timeouts, connection loss, server errors)
// is a local fault that must be retried, never read as "absent".
func isDeterministicReadMiss(err error) bool {
	return errors.Is(err, mongo.ErrNoDocuments) || errors.Is(err, db.ErrDecode) || isEncodeError(err)
}

// isEncodeError: the driver could not ENCODE the query or document
// (mongo.MarshalError, e.g. a height of MaxUint64 "overflows int64"). It is
// produced client-side from the value alone, so every node gets the same error
// for the same input, and retrying can never succeed: a fail-stop retry on it
// would halt the whole chain (devnet 11-28: every node at genesis retried
// GetBlock(18446744073709551615) forever). It is treated as the deterministic
// outcome it is, which is what the code did before fail-stop.
func isEncodeError(err error) bool {
	var me mongo.MarshalError
	return err != nil && errors.As(err, &me)
}

// electionByHeightOrBlock is GetElectionByHeight for consensus paths: it
// fail-stops on a transient read error (blockingRetry) and reports ok=false
// only for a deterministic miss (no election yet below that height, or an
// undecodable record).
func (se *StateEngine) electionByHeightOrBlock(height uint64, what string) (elections.ElectionResult, bool) {
	var res elections.ElectionResult
	ok := true
	blockingRetry(fmt.Sprintf("elections.GetElectionByHeight(%d) [%s]", height, what), func() error {
		r, err := se.electionDb.GetElectionByHeight(height)
		if err == nil {
			res, ok = r, true
			return nil
		}
		if isDeterministicReadMiss(err) {
			ok = false
			return nil
		}
		return err
	})
	return res, ok
}

// electionOrBlock is GetElection for consensus paths: fail-stop on a
// transient read, nil only for a deterministic miss.
func (se *StateEngine) electionOrBlock(epoch uint64, what string) *elections.ElectionResult {
	var res *elections.ElectionResult
	blockingRetry(fmt.Sprintf("elections.GetElectionStrict(%d) [%s]", epoch, what), func() error {
		r, err := se.electionDb.GetElectionStrict(epoch)
		if err == nil {
			res = r
			return nil
		}
		if isDeterministicReadMiss(err) {
			res = nil
			return nil
		}
		return err
	})
	return res
}

// setKeyOrBlock writes a TSS key row on a consensus path, fail-stop
// (TSSKEY-WRITE-1, row 47): a dropped activation or epoch update left this
// node with a key state its peers do not have (not active -> it does not sign
// or reshare for it). SetKey is a $set by id, safe to repeat; a key that is
// not there at all is a deterministic miss and is not retried.
func (se *StateEngine) setKeyOrBlock(k tss_db.TssKey, what string) {
	blockingRetry("tssKeys.SetKey("+k.Id+") ["+what+"]", func() error {
		err := se.tssKeys.SetKey(k)
		if isDeterministicReadMiss(err) {
			return nil
		}
		return err
	})
}

// parseGatewayDeposit is the general op loop's handling of a Hive transfer at
// opIndex: a transfer TO the gateway is credited (LedgerSystem.Deposit, memo
// honoured) and returned as the TxDeposit the transaction packet carries; any
// other op returns false. Extracted unchanged (H17, row 107) so the transfers
// behind an op-0 account_update / contract create or update use exactly the
// same path.
func (se *StateEngine) parseGatewayDeposit(tx hive_blocks.Tx, opIndex int, op hivego.Operation, blockInfo struct {
	BlockHeight uint64
	BlockId     string
	Timestamp   string
}) (TxDeposit, bool) {
	if op.Type == "transfer" {

		if op.Value["from"] == se.sconf.GatewayWallet() {
			return TxDeposit{}, false
		}

		//TODO: Finish up support for directly handling staked transfers

		// review2 MEDIUM #86: these came from untrusted L1 op
		// payloads via bare type assertions; a malformed transfer
		// (amount not an object, missing fields) panicked and
		// crashed block processing. Comma-ok and skip the op.
		amountMap, ok := op.Value["amount"].(map[string]interface{})
		if !ok {
			return TxDeposit{}, false
		}

		var token string
		if amountMap["nai"] == "@@000000021" {
			token = "hive"

		} else if amountMap["nai"] == "@@000000013" {
			token = "hbd"
		}

		// review2 LOW #104: an unrecognised NAI left token == "",
		// and the op was still credited as an empty-asset deposit.
		// Skip transfers whose asset we don't track.
		//
		// Defense-in-depth (milo review follow-up): Hive L1
		// transfers today only carry HIVE/HBD, so token == ""
		// should be unreachable for a real op — but if the L1
		// ever diverges, a transfer of an untracked asset TO the
		// gateway would be silently dropped, leaving funds in the
		// multisig with no L2 credit and no refund trail. Do not
		// credit it (no empty-asset record), but make it loud and
		// auditable so operators can refund manually. State
		// transition is unchanged (still skipped) — log only, so
		// this stays deterministic.
		if token == "" {
			if toStr, _ := op.Value["to"].(string); toStr == "vsc.gateway" {
				fromStr, _ := op.Value["from"].(string)
				log.Warn(
					"review2 #104: untracked-asset transfer to gateway stranded — NOT credited, manual refund required",
					"tx",
					tx.TransactionID,
					"op",
					opIndex,
					"from",
					fromStr,
					"nai",
					amountMap["nai"],
					"amount",
					amountMap["amount"],
					"blockHeight",
					blockInfo.BlockHeight,
				)
			}
			return TxDeposit{}, false
		}

		// review7 C7-a: removed a dead transfer_to_savings branch here —
		// it was nested inside `op.Type == "transfer"`, so the inner
		// `op.Type == "transfer_to_savings"` check was always false. The
		// transfer_to_savings case is now handled at the top of the op
		// loop (isUnsupportedGatewaySavingsDeposit), not silently here.
		amtStr, ok := amountMap["amount"].(string)
		if !ok {
			return TxDeposit{}, false // review2 #86
		}
		amt, err := strconv.ParseInt(amtStr, 10, 64)
		if err != nil {
			log.Warn(
				"skipping transfer with unparseable amount",
				"tx",
				tx.TransactionID,
				"op",
				opIndex,
				"amount",
				amtStr,
				"err",
				err,
			)
			return TxDeposit{}, false
		}

		if op.Value["to"] == "vsc.gateway" {
			fromStr, ok := op.Value["from"].(string)
			if !ok {
				return TxDeposit{}, false // review2 #86
			}
			// memo is optional on L1; default to "" rather than panic.
			depositMemo, _ := op.Value["memo"].(string)
			depositedFrom := "hive:" + fromStr
			leDeposit := ledgerSystem.Deposit{
				Id:     MakeTxId(tx.TransactionID, opIndex),
				Asset:  token,
				Amount: amt,
				From:   depositedFrom,
				Memo:   depositMemo,

				BlockHeight: blockInfo.BlockHeight,

				HivePrefixRecipientFix: consensusversion.HivePrefixRecipientActive(se.ActiveConsensusVersion(blockInfo.BlockHeight)),

				BIdx:  int64(tx.Index),
				OpIdx: int64(opIndex),
			}
			depositedTo := se.LedgerSystem.Deposit(leDeposit)

			// create deposit payload for indexing
			depositPayload := make(map[string]interface{})
			depositPayload["from"] = depositedFrom
			depositPayload["to"] = depositedTo
			depositPayload["amount"] = amt
			depositPayload["asset"] = token
			depositPayload["memo"] = depositMemo
			depositPayload["type"] = "deposit"

			txSelf := TxSelf{
				TxId:                 tx.TransactionID,
				BlockHeight:          blockInfo.BlockHeight,
				BlockId:              blockInfo.BlockId,
				Timestamp:            blockInfo.Timestamp,
				Index:                tx.Index,
				OpIndex:              opIndex,
				RequiredAuths:        []string{},
				RequiredPostingAuths: []string{},
			}
			return TxDeposit{
				Self:   txSelf,
				From:   depositedFrom,
				To:     depositedTo,
				Amount: amt,
				Asset:  token,
				Memo:   depositMemo,
			}, true
		}
	}
	return TxDeposit{}, false
}

// queueTxPacket queues a Hive transaction's Magi operations for the slot's
// batch and indexes the transaction. Extracted unchanged from ProcessBlock
// (H17, row 107) so the deposits behind an op-0 account_update / contract op
// are queued exactly like any other transaction's.
func (se *StateEngine) queueTxPacket(tx hive_blocks.Tx, opList []VSCTransaction, block hive_blocks.HiveBlock) {
	if len(opList) > 0 {
		se.TxBatch = append(se.TxBatch, TxPacket{
			TxId: tx.TransactionID,
			Ops:  opList,
		})

		self := opList[0].TxSelf()

		opDataList := make([]transactions.TransactionOperation, 0)
		opTypesSet := make(map[string]bool)
		for _, vscTx := range opList {
			txData := vscTx.ToData()

			opDataList = append(opDataList, transactions.TransactionOperation{
				RequiredAuths: vscTx.TxSelf().RequiredAuths,
				Type:          vscTx.Type(),
				Idx:           int64(vscTx.TxSelf().OpIndex),
				Data:          txData,
			})
			opTypesSet[vscTx.Type()] = true
		}

		opTypes := make([]string, 0)

		for k := range opTypesSet {
			opTypes = append(opTypes, k)
		}

		var defaultStatus string
		if slices.Contains(opTypes, "deposit") && len(opTypes) == 1 {
			defaultStatus = "CONFIRMED"
		} else {
			defaultStatus = "INCLUDED"
		}

		blkIdx := int64(self.Index)
		se.txDb.Ingest(transactions.IngestTransactionUpdate{
			Id:                   self.TxId,
			RequiredAuths:        self.RequiredAuths,
			RequiredPostingAuths: self.RequiredPostingAuths,
			Status:               defaultStatus,
			Type:                 "hive",
			OpTypes:              opTypes,
			Ops:                  opDataList,
			AnchoredBlock:        &block.BlockID,
			AnchoredHeight:       &block.BlockNumber,
			AnchoredIndex:        &blkIdx,
		})
	}
}

// depositTransfersBehindOp0 (H17 DEPOSIT-OP0-SKIP-1, row 107/96, 0.17.0
// consensusversion.DepositBehindOp0Active). A Hive transaction whose op 0 is an
// account_update or a contract create / update was handled by its op-0 branch
// and skipped whole, so a transfer to the gateway at op 1 or later was credited
// to nobody (the HBD sat at vsc.gateway with no record), and so was an
// underpaid or HIVE-denominated contract fee (hasFeePaymentOp refused it). From
// the line every such transfer the branch did not consume (op1Consumed: the fee
// op the branch accepted and booked) is processed exactly as the general op
// loop processes any deposit: credited per its memo (an empty memo credits the
// sender, as for every deposit) and queued in the transaction's packet.
// Nothing else of the transaction changes.
func (se *StateEngine) depositTransfersBehindOp0(tx hive_blocks.Tx, block hive_blocks.HiveBlock, blockInfo struct {
	BlockHeight uint64
	BlockId     string
	Timestamp   string
}, op1Consumed bool) {
	if !consensusversion.DepositBehindOp0Active(se.ActiveConsensusVersion(blockInfo.BlockHeight)) {
		return
	}
	opList := make([]VSCTransaction, 0)
	for opIndex := 1; opIndex < len(tx.Operations); opIndex++ {
		if opIndex == 1 && op1Consumed {
			continue
		}
		op := tx.Operations[opIndex]
		fromStr, _ := op.Value["from"].(string)
		toStr, _ := op.Value["to"].(string)
		if isUnsupportedGatewaySavingsDeposit(op.Type, fromStr, toStr) {
			continue
		}
		if dep, ok := se.parseGatewayDeposit(tx, opIndex, op, blockInfo); ok {
			opList = append(opList, dep)
		}
	}
	se.queueTxPacket(tx, opList, block)
}
