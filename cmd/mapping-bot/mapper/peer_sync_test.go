package mapper

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// peerTestBotConfig is testBotConfig with the peer settings a test needs.
type peerTestBotConfig struct {
	testBotConfig
	peers      []PeerBot
	peerApiKey string
}

func (c *peerTestBotConfig) Peers() []PeerBot   { return c.peers }
func (c *peerTestBotConfig) PeerApiKey() string { return c.peerApiKey }

// fakePeer is a sibling instance: it serves GET /instructions and records the
// instructions pushed to its public POST /.
type fakePeer struct {
	mu           sync.Mutex
	srv          *httptest.Server
	apiKey       string
	instructions []string
	asOf         time.Time
	seenAuth     []string
	seenSince    []string
	pushed       []string
	pullStatus   int
}

func newFakePeer(t *testing.T, apiKey string, instructions []string) *fakePeer {
	t.Helper()
	p := &fakePeer{apiKey: apiKey, instructions: instructions, asOf: time.Now().UTC()}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /instructions", func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.seenAuth = append(p.seenAuth, r.Header.Get("Authorization"))
		p.seenSince = append(p.seenSince, r.URL.Query().Get("since"))
		status, instrs, asOf := p.pullStatus, p.instructions, p.asOf
		p.mu.Unlock()
		if status != 0 && status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(InstructionsResponse{Instructions: instrs, AsOf: asOf})
	})
	mux.HandleFunc("POST /", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
		var parsed struct {
			Instruction string `json:"instruction"`
		}
		_ = json.Unmarshal(body, &parsed)
		p.mu.Lock()
		p.pushed = append(p.pushed, parsed.Instruction)
		p.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	})
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	return p
}

func (p *fakePeer) pushes() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.pushed...)
}

func botWithPeers(peers []PeerBot, apiKey string) (*Bot, *mockInstructionStore) {
	bot, _, _, _, _, _ := newTestBotWithMocks()
	instr := newMockInstructionStore()
	bot.InstrDB = instr
	bot.BotConfig = &peerTestBotConfig{peers: peers, peerApiKey: apiKey}
	return bot, instr
}

// BOT-PEER-SYNC-1: a standby cannot derive an address for an instruction it never
// saw, so the pull is what makes it able to map at all. It must also not take a
// peer's word on validity.
func TestPullPeer_WatchesThePeersInstructionsAndRejectsJunk(t *testing.T) {
	peer := newFakePeer(t, "peer-token", []string{
		"deposit_to=hive:alice",
		"deposit_to=hive:bob",
		"deposit_to=not a vsc address",
		"no_recognised_field=1",
	})
	bot, instr := botWithPeers([]PeerBot{{Url: peer.srv.URL, ApiKey: "peer-token"}}, "")

	asOf, err := bot.pullPeer(context.Background(), PeerBot{Url: peer.srv.URL, ApiKey: "peer-token"}, time.Time{})
	require.NoError(t, err)
	assert.False(t, asOf.IsZero(), "the peer's own clock is the next cursor")

	watched, err := instr.ListSince(context.Background(), time.Time{})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"deposit_to=hive:alice", "deposit_to=hive:bob"}, watched,
		"valid instructions are watched; a peer's junk is refused the same way a user's is")

	peer.mu.Lock()
	auth := peer.seenAuth
	peer.mu.Unlock()
	assert.Equal(t, []string{"Bearer peer-token"}, auth, "the peer's list is authenticated, never public")
}

