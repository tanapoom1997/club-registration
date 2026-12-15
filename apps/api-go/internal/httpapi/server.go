// Package httpapi is the api's HTTP layer: routing, body parsing, the error shape, security
// headers, request logging and the server's timeouts. Handlers stay thin (decode, validate, call
// a service, encode); the HTTP contract they keep is the Node api's (docs/go-migration.md).
package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/auth"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/logging"
)

// Server timeouts. Fastify's keep-alive timeout is 72 s (longer than the usual 60 s of a proxy
// in front), and Node refuses headers over 16 KiB with 431; the rest bound what Node left open.
const (
	readHeaderTimeout = 10 * time.Second
	readTimeout       = 60 * time.Second
	writeTimeout      = 60 * time.Second
	idleTimeout       = 72 * time.Second
	maxHeaderBytes    = 16 << 10
)

// Pinger is the database as the health check sees it.
type Pinger interface {
	Ping(ctx context.Context) error
}

// Options is what the handler is built from.
type Options struct {
	// DB is the pool: queries, transactions, and a ping for the health check.
	DB     *db.Pool
	Logger *slog.Logger
	// TrustProxy: the api sits behind Caddy, so X-Forwarded-* describe the client.
	TrustProxy bool
	// JWTSecret signs the session tokens.
	JWTSecret string
	// Hasher bounds Argon2 work for the whole process; commands that hash share none of it.
	Hasher *auth.Hasher
	// Now is the clock of sessions, rate limits and the status of a round in an admin answer; nil
	// means time.Now. Tests move it.
	Now func() time.Time
	// Queue is the queue's timeouts, which the queue routes and the queue gate of the student
	// routes read; the zero value means config.DefaultQueue (a zero idle timeout would expire
	// every ticket at once).
	Queue config.Queue
}

// NewHandler returns the api's whole HTTP handler.
func NewHandler(opts Options) http.Handler {
	return newHandler(opts, nil)
}

// newHandler lets tests add routes of their own (with the api they would use) before the
// handler is built.
func newHandler(opts Options, extra func(*router, *api)) http.Handler {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Queue == (config.Queue{}) {
		opts.Queue = config.DefaultQueue
	}
	a := newAPI(opts)
	rt := newRouter()
	rt.handle(http.MethodGet, "/api/health", health(opts.DB))
	a.authRoutes(rt)
	a.studentRoutes(rt)
	a.studentQueueRoutes(rt)
	a.adminRoundRoutes(rt)
	a.adminClubRoutes(rt)
	if extra != nil {
		extra(rt, a)
	}
	return observe(rt, opts.Logger, opts.TrustProxy)
}

// NewServer returns the server for h on addr, with its timeouts set. Its own errors (a broken
// connection, a refused request) go to logger.
func NewServer(addr string, h http.Handler, logger *slog.Logger) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
}

type healthResponse struct {
	Status   string `json:"status"`
	Database string `json:"database"`
}

// health answers whether the database does (routes/health.ts): 503 when it does not, which is
// what Docker's HEALTHCHECK and compose's depends_on read.
func health(db Pinger) handler {
	return func(w http.ResponseWriter, r *http.Request, _ Body) error {
		ctx := r.Context()
		if err := db.Ping(ctx); err != nil {
			logging.FromContext(ctx).LogAttrs(ctx, slog.LevelError, "database health check failed",
				logging.Err(err))
			return respond(w, http.StatusServiceUnavailable, healthResponse{"degraded", "down"})
		}
		return respond(w, http.StatusOK, healthResponse{"ok", "up"})
	}
}
