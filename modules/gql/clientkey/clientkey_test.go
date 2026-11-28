package clientkey

import (
	"net/http/httptest"
	"testing"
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
		{"ipv6 public direct", "[2001:db8::1]:443", []string{"198.51.100.1"}, "2001:db8::1"},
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
