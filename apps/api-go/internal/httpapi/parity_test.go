package httpapi

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
)

// The cases below were sent to the Node api (Fastify 5.12, @fastify/helmet 13, Node 24) on
// 2026-12-05 and its answers recorded: status, body and whether it closed the connection. Its
// login route (a plain z.object) stands in for stripRoute and its student registration route (a
// z.strictObject) for strictRoute; where Node then went on to check credentials or the session,
// the case only expects the body to be accepted.

const (
	notFoundBody   = `{"code":"not_found","message":"Route not found"}`
	badRequestBody = `{"code":"bad_request","message":"Invalid request"}`
	validationBody = `{"code":"validation_error","message":"Request failed validation"}`
	healthUpBody   = `{"status":"ok","database":"up"}`
	healthDownBody = `{"status":"degraded","database":"down"}`
	// accepted is a body the test route took (Node went on to answer 401).
	accepted = "accepted"
)

type stripBody struct {
	LoginID  string `json:"loginId"`
	Password string `json:"password"`
}

func (stripBody) JSONFields() []string { return []string{"loginId", "password"} }

func (b stripBody) Validate() error {
	if b.LoginID == "" || b.Password == "" {
		return errors.New("loginId and password are required")
	}
	return nil
}

type strictBody struct {
	ClubID         int    `json:"clubId"`
	IdempotencyKey string `json:"idempotencyKey"`
}

func (strictBody) JSONFields() []string { return []string{"clubId", "idempotencyKey"} }

func (b strictBody) Validate() error {
	if b.ClubID < 1 || b.IdempotencyKey == "" {
		return errors.New("clubId and idempotencyKey are required")
	}
	return nil
}

func testRoutes(rt *router) {
	rt.handle(http.MethodPost, "/api/test-only/strip", func(w http.ResponseWriter, _ *http.Request, body Body) error {
		var b stripBody
		if err := decode(body, &b, Strip); err != nil {
			return err
		}
		return respond(w, http.StatusOK, map[string]string{"result": accepted, "loginId": b.LoginID})
	})
	rt.handle(http.MethodPost, "/api/test-only/strict", func(w http.ResponseWriter, _ *http.Request, body Body) error {
		var b strictBody
		if err := decode(body, &b, Strict); err != nil {
			return err
		}
		return respond(w, http.StatusOK, map[string]string{"result": accepted})
	})
}

// loginOfSize is a JSON object of exactly n bytes, as the Node capture sent.
func loginOfSize(n int) []byte {
	prefix, suffix := `{"loginId":"a","password":"`, `"}`
	return []byte(prefix + strings.Repeat("x", n-len(prefix)-len(suffix)) + suffix)
}

const (
	jsonType  = "Content-Type: application/json"
	stripPath = "/api/test-only/strip"
	login     = `{"loginId":"fictional-login","password":"b"}`
)

type parityCase struct {
	name     string
	req      rawRequest
	status   int
	body     string // exact, or accepted
	closes   bool   // Connection: close
	noBodyOK bool   // HEAD
}

func post(path string, headers []string, body string) rawRequest {
	return rawRequest{method: http.MethodPost, path: path, headers: headers, body: []byte(body)}
}

