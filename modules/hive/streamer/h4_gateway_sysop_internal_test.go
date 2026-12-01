package streamer

import (
	"context"
	"testing"

	"github.com/vsc-eco/hivego"
)

// R1b H1 (incident run 11-30): gateway system ops (vsc.actions, vsc.tss_halt,
// ...) are accepted when RequiredAuths[0] is the gateway account, as read from
// the provider's JSON. The cross-check compares the full operations of every
// Magi transaction, required_auths included, so a lying provider cannot forge
// one alone.
type sysopProvider struct{ liar bool }

func sysopBlock(n int, auth string) hivego.Block {
	b := blockAt(n, false)
	b.Transactions = []hivego.Transaction{{Operations: []hivego.Operation{{Type: "custom_json_operation", Value: map[string]interface{}{
		"required_auths": []interface{}{auth}, "required_posting_auths": []interface{}{}, "id": "vsc.actions", "json": "{}",
	}}}}}
	b.TransactionIds = []string{"t-sysop"}
	return b
}

func (p *sysopProvider) GetDynamicGlobalProps() ([]byte, error) { return []byte(`{}`), nil }
func (p *sysopProvider) FetchVirtualOps(int, bool, bool) ([]hivego.VirtualOp, error) {
	return nil, nil
}
func (p *sysopProvider) GetBlockRange(start, count int) ([]hivego.Block, error) {
	auth := "mallory"
	if p.liar {
		auth = "vsc.gateway"
	}
	out := []hivego.Block{}
	for i := 0; i < count; i++ {
		out = append(out, sysopBlock(start+i, auth))
	}
	return out, nil
}

func TestH4_ForgedGatewaySystemOpNeedsASecondProvider(t *testing.T) {
	vscOps := func(op hivego.Operation, _ *BlockParams) bool {
		id, _ := op.Value["id"].(string)
		return op.Type == "custom_json" && len(id) > 4 && id[:4] == "vsc."
	}
	liar := &sysopProvider{liar: true}
	s := &Streamer{client: liar, ctx: context.Background(), filters: []FilterFunc{vscOps}}
	s.SetProviders([]BlockClient{liar, &sysopProvider{}, &sysopProvider{}})
	liarServed, honestAccepted := 0, 0
	for r := 1; r <= 6*CrossCheckMaxUnavailable; r++ {
		blocks, err := s.fetchBlockBatch(1001, 1)
		if err != nil {
			continue
		}
		auth := blocks[0].Transactions[0].Operations[0].Value["required_auths"].([]interface{})[0]
		ok, _ := s.crossCheckBatch(1001, blocks)
		if auth == "vsc.gateway" {
			liarServed++
			if ok {
				t.Fatalf("round %d: a vsc.actions op signed by the gateway, served by one provider, was accepted", r)
			}
		} else if ok {
			honestAccepted++
		}
	}
	// Both arms must have happened, or the test proved nothing.
	if liarServed == 0 || honestAccepted == 0 {
		t.Fatalf("liar copies offered %d, honest copies accepted %d: both must be > 0", liarServed, honestAccepted)
	}
	t.Logf("liar copies offered and refused: %d; honest copies accepted: %d", liarServed, honestAccepted)
}
