package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/auth"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
)

// Ported case by case from apps/api/test/auth.test.ts, with the cases Go adds marked as such.

type testUser struct {
	ID       int
	LoginID  string
	Password string
}

var userCounter atomic.Int32

// createTestUser is test/support/app.ts's createTestUser: a fictional user with a real hash.
func createTestUser(t *testing.T, pool *db.Pool, h *auth.Hasher, role auth.Role, mustChangePassword bool) testUser {
	t.Helper()
	loginID := string(role) + "-" + strconv.Itoa(int(userCounter.Add(1))) + "-" + pgtest.RandomHex(t, 3)
	password := "pw-" + pgtest.RandomHex(t, 8)
	hash, err := h.Hash(t.Context(), password)
	if err != nil {
		t.Fatal(err)
	}
	var id int
	if err := pool.QueryRow(t.Context(),
		`INSERT INTO users (login_id, full_name, role, password_hash, must_change_password)
     VALUES ($1, 'Fictional User', $2, $3, $4) RETURNING id`,
		loginID, string(role), hash, mustChangePassword).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return testUser{ID: id, LoginID: loginID, Password: password}
}

// authApp is the api with the test-only routes the Node tests add to exercise the guard the way
// the business routes use it.
type authApp struct {
	*testApp
	pool   *db.Pool
	hasher *auth.Hasher
	secret string
}

func newAuthApp(t *testing.T, pool *db.Pool) *authApp {
	t.Helper()
	h := newHasher(t)
	secret := pgtest.RandomHex(t, 32)
	app := newAppWith(t, Options{DB: pool, JWTSecret: secret, Hasher: h}, guardTestRoutes)
	return &authApp{testApp: app, pool: pool, hasher: h, secret: secret}
}

func guardTestRoutes(rt *router, a *api) {
	ok := func(opts guardOptions) handler {
		return func(w http.ResponseWriter, r *http.Request, _ Body) error {
			if _, err := a.guard(r, opts); err != nil {
				return err
			}
			return respond(w, http.StatusOK, map[string]bool{"ok": true})
		}
	}
	rt.handle(http.MethodGet, "/api/test/any-user", ok(guardOptions{}))
	rt.handle(http.MethodGet, "/api/test/admin-only", ok(guardOptions{roles: []auth.Role{auth.RoleAdmin}}))
}

func jsonText(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// answer is a response read to the end, as Fastify's inject returns it.
type answer struct {
	StatusCode int
	Header     http.Header
	Body       io.Reader
}

// Cookies are the Set-Cookie headers as net/http parses them.
func (a answer) Cookies() []*http.Cookie { return (&http.Response{Header: a.Header}).Cookies() }

// request is one in-process request, as Fastify's inject.
func (a *authApp) request(method, path, body, token string, headers ...string) answer {
	r := httptest.NewRequestWithContext(context.Background(), method, path, strings.NewReader(body))
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		r.Header.Set("Cookie", auth.SessionCookie+"="+token)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	rec := a.serve(r)
	return answer{StatusCode: rec.Code, Header: rec.Header(), Body: bytes.NewReader(rec.Body.Bytes())}
}

func (a *authApp) postLogin(t *testing.T, loginID, password string) answer {
	t.Helper()
	return a.request(http.MethodPost, "/api/auth/login",
		jsonText(t, map[string]string{"loginId": loginID, "password": password}), "")
}

func (a *authApp) loginAs(t *testing.T, u testUser) string {
	t.Helper()
	resp := a.postLogin(t, u.LoginID, u.Password)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login: %d", resp.StatusCode)
	}
	return sessionCookieOf(t, resp).Value
}

func (a *authApp) getMe(token string) answer {
	return a.request(http.MethodGet, "/api/auth/me", "", token)
}

func sessionCookieOf(t *testing.T, resp answer) *http.Cookie {
	t.Helper()
	for _, c := range resp.Cookies() {
		if c.Name == auth.SessionCookie {
			return c
		}
	}
	return nil
}

