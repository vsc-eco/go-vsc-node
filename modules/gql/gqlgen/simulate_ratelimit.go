package gqlgen

import (
	"context"
	"sync"
	"time"

	"vsc-node/modules/gql/clientkey"
)

// simulateRateLimit is the dry-run allowance PER CLIENT per minute.
//
// H25 SIMULATE-GLOBAL-BUCKET-1 (row 50): it used to be one process-wide bucket
// of 30/min, so a single client spending it refused every other client's dry
// runs (Altera previews every swap and send with one). Each client (IP, see
// clientkey.Of) now has its own bucket; a process-wide backstop of
// simulateGlobalRateLimit still bounds the total CPU dry runs can take.
const simulateRateLimit = 30

// simulateGlobalRateLimit bounds all clients together per minute.
const simulateGlobalRateLimit = 600

// simulateMaxClients bounds the per-client map; the stalest bucket is evicted
// when it is full (an evicted client simply starts again with a full bucket).
const simulateMaxClients = 4096

var simulateRateLimiter = newClientLimiter(simulateRateLimit, simulateGlobalRateLimit, time.Minute)

type tokenBucket struct {
	mu       sync.Mutex
	tokens   int
	max      int
	interval time.Duration
	last     time.Time
}

func newTokenBucket(max int, interval time.Duration) *tokenBucket {
	return &tokenBucket{
		tokens:   max,
		max:      max,
		interval: interval,
		last:     time.Now(),
	}
}

func (tb *tokenBucket) Allow() bool {
	tb.mu.Lock()
	defer tb.mu.Unlock()

	now := time.Now()
	elapsed := now.Sub(tb.last)
	refill := int(elapsed / (tb.interval / time.Duration(tb.max)))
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

// clientLimiter is a per-client tokenBucket plus a global one.
type clientLimiter struct {
	mu        sync.Mutex
	perClient int
	interval  time.Duration
	clients   map[string]*tokenBucket
	global    *tokenBucket
}

func newClientLimiter(perClient, global int, interval time.Duration) *clientLimiter {
	return &clientLimiter{
		perClient: perClient,
		interval:  interval,
		clients:   make(map[string]*tokenBucket),
		global:    newTokenBucket(global, interval),
	}
}

// Allow spends one token of the client's bucket and one of the global bucket.
// A refusal by the client's own bucket never spends a global token, so one
// client at its limit cannot drain the backstop for everyone else.
func (cl *clientLimiter) Allow(ctx context.Context) bool {
	key := clientkey.From(ctx)
	cl.mu.Lock()
	b, ok := cl.clients[key]
	if !ok {
		if len(cl.clients) >= simulateMaxClients {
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
	if !b.Allow() {
		return false
	}
	return cl.global.Allow()
}
