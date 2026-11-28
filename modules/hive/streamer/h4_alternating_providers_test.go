package streamer_test

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"vsc-node/lib/test_utils"
	"vsc-node/modules/aggregate"
	"vsc-node/modules/hive/streamer"

	"github.com/vsc-eco/hivego"
)

// H4 A/B: two providers, alternating per call; the liar adds a forged
// 1,000,000 HBD deposit to vsc.gateway in block 995. NOTE (11-28): this mock
// rotates on every GetBlockRange, which the real hivego does NOT do (see
// h4_real_hivego_test.go); it exercises only the shared-client fallback that
// production no longer uses for block batches (Streamer.SetProviders).
type altClient struct {
	mu    sync.Mutex
	calls int
}

func (*altClient) GetDynamicGlobalProps() ([]byte, error) {
	return json.Marshal(map[string]interface{}{"last_irreversible_block_num": float64(1000)})
}
func (c *altClient) GetBlockRange(start, count int) ([]hivego.Block, error) {
	c.mu.Lock()
	liar := c.calls%3 == 0 // three providers, one liar
	c.calls++
	c.mu.Unlock()
	out := []hivego.Block{}
	for i := 0; i < count; i++ {
		n := start + i
		b := hivego.Block{Timestamp: time.Now().UTC().Format(time.RFC3339), BlockNumber: n, BlockID: fmt.Sprintf("blk-%d", n)}
		if liar && n == 995 {
			b.TransactionIds = []string{"forged"}
			b.Transactions = []hivego.Transaction{{Operations: []hivego.Operation{{Type: "transfer_operation", Value: map[string]interface{}{
				"from": "mallory", "to": "vsc.gateway", "amount": "1000000.000 HBD", "memo": ""}}}}}
		}
		out = append(out, b)
	}
	return out, nil
}
func (*altClient) FetchVirtualOps(int, bool, bool) ([]hivego.VirtualOp, error) { return nil, nil }

func TestH4AlternatingProvidersOneLiar(t *testing.T) {
	db := &test_utils.MockHiveBlockDb{}
	start := uint64(990)
	gw := func(op hivego.Operation, _ *streamer.BlockParams) bool {
		to, _ := op.Value["to"].(string)
		return op.Type == "transfer" && to == "vsc.gateway"
	}
	s := streamer.NewStreamer(&altClient{}, db, []streamer.FilterFunc{gw}, nil, &start)
	test_utils.RunPlugin(t, aggregate.New([]aggregate.Plugin{db, s}))
	time.Sleep(8 * time.Second)
	forged := false
	stored := 0
	for _, b := range db.Blocks {
		stored++
		for _, tx := range b.Transactions {
			if tx.TransactionID == "forged" {
				forged = true
			}
		}
	}
	t.Logf("H4-AB stored=%d forged deposit stored=%v", stored, forged)
	if forged {
		t.Fatal("a forged deposit served by ONE of three providers was stored")
	}
	if stored < 10 {
		t.Fatalf("only %d blocks stored: the honest majority's data must still get through", stored)
	}
}
