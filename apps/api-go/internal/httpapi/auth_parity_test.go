package httpapi

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/argon2"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/auth"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
)

// The cases below were sent to the real Node api (NODE_ENV=production, connected as club_app)
// on 2026-12-09, against a throwaway Postgres holding the fictional users of parityUsers in this
// order, and its answers recorded in testdata/node-auth-parity.json. Here the same requests go,
// in the same order, to the Go api on a database with the same users, and every answer must be
// the same: status, body, the headers the auth routes set, and whether the connection closes.

type parityExpectation struct {
	Name    string
	Status  int
	Body    string
	Headers []string
	Closes  bool
}

type parityFixture struct {
	Token struct {
		Header  string
		Payload string
	}
	Cases           []parityExpectation
	TrustProxyCases []parityExpectation
}

func loadParityFixture(t *testing.T) parityFixture {
	t.Helper()
	raw, err := os.ReadFile("testdata/node-auth-parity.json")
	if err != nil {
		t.Fatal(err)
	}
	var f parityFixture
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

// parityUsers are the capture's users: login ID, role, password, must change password. Their
// ids follow from the order (1, 2, ...), and the unissued account comes last (12).
var parityUsers = []struct {
	loginID, role, password string
	mustChange              bool
}{
	{"fictional-student", "student", "fictional-pass-1", false},
	{"fictional-admin", "admin", "fictional-pass-2", false},
	{"fictional-newbie", "student", "fictional-pass-3", true},
	{"fictional-admin-new", "admin", "fictional-pass-4", true},
	{"fictional-limited", "student", "fictional-pass-5", false},
	{"fictional-classmate", "student", "fictional-pass-6", false},
	{"fictional-vlimit", "student", "fictional-pass-7", false},
	{"fictional-cpl", "student", "fictional-pass-8", false},
	{"fictional-logout", "student", "fictional-pass-9", false},
	{"fictional-k", "student", "fictional-pass-10", false},
	{"fictional-proxy", "student", "fictional-pass-11", false},
}

// cheapHash is a valid argon2id PHC string with the smallest parameters: Verify honours the
// parameters a hash names, so the users log in as with a real hash, a hundred times faster
// under the race detector. Timing is not what this test compares.
func cheapHash(password string) string {
	salt := []byte("fictional-salt-16")
	tag := argon2.IDKey([]byte(password), salt, 1, 8, 1, 32)
	return fmt.Sprintf("$argon2id$v=19$m=8,t=1,p=1$%s$%s",
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(tag))
}

func seedParityUsers(t *testing.T, pg *pgtest.Postgres) {
	t.Helper()
	for _, u := range parityUsers {
		pg.ExecAsOwner(t, `INSERT INTO users (login_id, full_name, role, password_hash, must_change_password)
       VALUES ($1, $2, $3, $4, $5)`, u.loginID, "Fictional "+u.loginID, u.role, cheapHash(u.password), u.mustChange)
	}
	pg.ExecAsOwner(t, `INSERT INTO users (login_id, full_name, role, password_hash)
     VALUES ('fictional-unissued', 'Fictional Unissued', 'student', $1)`, auth.UnissuedPasswordHash)
}

// parityRun sends requests and keeps the session cookies the answers hand out.
type parityRun struct {
	t      *testing.T
	addr   string
	secret string
	now    int64
	tokens map[string]string
	got    []parityExpectation
}

var (
	jwtPattern     = regexp.MustCompile(`[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*`)
	sessionPattern = regexp.MustCompile(`^session=([^;]*)`)
)

// Headers the comparison leaves out, as the fixture does: helmet's (G1 compares them), the date
// and keep-alive.
var parityIgnoredHeaders = func() map[string]bool {
	ignored := map[string]bool{"date": true, "keep-alive": true}
	for _, h := range securityHeaders {
		ignored[strings.ToLower(h[0])] = true
	}
	return ignored
}()

func (p *parityRun) step(name string, req rawRequest, save string) {
	p.t.Helper()
	resp := req.send(p.t, p.addr)
	var headers []string
	for name, values := range resp.header {
		lower := strings.ToLower(name)
		if parityIgnoredHeaders[lower] {
			continue
		}
		for _, v := range values {
			if lower == "set-cookie" && save != "" {
				if m := sessionPattern.FindStringSubmatch(v); m != nil && m[1] != "" {
					p.tokens[save] = m[1]
				}
			}
			headers = append(headers, lower+": "+jwtPattern.ReplaceAllString(v, "<token>"))
		}
	}
	slices.Sort(headers)
	p.got = append(p.got, parityExpectation{Name: name, Status: resp.status, Body: resp.body,
		Headers: headers, Closes: resp.closes})
}

func jsonRequest(method, path, body string, headers ...string) rawRequest {
	return rawRequest{method: method, path: path, headers: append([]string{jsonType}, headers...), body: []byte(body)}
}

func loginRequestOf(loginID, password any, extra ...string) rawRequest {
	b, _ := json.Marshal(map[string]any{"loginId": loginID, "password": password})
	body := string(b)
	if len(extra) > 0 {
		body = strings.TrimSuffix(body, "}") + "," + strings.Join(extra, ",") + "}"
	}
	return jsonRequest(http.MethodPost, "/api/auth/login", body)
}

func meRequest(cookie string) rawRequest {
	r := rawRequest{method: http.MethodGet, path: "/api/auth/me"}
	if cookie != "" {
		r.headers = []string{"Cookie: " + cookie}
	}
	return r
}

func changeRequest(cookie, body string) rawRequest {
	var headers []string
	if cookie != "" {
		headers = []string{"Cookie: " + cookie}
	}
	return jsonRequest(http.MethodPost, "/api/auth/change-password", body, headers...)
}

func b64url(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

func (p *parityRun) sign(header, payload, key string, alg func() hash.Hash) string {
	input := b64url(header) + "." + b64url(payload)
	mac := hmac.New(alg, []byte(key))
	mac.Write([]byte(input))
	return input + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// claims is user 1's payload with fields replaced (a value of nil drops the field).
func (p *parityRun) claims(changes map[string]any) string {
	c := map[string]any{"sub": "1", "role": "student", "sv": 0, "iat": p.now, "exp": p.now + 7200}
	for k, v := range changes {
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
	}
	b, _ := json.Marshal(c)
	return string(b)
}

func (p *parityRun) hs256(payload string) string {
	return p.sign(`{"alg":"HS256","typ":"JWT"}`, payload, p.secret, sha256.New)
}

func (p *parityRun) mainCases() {
	s := func(name string) string { return "session=" + p.tokens[name] }
	login := func(name string, loginID, password any, extra ...string) {
		p.step(name, loginRequestOf(loginID, password, extra...), "")
	}
	save := func(name, token string, loginID, password string) {
		p.step(name, loginRequestOf(loginID, password), token)
	}
	emoji := "\U0001F600"

	// Login.
	save("login ok", "student", "fictional-student", "fictional-pass-1")
	login("login trims and lower-cases the id", "  FICTIONAL-STUDENT  ", "fictional-pass-1")
	login("login with an extra field", "fictional-student", "fictional-pass-1", `"role":"admin"`, `"studentId":2`)
	login("login wrong password", "fictional-student", "not-the-password")
	login("login unknown id", "fictional-nobody", "whatever-password")
	login("login unissued account", "fictional-unissued", "whatever-password")
	p.step("login no body", rawRequest{method: http.MethodPost, path: "/api/auth/login"}, "")
	p.step("login empty object", jsonRequest(http.MethodPost, "/api/auth/login", "{}"), "")
	p.step("login wrong-case keys", jsonRequest(http.MethodPost, "/api/auth/login",
		`{"LoginId":"fictional-student","Password":"fictional-pass-1"}`), "")
	login("login id with spaces inside", "bad id", "x")
	login("login empty password", "fictional-student", "")
	login("login password 128", "fictional-student", strings.Repeat("p", 128))
	login("login password 129", "fictional-student", strings.Repeat("p", 129))
	login("login password 64 emoji", "fictional-student", strings.Repeat(emoji, 64))
	login("login password 65 emoji", "fictional-student", strings.Repeat(emoji, 65))
	login("login id 64", strings.Repeat("a", 64), "whatever")
	login("login id 65", strings.Repeat("a", 65), "whatever")
	login("login id number", 12345, "whatever")
	login("login password null", "fictional-student", nil)
	p.step("login array", jsonRequest(http.MethodPost, "/api/auth/login", "[]"), "")
	p.step("login null", jsonRequest(http.MethodPost, "/api/auth/login", "null"), "")
	p.step("login text/plain", rawRequest{method: http.MethodPost, path: "/api/auth/login",
		headers: []string{"Content-Type: text/plain"}, body: []byte("hello")}, "")
	login("login dotted capital I", "f\u0130ctional-student", "fictional-pass-1")
	login("login kelvin sign", "fictional-\u212A", "fictional-pass-10")
	login("login BOM before id", "\uFEFFfictional-student", "fictional-pass-1")
	login("login NEL before id", "\u0085fictional-student", "fictional-pass-1")
	login("login NBSP around id", "\u00A0fictional-student\u3000", "fictional-pass-1")
	save("login must-change user", "newbie", "fictional-newbie", "fictional-pass-3")
	save("login admin", "admin", "fictional-admin", "fictional-pass-2")
	save("login must-change admin", "adminNew", "fictional-admin-new", "fictional-pass-4")
	p.step("HEAD login", rawRequest{method: http.MethodHead, path: "/api/auth/login"}, "")

	// Rate limit by IP + login id.
	for i := 1; i <= 10; i++ {
		login(fmt.Sprintf("limited wrong %d", i), "fictional-limited", "wrong-password")
	}
	login("limited 11th with the right password", "fictional-limited", "fictional-pass-5")
	login("limited 12th upper-case id", "FICTIONAL-LIMITED", "fictional-pass-5")
	login("classmate after the limit", "fictional-classmate", "fictional-pass-6")
	for i := 1; i <= 12; i++ {
		login(fmt.Sprintf("vlimit invalid %d", i), "fictional-vlimit", "")
	}
	login("vlimit valid after invalid bodies", "fictional-vlimit", "fictional-pass-7")

	// /auth/me and the session token.
	student := p.tokens["student"]
	p.step("me without cookie", meRequest(""), "")
	p.step("me student", meRequest(s("student")), "")
	p.step("HEAD me student", rawRequest{method: http.MethodHead, path: "/api/auth/me",
		headers: []string{"Cookie: " + s("student")}}, "")
	p.step("me must-change user", meRequest(s("newbie")), "")
	p.step("me with other cookies first", meRequest("a=1; theme=dark; "+s("student")), "")
	p.step("me first session cookie wins (bad first)", meRequest("session=garbage; "+s("student")), "")
	p.step("me first session cookie wins (good first)", meRequest(s("student")+"; session=garbage"), "")
	p.step("me quoted cookie", meRequest(`session="`+student+`"`), "")
	p.step("me percent-encoded cookie", meRequest("session="+strings.ReplaceAll(student, ".", "%2E")), "")
	p.step("me cookie with spaces around", meRequest("session =  "+student+"  "), "")
	p.step("me empty cookie", meRequest("session="), "")
	p.step("me garbage cookie", meRequest("session=garbage"), "")
	me := func(name, token string) { p.step(name, meRequest("session="+token), "") }
	me("me other secret", p.sign(`{"alg":"HS256","typ":"JWT"}`, p.claims(nil), "another-secret-of-enough-length-000000", sha256.New))
	me("me alg none", b64url(`{"alg":"none","typ":"JWT"}`)+"."+b64url(p.claims(nil))+".")
	me("me HS512", p.sign(`{"alg":"HS512","typ":"JWT"}`, p.claims(nil), p.secret, sha512.New))
	me("me expired", p.hs256(p.claims(map[string]any{"iat": p.now - 9000, "exp": p.now - 1800})))
	me("me not yet valid", p.hs256(p.claims(map[string]any{"nbf": p.now + 600})))
	me("me no exp", p.hs256(p.claims(map[string]any{"exp": nil})))
	me("me no typ", p.sign(`{"alg":"HS256"}`, p.claims(nil), p.secret, sha256.New))
	me("me exp as string", p.hs256(p.claims(map[string]any{"exp": fmt.Sprint(p.now + 7200)})))
	me("me crit header", p.sign(`{"alg":"HS256","typ":"JWT","crit":["x"],"x":1}`, p.claims(nil), p.secret, sha256.New))
	me("me role from token differs", p.hs256(p.claims(map[string]any{"role": "admin"})))
	me("me sv differs", p.hs256(p.claims(map[string]any{"sv": 1})))
	me("me sv as float", p.hs256(fmt.Sprintf(`{"sub":"1","role":"student","sv":0.0,"iat":%d,"exp":%d}`, p.now, p.now+7200)))
	me("me sv as string", p.hs256(p.claims(map[string]any{"sv": "0"})))
	me("me sv negative", p.hs256(p.claims(map[string]any{"sv": -1})))
	me("me sub zero", p.hs256(p.claims(map[string]any{"sub": "0"})))
	me("me sub as number", p.hs256(p.claims(map[string]any{"sub": 1})))
	me("me unknown user", p.hs256(p.claims(map[string]any{"sub": "999"})))
	me("me sub out of int range", p.hs256(p.claims(map[string]any{"sub": "99999999999"})))
	me("me unknown role", p.hs256(p.claims(map[string]any{"role": "teacher"})))
	parts := strings.Split(student, ".")
	me("me tampered payload", parts[0]+"."+b64url(p.claims(map[string]any{"role": "admin"}))+"."+parts[2])
	me("me padded segment", student+"=")

	// The guard on another route, in its order: no session, then a forced password change, then
	// the role.
	adminRoute := func(name, cookie string) {
		req := rawRequest{method: http.MethodGet, path: "/api/admin/rounds"}
		if cookie != "" {
			req.headers = []string{"Cookie: " + cookie}
		}
		p.step(name, req, "")
	}
	adminRoute("admin route no cookie", "")
	adminRoute("admin route student", s("student"))
	adminRoute("admin route must-change student", s("newbie"))
	adminRoute("admin route must-change admin", s("adminNew"))
	adminRoute("admin route admin", s("admin"))

	// Change password.
	p.step("change no cookie invalid body", changeRequest("", `{"currentPassword":"","newPassword":"x"}`), "")
	p.step("change no cookie valid body", changeRequest("", `{"currentPassword":"whatever-1","newPassword":"whatever-2"}`), "")
	p.step("change garbage cookie valid body", changeRequest("session=garbage", `{"currentPassword":"whatever-1","newPassword":"whatever-2"}`), "")
	newbie := s("newbie")
	p.step("change wrong current", changeRequest(newbie, `{"currentPassword":"not-the-password","newPassword":"a-brand-new-password"}`), "")
	p.step("change short new", changeRequest(newbie, `{"currentPassword":"fictional-pass-3","newPassword":"short"}`), "")
	p.step("change same as current", changeRequest(newbie, `{"currentPassword":"fictional-pass-3","newPassword":"fictional-pass-3"}`), "")
	p.step("change current 129", changeRequest(newbie, `{"currentPassword":"`+strings.Repeat("p", 129)+`","newPassword":"a-brand-new-password"}`), "")
	p.step("change new 129", changeRequest(newbie, `{"currentPassword":"fictional-pass-3","newPassword":"`+strings.Repeat("p", 129)+`"}`), "")
	p.step("change wrong-case keys", changeRequest(newbie, `{"CurrentPassword":"fictional-pass-3","NewPassword":"a-brand-new-password"}`), "")
	p.step("change ok with an extra field", changeRequest(newbie,
		`{"currentPassword":"fictional-pass-3","newPassword":"a-brand-new-password","mustChangePassword":true}`), "newbie2")
	p.step("me old cookie after change", meRequest(newbie), "")
	p.step("me new cookie after change", meRequest(s("newbie2")), "")
	login("login old password after change", "fictional-newbie", "fictional-pass-3")
	login("login new password after change", "fictional-newbie", "a-brand-new-password")
	save("login cpl", "cpl", "fictional-cpl", "fictional-pass-8")
	for i := 1; i <= 10; i++ {
		p.step(fmt.Sprintf("cpl wrong current %d", i), changeRequest(s("cpl"),
			`{"currentPassword":"wrong-current","newPassword":"a-brand-new-password"}`), "")
	}
	p.step("cpl 11th right current", changeRequest(s("cpl"), `{"currentPassword":"fictional-pass-8","newPassword":"a-brand-new-password"}`), "")
	p.step("cpl invalid body after the limit", changeRequest(s("cpl"), `{"currentPassword":"","newPassword":"x"}`), "")

	// Logout.
	save("login logout user", "logout", "fictional-logout", "fictional-pass-9")
	logout := rawRequest{method: http.MethodPost, path: "/api/auth/logout", headers: []string{"Cookie: " + s("logout")}}
	p.step("logout", logout, "")
	p.step("me after logout", meRequest(s("logout")), "")
	p.step("logout again with the revoked cookie", logout, "")
	p.step("logout without cookie", rawRequest{method: http.MethodPost, path: "/api/auth/logout"}, "")
	p.step("logout JSON body", jsonRequest(http.MethodPost, "/api/auth/logout", `{"anything":1}`), "")
	p.step("logout empty JSON body", rawRequest{method: http.MethodPost, path: "/api/auth/logout",
		headers: []string{jsonType}, body: []byte{}}, "")
	p.step("GET logout", rawRequest{method: http.MethodGet, path: "/api/auth/logout"}, "")
}

func (p *parityRun) trustProxyCases() {
	from := func(name, xff, password string) {
		req := loginRequestOf("fictional-proxy", password)
		if xff != "" {
			req.headers = append(req.headers, "X-Forwarded-For: "+xff)
		}
		p.step(name, req, "")
	}
	for i := 1; i <= 10; i++ {
		from(fmt.Sprintf("proxy wrong %d", i), "203.0.113.5", "wrong-password")
	}
	from("proxy other client", "203.0.113.6", "fictional-pass-11")
	from("proxy same client leftmost", "203.0.113.5, 10.0.0.1", "fictional-pass-11")
	from("proxy same client padded", " 203.0.113.5 ,", "fictional-pass-11")
	from("proxy no header (socket)", "", "fictional-pass-11")
}

func compareParity(t *testing.T, want, got []parityExpectation) {
	t.Helper()
	byName := map[string]parityExpectation{}
	for _, g := range got {
		byName[g.Name] = g
	}
	compared := 0
	for _, w := range want {
		g, ok := byName[w.Name]
		if !ok {
			t.Errorf("%s: not sent", w.Name)
			continue
		}
		compared++
		if g.Status != w.Status || g.Body != w.Body || g.Closes != w.Closes || !slices.Equal(g.Headers, w.Headers) {
			t.Errorf("%s:\n got  %d %s closes=%v %q\n node %d %s closes=%v %q", w.Name,
				g.Status, g.Body, g.Closes, g.Headers, w.Status, w.Body, w.Closes, w.Headers)
		}
	}
	if compared != len(got) {
		t.Errorf("compared %d of %d answers", compared, len(got))
	}
}

func TestAuthRoutesAnswerAsNode(t *testing.T) {
	fixture := loadParityFixture(t)
	pg := pgtest.StartMigrated(t)
	seedParityUsers(t, pg)
	pool := newPool(t, pg.AppURL())
	// A clock that stands still, as the capture's requests all fell in one second: Retry-After is
	// the whole window, 900.
	at := time.Unix(time.Now().Unix(), 0)
	clock := func() time.Time { return at }
	secret := pgtest.RandomHex(t, 32)

	t.Run("TRUST_PROXY=false", func(t *testing.T) {
		app := newAppWith(t, Options{DB: pool, JWTSecret: secret, Now: clock}, nil)
		run := &parityRun{t: t, addr: startServer(t, app.handler), secret: secret, now: at.Unix(),
			tokens: map[string]string{}}

		run.mainCases()

		compareParity(t, fixture.Cases, run.got)
	})

	t.Run("TRUST_PROXY=true", func(t *testing.T) {
		app := newAppWith(t, Options{DB: pool, JWTSecret: secret, Now: clock, TrustProxy: true}, nil)
		run := &parityRun{t: t, addr: startServer(t, app.handler), secret: secret, now: at.Unix(),
			tokens: map[string]string{}}

		run.trustProxyCases()

		compareParity(t, fixture.TrustProxyCases, run.got)
	})

	t.Run("the token's header and payload are the bytes @fastify/jwt wrote", func(t *testing.T) {
		var captured struct{ Iat int64 }
		if err := json.Unmarshal([]byte(fixture.Token.Payload), &captured); err != nil {
			t.Fatal(err)
		}
		token, err := auth.NewSessions(secret, func() time.Time { return time.Unix(captured.Iat, 0) }).
			Issue(auth.User{ID: 1, Role: auth.RoleStudent})
		if err != nil {
			t.Fatal(err)
		}
		parts := strings.Split(token, ".")

		if parts[0] != b64url(fixture.Token.Header) || parts[1] != b64url(fixture.Token.Payload) {
			t.Errorf("token %s.%s, Node %s.%s", parts[0], parts[1],
				b64url(fixture.Token.Header), b64url(fixture.Token.Payload))
		}
	})
}
