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

// Every other provider down: after CrossCheckMaxUnavailable refusals the
// batch is accepted on one provider (bounded stall), never on a disagreement.
type oneUp struct{ calls int }

func (p *oneUp) GetDynamicGlobalProps() ([]byte, error)                      { return []byte(`{}`), nil }
func (p *oneUp) FetchVirtualOps(int, bool, bool) ([]hivego.VirtualOp, error) { return nil, nil }
func (p *oneUp) GetBlockRange(start, count int) ([]hivego.Block, error) {
	p.calls++
	return nil, context.DeadlineExceeded
}

func TestH4_SecondProviderUnreachableIsBounded(t *testing.T) {
	gatewayFilter := func(op hivego.Operation, _ *BlockParams) bool { return op.Type == "transfer" }
	s := &Streamer{client: &oneUp{}, ctx: context.Background(), filters: []FilterFunc{gatewayFilter}}
	batch := []hivego.Block{blockAt(1001, true)}
	accepted := -1
	for i := 1; i <= CrossCheckMaxUnavailable+1; i++ {
		if ok, _ := s.crossCheckBatch(1001, batch); ok {
			accepted = i
			break
		}
	}
	if accepted != CrossCheckMaxUnavailable {
		t.Fatalf("accepted on attempt %d, want %d (bounded degraded mode)", accepted, CrossCheckMaxUnavailable)
	}
}
