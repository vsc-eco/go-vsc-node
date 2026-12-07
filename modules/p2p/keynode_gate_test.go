package libp2p

import (
	"crypto/rand"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/crypto"
	libp2pNet "github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	multiaddr "github.com/multiformats/go-multiaddr"
	"github.com/robfig/cron/v3"
)

type stubConnAddrs struct{}

func (stubConnAddrs) LocalMultiaddr() multiaddr.Multiaddr {
	return multiaddr.StringCast("/ip4/127.0.0.1/tcp/10720")
}
func (stubConnAddrs) RemoteMultiaddr() multiaddr.Multiaddr {
	return multiaddr.StringCast("/ip4/203.0.113.7/tcp/4001")
}

func newPeerID(t *testing.T) peer.ID {
	t.Helper()
	_, pub, err := crypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id, err := peer.IDFromPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// Row 5c guard 1: the key-node gate.
func TestKeyNodeGate(t *testing.T) {
	member, boot, stranger := newPeerID(t), newPeerID(t), newPeerID(t)
	in := func(g *p2pConnectionGater, p peer.ID) bool {
		return g.InterceptSecured(libp2pNet.DirInbound, p, stubConnAddrs{})
	}
	out := func(g *p2pConnectionGater, p peer.ID) bool { return g.InterceptPeerDial(p) }

	// Off (the default): everyone, as before.
	off := newConnectionGater()
	if !in(off, stranger) || !out(off, stranger) {
		t.Fatal("gate off: a stranger was refused")
	}

	// On, committee not known yet: open, so a node that has not synced its
	// elections still starts and syncs.
	g := newConnectionGater()
	g.enableAllowMode([]peer.ID{boot})
	if !in(g, stranger) || !out(g, stranger) {
		t.Fatal("gate on, no committee yet: a stranger was refused (must fail open)")
	}

	// On with the committee: members and static peers only, both directions.
	g.setAllowedMembers([]peer.ID{member})
	for name, p := range map[string]peer.ID{"member": member, "bootstrap": boot} {
		if !in(g, p) || !out(g, p) {
			t.Fatalf("gate on: %s refused", name)
		}
	}
	if in(g, stranger) || out(g, stranger) || g.InterceptAddrDial(stranger, nil) {
		t.Fatal("gate on: a stranger was admitted")
	}

	// The deny list still applies to a member.
	g.BlockPeer(member)
	if in(g, member) || out(g, member) {
		t.Fatal("a blocked member was admitted")
	}
}

func TestPeerIDOf(t *testing.T) {
	id := newPeerID(t)
	for _, s := range []string{id.String(), "/ip4/1.2.3.4/tcp/10720/p2p/" + id.String(), "  " + id.String() + " "} {
		got, err := peerIDOf(s)
		if err != nil || got != id {
			t.Fatalf("peerIDOf(%q) = %v, %v", s, got, err)
		}
	}
	if _, err := peerIDOf("not a peer"); err == nil {
		t.Fatal("garbage parsed as a peer")
	}
}

// A gated node must admit a newly elected member within TSS's message retry
// window (3 retries on a 3 s ticker, modules/tss), or the member's reshare
// messages are dropped. The cron parses the interval from this constant.
func TestKeyNodeRefreshBeatsTssRetry(t *testing.T) {
	const tssRetryWindow = 9 * time.Second
	if keyNodeRefreshEvery >= tssRetryWindow {
		t.Fatalf("committee reload every %v; must be under TSS's %v retry window", keyNodeRefreshEvery, tssRetryWindow)
	}
	if _, err := cron.ParseStandard("@every " + keyNodeRefreshEvery.String()); err != nil {
		t.Fatalf("cron spec %q: %v", "@every "+keyNodeRefreshEvery.String(), err)
	}
}