func parityCases() []parityCase {
	ct := func(v string) []string { return []string{"Content-Type: " + v} }
	cases := []parityCase{
		// Routing.
		{name: "GET health", req: rawRequest{method: "GET", path: "/api/health"}, status: 200, body: healthUpBody},
		{name: "GET health with a query", req: rawRequest{method: "GET", path: "/api/health?x=1&y=2"}, status: 200, body: healthUpBody},
		{name: "GET health percent-encoded", req: rawRequest{method: "GET", path: "/api/%68ealth"}, status: 200, body: healthUpBody},
		{name: "HEAD health", req: rawRequest{method: "HEAD", path: "/api/health"}, status: 200, noBodyOK: true},
		{name: "HEAD unknown", req: rawRequest{method: "HEAD", path: "/api/does-not-exist"}, status: 404, noBodyOK: true},
		{name: "GET unknown", req: rawRequest{method: "GET", path: "/api/does-not-exist"}, status: 404, body: notFoundBody},
		{name: "GET root", req: rawRequest{method: "GET", path: "/"}, status: 404, body: notFoundBody},
		{name: "trailing slash", req: rawRequest{method: "GET", path: "/api/health/"}, status: 404, body: notFoundBody},
		{name: "encoded trailing slash", req: rawRequest{method: "GET", path: "/api/health%2F"}, status: 404, body: notFoundBody},
		{name: "upper case path", req: rawRequest{method: "GET", path: "/API/health"}, status: 404, body: notFoundBody},
		{name: "double slash", req: rawRequest{method: "GET", path: "/api//health"}, status: 404, body: notFoundBody},
		{name: "leading double slash", req: rawRequest{method: "GET", path: "//api/health"}, status: 404, body: notFoundBody},
		{name: "dot segment", req: rawRequest{method: "GET", path: "/api/./health"}, status: 404, body: notFoundBody},
		{name: "dot dot segment", req: rawRequest{method: "GET", path: "/api/../api/health"}, status: 404, body: notFoundBody},
		{name: "semicolon", req: rawRequest{method: "GET", path: "/api/health;x"}, status: 404, body: notFoundBody},
		{name: "GET ignores a broken body", req: rawRequest{method: "GET", path: "/api/health", headers: []string{jsonType}, body: []byte("{bad")}, status: 200, body: healthUpBody},
		{name: "TRACE", req: rawRequest{method: "TRACE", path: "/api/health"}, status: 404, body: notFoundBody},
		{name: "PROPFIND", req: rawRequest{method: "PROPFIND", path: "/api/health"}, status: 404, body: notFoundBody},
		{name: "SEARCH ignores a broken body", req: rawRequest{method: "SEARCH", path: "/api/health", headers: []string{jsonType}, body: []byte("{bad")}, status: 404, body: notFoundBody},
		{name: "QUERY without content type", req: rawRequest{method: "QUERY", path: "/api/health"}, status: 400, body: badRequestBody},
		{name: "POST health with a query", req: rawRequest{method: "POST", path: "/api/health?x=1"}, status: 404, body: notFoundBody},
		{name: "POST health JSON", req: post("/api/health", []string{jsonType}, "{}"), status: 404, body: notFoundBody},
		{name: "DELETE health broken JSON", req: rawRequest{method: "DELETE", path: "/api/health", headers: []string{jsonType}, body: []byte("{bad")}, status: 400, body: badRequestBody, closes: true},
		{name: "OPTIONS health broken JSON", req: rawRequest{method: "OPTIONS", path: "/api/health", headers: []string{jsonType}, body: []byte("{bad")}, status: 400, body: badRequestBody, closes: true},
		{name: "DELETE health body without content type", req: rawRequest{method: "DELETE", path: "/api/health", body: []byte("{bad")}, status: 404, body: notFoundBody},
		{name: "login route by GET", req: rawRequest{method: "GET", path: stripPath}, status: 404, body: notFoundBody},

		// Bodies sent to an unknown route.
		{name: "unknown route, broken JSON", req: post("/api/does-not-exist", []string{jsonType}, "{bad"), status: 400, body: badRequestBody, closes: true},
		{name: "unknown route, JSON too large", req: post("/api/does-not-exist", []string{jsonType}, string(loginOfSize(70000))), status: 413, body: badRequestBody, closes: true},
		{name: "unknown route, PATCH JSON too large", req: rawRequest{method: "PATCH", path: "/api/does-not-exist", headers: []string{jsonType}, body: loginOfSize(70000)}, status: 413, body: badRequestBody, closes: true},
		{name: "unknown route, text", req: post("/api/does-not-exist", ct("text/plain"), "hello"), status: 404, body: notFoundBody},
		{name: "unknown route, text too large", req: post("/api/does-not-exist", ct("text/plain"), string(loginOfSize(70000))), status: 413, body: badRequestBody, closes: true},
		{name: "unknown route, XML", req: post("/api/does-not-exist", ct("application/xml"), "<a/>"), status: 404, body: notFoundBody},
		{name: "unknown route, invalid content type", req: post("/api/does-not-exist", ct("foo"), "{}"), status: 415, body: badRequestBody},
		{name: "unknown route, body without content type", req: post("/api/does-not-exist", nil, "{}"), status: 404, body: notFoundBody},
		{name: "unknown route, PUT empty JSON", req: rawRequest{method: "PUT", path: "/api/does-not-exist", headers: []string{jsonType}}, status: 400, body: badRequestBody, closes: true},

		// Bodies sent to a route (Node: POST /api/auth/login).
		{name: "broken JSON", req: post(stripPath, []string{jsonType}, "{bad"), status: 400, body: badRequestBody, closes: true},
		{name: "JSON content type, no body", req: rawRequest{method: "POST", path: stripPath, headers: []string{jsonType}}, status: 400, body: badRequestBody, closes: true},
		{name: "JSON content type, Content-Length 0", req: post(stripPath, []string{jsonType}, ""), status: 400, body: badRequestBody, closes: true},
		{name: "whitespace only", req: post(stripPath, []string{jsonType}, "   "), status: 400, body: badRequestBody, closes: true},
		{name: "text body", req: post(stripPath, ct("text/plain"), "{}"), status: 400, body: validationBody},
		{name: "TEXT/PLAIN body", req: post(stripPath, ct("TEXT/PLAIN"), login), status: 400, body: validationBody},
		{name: "text body with charset", req: post(stripPath, ct("text/plain; charset=utf-8"), login), status: 400, body: validationBody},
		{name: "body without content type", req: post(stripPath, nil, login), status: 415, body: badRequestBody},
		{name: "no content type, no body", req: rawRequest{method: "POST", path: stripPath}, status: 400, body: validationBody},
		{name: "no content type, Content-Length 0", req: post(stripPath, nil, ""), status: 400, body: validationBody},
		{name: "trailing data", req: post(stripPath, []string{jsonType}, login+" x"), status: 400, body: badRequestBody, closes: true},
		{name: "two objects", req: post(stripPath, []string{jsonType}, login+"{}"), status: 400, body: badRequestBody, closes: true},
		{name: "trailing whitespace", req: post(stripPath, []string{jsonType}, login+" \n"), status: 200, body: accepted},
		{name: "byte order mark", req: post(stripPath, []string{jsonType}, "\xEF\xBB\xBF"+login), status: 200, body: accepted},
		{name: "__proto__", req: post(stripPath, []string{jsonType}, `{"loginId":"a","password":"b","__proto__":{"x":1}}`), status: 400, body: badRequestBody, closes: true},
		{name: "__proto__ nested in an array", req: post(stripPath, []string{jsonType}, `{"loginId":"a","password":"b","x":[{"__proto__":1}]}`), status: 400, body: badRequestBody, closes: true},
		{name: "__proto__ escaped", req: post(stripPath, []string{jsonType}, `{"loginId":"a","password":"b","__proto__":1}`), status: 400, body: badRequestBody, closes: true},
		{name: "constructor.prototype", req: post(stripPath, []string{jsonType}, `{"loginId":"a","password":"b","constructor":{"prototype":{"x":1}}}`), status: 400, body: badRequestBody, closes: true},
		{name: "constructor without prototype", req: post(stripPath, []string{jsonType}, `{"loginId":"a","password":"b","constructor":{"x":1}}`), status: 200, body: accepted},
		{name: "constructor null", req: post(stripPath, []string{jsonType}, `{"loginId":"a","password":"b","constructor":null}`), status: 200, body: accepted},
		{name: "constructor array", req: post(stripPath, []string{jsonType}, `{"loginId":"a","password":"b","constructor":[{"prototype":1}]}`), status: 200, body: accepted},
		{name: "array", req: post(stripPath, []string{jsonType}, "[]"), status: 400, body: validationBody},
		{name: "null", req: post(stripPath, []string{jsonType}, "null"), status: 400, body: validationBody},
		{name: "string", req: post(stripPath, []string{jsonType}, `"x"`), status: 400, body: validationBody},
		{name: "key in the wrong case is dropped", req: post(stripPath, []string{jsonType}, `{"LoginId":"a","password":"b"}`), status: 400, body: validationBody},
		{name: "unknown key is dropped", req: post(stripPath, []string{jsonType}, `{"loginId":"a","password":"b","extra":1}`), status: 200, body: accepted},
		{name: "64 KiB exactly", req: post(stripPath, []string{jsonType}, string(loginOfSize(65536))), status: 200, body: accepted},
		{name: "64 KiB and a byte", req: post(stripPath, []string{jsonType}, string(loginOfSize(65537))), status: 413, body: badRequestBody, closes: true},
		{name: "too large and chunked", req: rawRequest{method: "POST", path: stripPath, headers: []string{jsonType}, body: loginOfSize(70000), chunked: true}, status: 413, body: badRequestBody, closes: true},

		// Strict schemas (Node: POST /api/student/registration). Its broken body is a 400 before
		// the guard; the validation cases got 401 without a session in the capture, and are what
		// z.strictObject answers once past the guard.
		{name: "strict: broken JSON", req: post("/api/test-only/strict", []string{jsonType}, "{bad"), status: 400, body: badRequestBody, closes: true},
		{name: "strict: unknown key", req: post("/api/test-only/strict", []string{jsonType}, `{"clubId":1,"idempotencyKey":"k","studentId":5}`), status: 400, body: validationBody},
		{name: "strict: key in the wrong case", req: post("/api/test-only/strict", []string{jsonType}, `{"ClubId":1,"idempotencyKey":"k"}`), status: 400, body: validationBody},
		{name: "strict: wrong type", req: post("/api/test-only/strict", []string{jsonType}, `{"clubId":"1","idempotencyKey":"k"}`), status: 400, body: validationBody},
		{name: "strict: valid", req: post("/api/test-only/strict", []string{jsonType}, `{"clubId":1,"idempotencyKey":"k"}`), status: 200, body: accepted},
	}

	// Content types: Fastify reads the media type before any ";" and ignores the parameters.
	for _, v := range []string{"application/JSON", "application/json; charset=utf-16", "application/json;",
		" application/json", "application/json ", "application/json; charset",
		"application/json ; charset=utf-8", `application/json; charset="utf-8"`, "application/json;charset=latin1"} {
		cases = append(cases, parityCase{name: "content type " + strconv.Quote(v), req: post(stripPath, ct(v), login), status: 200, body: accepted})
	}
	for _, v := range []string{"application/jsonx", "application/vnd.api+json", "application/x-www-form-urlencoded",
		"multipart/form-data; boundary=x", "*/*", "application/", "/json", "application/json, text/plain",
		"application/json(x)", "application / json"} {
		cases = append(cases, parityCase{name: "content type " + strconv.Quote(v), req: post(stripPath, ct(v), login), status: 415, body: badRequestBody})
	}
	return cases
}