func errorCodeOf(t *testing.T, resp answer) apperr.Code {
	t.Helper()
	var body errorResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	return body.Code
}

func sessionUserOf(t *testing.T, resp answer) auth.SessionUser {
	t.Helper()
	var body sessionResponse
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	return body.User
}

func TestLogin(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	pool := newPool(t, pg.AppURL())

	t.Run("sets an HttpOnly, Secure, SameSite=Strict session cookie and returns the user", func(t *testing.T) {
		app := newAuthApp(t, pool)
		user := createTestUser(t, pool, app.hasher, auth.RoleStudent, false)

		resp := app.postLogin(t, user.LoginID, user.Password)

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d", resp.StatusCode)
		}
		want := auth.SessionUser{ID: user.ID, LoginID: user.LoginID, FullName: "Fictional User",
			Role: auth.RoleStudent, MustChangePassword: false}
		if got := sessionUserOf(t, resp); got != want {
			t.Errorf("user = %+v", got)
		}
		c := sessionCookieOf(t, resp)
		if c == nil || !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode ||
			c.Path != "/api" || c.MaxAge != int(auth.SessionTTL.Seconds()) {
			t.Errorf("cookie = %+v", c)
		}
	})

	t.Run("issues a token that expires after the session TTL", func(t *testing.T) {
		app := newAuthApp(t, pool)
		token := app.loginAs(t, createTestUser(t, pool, app.hasher, auth.RoleStudent, false))

		payload, err := base64.RawURLEncoding.DecodeString(strings.Split(token, ".")[1])
		if err != nil {
			t.Fatal(err)
		}
		var claims struct{ Iat, Exp int64 }
		if err := json.Unmarshal(payload, &claims); err != nil {
			t.Fatal(err)
		}

		if claims.Exp-claims.Iat != int64(auth.SessionTTL.Seconds()) {
			t.Errorf("exp - iat = %d", claims.Exp-claims.Iat)
		}
	})

	t.Run("never returns the password hash", func(t *testing.T) {
		app := newAuthApp(t, pool)
		user := createTestUser(t, pool, app.hasher, auth.RoleStudent, false)

		rec := app.serve(httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/auth/login", strings.NewReader(
			jsonText(t, map[string]string{"loginId": user.LoginID, "password": user.Password}))))

		if strings.Contains(rec.Body.String(), "argon2") {
			t.Error(rec.Body.String())
		}
	})

	t.Run("matches login IDs case-insensitively", func(t *testing.T) {
		app := newAuthApp(t, pool)
		user := createTestUser(t, pool, app.hasher, auth.RoleStudent, false)

		if resp := app.postLogin(t, strings.ToUpper(user.LoginID), user.Password); resp.StatusCode != http.StatusOK {
			t.Errorf("status %d", resp.StatusCode)
		}
	})

	t.Run("rejects a wrong password with invalid_credentials and no cookie", func(t *testing.T) {
		app := newAuthApp(t, pool)
		user := createTestUser(t, pool, app.hasher, auth.RoleStudent, false)

		resp := app.postLogin(t, user.LoginID, "not-the-password")

		if resp.StatusCode != http.StatusUnauthorized || errorCodeOf(t, resp) != apperr.InvalidCredentials {
			t.Errorf("status %d", resp.StatusCode)
		}
		if c := sessionCookieOf(t, resp); c != nil {
			t.Errorf("cookie %+v", c)
		}
	})

	t.Run("answers an unknown login ID exactly like a wrong password", func(t *testing.T) {
		app := newAuthApp(t, pool)

		resp := app.postLogin(t, "nobody-here", "whatever-password")

		if resp.StatusCode != http.StatusUnauthorized || errorCodeOf(t, resp) != apperr.InvalidCredentials {
			t.Errorf("status %d", resp.StatusCode)
		}
	})

	// The import creates students with no password until an admin issues one. If refusing them
	// were quicker than refusing a wrong password, timing the login would list which student IDs
	// are in the system and still waiting for a password.
	t.Run("takes as long to refuse an unknown ID or an account without a password as a wrong one", func(t *testing.T) {
		app := newAuthApp(t, pool)
		user := createTestUser(t, pool, app.hasher, auth.RoleStudent, false)
		unissued := "fictional-unissued-" + pgtest.RandomHex(t, 3)
		if _, err := pool.Exec(t.Context(), `INSERT INTO users (login_id, full_name, role, password_hash)
         VALUES ($1, 'Fictional Student', 'student', $2)`, unissued, auth.UnissuedPasswordHash); err != nil {
			t.Fatal(err)
		}
		refusals := map[apperr.Code]bool{}
		attempt := func(loginID string) func() {
			return func() { refusals[errorCodeOf(t, app.postLogin(t, loginID, "wrong-password"))] = true }
		}

		// 5 rounds stay under the per-account rate limit (10 per 15 minutes).
		medians := interleavedMedians(5, attempt(user.LoginID), attempt(unissued), attempt("fictional-nobody-here"))

		if len(refusals) != 1 || !refusals[apperr.InvalidCredentials] {
			t.Errorf("refusals = %v", refusals)
		}
		if half := medians[0] / 2; medians[1] <= half || medians[2] <= half {
			t.Errorf("wrong password %v, unissued %v, unknown %v", medians[0], medians[1], medians[2])
		}
	})

	t.Run("rejects a malformed body with validation_error", func(t *testing.T) {
		app := newAuthApp(t, pool)

		resp := app.postLogin(t, "bad id with spaces", "")

		if resp.StatusCode != http.StatusBadRequest || errorCodeOf(t, resp) != apperr.ValidationError {
			t.Errorf("status %d", resp.StatusCode)
		}
	})

	t.Run("rate limits repeated attempts on one account with 429 and Retry-After", func(t *testing.T) {
		app := newAuthApp(t, pool)
		user := createTestUser(t, pool, app.hasher, auth.RoleStudent, false)
		for range 10 {
			app.postLogin(t, user.LoginID, "wrong-password")
		}

		resp := app.postLogin(t, user.LoginID, user.Password)

		if resp.StatusCode != http.StatusTooManyRequests || errorCodeOf(t, resp) != apperr.RateLimited {
			t.Errorf("status %d", resp.StatusCode)
		}
		if n, err := strconv.Atoi(resp.Header.Get("Retry-After")); err != nil || n <= 0 {
			t.Errorf("Retry-After %q", resp.Header.Get("Retry-After"))
		}
	})

	t.Run("keeps other accounts behind the same IP usable while one is rate limited", func(t *testing.T) {
		app := newAuthApp(t, pool)
		target := createTestUser(t, pool, app.hasher, auth.RoleStudent, false)
		classmate := createTestUser(t, pool, app.hasher, auth.RoleStudent, false)
		for range 11 {
			app.postLogin(t, target.LoginID, "wrong-password")
		}

		if resp := app.postLogin(t, classmate.LoginID, classmate.Password); resp.StatusCode != http.StatusOK {
			t.Errorf("status %d", resp.StatusCode)
		}
	})

	// Go: the limits run after validation, so a body the schema refuses costs no attempt.
	t.Run("does not count refused bodies against the account", func(t *testing.T) {
		app := newAuthApp(t, pool)
		user := createTestUser(t, pool, app.hasher, auth.RoleStudent, false)
		for range 12 {
			app.postLogin(t, user.LoginID, "")
		}

		if resp := app.postLogin(t, user.LoginID, user.Password); resp.StatusCode != http.StatusOK {
			t.Errorf("status %d", resp.StatusCode)
		}
	})

	// Go: the address limit counts before the account one, by the address Fastify's request.ip
	// gives (the leftmost X-Forwarded-For behind a trusted proxy).
	t.Run("counts by the client address behind a trusted proxy", func(t *testing.T) {
		app := newAppWith(t, Options{DB: pool, TrustProxy: true}, nil)
		authed := &authApp{testApp: app, pool: pool}
		user := createTestUser(t, pool, newHasher(t), auth.RoleStudent, false)
		from := func(xff, password string) int {
			return authed.request(http.MethodPost, "/api/auth/login",
				jsonText(t, map[string]string{"loginId": user.LoginID, "password": password}), "",
				"X-Forwarded-For", xff).StatusCode
		}
		for range 10 {
			from("203.0.113.5", "wrong-password")
		}

		if got := from("203.0.113.6", user.Password); got != http.StatusOK {
			t.Errorf("another client: %d", got)
		}
		if got := from("203.0.113.5, 10.0.0.1", user.Password); got != http.StatusTooManyRequests {
			t.Errorf("the same client through another proxy: %d", got)
		}
	})
}

