package gqlgen

import (
	"context"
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

// clientLimiter adapts clientkey.RateLimiter to the request context.
type clientLimiter struct{ *clientkey.RateLimiter }

func newClientLimiter(perClient, global int, interval time.Duration) *clientLimiter {
	return &clientLimiter{clientkey.NewRateLimiter(perClient, global, interval, simulateMaxClients)}
}

// Allow spends a token for the request's client.
func (cl *clientLimiter) Allow(ctx context.Context) bool {
	return cl.RateLimiter.Allow(clientkey.From(ctx))
}