// Without the peer's token there is no catch-up, which is the one thing a standby
// needs. Fail loudly instead of looking healthy and watching nothing.
func TestPullPeer_WithoutApiKeyIsAnError(t *testing.T) {
	peer := newFakePeer(t, "peer-token", []string{"deposit_to=hive:alice"})
	bot, instr := botWithPeers(nil, "")

	_, err := bot.pullPeer(context.Background(), PeerBot{Url: peer.srv.URL}, time.Time{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ApiKey")

	watched, err := instr.ListSince(context.Background(), time.Time{})
	require.NoError(t, err)
	assert.Empty(t, watched)
}

// The cursor must not advance past a peer that failed, or the window it was asked
// for is lost for good and its instructions are never learned.
func TestPullAllPeers_CursorHoldsWhileAPeerIsFailing(t *testing.T) {
	good := newFakePeer(t, "tok", []string{"deposit_to=hive:alice"})
	bad := newFakePeer(t, "tok", []string{"deposit_to=hive:bob"})
	bad.mu.Lock()
	bad.pullStatus = http.StatusInternalServerError
	bad.mu.Unlock()
	peers := []PeerBot{{Url: good.srv.URL, ApiKey: "tok"}, {Url: bad.srv.URL, ApiKey: "tok"}}
	bot, instr := botWithPeers(peers, "")

	next := bot.pullAllPeers(context.Background(), peers, time.Time{})
	assert.True(t, next.IsZero(), "a failing peer keeps the cursor, so its window is re-asked")

	watched, err := instr.ListSince(context.Background(), time.Time{})
	require.NoError(t, err)
	assert.Equal(t, []string{"deposit_to=hive:alice"}, watched,
		"the reachable peer is still synced")

	// Once every peer answers, the cursor advances to the oldest peer clock.
	bad.mu.Lock()
	bad.pullStatus = http.StatusOK
	bad.mu.Unlock()
	next = bot.pullAllPeers(context.Background(), peers, time.Time{})
	assert.False(t, next.IsZero(), "with every peer answering the cursor advances")
	assert.True(t, next.Before(time.Now().UTC()), "the cursor is skewed back, never into the future")
}

// A push reaches the peer's ordinary public endpoint: the same request a user
// makes, so no secret is shared to send one.
func TestPushInstructionToPeers_UsesThePublicRequestEndpoint(t *testing.T) {
	peer := newFakePeer(t, "tok", nil)
	bot, _ := botWithPeers([]PeerBot{{Url: peer.srv.URL, ApiKey: "tok"}}, "")

	bot.PushInstructionToPeers("deposit_to=hive:carol")

	require.Eventually(t, func() bool { return len(peer.pushes()) == 1 }, 5*time.Second, 20*time.Millisecond)
	assert.Equal(t, []string{"deposit_to=hive:carol"}, peer.pushes())
}

func TestPushInstructionToPeers_NoPeersIsANoOp(t *testing.T) {
	bot, _ := botWithPeers(nil, "")
	bot.PushInstructionToPeers("deposit_to=hive:carol") // must not panic or block
}

// RunPeerSync must return at once with no peers, so an ordinary single bot pays
// nothing for the feature.
func TestRunPeerSync_NoPeersReturnsImmediately(t *testing.T) {
	bot, _ := botWithPeers(nil, "")
	done := make(chan struct{})
	go func() { bot.RunPeerSync(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RunPeerSync did not return with no peers configured")
	}
}

// ListInstructionsSince is what the endpoint serves; asOf is the server's clock so
// the caller's cursor cannot drift with its own.
func TestListInstructionsSince(t *testing.T) {
	bot, instr := botWithPeers(nil, "tok")
	_, err := instr.Touch(context.Background(), "deposit_to=hive:dave")
	require.NoError(t, err)

	resp, err := bot.ListInstructionsSince(context.Background(), time.Time{})
	require.NoError(t, err)
	assert.Equal(t, []string{"deposit_to=hive:dave"}, resp.Instructions)
	assert.False(t, resp.AsOf.IsZero())
}

// A pull must apply the SAME validity check as the bot's own POST /, contract and
// all. The BTC mapping contract proves the sending address itself
// (SENDER-REFUND-1), so refund_to is optional there — and a standby that
// validated a pull with the stricter ValidateInstruction silently refused every
// such swap instruction, i.e. exactly the deposits it exists to cover. Caught
// against milo's live testnet bot on 2026-12-20: 3 instructions served, 1 refused.
func TestPullPeer_AppliesTheSameRuleAsThePublicEndpoint(t *testing.T) {
	// The real instruction that exposed this, plus one that is junk either way.
	swapWithoutRefund := "swap_to=hive%3Atibfox&swap_asset_out=hbd&min_amount_out=12381"
	peer := newFakePeer(t, "peer-token", []string{
		swapWithoutRefund,
		"deposit_to=not a vsc address",
	})

	t.Run("a contract that proves senders needs no refund_to", func(t *testing.T) {
		bot, instr := botWithPeers([]PeerBot{{Url: peer.srv.URL, ApiKey: "peer-token"}}, "")
		bot.senderProbe.ok = true // as if proveSender answered
		bot.senderProbe.checked = time.Now()
		require.True(t, bot.ProvesSenders())

		_, err := bot.pullPeer(context.Background(), PeerBot{Url: peer.srv.URL, ApiKey: "peer-token"}, time.Time{})
		require.NoError(t, err)

		watched, err := instr.ListSince(context.Background(), time.Time{})
		require.NoError(t, err)
		assert.Equal(t, []string{swapWithoutRefund}, watched,
			"the swap POST / would have accepted is watched; the junk is still refused")
	})

	t.Run("a contract that does not still requires refund_to", func(t *testing.T) {
		bot, instr := botWithPeers([]PeerBot{{Url: peer.srv.URL, ApiKey: "peer-token"}}, "")
		bot.senderProbe.checked = time.Now() // probed, answered no
		require.False(t, bot.ProvesSenders())

		_, err := bot.pullPeer(context.Background(), PeerBot{Url: peer.srv.URL, ApiKey: "peer-token"}, time.Time{})
		require.NoError(t, err)

		watched, err := instr.ListSince(context.Background(), time.Time{})
		require.NoError(t, err)
		assert.Empty(t, watched, "without proveSender a swap really does need refund_to")
	})
}