// The address limit: 600 a minute, checked before the account one. Filling it through the route
// would cost 600 Argon2 verifies, so the test fills the route's own limiter first.
func TestLoginLimitsEachAddressBeforeTheAccount(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	pool := newPool(t, pg.AppURL())
	at := time.Unix(1_796_804_518, 0)
	var limiters *api
	app := newAppWith(t, Options{DB: pool, Now: func() time.Time { return at }},
		func(_ *router, a *api) { limiters = a })
	authed := &authApp{testApp: app}
	// httptest's requests come from 192.0.2.1.
	for range loginAttemptsPerIP {
		limiters.loginByIP.Incr("192.0.2.1")
	}

	resp := authed.request(http.MethodPost, "/api/auth/login", `{"loginId":"fictional","password":"x"}`, "")

	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "60" {
		t.Errorf("status %d, Retry-After %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if r := limiters.loginByAccount.Incr("192.0.2.1|fictional"); r.Exceeded || r.RetryAfter != 900 {
		t.Errorf("the account limit counted a request the address limit refused: %+v", r)
	}
	if r := limiters.passwordChanges.Incr("1"); r.RetryAfter != 900 {
		t.Errorf("the password change window: %+v", r)
	}
}

func TestSessionGuard(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	pool := newPool(t, pg.AppURL())

	t.Run("rejects requests without a session cookie", func(t *testing.T) {
		app := newAuthApp(t, pool)

		resp := app.getMe("")

		if resp.StatusCode != http.StatusUnauthorized || errorCodeOf(t, resp) != apperr.Unauthorized {
			t.Errorf("status %d", resp.StatusCode)
		}
	})

	t.Run("rejects a token signed with another secret", func(t *testing.T) {
		app := newAuthApp(t, pool)
		user := createTestUser(t, pool, app.hasher, auth.RoleStudent, false)
		forged, err := auth.NewSessions(pgtest.RandomHex(t, 32), time.Now).Issue(
			auth.User{ID: user.ID, Role: auth.RoleAdmin})
		if err != nil {
			t.Fatal(err)
		}

		if resp := app.getMe(forged); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("status %d", resp.StatusCode)
		}
	})

	t.Run("rejects an unsigned alg=none token", func(t *testing.T) {
		app := newAuthApp(t, pool)
		user := createTestUser(t, pool, app.hasher, auth.RoleAdmin, false)
		encode := func(v string) string { return base64.RawURLEncoding.EncodeToString([]byte(v)) }
		unsigned := encode(`{"alg":"none","typ":"JWT"}`) + "." +
			encode(`{"sub":"`+strconv.Itoa(user.ID)+`","role":"admin","sv":0}`) + "."

		if resp := app.getMe(unsigned); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("status %d", resp.StatusCode)
		}
	})

	t.Run("forbids a student from an admin-only route", func(t *testing.T) {
		app := newAuthApp(t, pool)
		token := app.loginAs(t, createTestUser(t, pool, app.hasher, auth.RoleStudent, false))

		// Client-supplied role hints must be ignored.
		resp := app.request(http.MethodGet, "/api/test/admin-only?role=admin", "", token, "X-Role", "admin")

		if resp.StatusCode != http.StatusForbidden || errorCodeOf(t, resp) != apperr.Forbidden {
			t.Errorf("status %d", resp.StatusCode)
		}
	})

	t.Run("lets an admin through an admin-only route", func(t *testing.T) {
		app := newAuthApp(t, pool)
		token := app.loginAs(t, createTestUser(t, pool, app.hasher, auth.RoleAdmin, false))

		if resp := app.request(http.MethodGet, "/api/test/admin-only", "", token); resp.StatusCode != http.StatusOK {
			t.Errorf("status %d", resp.StatusCode)
		}
	})

	t.Run("rejects a token whose role no longer matches the database", func(t *testing.T) {
		app := newAuthApp(t, pool)
		user := createTestUser(t, pool, app.hasher, auth.RoleAdmin, false)
		token := app.loginAs(t, user)
		if _, err := pool.Exec(t.Context(), `UPDATE users SET role = 'student' WHERE id = $1`, user.ID); err != nil {
			t.Fatal(err)
		}

		if resp := app.getMe(token); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("status %d", resp.StatusCode)
		}
	})

	t.Run("blocks other routes with password_change_required until the password is changed", func(t *testing.T) {
		app := newAuthApp(t, pool)
		token := app.loginAs(t, createTestUser(t, pool, app.hasher, auth.RoleStudent, true))

		resp := app.request(http.MethodGet, "/api/test/any-user", "", token)

		if resp.StatusCode != http.StatusForbidden || errorCodeOf(t, resp) != apperr.PasswordChangeRequired {
			t.Errorf("status %d", resp.StatusCode)
		}
	})

	// Go: Node's order, seen in the capture on an admin route: a pending change comes before the
	// role check.
	t.Run("asks a student with a pending change to change it before saying forbidden", func(t *testing.T) {
		app := newAuthApp(t, pool)
		token := app.loginAs(t, createTestUser(t, pool, app.hasher, auth.RoleStudent, true))

		resp := app.request(http.MethodGet, "/api/test/admin-only", "", token)

		if errorCodeOf(t, resp) != apperr.PasswordChangeRequired {
			t.Errorf("status %d", resp.StatusCode)
		}
	})

	t.Run("still lets a user with a pending password change read /api/auth/me", func(t *testing.T) {
		app := newAuthApp(t, pool)
		token := app.loginAs(t, createTestUser(t, pool, app.hasher, auth.RoleStudent, true))

		resp := app.getMe(token)

		if resp.StatusCode != http.StatusOK || !sessionUserOf(t, resp).MustChangePassword {
			t.Errorf("status %d", resp.StatusCode)
		}
	})
}

