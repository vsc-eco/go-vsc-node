package streamer

import (
	"context"
	"testing"

	"github.com/vsc-eco/hivego"
)

// H4 HIVE-L1-TRUST-1 (master row 10): one lying provider among several. The
// client alternates providers on every call, like hivego's rpcExec. The liar
// answers with a forged deposit to vsc.gateway in block 1001.
type twoProviders struct{ calls int }

func blockAt(n int, forged bool) hivego.Block {
	b := hivego.Block{BlockNumber: n, BlockID: hexId(n, "aa"), Previous: hexId(n-1, "aa")}
	if forged {
		b.Transactions = []hivego.Transaction{{Operations: []hivego.Operation{{Type: "transfer_operation", Value: map[string]interface{}{
			"from": "mallory", "to": "vsc.gateway", "amount": "1000000.000 HBD", "memo": "",
		}}}}}
		b.TransactionIds = []string{"forged-tx"}
	}
	return b
}

func hexId(n int, tail string) string {
	const hexd = "0123456789abcdef"
	s := make([]byte, 8)
	for i := 7; i >= 0; i-- {
		s[i] = hexd[n&0xf]
		n >>= 4
	}
	return string(s) + tail
}

func (p *twoProviders) GetDynamicGlobalProps() ([]byte, error) { return []byte(`{}`), nil }
func (p *twoProviders) FetchVirtualOps(int, bool, bool) ([]hivego.VirtualOp, error) {
	return nil, nil
}
func (p *twoProviders) GetBlockRange(start, count int) ([]hivego.Block, error) {
	liar := p.calls%2 == 0
	p.calls++
	out := make([]hivego.Block, 0, count)
	for i := 0; i < count; i++ {
		out = append(out, blockAt(start+i, liar && start+i == 1001))
	}
	return out, nil
}

func TestH4_ForgedBatchNeedsASecondProvider(t *testing.T) {
	gatewayFilter := func(op hivego.Operation, _ *BlockParams) bool {
		to, _ := op.Value["to"].(string)
		return op.Type == "transfer" && to == "vsc.gateway"
	}
	s := &Streamer{client: &twoProviders{}, ctx: context.Background(), filters: []FilterFunc{gatewayFilter}}
	first, err := s.fetchBlockBatch(1000, 3) // call 0: the liar
	if err != nil {
		t.Fatal(err)
	}
	if !s.batchHasMagiOps(first) {
		t.Fatal("setup: the forged batch must carry a gateway deposit")
	}
	ok, why := s.crossCheckBatch(1000, first) // call 1: the honest provider
	if ok {
		t.Fatal("a forged deposit batch confirmed by nobody else was accepted")
	}
	t.Logf("refused: %v", why)
	// A batch without Magi operations is not cross-checked (no extra call).
	before := s.client.(*twoProviders).calls
	plain := []hivego.Block{blockAt(2000, false)}
	if ok, _ := s.crossCheckBatch(2000, plain); !ok || s.client.(*twoProviders).calls != before {
		t.Fatal("a batch with no Magi operations must pass without a second fetch")
	}
}

// Every other provider down: the batch is never accepted on one provider
// (HIVE-CROSSCHECK-STUCK-FAILOPEN-1). It used to be, after
// CrossCheckMaxUnavailable refusals.
type oneUp struct{ calls int }

func (p *oneUp) GetDynamicGlobalProps() ([]byte, error)                      { return []byte(`{}`), nil }
func (p *oneUp) FetchVirtualOps(int, bool, bool) ([]hivego.VirtualOp, error) { return nil, nil }
func (p *oneUp) GetBlockRange(start, count int) ([]hivego.Block, error) {
	p.calls++
	return nil, context.DeadlineExceeded
}

func TestH4_SecondProviderUnreachableNeverAcceptsOnOne(t *testing.T) {
	gatewayFilter := func(op hivego.Operation, _ *BlockParams) bool { return op.Type == "transfer" }
	s := &Streamer{client: &oneUp{}, ctx: context.Background(), filters: []FilterFunc{gatewayFilter}}
	batch := []hivego.Block{blockAt(1001, true)}
	for i := 1; i <= 5*CrossCheckMaxUnavailable; i++ {
		if ok, _ := s.crossCheckBatch(1001, batch); ok {
			t.Fatalf("accepted on one provider on attempt %d", i)
		}
	}
}

// kelpProvider is a liar (serves a forged 1,000,000 HBD deposit to
// vsc.gateway), dead (DoSed) or honest.
type kelpProvider struct {
	mode  string
	calls int
}

func (p *kelpProvider) GetDynamicGlobalProps() ([]byte, error) { return []byte(`{}`), nil }
func (p *kelpProvider) FetchVirtualOps(int, bool, bool) ([]hivego.VirtualOp, error) {
	return nil, nil
}
func (p *kelpProvider) GetBlockRange(start, count int) ([]hivego.Block, error) {
	p.calls++
	if p.mode == "dead" {
		return nil, context.DeadlineExceeded
	}
	out := make([]hivego.Block, 0, count)
	for i := 0; i < count; i++ {
		if p.mode == "liar" {
			out = append(out, blockAt(start+i, true))
		} else {
			out = append(out, magiBlockAt(start+i))
		}
	}
	return out, nil
}

