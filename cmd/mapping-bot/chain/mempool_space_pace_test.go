package chain

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClock is a settable clock for the 429 pause.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// limitedServer answers 429 (with the given Retry-After, if any) while limited
// is set, else 200 "100" for the tip, and counts every request.
type limitedServer struct {
	*httptest.Server
	calls      atomic.Int32
	limited    atomic.Bool
	retryAfter atomic.Value // string
}

func newLimitedServer(t *testing.T) *limitedServer {
	s := &limitedServer{}
	s.retryAfter.Store("")
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.calls.Add(1)
		if s.limited.Load() {
			if ra := s.retryAfter.Load().(string); ra != "" {
				w.Header().Set("Retry-After", ra)
			}
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte("100"))
	}))
	t.Cleanup(s.Close)
	return s
}

func pacedClient(clock *fakeClock, urls ...string) *MempoolSpaceClient {
	c := NewMempoolSpaceClient(&http.Client{Timeout: 5 * time.Second}, urls[0])
	c.SetBaseURLs(urls)
	c.now = clock.now
	return c
}

// BOT-API-PACE-1: after a 429 the endpoint is not asked again until its pause
// ends; the pause doubles from 1 minute up to 15 while the 429s go on, and an
// answer ends the run.
func TestBotAPIPace_429PausesTheEndpoint(t *testing.T) {
	s := newLimitedServer(t)
	clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	c := pacedClient(clock, s.URL)
	s.limited.Store(true)

	if _, err := c.GetTipHeight(); err == nil {
		t.Fatal("a 429 gave no error")
	}
	if got := s.calls.Load(); got != 1 {
		t.Fatalf("%d requests for the first call, want 1", got)
	}
	// a bot polling every 10 s for the next 59 s sends nothing
	for i := 0; i < 5; i++ {
		clock.add(10 * time.Second)
		_, err := c.GetTipHeight()
		if !errors.Is(err, ErrChainAPIPaused) {
			t.Fatalf("call %d in the pause: err %v, want ErrChainAPIPaused", i, err)
		}
	}
	if got := s.calls.Load(); got != 1 {
		t.Fatalf("%d requests during the 1-minute pause, want 1 (the first)", got)
	}
	if until := c.RateLimitedUntil(); until.IsZero() {
		t.Fatal("RateLimitedUntil is zero during the pause")
	}

	// each further 429 doubles the pause: 2, 4, 8, 15 (cap), 15 minutes
	want := []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 15 * time.Minute, 15 * time.Minute}
	last := time.Minute
	for _, w := range want {
		clock.add(last) // the pause ends
		before := s.calls.Load()
		if _, err := c.GetTipHeight(); err == nil || errors.Is(err, ErrChainAPIPaused) {
			t.Fatalf("after the pause: err %v, want the 429 itself", err)
		}
		if s.calls.Load() != before+1 {
			t.Fatalf("the endpoint was not asked once after the pause")
		}
		clock.add(w - time.Second)
		if _, err := c.GetTipHeight(); !errors.Is(err, ErrChainAPIPaused) {
			t.Fatalf("1 s before a %v pause ends: err %v, want paused", w, err)
		}
		clock.add(time.Second)
		last = 0
		if s.calls.Load() != before+1 {
			t.Fatalf("asked during a %v pause", w)
		}
	}

	// an answer ends the run: the next 429 pauses for 1 minute again
	s.limited.Store(false)
	if h, err := c.GetTipHeight(); err != nil || h != 100 {
		t.Fatalf("after the limit lifted: tip %d err %v", h, err)
	}
	if !c.RateLimitedUntil().IsZero() {
		t.Fatal("RateLimitedUntil still set after an answer")
	}
	s.limited.Store(true)
	_, _ = c.GetTipHeight()
	clock.add(time.Minute - time.Second)
	if _, err := c.GetTipHeight(); !errors.Is(err, ErrChainAPIPaused) {
		t.Fatalf("a new run did not start at 1 minute: %v", err)
	}
	clock.add(time.Second)
	before := s.calls.Load()
	_, _ = c.GetTipHeight()
	if s.calls.Load() != before+1 {
		t.Fatal("a new run paused for more than 1 minute")
	}
}

