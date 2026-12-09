package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
)

// Documentation ranges (RFC 5737): never a real client.
const (
	socketIP    = "203.0.113.7"
	forwardedIP = "198.51.100.23"
)

func requestEntry(t *testing.T, logs *logBuffer) map[string]any {
	t.Helper()
	req, ok := logs.entry(t, "incoming request")["req"].(map[string]any)
	if !ok {
		t.Fatalf("incoming request without req:\n%s", logs)
	}
	return req
}

// withoutOwnNumbers drops the numbers the logger adds by itself: a responseTime such as
// 4.463165999 contains the digits of a student number by chance.
func withoutOwnNumbers(t *testing.T, logs *logBuffer) string {
	t.Helper()
	var lines []string
	for _, e := range logs.entries(t) {
		delete(e, "time")
		delete(e, "responseTime")
		line, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(line))
	}
	return strings.Join(lines, "\n")
}

func unhandledError(t *testing.T, logs *logBuffer) map[string]any {
	t.Helper()
	err, ok := logs.entry(t, "unhandled error")["err"].(map[string]any)
	if !ok {
		t.Fatalf("unhandled error without err:\n%s", logs)
	}
	return err
}

func TestRequestLogging(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	pool := newPool(t, pg.AppURL())

	t.Run("logs requests without the client IP address", func(t *testing.T) {
		// As in production behind Caddy, so the forwarded headers are trusted.
		app := newTestApp(t, pool, true, nil)
		r := httpRequest(t, "GET", "/api/health")
		r.RemoteAddr = socketIP + ":51234"
		r.Header.Set("X-Forwarded-For", forwardedIP)

		app.serve(r)

		if req := requestEntry(t, app.logs); req["method"] != "GET" || req["url"] != "/api/health" {
			t.Errorf("req = %v", req)
		}
		for _, ip := range []string{socketIP, forwardedIP} {
			if strings.Contains(app.logs.String(), ip) {
				t.Errorf("the log has %s:\n%s", ip, app.logs)
			}
		}
	})

	// No route takes personal data in its query, but a client can still send it there: a form that
	// falls back to GET, or a script that puts the login in the URL. The line is written before
	// validation could reject the request, so only the path and the parameter names are kept.
	t.Run("logs the path and query parameter names, never query values", func(t *testing.T) {
		app := newTestApp(t, pool, false, nil)
		values := []string{"fictional-secret-pw", "fictional-student-login", "6599999"}
		query := strings.Join([]string{
			"password=" + values[0],
			"loginId=" + values[1],
			"studentNo=" + values[2],
			// Names that are data themselves: a number and Thai text are counted, not logged.
			"6512345=x",
			url.QueryEscape("ชื่อสมมติ") + "=y",
		}, "&")

		app.serve(httpRequest(t, "GET", "/api/health?"+query))

		want := map[string]any{
			"method":           "GET",
			"url":              "/api/health",
			"host":             "localhost:80",
			"queryKeys":        []any{"loginId", "password", "studentNo"},
			"queryKeysOmitted": float64(2),
		}
		if got := requestEntry(t, app.logs); !reflect.DeepEqual(got, want) {
			t.Errorf("req = %v, want %v", got, want)
		}
		output := withoutOwnNumbers(t, app.logs)
		for _, leaked := range append(values, "6512345", "ชื่อสมมติ", url.QueryEscape("ชื่อสมมติ")) {
			if strings.Contains(output, leaked) {
				t.Errorf("the log has %q:\n%s", leaked, output)
			}
		}
	})

	t.Run("logs a request without a query string with no query fields", func(t *testing.T) {
		app := newTestApp(t, pool, false, nil)

		app.serve(httpRequest(t, "GET", "/api/health"))

		want := map[string]any{"method": "GET", "url": "/api/health", "host": "localhost:80"}
		if got := requestEntry(t, app.logs); !reflect.DeepEqual(got, want) {
			t.Errorf("req = %v, want %v", got, want)
		}
	})

	t.Run("logs the forwarded host behind a trusted proxy, the Host header otherwise", func(t *testing.T) {
		for trust, want := range map[bool]string{true: "school.example", false: "localhost:80"} {
			app := newTestApp(t, pool, trust, nil)
			r := httpRequest(t, "GET", "/api/health")
			r.Header.Add("X-Forwarded-Host", "first.example")
			r.Header.Add("X-Forwarded-Host", " school.example ")

			app.serve(r)

			if got := requestEntry(t, app.logs)["host"]; got != want {
				t.Errorf("trust proxy %v: host = %v, want %s", trust, got, want)
			}
		}
	})

	t.Run("ties every line of a request together with its own id", func(t *testing.T) {
		app := newTestApp(t, pool, false, nil)

		app.serve(httpRequest(t, "GET", "/api/health"))
		app.serve(httpRequest(t, "GET", "/api/does-not-exist"))

		var ids []any
		for _, e := range app.logs.entries(t) {
			ids = append(ids, e["reqId"])
		}
		if want := []any{"req-1", "req-1", "req-2", "req-2"}; !reflect.DeepEqual(ids, want) {
			t.Errorf("request ids = %v, want %v", ids, want)
		}
		completed := app.logs.entries(t)[3]
		if res, _ := completed["res"].(map[string]any); completed["msg"] != "request completed" ||
			res["statusCode"] != float64(404) {
			t.Errorf("last line = %v", completed)
		}
	})

	t.Run("logs a unique violation by code and constraint without the duplicated value", func(t *testing.T) {
		const loginID = "fictional-duplicate-login"
		app := newTestApp(t, pool, false, failingRoute(func(ctx context.Context) error {
			_, err := pool.Exec(ctx, `INSERT INTO users (login_id, full_name, role, password_hash)
				VALUES ($1, 'Fictional Person', 'student', 'x'), ($1, 'Fictional Person', 'student', 'x')`,
				loginID)
			return err
		}))

		rec := app.serve(httpRequest(t, "GET", "/api/test-only/fail"))

		if rec.Code != http.StatusInternalServerError ||
			rec.Body.String() != `{"code":"internal_error","message":"Internal server error"}` {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		err := unhandledError(t, app.logs)
		if err["code"] != "23505" || err["constraint"] != "users_login_id_key" || err["table"] != "users" {
			t.Errorf("err = %v", err)
		}
		if strings.Contains(app.logs.String(), loginID) {
			t.Errorf("the log has the value:\n%s", app.logs)
		}
	})

	t.Run("logs a data exception without the input value Postgres quotes in its message", func(t *testing.T) {
		const value = "fictional-not-a-number"
		app := newTestApp(t, pool, false, failingRoute(func(ctx context.Context) error {
			_, err := pool.Exec(ctx, "SELECT $1::int", value)
			return err
		}))

		rec := app.serve(httpRequest(t, "GET", "/api/test-only/fail"))

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		if err := unhandledError(t, app.logs); err["code"] != "22P02" {
			t.Errorf("err = %v", err)
		}
		if strings.Contains(app.logs.String(), value) {
			t.Errorf("the log has the value:\n%s", app.logs)
		}
	})

	t.Run("keeps the message of errors that do not come from Postgres", func(t *testing.T) {
		app := newTestApp(t, pool, false, failingRoute(func(context.Context) error {
			return errors.New("fictional failure in app code")
		}))

		app.serve(httpRequest(t, "GET", "/api/test-only/fail"))

		err := unhandledError(t, app.logs)
		if err["type"] != "*errors.errorString" || err["message"] != "fictional failure in app code" {
			t.Errorf("err = %v", err)
		}
	})

	t.Run("answers a business error with its code and status, without logging it", func(t *testing.T) {
		app := newTestApp(t, pool, false, failingRoute(func(context.Context) error {
			return apperr.New(apperr.ClubFull)
		}))

		rec := app.serve(httpRequest(t, "GET", "/api/test-only/fail"))

		if rec.Code != http.StatusConflict || rec.Body.String() != `{"code":"club_full","message":"This club is full"}` {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		if strings.Contains(app.logs.String(), "unhandled error") {
			t.Errorf("a business error was logged as unhandled:\n%s", app.logs)
		}
	})

	t.Run("answers a panic as a 500 and logs it with its stack", func(t *testing.T) {
		app := newTestApp(t, pool, false, failingRoute(func(context.Context) error {
			panic(errors.New("fictional bug"))
		}))

		rec := app.serve(httpRequest(t, "GET", "/api/test-only/fail"))

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		assertNodeHeaders(t, rec.Header(), rec.Body.Len(), false)
		err := unhandledError(t, app.logs)
		stack, _ := err["stack"].(string)
		if err["message"] != "fictional bug" || !strings.Contains(stack, "logging_test.go") {
			t.Errorf("err = %v", err)
		}
	})

	t.Run("never writes the value of a panic that is not an error", func(t *testing.T) {
		type row struct{ LoginID string }
		app := newTestApp(t, pool, false, failingRoute(func(context.Context) error {
			panic(row{LoginID: "fictional-panicked-login"})
		}))

		app.serve(httpRequest(t, "GET", "/api/test-only/fail"))

		err := unhandledError(t, app.logs)
		if err["message"] != "non-error value panicked" ||
			strings.Contains(app.logs.String(), "fictional-panicked-login") {
			t.Errorf("err = %v", err)
		}
	})

	t.Run("keeps the status of a response that was already started when it panicked", func(t *testing.T) {
		app := newTestApp(t, pool, false, func(rt *router) {
			rt.handle(http.MethodGet, "/api/test-only/late-panic", func(w http.ResponseWriter, _ *http.Request, _ Body) error {
				w.WriteHeader(http.StatusAccepted)
				panic("fictional late failure")
			})
		})

		rec := app.serve(httpRequest(t, "GET", "/api/test-only/late-panic"))

		res, _ := app.logs.entry(t, "request completed")["res"].(map[string]any)
		if rec.Code != http.StatusAccepted || res["statusCode"] != float64(http.StatusAccepted) {
			t.Errorf("status %d, logged %v", rec.Code, res)
		}
	})

	t.Run("logs 200 for a body written without a status, and lets the handler flush", func(t *testing.T) {
		app := newTestApp(t, pool, false, func(rt *router) {
			rt.handle(http.MethodGet, "/api/test-only/stream", func(w http.ResponseWriter, _ *http.Request, _ Body) error {
				if _, err := w.Write([]byte("fictional")); err != nil {
					return err
				}
				return http.NewResponseController(w).Flush()
			})
		})

		rec := app.serve(httpRequest(t, "GET", "/api/test-only/stream"))

		res, _ := app.logs.entry(t, "request completed")["res"].(map[string]any)
		if rec.Code != http.StatusOK || !rec.Flushed || res["statusCode"] != float64(http.StatusOK) {
			t.Errorf("status %d, flushed %v, logged %v", rec.Code, rec.Flushed, res)
		}
	})

	t.Run("lets net/http abort a response", func(t *testing.T) {
		app := newTestApp(t, pool, false, failingRoute(func(context.Context) error {
			panic(http.ErrAbortHandler)
		}))

		defer func() {
			if v := recover(); v != http.ErrAbortHandler { //nolint:errorlint // the sentinel itself
				t.Errorf("recovered %v, want http.ErrAbortHandler", v)
			}
		}()
		app.serve(httpRequest(t, "GET", "/api/test-only/fail"))
	})

	t.Run("writes the level in lower case and the time as Node's toISOString", func(t *testing.T) {
		app := newTestApp(t, pool, false, nil)

		app.serve(httpRequest(t, "GET", "/api/health"))

		e := app.logs.entry(t, "incoming request")
		isoTime := regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z$`)
		if e["level"] != "info" || !isoTime.MatchString(e["time"].(string)) {
			t.Errorf("level %v, time %v", e["level"], e["time"])
		}
	})
}
