package clientkey

import (
	"fmt"
	"net/http/httptest"
	"testing"
	"time"
)

func TestOf(t *testing.T) {
	cases := []struct {
		name, remote string
		xff          []string
		want         string
	}{
		{"direct public client", "203.0.113.7:5000", nil, "203.0.113.7"},
		{"direct public client cannot spoof XFF", "203.0.113.7:5000", []string{"198.51.100.1"}, "203.0.113.7"},
		{"behind local proxy", "127.0.0.1:4000", []string{"198.51.100.9"}, "198.51.100.9"},
		{"behind local proxy, client prepends a spoof", "127.0.0.1:4000", []string{"1.2.3.4, 198.51.100.9"}, "198.51.100.9"},
		{"proxy chain with a private hop", "10.0.0.5:4000", []string{"198.51.100.9, 10.0.0.2"}, "198.51.100.9"},
		{"two headers", "127.0.0.1:4000", []string{"1.2.3.4", "198.51.100.9"}, "198.51.100.9"},
		{"proxy but no XFF", "127.0.0.1:4000", nil, "127.0.0.1"},
		{"malformed rightmost hop", "127.0.0.1:4000", []string{"198.51.100.9, junk"}, "127.0.0.1"},
		{"only private hops", "127.0.0.1:4000", []string{"10.1.1.1, 192.168.1.2"}, "127.0.0.1"},
		{"ipv6 public direct: keyed by its /64", "[2001:db8::1]:443", []string{"198.51.100.1"}, "2001:db8::/64"},
		{"ipv6 same /64, other address: same key", "[2001:db8::abcd:1234]:443", nil, "2001:db8::/64"},
		{"ipv6 next /64: its own key", "[2001:db8:0:1::1]:443", nil, "2001:db8:0:1::/64"},
		{"ipv6 behind local proxy: keyed by its /64", "127.0.0.1:4000", []string{"2001:db8:aa:bb:1:2:3:4"}, "2001:db8:aa:bb::/64"},
		{"ipv4-mapped ipv6 is ipv4", "[::ffff:203.0.113.8]:443", nil, "203.0.113.8"},
		{"ipv6 loopback proxy, no XFF", "[::1]:4000", nil, "::1"},
	}
	for _, c := range cases {
		r := httptest.NewRequest("POST", "/api/v1/graphql", nil)
		r.RemoteAddr = c.remote
		for _, v := range c.xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		if got := Of(r); got != c.want {
			t.Errorf("%s: Of = %q, want %q", c.name, got, c.want)
		}
	}
}

// SIMULATE-BACKSTOP-DRAIN-1 (R1b row 22): 80 addresses of one IPv6 /64, each
// within its own per-client limit, used to hold the whole global backstop and
// leave an honest client a few previews. Keyed by /64 they are one client: it
// gets its per-client limit and the honest client keeps all of its own.
func TestOneIPv6SubnetCannotHoldTheBackstop(t *testing.T) {
	rl := NewRateLimiter(30, 600, time.Minute, 4096)
	flood := 0
	for i := 0; i < 80; i++ {
		r := httptest.NewRequest("POST", "/api/v1/graphql", nil)
		r.RemoteAddr = "127.0.0.1:4000"
		r.Header.Add("X-Forwarded-For", fmt.Sprintf("2001:db8:77:1::%x", i+1))
		for j := 0; j < 30; j++ {
			if rl.Allow(Of(r)) {
				flood++
			}
		}
	}
	if flood != 30 {
		t.Fatalf("80 addresses of one /64 got %d dry runs, want 30 (one client's limit)", flood)
	}
	honest := 0
	for j := 0; j < 30; j++ {
		if rl.Allow("198.51.100.20") {
			honest++
		}
	}
	if honest != 30 {
		t.Fatalf("an honest client got %d of 30 after the flood, want 30", honest)
	}
	if rl.Clients() != 2 {
		t.Fatalf("%d client buckets, want 2", rl.Clients())
	}
}