func TestChangePassword(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	pool := newPool(t, pg.AppURL())
	change := func(t *testing.T, app *authApp, token, current, next string) answer {
		t.Helper()
		return app.request(http.MethodPost, "/api/auth/change-password",
			jsonText(t, map[string]string{"currentPassword": current, "newPassword": next}), token)
	}

	t.Run("clears must_change_password and issues a working new session", func(t *testing.T) {
		app := newAuthApp(t, pool)
		user := createTestUser(t, pool, app.hasher, auth.RoleStudent, true)
		token := app.loginAs(t, user)

		resp := change(t, app, token, user.Password, "a-brand-new-password")

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status %d", resp.StatusCode)
		}
		newToken := sessionCookieOf(t, resp).Value
		if sessionUserOf(t, resp).MustChangePassword {
			t.Error("mustChangePassword still set")
		}
		if got := app.getMe(newToken).StatusCode; got != http.StatusOK {
			t.Errorf("new session: %d", got)
		}
	})

	t.Run("revokes sessions issued before the change", func(t *testing.T) {
		app := newAuthApp(t, pool)
		user := createTestUser(t, pool, app.hasher, auth.RoleStudent, true)
		oldToken := app.loginAs(t, user)

		change(t, app, oldToken, user.Password, "a-brand-new-password")

		if got := app.getMe(oldToken).StatusCode; got != http.StatusUnauthorized {
			t.Errorf("old session: %d", got)
		}
	})

	t.Run("makes the new password the only one that logs in", func(t *testing.T) {
		app := newAuthApp(t, pool)
		user := createTestUser(t, pool, app.hasher, auth.RoleStudent, false)
		change(t, app, app.loginAs(t, user), user.Password, "a-brand-new-password")

		oldLogin := app.postLogin(t, user.LoginID, user.Password)
		newLogin := app.postLogin(t, user.LoginID, "a-brand-new-password")

		if oldLogin.StatusCode != http.StatusUnauthorized || newLogin.StatusCode != http.StatusOK {
			t.Errorf("old %d, new %d", oldLogin.StatusCode, newLogin.StatusCode)
		}
	})

	t.Run("rejects a wrong current password with invalid_current_password", func(t *testing.T) {
		app := newAuthApp(t, pool)
		user := createTestUser(t, pool, app.hasher, auth.RoleStudent, false)

		resp := change(t, app, app.loginAs(t, user), "not-the-password", "a-brand-new-password")

		if resp.StatusCode != http.StatusBadRequest || errorCodeOf(t, resp) != apperr.InvalidCurrentPassword {
			t.Errorf("status %d", resp.StatusCode)
		}
	})

	t.Run("rejects a new password shorter than the minimum", func(t *testing.T) {
		app := newAuthApp(t, pool)
		user := createTestUser(t, pool, app.hasher, auth.RoleStudent, false)

		resp := change(t, app, app.loginAs(t, user), user.Password, "short")

		if resp.StatusCode != http.StatusBadRequest || errorCodeOf(t, resp) != apperr.ValidationError {
			t.Errorf("status %d", resp.StatusCode)
		}
	})

	t.Run("requires a session", func(t *testing.T) {
		app := newAuthApp(t, pool)

		if resp := change(t, app, "", "whatever-1", "whatever-2"); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("status %d", resp.StatusCode)
		}
	})

	// Go: the per-user limit counts every change that gets past the guard, wrong current
	// passwords included, and a refused body before the guard costs nothing.
	t.Run("rate limits a user's changes", func(t *testing.T) {
		app := newAuthApp(t, pool)
		user := createTestUser(t, pool, app.hasher, auth.RoleStudent, false)
		token := app.loginAs(t, user)
		for range 10 {
			change(t, app, token, "wrong-current", "a-brand-new-password")
		}

		resp := change(t, app, token, user.Password, "a-brand-new-password")

		if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
			t.Errorf("status %d", resp.StatusCode)
		}
	})
}

