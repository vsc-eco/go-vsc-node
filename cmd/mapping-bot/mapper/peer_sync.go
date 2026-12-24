package mapper

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
)

// BOT-PEER-SYNC-1: keeping a standby instance able to map.
//
// The contract credits a deposit by its INSTRUCTION, and every deposit address is
// derived from one (mapper/deposit_index.go). The P2WSH script commits only to
// sha256(instruction), so an instruction CANNOT be recovered from the chain: an
// instance that never saw the request can never derive the address, never match
// the output, and never map the deposit.
//
// Each instance stores the instructions requested through its own
// POST / (database.InstructionStore). A second instance therefore starts out
// watching nothing the first one handed out - so as a backup it covers exactly the
// deposits it is not needed for. That is the failure this closes: a deposit
// address handed out days ago, BTC arriving while the primary is down.
//
// Two directions, deliberately asymmetric:
//
//   - Push, on every newly requested instruction, to the peer's ordinary public
//     POST /. It is the same request a user makes, needs no shared secret, and the
//     peer derives the identical address. Best effort: a peer that is down is
//     caught by the pull.
//   - Pull, on an interval and once at startup, from the peer's GET /instructions.
//     This is the authoritative path - it is what lets an instance that was down
//     catch up on everything it missed. It needs the peer's PeerApiKey, because
//     that list names the VSC account behind every deposit address handed out.
//
// Pushes cannot ping-pong: an instance pushes only an instruction that was new to
// it, and a pushed instruction the peer already knows leaves its store unchanged.

const (
	// defaultPeerSyncInterval is how often each peer is pulled when the config
	// does not say. The instruction set changes slowly; this is about being
	// current enough at failover, not about latency.
	defaultPeerSyncInterval = 5 * time.Minute
	// peerPullSkew re-asks for instructions slightly older than the last
	// successful pull, so a peer whose clock runs behind this one is not missed.
	peerPullSkew = 1 * time.Hour
	// peerRequestTimeout bounds one call to one peer.
	peerRequestTimeout = 30 * time.Second
	// peerStoreTimeout bounds recording one pull's instructions, separately from
	// the HTTP call: a first full pull can carry thousands.
	peerStoreTimeout = 10 * time.Minute
	// peerPullLimit caps instructions accepted from one pull, so a peer cannot
	// make this instance watch an unbounded set.
	peerPullLimit = 50000
	// peerScanConcurrency is how many newly learned instructions have their
	// deposit history scanned at once. Each scan is several chain-API calls per
	// address per live vault generation, so this is the knob that keeps a bulk
	// first sync from rate-limiting the bot out of its own chain API.
	peerScanConcurrency = 4
)

var peerHTTPClient = &http.Client{Timeout: peerRequestTimeout}

// InstructionsResponse is the body of GET /instructions.
type InstructionsResponse struct {
	// Instructions requested or deposited-to at or after the requested `since`.
	Instructions []string `json:"instructions"`
	// AsOf is the server's clock when it read them; the caller uses it as the
	// next `since` so the cursor cannot drift with this instance's own clock.
	AsOf time.Time `json:"asOf"`
}

