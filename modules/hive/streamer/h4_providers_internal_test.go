package streamer

import (
	"context"
	"testing"

	"github.com/vsc-eco/hivego"
)

// countingProvider answers every range with honest Magi blocks (or `short`
// blocks fewer) and counts its calls.
type countingProvider struct {
	calls int
	short int
	dead  bool
}

func (p *countingProvider) GetDynamicGlobalProps() ([]byte, error) { return []byte(`{}`), nil }
func (p *countingProvider) FetchVirtualOps(int, bool, bool) ([]hivego.VirtualOp, error) {
	return nil, nil
}
func (p *countingProvider) GetBlockRange(start, count int) ([]hivego.Block, error) {
	p.calls++
	if p.dead {
		return nil, context.DeadlineExceeded
	}
	out := []hivego.Block{}
	for i := 0; i < count-p.short; i++ {
		out = append(out, magiBlockAt(start+i))
	}
	return out, nil
}

func allPass(hivego.Operation, *BlockParams) bool { return true }

// One API configured: no second fetch (it could only repeat the same answer).
func TestH4Providers_OneProviderNoRefetch(t *testing.T) {
	p := &countingProvider{}
	s := &Streamer{client: p, ctx: context.Background(), filters: []FilterFunc{allPass}}
	s.SetProviders([]BlockClient{p})
	blocks, err := s.fetchBlockBatch(1001, 2)
	if err != nil || len(blocks) != 2 {
		t.Fatalf("fetch: %v %d", err, len(blocks))
	}
	if ok, err := s.crossCheckBatch(1001, blocks); !ok {
		t.Fatalf("one provider: the batch must be taken from it: %v", err)
	}
	if p.calls != 1 {
		t.Fatalf("one provider: %d range calls, want 1 (no self-confirmation)", p.calls)
	}
}

// The confirmation never asks the provider that served the first copy, moves
// past a dead or short provider, and fails the batch only when every other
// provider it may ask fails.
func TestH4Providers_ConfirmationSkipsTheFirstProviderAndBadAnswers(t *testing.T) {
	ps := []*countingProvider{{}, {dead: true}, {short: 1}, {}}
	cl := []BlockClient{ps[0], ps[1], ps[2], ps[3]}
	s := &Streamer{client: ps[0], ctx: context.Background(), filters: []FilterFunc{allPass}}
	s.SetProviders(cl)
	for round := 0; round < 8; round++ {
		blocks, err := s.fetchBlockBatch(1001, 3)
		if err != nil {
			t.Fatalf("round %d fetch: %v", round, err)
		}
		first := s.servedBy - 1
		before := make([]int, len(ps))
		for i, p := range ps {
			before[i] = p.calls
		}
		ok, err := s.crossCheckBatch(1001, blocks)
		if !ok {
			t.Fatalf("round %d: two healthy providers exist, the batch must be confirmed: %v", round, err)
		}
		if ps[first].calls != before[first] {
			t.Fatalf("round %d: the confirmation asked provider %d, which served the first copy", round, first)
		}
	}
	// Only the first copy's provider is healthy: the confirmation fails (and
	// counts toward the bounded degraded mode), it never asks that provider.
	solo := []*countingProvider{{}, {dead: true}, {dead: true}}
	s2 := &Streamer{client: solo[0], ctx: context.Background(), filters: []FilterFunc{allPass}}
	s2.SetProviders([]BlockClient{solo[0], solo[1], solo[2]})
	s2.firstIdx = 0 // the first copy comes from provider 0
	blocks, err := s2.fetchBlockBatch(1001, 2)
	if err != nil || s2.servedBy != 1 {
		t.Fatalf("setup: first copy from provider 0, got servedBy=%d err=%v", s2.servedBy, err)
	}
	calls0 := solo[0].calls
	if ok, _ := s2.crossCheckBatch(1001, blocks); ok {
		t.Fatal("no OTHER provider answered, yet the batch was confirmed")
	}
	if solo[0].calls != calls0 {
		t.Fatal("the confirmation went back to the provider that served the first copy")
	}
	if s2.crossCheckUnavailable != 1 {
		t.Fatalf("unavailable counter %d, want 1", s2.crossCheckUnavailable)
	}
}

// Mainnet-conditions check (11-28: one of five providers dead): both fetches
// stay on a provider that answers, so the dead one is asked about once, not on
// every batch (each ask of a dead host can cost the 10 s fetch timeout).
func TestH4Providers_DeadProviderIsNotAskedEveryBatch(t *testing.T) {
	ps := []*countingProvider{{}, {dead: true}, {}, {}, {}}
	cl := []BlockClient{}
	for _, p := range ps {
		cl = append(cl, p)
	}
	s := &Streamer{client: ps[0], ctx: context.Background(), filters: []FilterFunc{allPass}}
	s.SetProviders(cl)
	s.firstIdx, s.confirmIdx = 1, 1 // start ON the dead provider, the worst case
	for batch := 0; batch < 40; batch++ {
		blocks, err := s.fetchBlockBatch(uint64(1001+batch), 2)
		if err != nil {
			t.Fatalf("batch %d: %v", batch, err)
		}
		if ok, err := s.crossCheckBatch(uint64(1001+batch), blocks); !ok {
			t.Fatalf("batch %d not confirmed: %v", batch, err)
		}
	}
	if ps[1].calls > 2 {
		t.Fatalf("the dead provider was asked %d times over 40 batches, want at most 2", ps[1].calls)
	}
}
