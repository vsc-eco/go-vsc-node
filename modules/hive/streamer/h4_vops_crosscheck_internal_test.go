package streamer

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	hiveblocks "vsc-node/modules/db/vsc/hive_blocks"

	"github.com/chebyrash/promise"
	"github.com/vsc-eco/hivego"
)

// HIVE-VOPS-UNCHECKED-INTEREST-1: a block carrying a savings transfer to a
// vsc.* account makes the node fetch that block's virtual ops; they came from
// one provider and were never compared, so a lying API could add an
// interest_operation for the gateway.

type vopsAPI struct {
	mode  string // "honest", "liar" (forged gateway interest), "dead", "honest-extra" (extra field)
	calls int
}

func vopsSavingsBlock(n int) hivego.Block {
	b := blockAt(n, false)
	b.Transactions = []hivego.Transaction{{Operations: []hivego.Operation{{Type: "transfer_to_savings_operation", Value: map[string]interface{}{
		"from": "alice", "to": "vsc.gateway", "amount": "0.001 HBD", "memo": "",
	}}}}}
	b.TransactionIds = []string{"t-savings"}
	return b
}

func interestOp(block int, amount string, extra bool) hivego.VirtualOp {
	v := hivego.VirtualOp{Block: block}
	v.Op.Type = "interest_operation"
	val := map[string]interface{}{
		"owner":    "vsc.gateway",
		"interest": map[string]interface{}{"amount": amount, "precision": 3, "nai": "@@000000013"},
	}
	if extra {
		val["is_saved_into_hbd_balance"] = true
	}
	v.Op.Value = val
	return v
}

func (p *vopsAPI) GetDynamicGlobalProps() ([]byte, error) { return []byte(`{}`), nil }
func (p *vopsAPI) GetBlockRange(start, count int) ([]hivego.Block, error) {
	out := []hivego.Block{}
	for i := 0; i < count; i++ {
		out = append(out, vopsSavingsBlock(start+i))
	}
	return out, nil
}
func (p *vopsAPI) FetchVirtualOps(block int, _ bool, _ bool) ([]hivego.VirtualOp, error) {
	p.calls++
	switch p.mode {
	case "dead":
		return nil, context.DeadlineExceeded
	case "liar":
		return []hivego.VirtualOp{interestOp(block, "1000000000", false)}, nil
	case "honest-extra":
		return []hivego.VirtualOp{interestOp(block, "12", true)}, nil
	default:
		return []hivego.VirtualOp{interestOp(block, "12", false)}, nil
	}
}

type storeRecorder struct{ stored []hiveblocks.HiveBlock }

func (r *storeRecorder) Init() error                            { return nil }
func (r *storeRecorder) Start() *promise.Promise[any]           { return nil }
func (r *storeRecorder) Stop() error                            { return nil }
func (r *storeRecorder) ClearBlocks() error                     { return nil }
func (r *storeRecorder) StoreLastProcessedBlock(uint64) error   { return nil }
func (r *storeRecorder) GetLastProcessedBlock() (uint64, error) { return 0, nil }
func (r *storeRecorder) FetchStoredBlocks(uint64, uint64) ([]hiveblocks.HiveBlock, error) {
	return nil, nil
}
func (r *storeRecorder) ListenToBlockUpdates(context.Context, uint64, func(hiveblocks.HiveBlock, *uint64) error) (context.CancelFunc, <-chan error) {
	return func() {}, nil
}
func (r *storeRecorder) GetHighestBlock() (uint64, error) { return 0, nil }
func (r *storeRecorder) GetBlock(uint64) (hiveblocks.HiveBlock, error) {
	return hiveblocks.HiveBlock{}, nil
}
func (r *storeRecorder) SetMetadata(hiveblocks.Document) error     { return nil }
func (r *storeRecorder) GetMetadata() (hiveblocks.Document, error) { return hiveblocks.Document{}, nil }
func (r *storeRecorder) StoreBlocks(_ uint64, blocks ...hiveblocks.HiveBlock) error {
	r.stored = append(r.stored, blocks...)
	return nil
}

