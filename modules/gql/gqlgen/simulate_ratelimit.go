package gqlgen

import (
	"context"
	"runtime"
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

// simulateMaxInflight bounds how many dry runs execute at once on this node
// (DRYRUN-CPU-UNBOUNDED-1). A dry run is up to 10 calls, each given its full
// rc_limit (<= 100,000 RC) as gas with no RC check on the caller and no
// wall-clock bound: about 1.4 ms of CPU per RC of compute, so one request
// can hold a core for many minutes. The rate limits bound how many START per
// minute, not how many RUN; this bounds the CPU they can take together, so
// block processing on the same machine keeps the rest. Half the cores, at
// least 2.
var simulateMaxInflight = max(2, runtime.NumCPU()/2)

var simulateSlots = make(chan struct{}, simulateMaxInflight)

// simulateSlotWait is how long a dry run waits for a free slot before it is
// refused as busy (honest dry runs take milliseconds, so a burst queues).
var simulateSlotWait = 2 * time.Second

// acquireSimulateSlot takes a dry-run slot, waiting at most simulateSlotWait.
func acquireSimulateSlot(ctx context.Context) (release func(), ok bool) {
	t := time.NewTimer(simulateSlotWait)
	defer t.Stop()
	select {
	case simulateSlots <- struct{}{}:
		return func() { <-simulateSlots }, true
	case <-t.C:
		return nil, false
	case <-ctx.Done():
		return nil, false
	}
}
