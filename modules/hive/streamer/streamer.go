package streamer

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"vsc-node/lib/vsclog"
	"vsc-node/modules/aggregate"
	hiveblocks "vsc-node/modules/db/vsc/hive_blocks"

	"github.com/chebyrash/promise"
	"github.com/vsc-eco/hivego"
	"go.mongodb.org/mongo-driver/mongo"
)

var vlog = vsclog.Module("streamer")

// ===== block client interface =====

// interface to add generality to block data source to
// aid in mocking this service for unit tests
type BlockClient interface {
	GetDynamicGlobalProps() ([]byte, error)
	GetBlockRange(startBlock int, count int) ([]hivego.Block, error)
	FetchVirtualOps(block int, onlyVirtual bool, includeReversible bool) ([]hivego.VirtualOp, error)
}

// ===== variables =====

// these are not constants because it should be possible (although not likely)
// to modify these values at runtime
var (
	// how many blocks we pull per batch
	BlockBatchSize = uint64(100)
	// how far behind we're willing to be in blocks from the head before
	// we re-pull the newest batch
	//
	// the code will ignore this if we're more than [blockBatchSize] behind
	//
	// @Vaultec says lag should be 0
	AcceptableBlockLag = uint64(0)
	// delay between re-polling for the newest information about the chain height
	// before we've updated it once
	HeadBlockCheckPollIntervalBeforeFirstUpdate = time.Millisecond * 1500
	// delay between re-polling for the newest information about the chain height
	// once we've updated it once, since we know it's not going to change much
	//
	// we need this because if we call it too often, this route seems
	// to get rate limited very, very easily
	//
	// FIX-E-INCOMPLETE-1 (H5, row 16): this was 1 minute, and between polls the
	// streamer GUESSED one new block per 3 s and processed up to the guess, so
	// an API-mode node ingested blocks above the last irreversible block (a Hive
	// fork then left it with deposits that never finalized; with a rogue
	// scheduled witness, a forged-signature transfer in its block, row 121).
	// Processing now stops at the POLLED LIB, polled every block (3 s). hivego
	// rotates the provider on every call (rpcExec starts at currentIndex+1), so
	// each of the configured providers sees one poll per node every ~15 s. The
	// error backoff below still applies.
	HeadBlockCheckPollIntervalOnceUpdated = 3 * time.Second
	// maximum backoff interval for fetching the head block number
	HeadBlockMaxBackoffInterval = time.Minute * 5
	// even if all predicate funcs say we should keep pulling the next batch of
	// blocks, this is how long we should wait between fetches
	MinTimeBetweenBlockBatchFetches = time.Millisecond * 1
	// how long the stream loop waits before re-checking when it has caught up
	// with the head, is paused, or cannot store yet
	StreamIdleSleep = time.Millisecond * 100
	// how long the stream loop waits when its cursor is past the head it knows
	// (the head guess below ran ahead of the last poll)
	StreamAheadSleep = time.Second
	// HeadGuessInterval is no longer used to advance the processing head (H5,
	// see HeadBlockCheckPollIntervalOnceUpdated); kept so existing overrides
	// (devnet VSC_DEVNET_STREAM_SLEEP) still compile and are harmless.
	HeadGuessInterval = 3 * time.Second
	// how often the stream reader persists its last processed block (the
	// restart point readers see in hive_blocks metadata)
	CheckpointInterval = time.Second
	// where the hive block streamer starts from by default if nothing
	// has been persisted yet or overridden as a starting point
	DefaultBlockStart = uint64(81614028)
	// db poll interval
	//
	// @Vaultec says 500ms is ideal
	DbPollInterval = time.Millisecond * 100
	// how long StreamReader.Stop waits for the in-flight block to finish
	// processing in the state engine before giving up. Normally a block
	// processes well inside a second; the bound only matters when the
	// current block hangs (e.g. a stuck wasm call). magid's signal
	// handler leans on this drain, and its second-signal / 30s
	// force-exit backstops cover the pathological case.
	StopDrainTimeout = time.Second * 10
)

// ===== StreamReader =====

type StreamReader struct {
	process        ProcessFunction
	getBlockHeight BlockHeightFunction
	ctx            context.Context
	cancel         context.CancelFunc
	// mtx           sync.Mutex
	isPaused      atomic.Bool
	lastProcessed uint64
	lastSaved     *uint64
	headHeight    uint64
	// stopped is closed by pollDb on exit — after the in-flight block has
	// fully processed and the final cursor checkpoint is written. Stop()
	// waits on it so a shutdown never cuts the current block mid-apply.
	stopped      chan struct{}
	hiveBlocks   hiveblocks.HiveBlocks
	stopOnlyOnce sync.Once
	wg           sync.WaitGroup
	startBlock   uint64
	// pollStarted records whether Start() launched the poll loop. Stop()
	// only waits on the drain if it did, else nothing would ever close it.
	pollStarted atomic.Bool
}

// inits a StreamReader with the provided hiveBlocks interface and process function
func NewStreamReader(
	hiveBlocks hiveblocks.HiveBlocks,
	process ProcessFunction,
	getBlockHeight BlockHeightFunction,
	maybeStartBlock ...uint64,
) *StreamReader {
	startBlock := DefaultBlockStart
	if len(maybeStartBlock) > 0 {
		startBlock = maybeStartBlock[0]
	}
	if process == nil {
		process = func(block hiveblocks.HiveBlock, headHeight *uint64) {} // no-op
	}
	vlog.Verbose("stream reader initialized", "startBlock", startBlock)

	ctx, cancel := context.WithCancel(context.Background())
	return &StreamReader{
		process:        process,
		getBlockHeight: getBlockHeight,
		hiveBlocks:     hiveBlocks,
		ctx:            ctx,
		cancel:         cancel,
		stopped:        make(chan struct{}),
		startBlock:     startBlock,
	}
}