func TestLogout(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	pool := newPool(t, pg.AppURL())

	t.Run("revokes the session server-side and clears the cookie", func(t *testing.T) {
		app := newAuthApp(t, pool)
		token := app.loginAs(t, createTestUser(t, pool, app.hasher, auth.RoleStudent, false))

		resp := app.request(http.MethodPost, "/api/auth/logout", "", token)

		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("status %d", resp.StatusCode)
		}
		if c := sessionCookieOf(t, resp); c == nil || c.Value != "" || c.Path != "/api" {
			t.Errorf("cookie = %+v", c)
		}
		if got := app.getMe(token).StatusCode; got != http.StatusUnauthorized {
			t.Errorf("after logout: %d", got)
		}
	})

	t.Run("succeeds without a session so a stale cookie can always be cleared", func(t *testing.T) {
		app := newAuthApp(t, pool)

		if resp := app.request(http.MethodPost, "/api/auth/logout", "", ""); resp.StatusCode != http.StatusNoContent {
			t.Errorf("status %d", resp.StatusCode)
		}
	})
}

// Go: a database that fails is a 500 on every auth route, never a 401 that would log the user
// out.
func TestAuthRoutesAnswerADatabaseFailureWith500(t *testing.T) {
	broken := newPool(t, pgtest.UnreachableURL)
	sessions := auth.NewSessions("fictional-secret-of-enough-length-000000", time.Now)
	token, err := sessions.Issue(auth.User{ID: 1, Role: auth.RoleStudent})
	if err != nil {
		t.Fatal(err)
	}
	app := newAppWith(t, Options{DB: broken, JWTSecret: "fictional-secret-of-enough-length-000000"}, nil)
	authed := &authApp{testApp: app}
	login := `{"loginId":"fictional","password":"x"}`
	change := `{"currentPassword":"whatever-1","newPassword":"whatever-2"}`

	for _, rq := range []struct{ method, path, body string }{
		{http.MethodPost, "/api/auth/login", login},
		{http.MethodGet, "/api/auth/me", ""},
		{http.MethodPost, "/api/auth/change-password", change},
		{http.MethodPost, "/api/auth/logout", ""},
	} {
		if got := authed.request(rq.method, rq.path, rq.body, token).StatusCode; got != http.StatusInternalServerError {
			t.Errorf("%s %s: %d", rq.method, rq.path, got)
		}
	}
}

