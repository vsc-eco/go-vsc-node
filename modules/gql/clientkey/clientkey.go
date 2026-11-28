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
	if ip == nil || !(ip.IsLoopback() || ip.IsPrivate()) {
		return peer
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
			return c.String()
		}
	}
	return peer
}