// RunPeerSync pulls every peer's instructions at startup and then on an interval,
// until ctx ends. No peers configured: returns at once.
func (b *Bot) RunPeerSync(ctx context.Context) {
	peers := b.BotConfig.Peers()
	if len(peers) == 0 {
		return
	}
	interval := b.BotConfig.PeerSyncInterval()
	b.L.Info("deposit-instruction sync with peer instances is on",
		"peers", len(peers), "interval", interval)

	// A full first pull (since zero): a standby that has been down, or is new,
	// must start from the peer's whole set, not from now.
	var cursor time.Time
	for {
		cursor = b.pullAllPeers(ctx, peers, cursor)
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// pullAllPeers pulls each peer once and returns the cursor for the next round:
// the oldest of the peers' own clocks, less the skew, so a peer that failed this
// round is re-asked for the same window next time. The cursor only advances when
// every peer answered.
func (b *Bot) pullAllPeers(ctx context.Context, peers []PeerBot, cursor time.Time) time.Time {
	var oldest time.Time
	allOk := true
	for _, p := range peers {
		asOf, err := b.pullPeer(ctx, p, cursor)
		if err != nil {
			allOk = false
			b.L.Warn("could not pull deposit instructions from a peer", "peer", p.Url, "err", err)
			continue
		}
		if oldest.IsZero() || asOf.Before(oldest) {
			oldest = asOf
		}
	}
	if !allOk || oldest.IsZero() {
		return cursor // re-ask the same window next round
	}
	return oldest.Add(-peerPullSkew)
}

// pullPeer fetches one peer's instructions since `since` and starts watching each.
// Returns the peer's own clock for the read, for the next cursor.
func (b *Bot) pullPeer(ctx context.Context, p PeerBot, since time.Time) (time.Time, error) {
	if p.ApiKey == "" {
		return time.Time{}, fmt.Errorf("no ApiKey configured for this peer, so its instruction list cannot be read")
	}
	endpoint := p.Url + "/instructions"
	if !since.IsZero() {
		endpoint += "?since=" + url.QueryEscape(since.UTC().Format(time.RFC3339))
	}
	reqCtx, cancel := context.WithTimeout(ctx, peerRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return time.Time{}, err
	}
	req.Header.Set("Authorization", "Bearer "+p.ApiKey)

	resp, err := peerHTTPClient.Do(req)
	if err != nil {
		return time.Time{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return time.Time{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return time.Time{}, fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var parsed InstructionsResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return time.Time{}, fmt.Errorf("undecodable response: %w", err)
	}
	if parsed.AsOf.IsZero() {
		return time.Time{}, fmt.Errorf("response has no asOf timestamp")
	}
	if len(parsed.Instructions) > peerPullLimit {
		return time.Time{}, fmt.Errorf("peer returned %d instructions, over the %d cap", len(parsed.Instructions), peerPullLimit)
	}

	mainnet := b.SystemConfig != nil && b.SystemConfig.OnMainnet()
	var chainParams *chaincfg.Params
	if b.Chain != nil {
		chainParams = b.Chain.ChainParams
	}
	// Recording the instructions gets its own budget: peerRequestTimeout covers
	// one HTTP call, and a first full pull can carry thousands of them.
	storeCtx, storeCancel := context.WithTimeout(ctx, peerStoreTimeout)
	defer storeCancel()

	added, rejected := 0, 0
	var fresh []string
	for _, instr := range parsed.Instructions {
		// A peer is not trusted to have validated: the same check the public
		// request endpoint applies, so a peer cannot make this instance derive
		// addresses for junk. It must be the SAME check, contract and all:
		// ValidateInstruction (senderRefunds false) demands a refund_to that the
		// BTC mapping contract does not, because that contract proves the sending
		// address itself (SENDER-REFUND-1). Validating a pull more strictly than
		// POST / made a standby silently refuse the very swap instructions its own
		// endpoint accepts - the deposits it exists to cover.
		if err := ValidateInstructionFor(instr, mainnet, chainParams, b.ProvesSenders()); err != nil {
			rejected++
			// Named, not just counted: a rejection here is a deposit this
			// instance will NOT be able to map, so an operator has to be able to
			// see which one and why.
			b.L.Warn("refused a peer's deposit instruction; this instance cannot map a deposit to it",
				"peer", p.Url, "instruction", instr, "err", err)
			continue
		}
		created, err := b.TouchInstruction(storeCtx, instr)
		if err != nil {
			return time.Time{}, fmt.Errorf("could not record a peer's instruction: %w", err)
		}
		if created {
			added++
			fresh = append(fresh, instr)
		}
	}
	// Deposits may already be sitting at these addresses: the peer handed them out,
	// possibly long ago, so scanning their recent history is the catch-up a standby
	// needs. Bounded: a first full pull can learn thousands at once, and one
	// unbounded goroutine each would bury the chain API under its own rate limit.
	if len(fresh) > 0 {
		go b.scanNewPeerInstructions(ctx, fresh)
	}
	if added > 0 || rejected > 0 {
		b.L.Info("pulled deposit instructions from a peer",
			"peer", p.Url, "seen", len(parsed.Instructions), "new", added, "rejected", rejected)
	} else {
		b.L.Debug("pulled deposit instructions from a peer",
			"peer", p.Url, "seen", len(parsed.Instructions))
	}
	return parsed.AsOf, nil
}

// scanNewPeerInstructions scans the deposit history of instructions just learned
// from a peer, at most peerScanConcurrency at a time.
func (b *Bot) scanNewPeerInstructions(ctx context.Context, instructions []string) {
	sem := make(chan struct{}, peerScanConcurrency)
	var wg sync.WaitGroup
	for _, instr := range instructions {
		if ctx.Err() != nil {
			break
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Add(1)
		go func(instruction string) {
			defer wg.Done()
			defer func() { <-sem }()
			b.HandleExistingDeposits(instruction, "")
		}(instr)
	}
	wg.Wait()
	b.L.Info("scanned the deposit history of instructions learned from a peer", "count", len(instructions))
}

// PushInstructionToPeers tells every peer about a newly requested instruction, so
// a standby watches it immediately rather than at its next pull. Best effort and
// non-blocking: the pull is the path that must be right.
//
// Call it only for an instruction that was NEW to this instance - that is what
// keeps a push from bouncing back and forth between instances forever.
func (b *Bot) PushInstructionToPeers(instruction string) {
	peers := b.BotConfig.Peers()
	if len(peers) == 0 {
		return
	}
	body, err := json.Marshal(map[string]string{"instruction": instruction})
	if err != nil {
		b.L.Warn("could not encode an instruction for its peers", "err", err)
		return
	}
	for _, p := range peers {
		go func(peer PeerBot) {
			ctx, cancel := context.WithTimeout(context.Background(), peerRequestTimeout)
			defer cancel()
			// The peer's ordinary public request endpoint: same request a user
			// makes, no shared secret needed, identical address derived.
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, peer.Url+"/", bytes.NewReader(body))
			if err != nil {
				b.L.Warn("could not build an instruction push", "peer", peer.Url, "err", err)
				return
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := peerHTTPClient.Do(req)
			if err != nil {
				b.L.Warn("could not push an instruction to a peer; its next pull will catch it",
					"peer", peer.Url, "err", err)
				return
			}
			defer resp.Body.Close()
			io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
			switch resp.StatusCode {
			case http.StatusCreated, http.StatusOK:
				b.L.Debug("pushed an instruction to a peer", "peer", peer.Url, "status", resp.StatusCode)
			default:
				b.L.Warn("a peer refused an instruction push; its next pull will catch it",
					"peer", peer.Url, "status", resp.StatusCode)
			}
		}(p)
	}
}

// ListInstructionsSince serves GET /instructions: the instructions this instance
// watches, with the clock it read them at for the caller's next cursor.
func (b *Bot) ListInstructionsSince(ctx context.Context, since time.Time) (InstructionsResponse, error) {
	asOf := time.Now().UTC()
	instructions, err := b.instrDB().ListSince(ctx, since)
	if err != nil {
		return InstructionsResponse{}, err
	}
	if instructions == nil {
		instructions = []string{}
	}
	return InstructionsResponse{Instructions: instructions, AsOf: asOf}, nil
}
