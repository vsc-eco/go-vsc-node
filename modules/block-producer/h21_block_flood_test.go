package blockproducer

import (
	"context"
	"testing"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"
)

// H21 BLOCK-TOPIC-FLOOD-1 (master row 51, HIGH): the block topic admitted any
// message, and `producer` / `account` are unsigned, so any peer could send
// "the scheduled producer's" block for a future slot and hold a dispatch slot
// for 10 s each. These pin the guard: the authenticated author must be the
// member the message names, and each author is capped.

func authoredBy(id peer.ID) *pubsub.Message {
	return &pubsub.Message{Message: &pb.Message{From: []byte(id)}}
}

func blockFrom(producer string, slot uint64) p2pMessage {
	return p2pMessage{Type: "block", SlotHeight: slot, Data: map[string]interface{}{"producer": producer}}
}

func sigFrom(account string, slot uint64) p2pMessage {
	return p2pMessage{Type: "block_sig", SlotHeight: slot, Data: map[string]interface{}{"account": account, "sig": "x"}}
}

func TestH21_BlockAuthorMustBeTheNamedMember(t *testing.T) {
	alicePeer, bobPeer, stranger := peer.ID("alice-peer-h21"), peer.ID("bob-peer-h21"), peer.ID("stranger-h21")
	bp := &BlockProducer{}
	bp.memberPeers.Store(map[peer.ID]string{alicePeer: "alice", bobPeer: "bob"})
	spec := p2pSpec{bp: bp}
	ctx := context.Background()
	cases := []struct {
		name   string
		author peer.ID
		msg    p2pMessage
		want   bool
	}{
		{"producer's own block", alicePeer, blockFrom("alice", 100), true},
		{"member forging another member's block", bobPeer, blockFrom("alice", 110), false},
		{"stranger claiming the producer", stranger, blockFrom("alice", 120), false},
		{"member's own block_sig", bobPeer, sigFrom("bob", 100), true},
		{"stranger block_sig claiming a member", stranger, sigFrom("bob", 100), false},
		{"member block_sig claiming another member", alicePeer, sigFrom("bob", 100), false},
		{"unknown type", alicePeer, p2pMessage{Type: "garbage"}, false},
	}
	for _, c := range cases {
		if got := spec.ValidateMessage(ctx, c.author, authoredBy(c.author), c.msg); got != c.want {
			t.Errorf("%s: admitted=%v, want %v", c.name, got, c.want)
		}
	}
}

func TestH21_NoMapYetFailsOpen(t *testing.T) {
	spec := p2pSpec{bp: &BlockProducer{}}
	a := peer.ID("anyone-h21-open")
	if !spec.ValidateMessage(context.Background(), a, authoredBy(a), blockFrom("alice", 1)) {
		t.Fatal("before the member map exists a block must be admitted (today's behaviour)")
	}
}

func TestH21_FutureSlotFloodCappedPerAuthor(t *testing.T) {
	rogue := peer.ID("rogue-producer-h21")
	bp := &BlockProducer{}
	bp.memberPeers.Store(map[peer.ID]string{rogue: "rogue"})
	spec := p2pSpec{bp: bp}
	admitted := 0
	// 26 msg/s for 10 s kept the 256 dispatch slots full before the guard.
	for i := 0; i < 260; i++ {
		if spec.ValidateMessage(context.Background(), rogue, authoredBy(rogue), blockFrom("rogue", uint64(1000+i))) {
			admitted++
		}
	}
	if admitted > 21 {
		t.Fatalf("a single (even scheduled) author got %d of 260 block messages through, want <= 21 (burst)", admitted)
	}
}