// Ported from create-admin.test.ts and demo-accounts.test.ts: the accounts the commands create
// log in through the route.
func TestAccountsFromTheCommandsLogIn(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	pool := newPool(t, pg.AppURL())
	app := newAuthApp(t, pool)

	result, err := auth.CreateAdmin(t.Context(), pool, app.hasher, "fictional-admin")
	if err != nil || result.Status != auth.AdminCreated {
		t.Fatalf("CreateAdmin = %+v, %v", result, err)
	}

	resp := app.postLogin(t, "fictional-admin", result.InitialPassword)

	if resp.StatusCode != http.StatusOK {
		t.Errorf("status %d", resp.StatusCode)
	}
}

// Rule 10: a login, a password change and a logout write no password, login ID, token or
// cookie to the log, at debug level too.
func TestAuthRoutesLogNoSecrets(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	pool := newPool(t, pg.AppURL())
	app := newAuthApp(t, pool)
	user := createTestUser(t, pool, app.hasher, auth.RoleStudent, true)

	token := app.loginAs(t, user)
	app.postLogin(t, user.LoginID, "fictional-wrong-password")
	resp := app.request(http.MethodPost, "/api/auth/change-password",
		jsonText(t, map[string]string{"currentPassword": user.Password, "newPassword": "fictional-new-password"}), token)
	newToken := sessionCookieOf(t, resp).Value
	app.getMe(token) // a revoked token
	app.getMe("forged." + token)
	app.request(http.MethodPost, "/api/auth/logout", "", newToken)

	logs := app.logs.String()
	if !strings.Contains(logs, "rejected session token") {
		t.Fatalf("the log has no rejected token line:\n%s", logs)
	}
	for _, secret := range []string{user.Password, "fictional-wrong-password", "fictional-new-password",
		user.LoginID, token, newToken, strings.Split(token, ".")[2], "argon2"} {
		if strings.Contains(logs, secret) {
			t.Errorf("the log contains %q:\n%s", secret, logs)
		}
	}
}

func interleavedMedians(rounds int, works ...func()) []time.Duration {
	samples := make([][]time.Duration, len(works))
	for range rounds {
		for i, work := range works {
			started := time.Now()
			work()
			samples[i] = append(samples[i], time.Since(started))
		}
	}
	medians := make([]time.Duration, len(works))
	for i, s := range samples {
		slices.Sort(s)
		medians[i] = s[len(s)/2]
	}
	return medians
}
