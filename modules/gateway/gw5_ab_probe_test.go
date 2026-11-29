package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/libp2p/go-libp2p/core/peer"
)

// A/B probe for NEW-GW-5: a rogue sends 100 junk responses for an open batch,
// then 6 honest signers answer. Unfixed: the 16-slot channel is full of junk
// and every honest signature is dropped. Fixed: 1 junk + 6 honest.
func TestNewGW5AB_FloodCrowdsOutHonest(t *testing.T) {
	ms := &MultiSig{msgChan: make(map[string]chan *p2pMessage)}
	ch := ms.setMsgChan("tx-ab")
	spec := p2pSpec{ms: ms}
	ctx := context.Background()
	mk := func(sig string) p2pMessage {
		b, _ := json.Marshal(signResponse{TxId: "tx-ab", Sig: sig})
		return p2pMessage{Type: "sign_response", Op: "execute_actions", Data: string(b)}
	}
	for i := 0; i < 100; i++ {
		_ = spec.HandleMessage(ctx, peer.ID("rogue"), mk(fmt.Sprint("junk", i)), nil)
	}
	for i := 0; i < 6; i++ {
		_ = spec.HandleMessage(ctx, peer.ID(fmt.Sprint("honest", i)), mk("real"), nil)
	}
	honest := 0
	for len(ch) > 0 {
		m := <-ch
		var r signResponse
		_ = json.Unmarshal([]byte(m.Data), &r)
		if r.Sig == "real" {
			honest++
		}
	}
	t.Logf("GW5-AB honest signatures reaching the collector: %d of 6", honest)
	if honest != 6 {
		t.Fatalf("only %d of 6 honest signatures reached the collector", honest)
	}
}
