package gql

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"sync/atomic"
	"time"
	"vsc-node/modules/gql/clientkey"

	"vsc-node/lib/utils"
	"vsc-node/lib/vsclog"
	a "vsc-node/modules/aggregate"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/99designs/gqlgen/graphql/handler/extension"
	"github.com/99designs/gqlgen/graphql/handler/transport"
	pg "github.com/99designs/gqlgen/graphql/playground"
	"github.com/chebyrash/promise"
	"github.com/rs/cors"
)

var gqlLog = vsclog.Module("gql")

// ===== constants =====

const shutdownTimeout = 5 * time.Second

// MaxRequestBodyBytes caps the GraphQL POST body before gqlgen reads
// it. The alias limit (F10) bounds execution-time amplification but
// fires only after parse + validate, so an unbounded body would still
// let an attacker exhaust memory by streaming a huge query that gets
// fully read + AST-built before rejection. 1 MiB is ~30x the largest
// plausible legitimate query (see alias_limit_test.go: 1000 aliases
// is ~30 KiB). Operators exposing the GQL port directly to the
// internet should still front it with a reverse proxy enforcing its
// own body cap, rate limit, and CORS allowlist — this constant is
// defense-in-depth, not a substitute for that.
const MaxRequestBodyBytes = 1 << 20

// ===== types =====

type gqlManager struct {
	server       *http.Server
	started      atomic.Bool
	startPromise *promise.Promise[any]
	conf         GqlConfig
	schema       graphql.ExecutableSchema
	// devnetStatus, when set, serves GET /devnet/quiescence for the devnet block
	// pacemaker. main sets it only on vsc-devnet, so no other network has the route.
	devnetStatus func() any
}

// SetDevnetStatus registers the devnet quiescence probe. Call before Init.
func (g *gqlManager) SetDevnetStatus(status func() any) {
	g.devnetStatus = status
}

// ===== interface assertion =====

var _ a.Plugin = &gqlManager{}

// ===== implementing the a.Plugin interface =====

func New(schema graphql.ExecutableSchema, conf GqlConfig) *gqlManager {
	return &gqlManager{
		conf:   conf,
		schema: schema,
	}
}

func (g *gqlManager) Init() error {
	mux := http.NewServeMux()

	// creates GraphQL server with Apollo
	gqlServer := handler.New(g.schema)
	gqlServer.AddTransport(transport.POST{})
	// Keep parser messages, Go type names and database text out of client
	// responses (errors.go).
	gqlServer.SetErrorPresenter(presentError)
	gqlServer.Use(extension.Introspection{})
	gqlServer.Use(extension.FixedComplexityLimit(g.conf.GetMaxComplexity()))
	// F10: cap total field selections per operation, independent
	// of per-field complexity (cheap fields can otherwise be
	// aliased thousands of times under the complexity ceiling).
	gqlServer.Use(NewAliasLimit(DefaultAliasLimit))

	// OPTIONAL, UNCOMMENT TO ENABLE TRACING
	// gqlServer.Use(apollotracing.Tracer{})

	// adds handlers for GraphQL and Apollo sandbox environment.
	// W-C1: fragmentDefLimiter sits between the MaxBytesHandler body
	// cap and gqlgen so a request with thousands of fragment
	// definitions is rejected before gqlparser's O(F^2) fragment
	// cycle validator can stall the server.
	mux.Handle("POST /api/v1/graphql",
		http.MaxBytesHandler(fragmentDefLimiter(clientkey.Middleware(gqlServer)), MaxRequestBodyBytes))
	mux.Handle("GET /sandbox", pg.ApolloSandboxHandler("Apollo Sandbox", "/api/v1/graphql"))

	// review2 HIGH #18: previously /health (and any non-GraphQL path) fell
	// through to the catch-all and returned SPA HTML, so external probes
	// could not tell "node up" from "serving stale HTML". This is a
	// *liveness* probe only (HTTP server responsive). Readiness/solvency
	// (L2-vs-L1 reconciliation, sync lag) is the separate hardening H1
	// system and is intentionally NOT implemented here — it needs
	// DB/head-height wiring and is consensus-sensitive.
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})

	if g.devnetStatus != nil {
		mux.HandleFunc("GET /devnet/quiescence", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(g.devnetStatus())
		})
	}

	c := cors.New(cors.Options{
		AllowedOrigins:   []string{"*"},
		AllowedMethods:   []string{"GET", "POST", "OPTIONS"},
		AllowedHeaders:   []string{"*"},
		AllowCredentials: false,
	})

	// F15: security headers wrap the whole stack so every response
	// (including OPTIONS preflights) gets HSTS / nosniff / etc.
	// assigns the HTTP server
	g.server = &http.Server{
		Addr:              g.conf.GetHostAddr(),
		Handler:           securityHeaders(c.Handler(mux)),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
	}

	g.startPromise = promise.New(func(resolve func(any), reject func(error)) {
		g.server.BaseContext = func(l net.Listener) context.Context {
			g.started.Store(true)
			resolve(nil)
			return context.Background()
		}
	})

	return nil
}

func (g *gqlManager) Start() *promise.Promise[any] {
	return promise.New(func(resolve func(any), reject func(error)) {
		gqlLog.Info("GraphQL sandbox available", "addr", g.conf.GetHostAddr()+"/sandbox")

		if err := g.server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			reject(err)
		}

		resolve(nil)
	})
}

func (g *gqlManager) Stop() error {
	gqlLog.Info("shutting down GraphQL server")

	// gracefully shuts down the server with a timeout
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	if err := g.server.Shutdown(ctx); err != nil {
		return err
	}

	gqlLog.Info("GraphQL server shut down successfully")
	return nil
}

func (g *gqlManager) Started() *promise.Promise[any] {
	if g.started.Load() {
		return utils.PromiseResolve[any](nil)
	}
	return g.startPromise
}