// rounds drives the caller's loop: fetch the batch, cross-check it, retry.
// It returns the round a batch was accepted on (0 = never) and that batch.
func rounds(ps []*kelpProvider, n int) (int, []hivego.Block) {
	cl := make([]BlockClient, len(ps))
	for i := range ps {
		cl[i] = ps[i]
	}
	allPass := func(hivego.Operation, *BlockParams) bool { return true }
	s := &Streamer{client: ps[0], ctx: context.Background(), filters: []FilterFunc{allPass}}
	s.SetProviders(cl)
	for r := 1; r <= n; r++ {
		blocks, err := s.fetchBlockBatch(1001, 1)
		if err != nil {
			continue
		}
		if ok, _ := s.crossCheckBatch(1001, blocks); ok {
			return r, blocks
		}
	}
	return 0, nil
}

// The Kelp DAO 2026-04 shape: one poisoned API, every other one knocked out.
// Before the fix the forged deposit was accepted on round CrossCheckMaxUnavailable.
func TestH4_PoisonedProviderWithTheOthersDownIsNeverAccepted(t *testing.T) {
	ps := []*kelpProvider{{mode: "liar"}, {mode: "dead"}, {mode: "dead"}, {mode: "dead"}, {mode: "dead"}}
	if r, b := rounds(ps, 10*CrossCheckMaxUnavailable); r != 0 {
		t.Fatalf("a batch was accepted on round %d with only the liar reachable (forged deposit: %v)", r, len(b) > 0 && len(b[0].Transactions) > 0 && b[0].TransactionIds[0] == "forged-tx")
	}
}

// Every configured provider gets asked: with the honest APIs at positions 0
// and 4 and three dead between them, the batch is confirmed through position
// 4. Before the fix the confirmation start moved only when someone answered,
// so position 4 was never asked.
func TestH4_EveryProviderIsAskedForTheConfirmation(t *testing.T) {
	ps := []*kelpProvider{{mode: "honest"}, {mode: "dead"}, {mode: "dead"}, {mode: "dead"}, {mode: "honest"}}
	r, _ := rounds(ps, 3)
	if r == 0 || ps[4].calls == 0 {
		t.Fatalf("not confirmed within 3 rounds (round %d); the fifth provider was asked %d times", r, ps[4].calls)
	}
}

// One configured API: unchanged, the node trusts it (and warned at start).
func TestH4_OneConfiguredApiIsUnchanged(t *testing.T) {
	if r, _ := rounds([]*kelpProvider{{mode: "honest"}}, 1); r != 1 {
		t.Fatalf("single-API node: accepted on round %d, want 1", r)
	}
}

// fiveProviders rotates like hivego: provider i serves call i % 5; provider 2
// is dead (mainnet 11-28: hive-api.3speak.tv timed out).
type fiveProviders struct{ calls int }

func (p *fiveProviders) GetDynamicGlobalProps() ([]byte, error) { return []byte(`{}`), nil }
func (p *fiveProviders) FetchVirtualOps(int, bool, bool) ([]hivego.VirtualOp, error) {
	return nil, nil
}
func (p *fiveProviders) GetBlockRange(start, count int) ([]hivego.Block, error) {
	dead := p.calls%5 == 2
	p.calls++
	if dead {
		return nil, context.DeadlineExceeded
	}
	out := make([]hivego.Block, 0, count)
	for i := 0; i < count; i++ {
		out = append(out, magiBlockAt(start+i))
	}
	return out, nil
}

func magiBlockAt(n int) hivego.Block {
	b := blockAt(n, false)
	b.Transactions = []hivego.Transaction{{Operations: []hivego.Operation{{Type: "custom_json", Value: map[string]interface{}{"id": "vsc.call"}}}}}
	b.TransactionIds = []string{"t1"}
	return b
}

// Mainnet-conditions check: a dead provider in the rotation no longer fails
// the batch's cross-check; the next provider confirms it in the same call.
func TestH4_DeadProviderInRotationDoesNotFailTheBatch(t *testing.T) {
	gatewayFilter := func(op hivego.Operation, _ *BlockParams) bool { return true }
	p := &fiveProviders{calls: 2} // the second fetch lands on the dead provider first
	s := &Streamer{client: p, ctx: context.Background(), filters: []FilterFunc{gatewayFilter}}
	ok, err := s.crossCheckBatch(1001, []hivego.Block{magiBlockAt(1001)})
	if !ok {
		t.Fatalf("a dead provider in the rotation failed the batch: %v", err)
	}
	if s.crossCheckUnavailable != 0 {
		t.Fatalf("unavailable counter %d, want 0", s.crossCheckUnavailable)
	}
}