// inits the StreamReader, fetching the last processed block
func (s *StreamReader) Init() error {
	// fetch the last processed block number
	lp, err := s.hiveBlocks.GetLastProcessedBlock()
	if err != nil {
		return fmt.Errorf("error getting last processed block: %v", err)
	}

	if lp < s.startBlock {
		lp = s.startBlock - 1
	}

	// guard against stale lastProcessed that's ahead of actual stored blocks
	highestBlock, err := s.hiveBlocks.GetHighestBlock()
	if err == nil && highestBlock > 0 && lp > highestBlock {
		vlog.Warn("lastProcessed exceeds highestBlock, resetting", "lastProcessed", lp, "highestBlock", highestBlock)
		lp = highestBlock
	}

	s.lastProcessed = lp
	s.lastSaved = &lp
	return nil
}

// begins the polling loop for the StreamReader
func (s *StreamReader) Start() *promise.Promise[any] {
	// Flag the poll loop as launched synchronously (the promise executor
	// itself may run later on a pool goroutine) so Stop() knows the drain
	// channel will eventually be closed. If Start is never called, Stop
	// skips the drain wait instead of burning StopDrainTimeout.
	s.pollStarted.Store(true)
	return promise.New(func(resolve func(any), reject func(error)) {
		defer inteceptError(reject)
		s.pollDb(reject)
		resolve(nil)
	})
}

// review2 HIGH #78: this previously did `recover()` + `vlog.Warn` only and
// never rejected the promise. A panic in the poll loop therefore killed the
// block pipeline silently — promise neither resolved nor rejected, no
// restart, no health signal. It now rejects so the supervisor observes the
// failure.
func inteceptError(reject func(error)) {
	if myError := recover(); myError != nil {
		vlog.Error("streamer StreamReader panic — rejecting", "err", myError)
		reject(fmt.Errorf("streamer: StreamReader panicked: %v", myError))
	}
}

// polls the database at intervals, processing new blocks as they arrive
func (s *StreamReader) pollDb(fail func(error)) {
	// stopped closes when this function returns — which, on the graceful
	// path, is only after the block feed's cancel drained the listener
	// goroutine, i.e. after the in-flight block fully finished processing.
	// Stop() waits on it.
	defer close(s.stopped)
	ticker := time.NewTicker(CheckpointInterval)
	quit := make(chan struct{})
	// lastSavedMtx guards lastSaved: the ticker goroutine below persists it
	// every second while the block listener updates it after each processed
	// block. Both goroutines are created here, so a local mutex suffices.
	var lastSavedMtx sync.Mutex
	go func() {
		for {
			select {
			case <-ticker.C:
				// do stuff
				lastSavedMtx.Lock()
				saved := s.lastSaved
				lastSavedMtx.Unlock()
				if saved != nil {
					if err := s.hiveBlocks.StoreLastProcessedBlock(*saved); err != nil {

					}
				}
			case <-quit:
				ticker.Stop()
				return
			}
		}
	}()
	defer func() {
		quit <- struct{}{}
	}()
	newBlocksProcessed := 0
	processBlock := func(block hiveblocks.HiveBlock, headHeight *uint64) error {
		s.process(block, headHeight)
		// update last processed block

		lastSavedMtx.Lock()
		if s.getBlockHeight == nil {
			s.lastSaved = &block.BlockNumber
		} else {
			//Retrieves the calculated block height
			bh := s.getBlockHeight(block.BlockNumber, s.lastProcessed)
			s.lastSaved = &bh
		}
		lastSavedMtx.Unlock()

		s.lastProcessed = block.BlockNumber

		newBlocksProcessed++

		if newBlocksProcessed > 100 {
			lastSavedMtx.Lock()
			saved := s.lastSaved
			lastSavedMtx.Unlock()
			if saved != nil {
				if err := s.hiveBlocks.StoreLastProcessedBlock(*saved); err != nil {
					return fmt.Errorf("error updating last processed block: %v", err)
				}
				newBlocksProcessed = 0
			}
		}
		return nil
	}
	cancel, errChan := s.hiveBlocks.ListenToBlockUpdates(s.ctx, s.lastProcessed, processBlock)
	select {
	case err := <-errChan:
		// Two-step output to keep the structured prefix line while still
		// rendering the multi-line panic/stack trace correctly. slog's
		// TextHandler escapes \n and \t inside string values, so passing
		// the stack as an "err" attr produces unreadable output. Instead,
		// log the structured "StreamReader stopped" line first, then write
		// the verbatim error+stack to stderr — gated on the same level so
		// disabling Error-level logs for this module suppresses both.
		vlog.Error("StreamReader stopped — listener error", "lastProcessed", s.lastProcessed)
		if vlog.Enabled(context.Background(), slog.LevelError) {
			fmt.Fprintln(os.Stderr, err)
		}
		fail(err)
	case <-s.ctx.Done():
		// Quiesce the feed. ListenToBlockUpdates' cancel drains: it returns
		// only once the listener goroutine has exited, i.e. once the
		// in-flight block's processing (the state engine's ProcessBlock,
		// including all of its DB writes and the cursor bookkeeping above)
		// has fully completed. No new block can start after this point.
		cancel()
	}

	// Final checkpoint: persist the drained height so a restart resumes
	// exactly where the state engine stopped instead of replaying the last
	// blocks. Best-effort — the periodic ticker above usually already
	// stored this value; a failure here only costs a bounded replay.
	lastSavedMtx.Lock()
	saved := s.lastSaved
	lastSavedMtx.Unlock()
	if saved != nil {
		if err := s.hiveBlocks.StoreLastProcessedBlock(*saved); err != nil {
			vlog.Warn("failed to persist final last-processed block", "height", *saved, "err", err)
		}
	}
}

