package httpapi

import (
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/logging"
)

// securityHeaders are what @fastify/helmet 13 with its defaults sends on every response of the
// Node api (captured from it), with the header names spelled as helmet spells them. They are
// assigned to the header map directly, since Header.Set would rewrite X-XSS-Protection as
// X-Xss-Protection.
var securityHeaders = [...][2]string{
	{"Content-Security-Policy", "default-src 'self';base-uri 'self';font-src 'self' https: data:;" +
		"form-action 'self';frame-ancestors 'self';img-src 'self' data:;object-src 'none';" +
		"script-src 'self';script-src-attr 'none';style-src 'self' https: 'unsafe-inline';" +
		"upgrade-insecure-requests"},
	{"Cross-Origin-Opener-Policy", "same-origin"},
	{"Cross-Origin-Resource-Policy", "same-origin"},
	{"Origin-Agent-Cluster", "?1"},
	{"Referrer-Policy", "no-referrer"},
	{"Strict-Transport-Security", "max-age=31536000; includeSubDomains"},
	{"X-Content-Type-Options", "nosniff"},
	{"X-DNS-Prefetch-Control", "off"},
	{"X-Download-Options", "noopen"},
	{"X-Frame-Options", "SAMEORIGIN"},
	{"X-Permitted-Cross-Domain-Policies", "none"},
	{"X-XSS-Protection", "0"},
}

func setSecurityHeaders(h http.Header) {
	for _, header := range securityHeaders {
		h[header[0]] = []string{header[1]}
	}
}

// statusRecorder remembers the status a handler wrote, for the log and for the recovery, which
// can still answer only when nothing was written yet.
type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (r *statusRecorder) WriteHeader(status int) {
	if !r.wroteHeader {
		r.status, r.wroteHeader = status, true
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if !r.wroteHeader {
		r.status, r.wroteHeader = http.StatusOK, true
	}
	return r.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the connection beneath.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// observe is the outermost layer: the security headers, a request id on every log line of the
// request (through the logger in its context), one line when the request comes in and one when
// it is answered, as Fastify logs them, and the recovery of a panic as a logged 500.
func observe(next http.Handler, base *slog.Logger, trustProxy bool) http.Handler {
	var lastID atomic.Uint64
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		// Fastify's ids: req-1, req-2, ... in base 36. They tie a request's lines together; they
		// are not sent to the client.
		id := "req-" + strconv.FormatUint(lastID.Add(1), 36)
		log := base.With(slog.String("reqId", id))
		ctx := logging.WithLogger(r.Context(), log)
		r = r.WithContext(ctx)
		log.LogAttrs(ctx, slog.LevelInfo, "incoming request",
			logging.Request(r.Method, r.RequestURI, requestHost(r, trustProxy)))

		setSecurityHeaders(w.Header())
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			if v := recover(); v != nil {
				if v == http.ErrAbortHandler { //nolint:errorlint // the sentinel net/http panics with itself
					panic(v)
				}
				log.LogAttrs(ctx, slog.LevelError, "unhandled error", logging.Panic(v, debug.Stack()))
				if !rec.wroteHeader {
					internal := apperr.New(apperr.InternalError)
					writeErrorBody(rec, internal.Status(), internal.Code, internal.Message)
				}
			}
			log.LogAttrs(ctx, slog.LevelInfo, "request completed",
				slog.Group("res", slog.Int("statusCode", rec.status)),
				slog.Float64("responseTime", float64(time.Since(started).Microseconds())/1000))
		}()
		next.ServeHTTP(rec, r)
	})
}

// requestHost is Fastify's request.host: behind a trusted proxy (TRUST_PROXY, Caddy in
// production) the last X-Forwarded-Host, else the Host header.
func requestHost(r *http.Request, trustProxy bool) string {
	if trustProxy {
		if forwarded := strings.Join(r.Header.Values("X-Forwarded-Host"), ", "); forwarded != "" {
			if i := strings.LastIndexByte(forwarded, ','); i >= 0 {
				forwarded = forwarded[i+1:]
			}
			return strings.TrimSpace(forwarded)
		}
	}
	return r.Host
}
