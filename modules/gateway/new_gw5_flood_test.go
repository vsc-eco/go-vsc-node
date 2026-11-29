package gateway

import (
	"context"
	"encoding/json"
	"testing"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"
)

// NEW-GW-5 SIGN-RESPONSE-FLOOD-FREEZE (master row 99a, HIGH, devnet-proven
// 11-10: one current witness sending ~7,500 junk sign_response/s froze Hive
// payouts). These pin the three parts of the guard.

func authored(id peer.ID) *pubsub.Message {
	return &pubsub.Message{Message: &pb.Message{From: []byte(id)}}
}

func signResp(txId, sig string) p2pMessage {
	b, _ := json.Marshal(signResponse{TxId: txId, Sig: sig})
	return p2pMessage{Type: "sign_response", Op: "execute_actions", Data: string(b)}
}

// (1) A sign_response authored by a peer that is not a registered witness is
// dropped at the validator (not handled, not relayed), once the map exists.
func TestNewGW5_SignResponseFromNonWitnessRejected(t *testing.T) {
	witness := peer.ID("witness-peer")
	ms := &MultiSig{}
	wp := map[string]bool{witness.String(): true}
	ms.witnessPeerIDs.Store(&wp)
	spec := p2pSpec{ms: ms}
	ctx := context.Background()
	if !spec.ValidateMessage(ctx, witness, authored(witness), signResp("tx", "s")) {
		t.Fatal("a registered witness's sign_response was rejected")
	}
	stranger := peer.ID("stranger-peer")
	if spec.ValidateMessage(ctx, witness, authored(stranger), signResp("tx", "s")) {
		t.Fatal("a non-witness's sign_response was admitted (relayed by a witness, authored by a stranger)")
	}
}

// (2) Even a registered witness is capped per author: a flood is cut after the
// burst, while a second, honest author is unaffected.
func TestNewGW5_PerAuthorCap(t *testing.T) {
	rogue := peer.ID("rogue-witness-gw5-cap")
	honest := peer.ID("honest-witness-gw5-cap")
	ms := &MultiSig{}
	wp := map[string]bool{rogue.String(): true, honest.String(): true}
	ms.witnessPeerIDs.Store(&wp)
	spec := p2pSpec{ms: ms}
	ctx := context.Background()
	admitted := 0
	for i := 0; i < 7500; i++ {
		if spec.ValidateMessage(ctx, rogue, authored(rogue), signResp("tx", "junk")) {
			admitted++
		}
	}
	if admitted > 31 {
		t.Fatalf("rogue author admitted %d of 7500 in one burst, want <= 31", admitted)
	}
	if !spec.ValidateMessage(ctx, honest, authored(honest), signResp("tx", "real")) {
		t.Fatal("an honest author was throttled by another author's flood")
	}
}

// (3) The collector gets at most ONE response per author per txId, however
// many that author's messages got through: the rogue cannot crowd honest
// signatures out of the 16-slot channel or make the collector verify junk.
func TestNewGW5_OneResponsePerAuthorPerTx(t *testing.T) {
	ms := &MultiSig{msgChan: make(map[string]chan *p2pMessage)}
	ch := ms.setMsgChan("tx1")
	spec := p2pSpec{ms: ms}
	ctx := context.Background()
	rogue := peer.ID("rogue-witness")
	for i := 0; i < 100; i++ {
		_ = spec.HandleMessage(ctx, rogue, signResp("tx1", "junk"), nil)
	}
	honest := []peer.ID{"h1", "h2", "h3", "h4", "h5", "h6"}
	for _, h := range honest {
		_ = spec.HandleMessage(ctx, h, signResp("tx1", "real-"+string(h)), nil)
	}
	got := len(ch)
	if got != 1+len(honest) {
		t.Fatalf("collector channel holds %d messages, want %d (1 from the rogue + one per honest signer)", got, 1+len(honest))
	}
	ms.deleteMsgChan("tx1")
	// After the collection is over the txId is forgotten.
	ch2 := ms.setMsgChan("tx1")
	_ = spec.HandleMessage(ctx, rogue, signResp("tx1", "x"), nil)
	if len(ch2) != 1 {
		t.Fatal("a new collection for the same txId did not admit the author again")
	}
}