// stops the StreamReader
//
// Drain semantics: Stop cancels the block feed (no new block can start)
// and then waits — bounded by StopDrainTimeout — for pollDb to exit. pollDb
// only exits after ListenToBlockUpdates' cancel drained the listener
// goroutine, i.e. after the in-flight block finished processing in the
// state engine (all DB writes included). On timeout a warning is logged and
// teardown proceeds; magid's second-signal and force-exit backstops remain
// the escape hatch for a genuinely stuck block. Idempotent via stopOnlyOnce
// so both magid's signal handler and the aggregate teardown can call it.
func (s *StreamReader) Stop() error {
	s.stopOnlyOnce.Do(func() {
		s.cancel()
		if !s.pollStarted.Load() {
			// Start never ran: nothing will close the drain channel.
			return
		}
		select {
		case <-s.stopped:
			vlog.Debug("stream reader drained — current block finished processing")
		case <-time.After(StopDrainTimeout):
			vlog.Warn("timed out waiting for the current block to finish processing; proceeding with shutdown")
		}
	})
	return nil
}

// ===== interface implementation =====

var _ aggregate.Plugin = &Streamer{}
var _ aggregate.Plugin = &StreamReader{}

// ===== type definitions =====

type FilterFunc func(tx hivego.Operation, ctx *BlockParams) bool
type VirtualFilterFunc func(vop hivego.VirtualOp) bool
type ProcessFunction func(block hiveblocks.HiveBlock, headHeight *uint64)

// Block height function returns the last block height that should be resumed form
// This is useful for production where there is a replay requirement to get into *now* state
// Or tests...
type BlockHeightFunction func(lastBlock uint64, lastSavedBlk uint64) uint64

type BlockParams struct {
	NeedsVirtualOps bool
	BlockHeight     uint64
}

type Streamer struct {
	hiveBlocks     hiveblocks.HiveBlocks
	client         BlockClient
	startBlock     *uint64
	ctx            context.Context
	cancel         context.CancelFunc
	filters        []FilterFunc
	vFilters       []VirtualFilterFunc
	streamPaused   bool
	mtx            sync.Mutex
	stopOnlyOnce   sync.Once
	headHeight     uint64
	hasFetchedHead bool
	processWg      sync.WaitGroup
	// streamExited/trackerExited close when the stream/track goroutines
	// have fully returned; Stop waits on them so teardown never races the
	// loop's shared-state reads.
	streamExited  chan struct{}
	trackerExited chan struct{}
	started       bool
	// crossCheckUnavailable counts consecutive batches whose second-provider
	// fetch failed outright (H4 degraded mode, see crossCheckBatch).
	crossCheckUnavailable int
	// providers: one client per configured Hive API (SetProviders). With two or
	// more, the streamer picks the provider of every block batch itself, so the
	// H4 confirmation provably comes from a DIFFERENT provider than the copy it
	// confirms. Through the node's shared hivego client it did not: that client
	// rotates on EVERY call the node makes (head polls, gateway, TSS ...), so a
	// call landing between the two fetches could send the confirmation back to
	// the provider that served the first copy, and a lying provider then
	// confirmed its own forgery.
	providers []BlockClient
	// firstIdx / confirmIdx: the provider each fetch starts at. Both stay on a
	// provider that answers (like hivego, so a dead or slow provider in the
	// list is hit once, not on every batch) and move on after a failure, a
	// refused batch (rotateAfterRefusal) or a disagreement, which moves BOTH,
	// so a lying provider can neither keep serving every first copy nor keep
	// vetoing every confirmation.
	firstIdx   int
	confirmIdx int
	// vopsIdx: the provider the next virtual-op fetch starts at
	// (HIVE-VOPS-UNCHECKED-INTEREST-1).
	vopsIdx int
	// servedBy is the index+1 of the provider that served the last
	// fetchBlockBatch; 0 = the shared client (no providers set).
	servedBy int
}

// ===== streamer =====

func NewStreamer(
	blockClient BlockClient,
	hiveBlocks hiveblocks.HiveBlocks,
	filters []FilterFunc,
	vFilters []VirtualFilterFunc,
	startAtBlock *uint64,
) *Streamer {
	ctx, cancel := context.WithCancel(context.Background())
	return &Streamer{
		hiveBlocks:     hiveBlocks,
		client:         blockClient,
		filters:        filters,
		vFilters:       vFilters,
		ctx:            ctx,
		cancel:         cancel,
		startBlock:     startAtBlock,
		streamPaused:   false,
		hasFetchedHead: false,
		processWg:      sync.WaitGroup{},
		stopOnlyOnce:   sync.Once{},
		streamExited:   make(chan struct{}),
		trackerExited:  make(chan struct{}),
	}
}

func (s *Streamer) Init() error {
	if s.client == nil || s.hiveBlocks == nil {
		return fmt.Errorf("client or hiveBlocks not initialized")
	}

	if s.filters == nil {
		s.filters = []FilterFunc{}
	}

	// gets the last processed block
	lastBlock, err := s.hiveBlocks.GetHighestBlock()
	if err != nil {
		if err != mongo.ErrNoDocuments {
			return fmt.Errorf("error getting last block: %v", err)
		}
	}

	// ensures startBlock is either the given startBlock, lastBlock+1, or DefaultBlockStart
	if s.startBlock == nil || *s.startBlock < lastBlock {
		if lastBlock == 0 {
			s.startBlock = &[]uint64{DefaultBlockStart}[0]
		} else {
			s.startBlock = &[]uint64{lastBlock}[0]
		}
	}

	return nil
}

func (s *Streamer) Start() *promise.Promise[any] {
	s.mtx.Lock()
	s.started = true
	s.mtx.Unlock()
	stream := promise.New(func(resolve func(any), reject func(error)) {
		s.streamBlocks()
		reject(fmt.Errorf("streamer: block stream: exited prematurely"))
	})
	tracker := promise.New(func(resolve func(any), reject func(error)) {
		s.trackHeadHeight()
		reject(fmt.Errorf("streamer: head tracker: exited prematurely"))
	})
	return promise.Then(
		promise.All(context.Background(), stream, tracker),
		context.Background(),
		func([]any) (any, error) {
			return nil, nil
		},
	)
}

