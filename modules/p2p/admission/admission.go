// Package admission is the shared flood guard for pubsub topic validators.
//
// Every Magi topic validator runs on untrusted input from any connected peer
// before the message is relayed or handled. Several of them admitted every
// message (block, data-availability) or admitted any registered witness at any
// rate (gateway sign_response, election sign requests), so one peer could keep
// the handlers busy and starve honest traffic: NEW-GW-5 froze every Hive payout
// this way on a devnet (one current witness, ~7,500 junk sign_response/s), and
// H21 / H23 / H27 are the same shape on other topics.
//
// The guard is deliberately small and per node:
//
//   - Limiter is a token bucket per AUTHOR. GossipSub runs the default
//     StrictSign policy, so pubsub.Message.GetFrom() is the cryptographically
//     authenticated author and cannot be spoofed; relays forward the author
//     unchanged, so an honest relay is never throttled for what it forwards.
//   - It only ever DROPS a message at the validator (the message is then
//     neither handled nor relayed). It writes no state and feeds no consensus
//     input, so two nodes that admit different sets of junk cannot diverge.
//   - The rates are set far above what an honest author sends (see each
//     caller), so in normal operation it never fires.
//   - The map of authors is bounded: an attacker rotating peer ids cannot grow
//     it without limit; when full, the stalest bucket is evicted.
package admission

import (
	"sync"
	"sync/atomic"
	"time"

	"vsc-node/lib/vsclog"

	"github.com/libp2p/go-libp2p/core/peer"
)

var log = vsclog.Module("admission")

// maxTrackedAuthors bounds the per-author map. Far above the number of
// witnesses; an author evicted while idle simply starts with a full bucket.
const maxTrackedAuthors = 4096

type bucket struct {
	tokens float64
	last   time.Time
}

// Limiter is a per-author token bucket. Cost is per call (1 for a message
// count limit, len(data) for a byte limit). Safe for concurrent use.
type Limiter struct {
	mu      sync.Mutex
	rate    float64 // tokens per second
	burst   float64 // bucket capacity
	now     func() time.Time
	buckets map[peer.ID]*bucket
	// Name labels the drop log (set by the caller, e.g. "gateway sign_response").
	Name string
	// drops counts refusals. Mainnet-conditions check (owner rule 11-28): the
	// rates were chosen "far above honest" without a mainnet measurement, so
	// every refusal is counted and the first one and every 1,000th are logged
	// at INFO with the author: operators can see whether honest bursts (an
	// overdue election, a catching-up node) ever reach the limit.
	drops atomic.Uint64
}

// Named sets the label the drop log uses and returns l.
func (l *Limiter) Named(name string) *Limiter { l.Name = name; return l }

// Drops is how many messages this limiter has refused.
func (l *Limiter) Drops() uint64 {
	if l == nil {
		return 0
	}
	return l.drops.Load()
}

func (l *Limiter) refused(author peer.ID, cost float64) {
	n := l.drops.Add(1)
	if n == 1 || n%1000 == 0 {
		log.Info("p2p admission: message over the per-author limit dropped", "limiter", l.Name, "author", author.String(), "cost", cost, "drops_total", n)
	}
}

// NewLimiter returns a limiter that refills `perSecond` tokens per second up to
// `burst`.
func NewLimiter(perSecond float64, burst float64) *Limiter {
	return &Limiter{
		rate:    perSecond,
		burst:   burst,
		now:     time.Now,
		buckets: make(map[peer.ID]*bucket),
	}
}

// Allow reports whether `author` may spend `cost` tokens now, and spends them
// if so. A cost larger than the burst is never allowed.
func (l *Limiter) Allow(author peer.ID, cost float64) bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	b, ok := l.buckets[author]
	if !ok {
		if len(l.buckets) >= maxTrackedAuthors {
			l.evictStalest()
		}
		b = &bucket{tokens: l.burst, last: now}
		l.buckets[author] = b
	} else {
		elapsed := now.Sub(b.last).Seconds()
		if elapsed > 0 {
			b.tokens += elapsed * l.rate
			if b.tokens > l.burst {
				b.tokens = l.burst
			}
		}
		b.last = now
	}
	if cost > b.tokens {
		l.refused(author, cost)
		return false
	}
	b.tokens -= cost
	return true
}

func (l *Limiter) evictStalest() {
	var stalest peer.ID
	var t time.Time
	first := true
	for id, b := range l.buckets {
		if first || b.last.Before(t) {
			stalest, t, first = id, b.last, false
		}
	}
	delete(l.buckets, stalest)
}

// SetClockForTest replaces the clock.
func (l *Limiter) SetClockForTest(now func() time.Time) { l.now = now }

// Seen is a bounded per-key set of authors: "has this author already been
// counted for this key (a gateway txId, a block slot)?". The collectors that
// verify signatures use it so each author costs them at most one verification
// per key, however many messages it sends.
type Seen struct {
	mu   sync.Mutex
	keys map[string]map[peer.ID]struct{}
}

// NewSeen returns an empty Seen.
func NewSeen() *Seen { return &Seen{keys: make(map[string]map[peer.ID]struct{})} }

// First records author under key and reports whether this is its first time.
func (s *Seen) First(key string, author peer.ID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.keys[key]
	if !ok {
		m = make(map[peer.ID]struct{})
		s.keys[key] = m
	}
	if _, dup := m[author]; dup {
		return false
	}
	m[author] = struct{}{}
	return true
}

// Forget drops a key once its collection is over.
func (s *Seen) Forget(key string) {
	s.mu.Lock()
	delete(s.keys, key)
	s.mu.Unlock()
}

// PeerAccounts maps the libp2p peer ids of the current election's members to
// their Hive accounts. A module rebuilds it on its own block tick from chain
// state (the election + the witness table), so a validator never queries the
// database per message: a flood of messages under fresh author keys costs a
// map lookup each, not a Mongo round trip.
//
// Lookup reports known=false until the first Store, and callers then keep
// today's behaviour (fail open): a node that has not built the map yet must
// not drop honest traffic.
type PeerAccounts struct {
	m atomic.Pointer[map[peer.ID]string]
}

// Store replaces the map. A nil or empty map is ignored, so a read error
// during a rebuild keeps the previous map instead of emptying it.
func (pa *PeerAccounts) Store(m map[peer.ID]string) {
	if len(m) == 0 {
		return
	}
	pa.m.Store(&m)
}

// Replace is Store for a map made for one round; a nil or empty map clears it.
func (pa *PeerAccounts) Replace(m map[peer.ID]string) {
	if len(m) == 0 {
		pa.m.Store(nil)
		return
	}
	pa.m.Store(&m)
}

// Lookup returns the member account for id. known=false means no map yet.
func (pa *PeerAccounts) Lookup(id peer.ID) (account string, member bool, known bool) {
	p := pa.m.Load()
	if p == nil {
		return "", false, false
	}
	account, member = (*p)[id]
	return account, member, true
}
