// Package clientkey carries the requesting client's identity (an IP) from the
// HTTP layer to resolvers, for per-client limits (H25 SIMULATE-GLOBAL-BUCKET-1,
// row 50). It is a separate package so modules/gql (the HTTP layer) and
// modules/gql/gqlgen (the resolvers) can both use it without an import cycle.
package clientkey

import (
	"context"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

type ctxKey struct{}

// From returns the client key stored by Middleware, or "" when there is none
// (tests and in-process callers).
func From(ctx context.Context) string {
	v, _ := ctx.Value(ctxKey{}).(string)
	return v
}

// With returns ctx carrying key (for tests).
func With(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, ctxKey{}, key)
}

// Middleware stores the client key of every request in its context.
func Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(With(r.Context(), Of(r))))
	})
}

// Of is the client's IP. The direct peer (RemoteAddr) is the client unless it
// is a loopback or private address, i.e. a reverse proxy on this host or its
// network (the public API nodes run behind one). Only then is X-Forwarded-For
// read, from the RIGHT: entries are appended by each proxy, so the rightmost
// public entry is the one our own proxy chain vouches for; anything a client
// writes into the header itself sits to the left of it and is never used. A
// request with no usable entry is keyed by its direct peer.
func Of(r *http.Request) string {
	peer := r.RemoteAddr
	if h, _, err := net.SplitHostPort(peer); err == nil {
		peer = h
	}
	ip := net.ParseIP(peer)
	if ip == nil {
		return peer
	}
	if !(ip.IsLoopback() || ip.IsPrivate()) {
		return keyFor(ip)
	}
	xff := r.Header.Values("X-Forwarded-For")
	parts := make([]string, 0, 4)
	for _, v := range xff {
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				parts = append(parts, p)
			}
		}
	}
	for i := len(parts) - 1; i >= 0; i-- {
		c := net.ParseIP(parts[i])
		if c == nil {
			return peer // a malformed hop: do not guess further left
		}
		if !(c.IsLoopback() || c.IsPrivate()) {
			return keyFor(c)
		}
	}
	return peer
}

// keyFor is the limiter key of a public client address: an IPv4 address as
// is, an IPv6 address by its /64. SIMULATE-BACKSTOP-DRAIN-1 (R1b row 22): one
// subscriber holds a whole /64 (2^64 addresses), so keying IPv6 by the full
// address gave one client as many buckets as it liked, and 21 of them at their
// own limit held the global backstop (devnet: 80 addresses of one /64 left an
// honest client 11 of 90 previews). A /64 is the unit a provider hands one
// customer, the same unit IPv6 rate limiters use.
func keyFor(ip net.IP) string {
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
}

// RateLimiter is a per-client token bucket plus a global one (H25 / H31). Each
// client key (Of) gets perClient tokens per interval; all clients together get
// global. A client's own refusal never spends a global token, so one client at
// its limit cannot drain the backstop for everyone else. The client map is
// bounded at maxClients (the stalest bucket is evicted).
type RateLimiter struct {
	mu         sync.Mutex
	perClient  int
	interval   time.Duration
	maxClients int
	clients    map[string]*tokenBucket
	global     *tokenBucket
}

// NewRateLimiter returns a limiter of perClient and global tokens per interval.
func NewRateLimiter(perClient, global int, interval time.Duration, maxClients int) *RateLimiter {
	return &RateLimiter{
		perClient:  perClient,
		interval:   interval,
		maxClients: maxClients,
		clients:    make(map[string]*tokenBucket),
		global:     newTokenBucket(global, interval),
	}
}

// Allow spends one token of key's bucket and one of the global bucket.
func (cl *RateLimiter) Allow(key string) bool {
	cl.mu.Lock()
	b, ok := cl.clients[key]
	if !ok {
		if len(cl.clients) >= cl.maxClients {
			var stalest string
			var t time.Time
			first := true
			for k, v := range cl.clients {
				v.mu.Lock()
				l := v.last
				v.mu.Unlock()
				if first || l.Before(t) {
					stalest, t, first = k, l, false
				}
			}
			delete(cl.clients, stalest)
		}
		b = newTokenBucket(cl.perClient, cl.interval)
		cl.clients[key] = b
	}
	cl.mu.Unlock()
	if !b.allow() {
		return false
	}
	return cl.global.allow()
}

// Clients reports how many client buckets are held (tests).
func (cl *RateLimiter) Clients() int {
	cl.mu.Lock()
	defer cl.mu.Unlock()
	return len(cl.clients)
}

type tokenBucket struct {
	mu       sync.Mutex
	tokens   int
	max      int
	interval time.Duration
	last     time.Time
}

func newTokenBucket(max int, interval time.Duration) *tokenBucket {
	return &tokenBucket{tokens: max, max: max, interval: interval, last: time.Now()}
}

func (tb *tokenBucket) allow() bool {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	now := time.Now()
	refill := int(now.Sub(tb.last) / (tb.interval / time.Duration(tb.max)))
	if refill > 0 {
		tb.tokens += refill
		if tb.tokens > tb.max {
			tb.tokens = tb.max
		}
		tb.last = now
	}
	if tb.tokens > 0 {
		tb.tokens--
		return true
	}
	return false
}