func TestHTTPContractMatchesNode(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	app := newTestApp(t, newPool(t, pg.AppURL()), false, testRoutes)
	addr := startServer(t, app.handler)

	for _, tc := range parityCases() {
		t.Run(tc.name, func(t *testing.T) {
			resp := tc.req.send(t, addr)

			if resp.status != tc.status {
				t.Errorf("status = %d, Node answered %d (body %s)", resp.status, tc.status, resp.body)
			}
			switch {
			case tc.noBodyOK:
				if resp.body != "" {
					t.Errorf("HEAD body = %q", resp.body)
				}
			case tc.body == accepted:
				if !strings.Contains(resp.body, `"result":"accepted"`) {
					t.Errorf("body = %s, want it accepted", resp.body)
				}
			case resp.body != tc.body:
				t.Errorf("body = %s, Node answered %s", resp.body, tc.body)
			}
			if closes := resp.closes; closes != tc.closes {
				t.Errorf("Connection: close = %v, Node: %v", closes, tc.closes)
			}
			assertNodeHeaders(t, resp.header, len(tc.body), tc.noBodyOK || tc.body == accepted)
		})
	}
}

// assertNodeHeaders checks what every response of the Node api carried: helmet's headers, the
// JSON content type and the length of the body (for HEAD, of the body a GET would get).
func assertNodeHeaders(t *testing.T, h http.Header, bodyLen int, skipLength bool) {
	t.Helper()
	for _, header := range securityHeaders {
		// Over the wire the client canonicalises the names; in process they are as the api set them.
		got := h.Get(header[0])
		if values := h[header[0]]; got == "" && len(values) > 0 {
			got = values[0]
		}
		if got != header[1] {
			t.Errorf("%s = %q, want %q", header[0], got, header[1])
		}
	}
	if got := h.Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}
	if !skipLength && h.Get("Content-Length") != strconv.Itoa(bodyLen) {
		t.Errorf("Content-Length = %q, want %d", h.Get("Content-Length"), bodyLen)
	}
}