// ProviderCallTimeout bounds one Hive API call. hivego sets no HTTP timeout
// (jsonrpc2client uses fasthttp's default client): an API process that stays
// alive and never answers blocks the caller indefinitely (measured 11-30:
// still blocked after 150 s), and a dead or dropped connection only errors
// when TCP keepalive gives up, about 2.5 min. Block ranges already had this
// bound (awaitBlockRange, 10 s); virtual ops and the head poll did not, and
// from 0.19 virtual ops are asked of a second provider too.
var ProviderCallTimeout = 10 * time.Second

// boundedCall runs one provider call and gives up after ProviderCallTimeout.
// A call that never returns leaks its goroutine; fasthttp caps open
// connections per host (512), after which calls to that host fail at once.
func boundedCall[T any](ctx context.Context, call func() (T, error)) (T, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	type result struct {
		v   T
		err error
	}
	ch := make(chan result, 1)
	go func() {
		v, err := call()
		ch <- result{v, err}
	}()
	tctx, cancel := context.WithTimeout(ctx, ProviderCallTimeout)
	defer cancel()
	select {
	case r := <-ch:
		return r.v, r.err
	case <-tctx.Done():
		var zero T
		return zero, fmt.Errorf("hive api call gave up: %w", tctx.Err())
	}
}

func updateHead(bc BlockClient) (uint64, error) {
	props, err := bc.GetDynamicGlobalProps()
	if err != nil {
		return 0, fmt.Errorf("failed to get dynamic global properties: %v", err)
	}

	var data struct {
		LastIrreversibleBlockNum uint64 `json:"last_irreversible_block_num"`
	}
	if err := json.Unmarshal(props, &data); err != nil {
		return 0, fmt.Errorf("failed to unmarshal dynamic global properties: %v", err)
	}

	return data.LastIrreversibleBlockNum, nil
}

// updates the head height of the streamer at intervals, and since this endpiont is sensitive
// to rate limiting, we apply backoff intervals
func (s *Streamer) trackHeadHeight() {
	if s.trackerExited != nil {
		defer close(s.trackerExited)
	}
	ticker := time.NewTicker(HeadBlockCheckPollIntervalBeforeFirstUpdate)
	defer ticker.Stop()
	var updateLock sync.Mutex
	backoff := HeadBlockCheckPollIntervalBeforeFirstUpdate

	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			if updateLock.TryLock() {
				// unlock immediately since we're not in a nested goroutine
				updateLock.Unlock()

				head, err := boundedCall(s.ctx, func() (uint64, error) { return updateHead(s.client) })
				if err != nil {
					vlog.Error("failed to update head height", "err", err)

					// apply backoff with max cap if update fails
					if backoff < HeadBlockMaxBackoffInterval {
						backoff *= 2
						if backoff > HeadBlockMaxBackoffInterval {
							backoff = HeadBlockMaxBackoffInterval
						}
					}
					ticker.Reset(backoff)
					continue
				}

				// on successful head height update
				s.mtx.Lock()
				s.headHeight = head
				if !s.hasFetchedHead {
					s.hasFetchedHead = true // this will then allow the streamer to start
				}
				s.mtx.Unlock()

				// reset backoff to normal interval after successful update
				backoff = HeadBlockCheckPollIntervalOnceUpdated
				ticker.Reset(backoff)
			}
		}
	}
}

func (s *Streamer) streamBlocks() {
	// nil-safe: in-package tests may build a bare Streamer literal and run
	// the loop directly without the exit signals.
	if s.streamExited != nil {
		defer close(s.streamExited)
	}
	// last := time.Now()
	for {
		select {
		case <-s.ctx.Done():
			return
		default:
			// snapshot the shared cursor/head under the lock — trackHeadHeight
			// mutates headHeight/hasFetchedHead and the cursor advance below
			// mutates startBlock on other goroutines
			s.mtx.Lock()
			headHeight := s.headHeight
			startBlock := *s.startBlock
			hasFetchedHead := s.hasFetchedHead
			s.mtx.Unlock()

			if s.IsPaused() || !hasFetchedHead {
				time.Sleep(StreamIdleSleep)

				continue
			}

			if max(headHeight, startBlock)-min(headHeight, startBlock) <= AcceptableBlockLag {
				time.Sleep(StreamIdleSleep)

				continue
			}

			if startBlock >= headHeight {
				time.Sleep(StreamAheadSleep)
				continue
			}

			blocks, err := s.fetchBlockBatch(startBlock, min(BlockBatchSize, headHeight-startBlock))
			if err != nil {
				vlog.Warn("error fetching block batch", "err", err)
				time.Sleep(MinTimeBetweenBlockBatchFetches + 3*time.Second)

				continue
			}

			if len(blocks) == 0 {
				vlog.Warn("no blocks fetched")
				time.Sleep(MinTimeBetweenBlockBatchFetches + 3*time.Second)

				continue
			}

			// H18 HIVE-BLOCK-GAP-1 / STREAMER-TXIDS-INDEX-1 / H4 linkage: refuse a
			// batch that is not exactly the next contiguous, linked run of blocks.
			// A provider that leaves a block out used to make this node skip it
			// for good (its deposits never credited here), and a short
			// transaction_ids list panicked storeBlocks. The retry goes to the
			// next provider (rotateAfterRefusal; through the shared client only
			// if no providers are set, and hivego moves only on a failure).
			if err := s.validateBatch(startBlock, blocks); err != nil {
				vlog.Error("refusing block batch from the provider; retrying from the next one", "startBlock", startBlock, "err", err)
				s.rotateAfterRefusal()
				select {
				case <-s.ctx.Done():
					return
				case <-time.After(MinTimeBetweenBlockBatchFetches + 3*time.Second):
				}
				continue
			}

			// H4 HIVE-L1-TRUST-1 (row 10, devnet-proven: a lying API made a node
			// credit a deposit that exists on no chain): a batch that carries
			// Magi operations is stored only when a SECOND provider returns the
			// same block ids, transaction ids and Magi operations (hivego rotates
			// to the next configured provider on every call). A forgery then
			// needs two colluding providers. A disagreement is retried (the
			// rotation reaches two honest providers). A second provider that cannot
			// be reached is retried until one answers: the batch is never taken
			// on one provider when two or more are configured
			// (HIVE-CROSSCHECK-STUCK-FAILOPEN-1).
			if ok, err := s.crossCheckBatch(startBlock, blocks); !ok {
				vlog.Error("block batch not confirmed by a second provider; retrying", "startBlock", startBlock, "err", err)
				select {
				case <-s.ctx.Done():
					return
				case <-time.After(MinTimeBetweenBlockBatchFetches + time.Second):
				}
				continue
			}

			// if not can store, across this async gap, we should skip processing
			if !s.canStore() || len(blocks) == 0 {
				time.Sleep(StreamIdleSleep)

				continue
			}

			// review2 HIGH #25 follow-up: do NOT advance the cursor
			// before the batch is durably stored. The previous code
			// incremented *s.startBlock and then launched storeBlocks
			// in a detached goroutine, so an in-process failure
			// (FetchVirtualOps RPC error, DB store error, or a
			// pause/stop mid-batch) permanently skipped the batch —
			// the only recovery was a process restart, since Init
			// re-reads GetHighestBlock. The PR's in-process bail at
			// storeBlocks (HIGH #25) is correct, but it only achieves
			// "retried" across restarts while the cursor moves first.
			//
			// Store synchronously and advance the cursor only after
			// success; on failure back off and retry the SAME range
			// in-process. This trades the previous fetch/store
			// pipelining for correctness of fund-bearing block
			// ingest (a follow-up could reintroduce pipelining with
			// an explicit rewind-on-failure high-water mark).
			batchStart := startBlock
			s.processWg.Add(1)
			storeErr := func() error {
				defer s.processWg.Done()
				return s.storeBlocks(blocks)
			}()
			if storeErr != nil {
				if storeErr.Error() != "empty blocks" {
					vlog.Error("processing blocks failed, retrying in-process", "batchStart", batchStart, "err", storeErr)
				}
				// Interruptible backoff: a failing range is retried in
				// place, but ctx cancel (Stop) must not wait out the
				// full backoff.
				select {
				case <-s.ctx.Done():
					return
				case <-time.After(MinTimeBetweenBlockBatchFetches + 3*time.Second):
				}

				continue
			}

			s.mtx.Lock()
			*s.startBlock += uint64(len(blocks))
			s.mtx.Unlock()

			// wait before fetching the next batch whatever min duration that is preset
			time.Sleep(MinTimeBetweenBlockBatchFetches)
		}
	}
}