// newVopsStreamer wires the node's real filters (cmd/vsc-node/utils.go: a
// savings transfer to vsc.* needs virtual ops; main.go: keep interest ops).
func newVopsStreamer(shared BlockClient, providers ...*vopsAPI) (*Streamer, *storeRecorder) {
	savings := func(op hivego.Operation, bp *BlockParams) bool {
		if op.Type == "transfer_to_savings" {
			if to, _ := op.Value["to"].(string); len(to) > 4 && to[:4] == "vsc." {
				bp.NeedsVirtualOps = true
				return true
			}
		}
		return false
	}
	interest := func(v hivego.VirtualOp) bool { return v.Op.Type == "interest_operation" }
	rec := &storeRecorder{}
	s := &Streamer{client: shared, hiveBlocks: rec, ctx: context.Background(),
		filters: []FilterFunc{savings}, vFilters: []VirtualFilterFunc{interest}}
	if len(providers) > 0 {
		cl := make([]BlockClient, len(providers))
		for i := range providers {
			cl[i] = providers[i]
		}
		s.SetProviders(cl)
	}
	return s, rec
}

func storedInterest(rec *storeRecorder) []string {
	var out []string
	for _, b := range rec.stored {
		for _, v := range b.VirtualOps {
			if in, ok := v.Op.Value["interest"].(map[string]interface{}); ok {
				a, _ := in["amount"].(string)
				out = append(out, a)
			}
		}
	}
	return out
}

// storeUntil retries the batch the way the caller does, up to n times.
func storeUntil(s *Streamer, n int) (int, error) {
	var err error
	for r := 1; r <= n; r++ {
		if err = s.storeBlocks([]hivego.Block{vopsSavingsBlock(1001)}); err == nil {
			return r, nil
		}
	}
	return 0, err
}

// The other session's proof shape: the shared client lies, the providers are
// honest. Before the fix the forged interest was stored.
func TestH4_VopsFromALyingSharedClientAreNotStored(t *testing.T) {
	s, rec := newVopsStreamer(&vopsAPI{mode: "liar"}, &vopsAPI{mode: "honest"}, &vopsAPI{mode: "honest"})
	if _, err := storeUntil(s, 3); err != nil {
		t.Fatalf("two honest providers agree, the batch must store: %v", err)
	}
	for _, a := range storedInterest(rec) {
		if a == "1000000000" {
			t.Fatal("the forged gateway interest was stored")
		}
	}
}

// A liar among the providers: never stored; two honest ones confirm the truth.
func TestH4_LyingProviderVopsAreNeverStored(t *testing.T) {
	liar := &vopsAPI{mode: "liar"}
	s, rec := newVopsStreamer(liar, liar, &vopsAPI{mode: "honest"}, &vopsAPI{mode: "honest"})
	r, err := storeUntil(s, 6)
	if err != nil {
		t.Fatalf("not stored within 6 rounds: %v", err)
	}
	got := storedInterest(rec)
	if len(got) != 1 || got[0] != "12" {
		t.Fatalf("stored interest %v, want the honest [12]", got)
	}
	t.Logf("honest virtual ops stored on round %d; liar asked %d times", r, liar.calls)
	// Only the liar and one dead provider: never stored.
	s2, rec2 := newVopsStreamer(liar, liar, &vopsAPI{mode: "dead"})
	if _, err := storeUntil(s2, 20); err == nil || len(rec2.stored) != 0 {
		t.Fatalf("stored on one provider's word: %v %v", err, storedInterest(rec2))
	}
}

// Two honest APIs that format a field the node never reads differently still agree.
func TestH4_VopsAgreeOnTheFieldsTheNodeUses(t *testing.T) {
	s, rec := newVopsStreamer(&vopsAPI{mode: "honest"}, &vopsAPI{mode: "honest"}, &vopsAPI{mode: "honest-extra"})
	if _, err := storeUntil(s, 3); err != nil || len(storedInterest(rec)) != 1 {
		t.Fatalf("honest providers with an extra unused field disagreed: %v", err)
	}
}

// One configured API: unchanged (the shared client is trusted, and warned about at start).
func TestH4_VopsWithOneApiAreUnchanged(t *testing.T) {
	s, rec := newVopsStreamer(&vopsAPI{mode: "honest"})
	if _, err := storeUntil(s, 1); err != nil || len(storedInterest(rec)) != 1 {
		t.Fatalf("single-API node changed: %v", err)
	}
}

// emptyVops answers every virtual-op query with no ops and no error. hivego's
// batch path (rpcExecBatchFast) never turns a JSON-RPC error reply into an
// error, so this is what an API without account_history_api returns, and what
// a provider that suppresses interest returns.
type emptyVops struct{ vopsAPI }