func TestHeadLengthIsTheGetBody(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	addr := startServer(t, newTestApp(t, newPool(t, pg.AppURL()), false, nil).handler)

	head := rawRequest{method: "HEAD", path: "/api/health"}.send(t, addr)
	missing := rawRequest{method: "HEAD", path: "/api/does-not-exist"}.send(t, addr)

	if head.header.Get("Content-Length") != strconv.Itoa(len(healthUpBody)) ||
		missing.header.Get("Content-Length") != strconv.Itoa(len(notFoundBody)) {
		t.Errorf("Content-Length %q and %q, Node sends %d and %d", head.header.Get("Content-Length"),
			missing.header.Get("Content-Length"), len(healthUpBody), len(notFoundBody))
	}
}

func TestHealth(t *testing.T) {
	t.Run("reports 503 when the database cannot be reached, logging why without the password", func(t *testing.T) {
		app := newTestApp(t, newPool(t, pgtest.UnreachableURL), false, nil)

		rec := app.serve(httpRequest(t, "GET", "/api/health"))

		if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != healthDownBody {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		assertNodeHeaders(t, rec.Header(), len(healthDownBody), false)
		err, _ := app.logs.entry(t, "database health check failed")["err"].(map[string]any)
		if err["code"] != "ECONNREFUSED" {
			t.Errorf("err = %v", err)
		}
		if strings.Contains(app.logs.String(), "fictional-secret-pw") {
			t.Errorf("the log has the password:\n%s", app.logs)
		}
	})
}

func httpRequest(t *testing.T, method, target string) *http.Request {
	t.Helper()
	r, err := http.NewRequestWithContext(t.Context(), method, target, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.RequestURI = target
	r.Host = "localhost:80"
	return r
}

// Header names are case-insensitive, but the bytes on the wire are what a proxy or a person
// comparing the two apis sees: helmet writes X-XSS-Protection and X-DNS-Prefetch-Control.
func TestSecurityHeaderNamesAreSpelledAsHelmetSpellsThem(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	addr := startServer(t, newTestApp(t, newPool(t, pg.AppURL()), false, nil).handler)
	var dialer net.Dialer
	conn, err := dialer.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := fmt.Fprintf(conn, "GET /api/health HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", addr); err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(conn)
	if err != nil {
		t.Fatal(err)
	}

	for _, header := range securityHeaders {
		if line := header[0] + ": " + header[1] + "\r\n"; !strings.Contains(string(raw), line) {
			t.Errorf("response lacks %q:\n%s", line, raw)
		}
	}
}