// SetProviders gives the streamer one BlockClient per configured Hive API
// (H4, see the providers field). Call before Start. With exactly one there is
// no independent second view: the node trusts that API for every Magi
// operation, as a node reading its own hived does, and says so once.
func (s *Streamer) SetProviders(providers []BlockClient) {
	s.providers = providers
	if len(providers) == 1 {
		vlog.Warn("H4: one Hive API configured; deposits and every Magi operation are taken from it with no second provider to confirm them (configure 3 or more independent APIs, or use HAF)")
	}
}

func (s *Streamer) fetchBlockBatch(startBlock, batchSize uint64) ([]hivego.Block, error) {
	vlog.Debug("fetching block range", "startBlock", startBlock, "endBlock", startBlock+batchSize-1)
	if len(s.providers) >= 2 {
		blocks, idx, err := s.fetchFromProviders(s.firstIdx, startBlock, batchSize, -1, 0, len(s.providers))
		if idx >= 0 {
			s.firstIdx = idx
		}
		s.servedBy = idx + 1
		return blocks, err
	}
	s.servedBy = 0
	return s.awaitBlockRange(s.client, startBlock, batchSize)
}

// rotateAfterRefusal moves the first-copy provider on: the batch it served
// was refused (a hole, a broken link, or a disagreement), so the next attempt
// asks someone else.
func (s *Streamer) rotateAfterRefusal() {
	if n := len(s.providers); n >= 2 {
		s.firstIdx = (s.firstIdx + 1) % n
	}
}