func (p *emptyVops) FetchVirtualOps(int, bool, bool) ([]hivego.VirtualOp, error) {
	p.calls++
	return nil, nil
}

// A provider answering "no interest" cannot drop real interest: with two honest
// APIs the honest answer is stored; with only one honest API next to it the
// block is held (fail closed, retried), never stored without the interest.
func TestH4_EmptyVopsProviderCannotDropInterest(t *testing.T) {
	empty := &emptyVops{}
	s, rec := newVopsStreamer(empty)
	s.SetProviders([]BlockClient{empty, &vopsAPI{mode: "honest"}, &vopsAPI{mode: "honest"}})
	if _, err := storeUntil(s, 6); err != nil {
		t.Fatalf("two honest APIs agree, the batch must store: %v", err)
	}
	if got := storedInterest(rec); len(got) != 1 || got[0] != "12" {
		t.Fatalf("stored interest %v, want the honest [12]", got)
	}
	s2, rec2 := newVopsStreamer(empty)
	s2.SetProviders([]BlockClient{empty, &vopsAPI{mode: "honest"}})
	if _, err := storeUntil(s2, 20); err == nil || len(rec2.stored) != 0 {
		t.Fatalf("stored without the second provider's agreement: %v %v", err, storedInterest(rec2))
	}
}

// silentVops holds every virtual-op request open and never answers, like an
// API whose connection dropped mid-request (hivego has no HTTP timeout).
type silentVops struct {
	vopsAPI
	release chan struct{}
	heads   atomic.Int32
}

func (p *silentVops) FetchVirtualOps(int, bool, bool) ([]hivego.VirtualOp, error) {
	p.calls++
	<-p.release
	return nil, context.Canceled
}

func (p *silentVops) GetDynamicGlobalProps() ([]byte, error) {
	p.heads.Add(1)
	<-p.release
	return nil, context.Canceled
}

// returnsWithin fails the test if f has not returned within d.
func returnsWithin(t *testing.T, d time.Duration, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { f(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s: still blocked after %v (a silent Hive API froze the node)", what, d)
	}
}

// Mainnet conditions (owner 11-30): an API that never answers must not freeze
// block ingestion. With two other APIs the virtual ops are still confirmed; on a
// single-API node the batch fails and is retried instead of hanging; the head
// poll gives up and backs off.
func TestH4_SilentApiDoesNotFreezeTheNode(t *testing.T) {
	old := ProviderCallTimeout
	ProviderCallTimeout = 200 * time.Millisecond
	t.Cleanup(func() { ProviderCallTimeout = old })
	silent := &silentVops{release: make(chan struct{})}
	t.Cleanup(func() { close(silent.release) })

	s, rec := newVopsStreamer(silent)
	s.SetProviders([]BlockClient{silent, &vopsAPI{mode: "honest"}, &vopsAPI{mode: "honest"}})
	returnsWithin(t, 5*time.Second, "virtual ops with a silent API among three", func() {
		if _, err := storeUntil(s, 6); err != nil {
			t.Errorf("two answering APIs, the batch must store: %v", err)
		}
	})
	if got := storedInterest(rec); len(got) != 1 || got[0] != "12" {
		t.Fatalf("stored interest %v, want [12]", got)
	}

	s1, rec1 := newVopsStreamer(silent)
	returnsWithin(t, 5*time.Second, "virtual ops on a single silent API", func() {
		if _, err := storeUntil(s1, 2); err == nil || len(rec1.stored) != 0 {
			t.Errorf("a single silent API: want an error and nothing stored, got %v", err)
		}
	})

	// The head tracker keeps polling (and backing off) instead of hanging on
	// its first call.
	oldPoll := HeadBlockCheckPollIntervalBeforeFirstUpdate
	HeadBlockCheckPollIntervalBeforeFirstUpdate = 50 * time.Millisecond
	t.Cleanup(func() { HeadBlockCheckPollIntervalBeforeFirstUpdate = oldPoll })
	ctx, cancel := context.WithCancel(context.Background())
	st := &Streamer{client: silent, ctx: ctx}
	go st.trackHeadHeight()
	time.Sleep(1500 * time.Millisecond)
	cancel()
	if n := silent.heads.Load(); n < 2 {
		t.Fatalf("head poll asked the silent API %d time(s) in 1.5 s: it hung on the first call", n)
	}
}
