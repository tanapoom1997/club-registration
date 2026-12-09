package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/auth"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/logging"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
)

// logBuffer collects log lines; the server writes them from its own goroutines.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *logBuffer) entries(t *testing.T) []map[string]any {
	t.Helper()
	var entries []map[string]any
	for line := range strings.Lines(b.String()) {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		entries = append(entries, entry)
	}
	return entries
}

// entry is the first line with msg.
func (b *logBuffer) entry(t *testing.T, msg string) map[string]any {
	t.Helper()
	for _, e := range b.entries(t) {
		if e["msg"] == msg {
			return e
		}
	}
	t.Fatalf("no %q line in the log:\n%s", msg, b.String())
	return nil
}

func newPool(t *testing.T, databaseURL string) *db.Pool {
	t.Helper()
	pool, err := db.NewPool(t.Context(), databaseURL, config.DefaultPool)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

type testApp struct {
	handler http.Handler
	logs    *logBuffer
}

func newTestApp(t *testing.T, database Database, trustProxy bool, extra func(*router)) *testApp {
	t.Helper()
	var withAPI func(*router, *api)
	if extra != nil {
		withAPI = func(rt *router, _ *api) { extra(rt) }
	}
	return newAppWith(t, Options{DB: database, TrustProxy: trustProxy}, withAPI)
}

// newAppWith builds the handler from opts, filling in what a test leaves out: a capturing
// logger, a random JWT secret and a hasher of its own.
func newAppWith(t *testing.T, opts Options, extra func(*router, *api)) *testApp {
	t.Helper()
	logs := &logBuffer{}
	opts.Logger = logging.New(logs, slog.LevelDebug)
	if opts.JWTSecret == "" {
		opts.JWTSecret = pgtest.RandomHex(t, 32)
	}
	if opts.Hasher == nil {
		opts.Hasher = newHasher(t)
	}
	return &testApp{handler: newHandler(opts, extra), logs: logs}
}

func newHasher(t *testing.T) *auth.Hasher {
	t.Helper()
	h, err := auth.NewHasher(auth.DefaultHashSlots)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// serve answers r in process, like Fastify's inject.
func (a *testApp) serve(r *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	a.handler.ServeHTTP(rec, r)
	return rec
}

// rawRequest is one request written byte for byte to a real server, so a test controls what
// Go's client would add or normalise: a missing Content-Type, Content-Length: 0, chunked
// encoding, an unclean path or a method such as QUERY.
type rawRequest struct {
	method  string
	path    string
	headers []string // "Name: value"
	body    []byte
	chunked bool
}

type rawResponse struct {
	status int
	header http.Header
	body   string
	// closes: the server said Connection: close (ReadResponse takes the header out).
	closes bool
}

func (rr rawRequest) send(t *testing.T, addr string) rawResponse {
	t.Helper()
	var dialer net.Dialer
	conn, err := dialer.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	var req bytes.Buffer
	fmt.Fprintf(&req, "%s %s HTTP/1.1\r\nHost: %s\r\n", rr.method, rr.path, addr)
	for _, h := range rr.headers {
		req.WriteString(h + "\r\n")
	}
	switch {
	case rr.chunked:
		req.WriteString("Transfer-Encoding: chunked\r\n\r\n")
		for chunk := range slices.Chunk(rr.body, 8<<10) {
			fmt.Fprintf(&req, "%x\r\n%s\r\n", len(chunk), chunk)
		}
		req.WriteString("0\r\n\r\n")
	case rr.body != nil:
		fmt.Fprintf(&req, "Content-Length: %d\r\n\r\n", len(rr.body))
		req.Write(rr.body)
	default:
		req.WriteString("\r\n")
	}
	if _, err := conn.Write(req.Bytes()); err != nil {
		t.Fatal(err)
	}

	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: rr.method})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return rawResponse{status: resp.StatusCode, header: resp.Header, body: string(body), closes: resp.Close}
}

func startServer(t *testing.T, h http.Handler) string {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}

// failingRoute adds GET /api/test-only/fail, which returns or panics with what work does.
func failingRoute(work func(ctx context.Context) error) func(*router) {
	return func(rt *router) {
		rt.handle(http.MethodGet, "/api/test-only/fail", func(_ http.ResponseWriter, r *http.Request, _ Body) error {
			return work(r.Context())
		})
	}
}
