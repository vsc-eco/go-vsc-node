package gqlgen

import (
	"context"
	"testing"
	"time"

	"vsc-node/modules/gql/clientkey"
)

// H25 SIMULATE-GLOBAL-BUCKET-1 (row 50): one client spending its dry-run
// allowance must not refuse another client's.
func TestSimulateLimiterIsPerClient(t *testing.T) {
	cl := newClientLimiter(30, 600, time.Minute)
	a := clientkey.With(context.Background(), "198.51.100.1")
	b := clientkey.With(context.Background(), "198.51.100.2")
	for i := 0; i < 30; i++ {
		if !cl.Allow(a) {
			t.Fatalf("client A refused at request %d of its 30", i+1)
		}
	}
	for i := 0; i < 50; i++ {
		if cl.Allow(a) {
			t.Fatalf("client A allowed past its 30/min")
		}
	}
	for i := 0; i < 30; i++ {
		if !cl.Allow(b) {
			t.Fatalf("client B refused at request %d after A drained its own bucket (the H25 shape)", i+1)
		}
	}
}

func TestSimulateLimiterGlobalBackstop(t *testing.T) {
	cl := newClientLimiter(30, 60, time.Minute)
	allowed := 0
	for c := 0; c < 10; c++ {
		ctx := clientkey.With(context.Background(), "198.51.100."+string(rune('a'+c)))
		for i := 0; i < 30; i++ {
			if cl.Allow(ctx) {
				allowed++
			}
		}
	}
	if allowed != 60 {
		t.Fatalf("10 clients x 30 under a 60/min backstop: %d allowed, want 60", allowed)
	}
}

func TestSimulateLimiterMapBounded(t *testing.T) {
	cl := newClientLimiter(1, 1<<30, time.Minute)
	for i := 0; i < simulateMaxClients+500; i++ {
		cl.Allow(clientkey.With(context.Background(), time.Duration(i).String()))
	}
	if n := len(cl.clients); n > simulateMaxClients {
		t.Fatalf("client map grew to %d (> %d)", n, simulateMaxClients)
	}
}