// The endpoint's own Retry-After wins, in seconds or as a date, capped at 1 hour.
func TestBotAPIPace_RetryAfterIsHonoured(t *testing.T) {
	for _, tc := range []struct {
		name   string
		header func(now time.Time) string
		pause  time.Duration
	}{
		{"seconds", func(time.Time) string { return "300" }, 5 * time.Minute},
		{"date", func(now time.Time) string { return now.Add(7 * time.Minute).UTC().Format(http.TimeFormat) }, 7 * time.Minute},
		{"capped", func(time.Time) string { return "86400" }, time.Hour},
		{"garbage falls back to 1 minute", func(time.Time) string { return "soon" }, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newLimitedServer(t)
			clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
			c := pacedClient(clock, s.URL)
			s.limited.Store(true)
			s.retryAfter.Store(tc.header(clock.now()))
			_, _ = c.GetTipHeight()
			clock.add(tc.pause - time.Second)
			if _, err := c.GetTipHeight(); !errors.Is(err, ErrChainAPIPaused) {
				t.Fatalf("1 s before the %v pause ends: %v", tc.pause, err)
			}
			clock.add(time.Second)
			_, _ = c.GetTipHeight()
			if got := s.calls.Load(); got != 2 {
				t.Fatalf("%d requests, want 2 (one each side of the %v pause)", got, tc.pause)
			}
		})
	}
}

// With a second endpoint (-chain-api) a 429 fails over as before, and the
// paused endpoint is skipped until its pause ends; the client is only "paused"
// when every endpoint is.
func TestBotAPIPace_FailoverSkipsThePausedEndpoint(t *testing.T) {
	a, b := newLimitedServer(t), newLimitedServer(t)
	clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	c := pacedClient(clock, a.URL, b.URL)
	a.limited.Store(true)

	if h, err := c.GetTipHeight(); err != nil || h != 100 {
		t.Fatalf("tip %d err %v, want 100 from the second endpoint", h, err)
	}
	if !c.RateLimitedUntil().IsZero() {
		t.Fatal("RateLimitedUntil set while the second endpoint answers")
	}
	a.limited.Store(false)
	c.start.Store(0) // even when the first endpoint is tried first again
	for i := 0; i < 5; i++ {
		clock.add(10 * time.Second)
		if _, err := c.GetTipHeight(); err != nil {
			t.Fatal(err)
		}
		c.start.Store(0)
	}
	if got := a.calls.Load(); got != 1 {
		t.Fatalf("the paused endpoint got %d requests in its pause, want 1", got)
	}
	clock.add(10 * time.Second)
	_, _ = c.GetTipHeight()
	if got := a.calls.Load(); got != 2 {
		t.Fatalf("the endpoint was not asked again after its pause (%d requests)", got)
	}

	// both limited: paused, no requests, until the first pause ends
	a.limited.Store(true)
	b.limited.Store(true)
	c.start.Store(0)
	_, _ = c.GetTipHeight()
	na, nb := a.calls.Load(), b.calls.Load()
	if _, err := c.GetTipHeight(); !errors.Is(err, ErrChainAPIPaused) {
		t.Fatalf("both endpoints paused: err %v", err)
	}
	if a.calls.Load() != na || b.calls.Load() != nb {
		t.Fatal("a paused endpoint was asked")
	}
	if c.RateLimitedUntil().IsZero() {
		t.Fatal("RateLimitedUntil zero with every endpoint paused")
	}
}

// Broadcasts obey the pause too.
func TestBotAPIPace_PostTxObeysThePause(t *testing.T) {
	s := newLimitedServer(t)
	clock := &fakeClock{t: time.Unix(1_800_000_000, 0)}
	c := pacedClient(clock, s.URL)
	s.limited.Store(true)
	_ = c.PostTx("00")
	if err := c.PostTx("00"); !errors.Is(err, ErrChainAPIPaused) {
		t.Fatalf("PostTx in the pause: %v", err)
	}
	if got := s.calls.Load(); got != 1 {
		t.Fatalf("%d requests, want 1", got)
	}
}