// fetchFromProviders asks the providers in order from index begin, skipping
// index exclude, at most maxTries of them, and returns the first answer that
// is not empty (and, when want > 0, has exactly want blocks) with the index of
// the provider that gave it (-1 if none did). Like hivego's failover, only a
// failed or unusable answer moves on to the next provider.
func (s *Streamer) fetchFromProviders(begin int, startBlock, batchSize uint64, exclude int, want int, maxTries int) ([]hivego.Block, int, error) {
	n := len(s.providers)
	tries := 0
	var lastErr error
	for i := 0; i < n && tries < maxTries; i++ {
		idx := ((begin+i)%n + n) % n
		if idx == exclude {
			continue
		}
		tries++
		blocks, err := s.awaitBlockRange(s.providers[idx], startBlock, batchSize)
		if err == nil && len(blocks) > 0 && (want == 0 || len(blocks) == want) {
			return blocks, idx, nil
		}
		if err == nil {
			err = fmt.Errorf("provider %d returned %d blocks", idx, len(blocks))
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no other provider to ask")
	}
	return make([]hivego.Block, 0), -1, lastErr
}

func (s *Streamer) awaitBlockRange(client BlockClient, startBlock, batchSize uint64) ([]hivego.Block, error) {
	p := promise.New(func(resolve func([]hivego.Block), reject func(error)) {
		blocks, err := client.GetBlockRange(int(startBlock), int(batchSize))
		if err != nil {
			reject(err)
			return
		}
		resolve(blocks)
	})

	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()

	blocks, err := p.Await(ctx)
	if blocks == nil || *blocks == nil {
		return make([]hivego.Block, 0), err
	}
	return *blocks, err
}

func (s *Streamer) storeBlocks(blocks []hivego.Block) error {
	hiveBlocks := make([]hiveblocks.HiveBlock, len(blocks))
	for i, block := range blocks {
		// init the filtered block with essential fields
		hiveBlock := hiveblocks.HiveBlock{
			BlockNumber:  uint64(block.BlockNumber),
			BlockID:      block.BlockID,
			Witness:      block.Witness,
			Timestamp:    block.Timestamp,
			Transactions: []hiveblocks.Tx{},
			MerkleRoot:   block.TransactionMerkleRoot,
		}

		needsVirtualOps := false

		txIds := block.TransactionIds

		// filter txs within the block
		for i, tx := range block.Transactions {
			// filter the ops within this tx
			filteredTx := hiveblocks.Tx{
				Index:         i,
				TransactionID: txIds[i],
				Operations:    []hivego.Operation{},
			}
			shouldInclude := false

			for _, op := range tx.Operations {
				// remove any postfix of "_operation" if it exists from op.Type
				if len(op.Type) > 10 && op.Type[len(op.Type)-10:] == "_operation" {
					op.Type = op.Type[:len(op.Type)-10]
				}
				for _, filter := range s.filters {
					// if the streamer is paused or stopped, skip block processing, this
					// fixes some case where the streamer is stopped but some other go routine
					// is still finishing up a cycle of processing
					if !s.canStore() {
						return fmt.Errorf("streamer is paused or stopped")
					}
					blockParams := &BlockParams{
						NeedsVirtualOps: false,
						BlockHeight:     uint64(block.BlockNumber),
					}
					if filter(op, blockParams) {
						if blockParams.NeedsVirtualOps {
							needsVirtualOps = true
						}
						shouldInclude = true
						break
					}
				}

				filteredTx.Operations = append(filteredTx.Operations, op)
			}

			// add the tx if it has any ops that passed the filters
			if shouldInclude {
				hiveBlock.Transactions = append(hiveBlock.Transactions, filteredTx)
			}
		}

		if needsVirtualOps {
			vlog.Trace("Pulling virtual ops")
			// review2 HIGH #25: the error was discarded with `_`. On an RPC
			// failure virtualOps would be empty and the block was stored as
			// if it had no virtual ops — permanently dropping deposits /
			// payouts that depend on them. Fail closed: abort this batch so
			// it is retried rather than persisting an incomplete block.
			// HIVE-VOPS-UNCHECKED-INTEREST-1: with two or more APIs the virtual
			// ops are confirmed by a second provider, as the block itself is.
			virtualOps, vopErr := s.fetchVirtualOpsConfirmed(int(block.BlockNumber))
			if vopErr != nil {
				return fmt.Errorf("streamer: FetchVirtualOps block %d: %w", block.BlockNumber, vopErr)
			}
			bbytes, _ := json.Marshal(virtualOps)
			vlog.Trace("virtual ops fetched", "data", string(bbytes))
			filteredOps := make([]hivego.VirtualOp, 0)
			for _, vop := range virtualOps {
				for _, vFilter := range s.vFilters {
					if vFilter(vop) {
						filteredOps = append(filteredOps, vop)
					}
				}
			}
			hiveBlock.VirtualOps = filteredOps
		}

		hiveBlocks[i] = hiveBlock
	}

	// if the streamer is paused or stopped, skip block processing, this
	// fixes some case where the streamer is stopped but some other go routine
	// is still finishing up a cycle of processing
	if !s.canStore() {
		return fmt.Errorf("streamer is paused or stopped")
	}

	// store the block with filtered txs
	//
	// even if a block has no txs, we store
	if err := s.hiveBlocks.StoreBlocks(s.headHeight, hiveBlocks...); err != nil {
		if err.Error() == "empty blocks" {
			return nil
		}
		return fmt.Errorf("failed to store block: %v", err)
	}

	return nil
}

func (s *Streamer) Pause() {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.streamPaused = true
}

func (s *Streamer) Resume() error {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	select {
	case <-s.ctx.Done():
		return fmt.Errorf("streamer is stopped")
	default:
		s.streamPaused = false
		return nil
	}
}

func (s *Streamer) canStore() bool {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	return !s.streamPaused && !s.IsStopped()
}

func (s *Streamer) Stop() error {
	s.stopOnlyOnce.Do(func() {
		s.cancel() // cancel context to signal all goroutines to stop

		// wait for the block processing goroutines with a timeout
		// to ensure we don't wait forever
		stoppedProcessing := make(chan struct{})
		go func() {
			s.processWg.Wait()
			close(stoppedProcessing)
		}()

		select {
		case <-stoppedProcessing:
			vlog.Debug("all processing routines stopped successfully")
		case <-time.After(5 * time.Second):
			vlog.Warn("timeout waiting for processing routines to stop")
		}

		// Wait (bounded) for the stream and head-tracker loops to fully
		// exit so nothing reads the streamer's shared state after Stop
		// returns — teardown and tests rely on that ordering.
		if func() bool {
			s.mtx.Lock()
			defer s.mtx.Unlock()
			return s.started
		}() {
			select {
			case <-s.streamExited:
			case <-time.After(5 * time.Second):
				vlog.Warn("timeout waiting for the block stream loop to stop")
			}
			select {
			case <-s.trackerExited:
			case <-time.After(5 * time.Second):
				vlog.Warn("timeout waiting for the head tracker loop to stop")
			}
		}
	})
	return nil
}

func (s *Streamer) IsPaused() bool {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	return s.streamPaused
}

func (s *Streamer) IsStopped() bool {
	return false
}

func (s *Streamer) HeadHeight() uint64 {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	return s.headHeight
}

func (s *Streamer) StartBlock() uint64 {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	return *s.startBlock
}

// validateBatch checks that blocks is exactly the contiguous, linked run that
// starts at startBlock: block numbers startBlock, startBlock+1, ... with no
// hole; each block's `previous` is the id of the one before it, and the first
// one's `previous` is the stored id of startBlock-1 when that block is stored
// (skipped when a provider leaves `previous` empty: the contiguity check is
// the one that cannot be bypassed); and every block carries one transaction
// id per transaction.
//
// It cannot detect a provider that forges a whole consistent chain of its own
// (that needs the witness signature or a second provider, design 10c option
// 2/3, owner decision); it does make one omitted, reordered or altered block
// fail instead of being silently skipped or crash-looping the node.
func (s *Streamer) validateBatch(startBlock uint64, blocks []hivego.Block) error {
	prevId := ""
	if startBlock > 0 && s.hiveBlocks != nil {
		if prev, err := s.hiveBlocks.GetBlock(startBlock - 1); err == nil {
			prevId = prev.BlockID
		}
	}
	for i, b := range blocks {
		want := startBlock + uint64(i)
		if uint64(b.BlockNumber) != want {
			return fmt.Errorf("block %d of the batch is #%d, want #%d (a hole or a reorder)", i, b.BlockNumber, want)
		}
		if prevId != "" && b.Previous != "" && b.Previous != prevId {
			return fmt.Errorf("block #%d previous=%s, but block #%d is %s (not linked)", want, b.Previous, want-1, prevId)
		}
		if len(b.TransactionIds) != len(b.Transactions) {
			return fmt.Errorf("block #%d has %d transactions but %d transaction ids", want, len(b.Transactions), len(b.TransactionIds))
		}
		prevId = b.BlockID
	}
	return nil
}

// CrossCheckMaxUnavailable: how many consecutive unconfirmed rounds pass
// between two ERROR lines while no second provider can be reached. It no
// longer lets a batch through on one provider (HIVE-CROSSCHECK-STUCK-FAILOPEN-1);
// a provider that answers but DISAGREES never counts toward it.
var CrossCheckMaxUnavailable = 7

// crossCheckFetchTries: second-provider fetches per batch before the batch
// counts as unconfirmed (each fetch rotates to the next provider).
var crossCheckFetchTries = 3

// CrossCheckEnabled turns the second-provider check on (H4). Off in in-process
// tests that use a single mock provider; production and devnet (several
// hived / one hived, which agrees with itself) keep it on.
var CrossCheckEnabled = true

// crossCheckBatch re-fetches the batch from the next provider when it carries
// Magi operations and compares block ids, transaction ids and the Magi
// operations themselves. Returns ok=false to make the caller retry.
func (s *Streamer) crossCheckBatch(startBlock uint64, blocks []hivego.Block) (bool, error) {
	if !CrossCheckEnabled || !s.batchHasMagiOps(blocks) {
		return true, nil
	}
	// Mainnet-conditions check (owner rule 11-28; measured that day: one of
	// the five listed providers dead, one at ~6 s): a single failed second
	// fetch used to fail the whole batch (re-fetched after a 1 s backoff), so
	// a dead provider in the rotation cost about one batch in five. Each call
	// rotates to the next provider, so try up to crossCheckFetchTries in a row
	// and take the first FULL answer. Only a fetch FAILURE moves on; an answer
	// that disagrees is never shopped around (it fails the batch below).
	var second []hivego.Block
	var err error
	switch {
	case len(s.providers) == 1:
		// One API configured: asking it again only gets the same answer.
		return true, nil
	case len(s.providers) >= 2 && s.servedBy > 0:
		// A DIFFERENT provider than the one that served this copy, chosen here,
		// not by the shared client's rotation.
		var idx int
		second, idx, err = s.fetchFromProviders(s.confirmIdx, startBlock, uint64(len(blocks)), s.servedBy-1, len(blocks), crossCheckFetchTries)
		if idx >= 0 {
			s.confirmIdx = idx
		}
	default:
		for try := 0; try < crossCheckFetchTries; try++ {
			second, err = s.awaitBlockRange(s.client, startBlock, uint64(len(blocks)))
			if err == nil && len(second) == len(blocks) {
				break
			}
		}
	}
	if err != nil || len(second) != len(blocks) {
		// HIVE-CROSSCHECK-STUCK-FAILOPEN-1 (incident run 11-30, the Kelp DAO
		// 2026-04 shape: poison one source, knock out the others, the verifier
		// falls back to the poisoned one). A batch with Magi operations used to
		// be accepted on ONE provider after CrossCheckMaxUnavailable unconfirmed
		// rounds, so one lying API plus a few dead ones got a forged deposit
		// credited. With two or more APIs configured it is now never taken on
		// one: the node waits (the cursor holds, nothing is lost) and logs an
		// ERROR every CrossCheckMaxUnavailable rounds until a second provider
		// answers. A node with one configured API is unchanged (above).
		s.crossCheckUnavailable++
		// The next round asks the providers this one did not: the start used
		// to move only when someone answered, so with five APIs the fourth
		// alternative was never asked.
		if n := len(s.providers); n >= 2 {
			s.confirmIdx = (s.confirmIdx + crossCheckFetchTries) % n
		}
		if s.crossCheckUnavailable%CrossCheckMaxUnavailable == 0 {
			vlog.Error("H4: no second Hive provider has confirmed this batch; it is NOT taken on one provider. Check this node's Hive APIs (HiveURIs)", "startBlock", startBlock, "rounds", s.crossCheckUnavailable, "err", err)
		}
		if err == nil {
			err = fmt.Errorf("second provider returned %d blocks, want %d", len(second), len(blocks))
		}
		return false, err
	}
	s.crossCheckUnavailable = 0
	if why := s.compareCopies(blocks, second); why != nil {
		// A disagreement moves BOTH providers on, so the next attempt pairs two
		// different ones: a liar can neither keep serving the first copy nor
		// keep vetoing the confirmation of honest copies.
		s.rotateAfterRefusal()
		if n := len(s.providers); n >= 2 {
			s.confirmIdx = (s.confirmIdx + 1) % n
		}
		return false, why
	}
	return true, nil
}

// compareCopies reports how two copies of a batch disagree on block ids,
// transaction ids or Magi operations (nil when they agree).
func (s *Streamer) compareCopies(blocks, second []hivego.Block) error {
	for i := range blocks {
		a, b := blocks[i], second[i]
		if a.BlockID != b.BlockID {
			return fmt.Errorf("block #%d: providers disagree on the block id (%s vs %s)", a.BlockNumber, a.BlockID, b.BlockID)
		}
		// C0-L4 (R1b, 12-01): the header fields the node stores from the first
		// copy. Timestamp becomes a Magi tx's timestamp (contracts read it as
		// block.timestamp); Witness feeds the HBD price-feed tracker's active
		// witness set. The block id does not bind them here: the node never
		// recomputes it from the header, so a provider could serve the honest
		// id with a forged timestamp or witness. Honest APIs return identical
		// headers (measured 12-01 on all 4 defaults, 50 blocks).
		if a.Timestamp != b.Timestamp || a.Witness != b.Witness || a.Previous != b.Previous || a.TransactionMerkleRoot != b.TransactionMerkleRoot {
			return fmt.Errorf("block #%d: providers disagree on the block header", a.BlockNumber)
		}
		if strings.Join(a.TransactionIds, ",") != strings.Join(b.TransactionIds, ",") {
			return fmt.Errorf("block #%d: providers disagree on the transaction ids", a.BlockNumber)
		}
		if len(a.Transactions) != len(b.Transactions) {
			return fmt.Errorf("block #%d: providers disagree on the transaction count", a.BlockNumber)
		}
		for t := range a.Transactions {
			if !s.txHasMagiOps(a.Transactions[t], uint64(a.BlockNumber)) && !s.txHasMagiOps(b.Transactions[t], uint64(b.BlockNumber)) {
				continue
			}
			ja, _ := json.Marshal(a.Transactions[t].Operations)
			jb, _ := json.Marshal(b.Transactions[t].Operations)
			if string(ja) != string(jb) {
				return fmt.Errorf("block #%d tx %d: providers disagree on its operations", a.BlockNumber, t)
			}
		}
	}
	return nil
}

func (s *Streamer) batchHasMagiOps(blocks []hivego.Block) bool {
	for _, b := range blocks {
		for _, tx := range b.Transactions {
			if s.txHasMagiOps(tx, uint64(b.BlockNumber)) {
				return true
			}
		}
	}
	return false
}

// txHasMagiOps runs the streamer's own filters (the ones storeBlocks uses) on
// a scratch BlockParams.
func (s *Streamer) txHasMagiOps(tx hivego.Transaction, height uint64) bool {
	for _, op := range tx.Operations {
		if len(op.Type) > 10 && op.Type[len(op.Type)-10:] == "_operation" {
			op.Type = op.Type[:len(op.Type)-10]
		}
		for _, f := range s.filters {
			if f(op, &BlockParams{BlockHeight: height}) {
				return true
			}
		}
	}
	return false
}

// fetchVirtualOpsConfirmed fetches a block's virtual ops and, with two or more
// APIs configured, has a second, different provider confirm the ones this node
// uses (HIVE-VOPS-UNCHECKED-INTEREST-1, incident run 11-30). They used to come
// from one provider and were never compared: the block cross-check covers block
// ids, transaction ids and Magi operations only, so a lying API could add an
// interest_operation for the gateway, which is credited with no cap. A
// disagreement or an unreachable second provider fails the batch, which the
// caller retries; it is never taken on one provider. One configured API: as
// before.
func (s *Streamer) fetchVirtualOpsConfirmed(block int) ([]hivego.VirtualOp, error) {
	n := len(s.providers)
	if n < 2 {
		return boundedCall(s.ctx, func() ([]hivego.VirtualOp, error) { return s.client.FetchVirtualOps(block, true, false) })
	}
	first, i1, err := s.fetchVopsFrom(s.vopsIdx, -1, block, n)
	if err != nil {
		return nil, err
	}
	second, i2, err := s.fetchVopsFrom(i1+1, i1, block, crossCheckFetchTries)
	if err != nil {
		s.vopsIdx = (i1 + 1) % n
		return nil, fmt.Errorf("virtual ops of block %d not confirmed by a second provider: %w", block, err)
	}
	if a, b := s.usedVopsKey(first), s.usedVopsKey(second); a != b {
		s.vopsIdx = (i1 + 1) % n
		return nil, fmt.Errorf("virtual ops of block %d: providers %d and %d disagree", block, i1, i2)
	}
	s.vopsIdx = (i2 + 1) % n
	return first, nil
}

// fetchVopsFrom asks the providers in order from begin, skipping exclude, at
// most maxTries of them, and returns the first answer with its provider index.
func (s *Streamer) fetchVopsFrom(begin, exclude, block, maxTries int) ([]hivego.VirtualOp, int, error) {
	n := len(s.providers)
	tries := 0
	var lastErr error
	for i := 0; i < n && tries < maxTries; i++ {
		idx := ((begin+i)%n + n) % n
		if idx == exclude {
			continue
		}
		tries++
		p := s.providers[idx]
		ops, err := boundedCall(s.ctx, func() ([]hivego.VirtualOp, error) { return p.FetchVirtualOps(block, true, false) })
		if err == nil {
			return ops, idx, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no other provider to ask")
	}
	return nil, -1, lastErr
}

// usedVopsKey is the part of a block's virtual ops this node acts on: the ops
// its virtual filters keep, by type, and for interest_operation the owner and
// the interest amount and asset (state_engine.go reads exactly these). Fields
// the node never reads are left out, so two honest APIs that format them
// differently still agree.
func (s *Streamer) usedVopsKey(ops []hivego.VirtualOp) string {
	var b strings.Builder
	for _, vop := range ops {
		keep := false
		for _, f := range s.vFilters {
			if f(vop) {
				keep = true
				break
			}
		}
		if !keep {
			continue
		}
		b.WriteString(vop.Op.Type)
		b.WriteByte('|')
		if vop.Op.Type == "interest_operation" {
			owner, _ := vop.Op.Value["owner"].(string)
			b.WriteString(owner)
			if in, ok := vop.Op.Value["interest"].(map[string]interface{}); ok {
				amount, _ := in["amount"].(string)
				nai, _ := in["nai"].(string)
				b.WriteString("|" + amount + "|" + nai)
			}
		} else {
			v, _ := json.Marshal(vop.Op.Value)
			b.Write(v)
		}
		b.WriteByte('\n')
	}
	return b.String()
}
