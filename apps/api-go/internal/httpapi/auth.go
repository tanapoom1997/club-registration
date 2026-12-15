package httpapi

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/auth"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/ratelimit"
)

// The rate limits of apps/api/src/routes/auth.ts.
const (
	// Keyed by IP + login ID, not login ID alone, so someone elsewhere cannot lock a student out
	// by spamming that student's ID.
	loginAttemptsPerAccount = 10
	loginAccountWindow      = 15 * time.Minute
	// Generous because a whole school can sit behind one NAT address when a round opens; this
	// only caps how much Argon2 work a single source can force. Revisit after the load test.
	loginAttemptsPerIP     = 600
	loginIPWindow          = time.Minute
	passwordChangesPerUser = 10
	passwordChangeWindow   = 15 * time.Minute
)

// api is what the routes share: the database, the hasher, sessions, the queue settings and the
// rate limiters. One is built per handler, as the Node api builds its limiters per app.
type api struct {
	db         *db.Pool
	hasher     *auth.Hasher
	sessions   *auth.Sessions
	trustProxy bool
	queue      config.Queue
	// now is the app clock: a round's status in an admin answer is derived from it, as the Node
	// api derives it from new Date().
	now func() time.Time

	loginByIP       *ratelimit.Limiter
	loginByAccount  *ratelimit.Limiter
	passwordChanges *ratelimit.Limiter
	studentWrites   *ratelimit.Limiter
	queuePolls      *ratelimit.Limiter
	queueWrites     *ratelimit.Limiter
}

func newAPI(opts Options) *api {
	queuePolls, queueWrites := queueLimiters(opts.Now)
	return &api{
		db:              opts.DB,
		hasher:          opts.Hasher,
		sessions:        auth.NewSessions(opts.JWTSecret, opts.Now),
		trustProxy:      opts.TrustProxy,
		queue:           opts.Queue,
		now:             opts.Now,
		loginByIP:       ratelimit.New(loginAttemptsPerIP, loginIPWindow, opts.Now),
		loginByAccount:  ratelimit.New(loginAttemptsPerAccount, loginAccountWindow, opts.Now),
		passwordChanges: ratelimit.New(passwordChangesPerUser, passwordChangeWindow, opts.Now),
		studentWrites:   ratelimit.New(writesPerStudent, studentWriteWindow, opts.Now),
		queuePolls:      queuePolls,
		queueWrites:     queueWrites,
	}
}

// guardOptions is createAuthGuard's options.
type guardOptions struct {
	// roles, when set, are the only roles let through.
	roles []auth.Role
	// Only the endpoints a user needs to get past the forced password change set this.
	allowPendingPasswordChange bool
}

// guard returns the signed-in user or the error that refuses the request: unauthorized, then
// password_change_required, then forbidden, in that order. Each route calls it where its Node
// route ran the guard: before decoding the body for a preValidation guard (admin and student
// routes), after it for a preHandler one (the auth routes).
func (a *api) guard(r *http.Request, opts guardOptions) (auth.User, error) {
	u, ok, err := a.readSession(r)
	switch {
	case err != nil:
		return auth.User{}, err
	case !ok:
		return auth.User{}, apperr.New(apperr.Unauthorized)
	case u.MustChangePassword && !opts.allowPendingPasswordChange:
		return auth.User{}, apperr.New(apperr.PasswordChangeRequired)
	case opts.roles != nil && !slices.Contains(opts.roles, u.Role):
		return auth.User{}, apperr.New(apperr.Forbidden)
	}
	return u, nil
}

// readSession is the user of the request's session cookie, if it still holds.
func (a *api) readSession(r *http.Request) (auth.User, bool, error) {
	// Node joins repeated Cookie headers with "; ".
	token, ok := auth.SessionToken(strings.Join(r.Header.Values("Cookie"), "; "))
	if !ok {
		return auth.User{}, false, nil
	}
	return a.sessions.Read(r.Context(), a.db, token)
}

func (a *api) issueSession(w http.ResponseWriter, u auth.User) error {
	token, err := a.sessions.Issue(u)
	if err != nil {
		return err
	}
	w.Header().Add("Set-Cookie", auth.SessionCookieHeader(token))
	return nil
}

// enforce refuses a request its limiter counted over the limit, telling the client when to try
// again. Only Retry-After is sent: the Node routes check their limiters by hand, which leaves out
// the plugin's X-RateLimit-* headers.
func enforce(w http.ResponseWriter, result ratelimit.Result) error {
	if !result.Exceeded {
		return nil
	}
	w.Header().Set("Retry-After", strconv.Itoa(result.RetryAfter))
	return apperr.New(apperr.RateLimited)
}

type sessionResponse struct {
	User auth.SessionUser `json:"user"`
}

// loginRequest is loginRequestSchema, a plain object: other keys are dropped.
type loginRequest struct {
	LoginID  string `json:"loginId"`
	Password string `json:"password"`
}

func (*loginRequest) JSONFields() []string { return []string{"loginId", "password"} }

var errInvalidField = errors.New("field outside its schema")

// Validate normalizes the login ID as the schema's transform does.
func (r *loginRequest) Validate() error {
	id, err := auth.NormalizeLoginID(r.LoginID)
	if err != nil {
		return err
	}
	r.LoginID = id
	if n := auth.CodePoints(r.Password); n < 1 || n > auth.PasswordMaxLength {
		return errInvalidField
	}
	return nil
}

// changePasswordRequest is changePasswordRequestSchema, a plain object.
type changePasswordRequest struct {
	CurrentPassword string `json:"currentPassword"`
	NewPassword     string `json:"newPassword"`
}

func (*changePasswordRequest) JSONFields() []string {
	return []string{"currentPassword", "newPassword"}
}

// Validate: no account can have a password longer than the maximum, so one that long cannot be
// the current one; the new one must differ from it.
func (r *changePasswordRequest) Validate() error {
	current, next := auth.CodePoints(r.CurrentPassword), auth.CodePoints(r.NewPassword)
	if current < 1 || current > auth.PasswordMaxLength ||
		next < auth.PasswordMinLength || next > auth.PasswordMaxLength ||
		r.CurrentPassword == r.NewPassword {
		return errInvalidField
	}
	return nil
}

func (a *api) authRoutes(rt *router) {
	rt.handle(http.MethodPost, "/api/auth/login", a.login)
	rt.handle(http.MethodGet, "/api/auth/me", a.me)
	rt.handle(http.MethodPost, "/api/auth/change-password", a.changePassword)
	rt.handle(http.MethodPost, "/api/auth/logout", a.logout)
}

// login: validate, then both limiters (the address first; a request it refuses is not counted
// against the account), then the credentials.
func (a *api) login(w http.ResponseWriter, r *http.Request, body Body) error {
	var req loginRequest
	if err := decode(body, &req, Strip); err != nil {
		return err
	}
	ip := clientIP(r, a.trustProxy)
	if err := enforce(w, a.loginByIP.Incr(ratelimit.NormalizeIP(ip))); err != nil {
		return err
	}
	if err := enforce(w, a.loginByAccount.Incr(ip+"|"+req.LoginID)); err != nil {
		return err
	}
	u, err := auth.Login(r.Context(), a.db, a.hasher, req.LoginID, req.Password)
	if err != nil {
		return err
	}
	if err := a.issueSession(w, u); err != nil {
		return err
	}
	return respond(w, http.StatusOK, sessionResponse{User: u.Session()})
}

func (a *api) me(w http.ResponseWriter, r *http.Request, _ Body) error {
	u, err := a.guard(r, guardOptions{allowPendingPasswordChange: true})
	if err != nil {
		return err
	}
	return respond(w, http.StatusOK, sessionResponse{User: u.Session()})
}

// changePassword: validate, then the guard (a preHandler in Node, so a bad body is a 400 even
// without a session), then the per-user limit, then the change.
func (a *api) changePassword(w http.ResponseWriter, r *http.Request, body Body) error {
	var req changePasswordRequest
	if err := decode(body, &req, Strip); err != nil {
		return err
	}
	u, err := a.guard(r, guardOptions{allowPendingPasswordChange: true})
	if err != nil {
		return err
	}
	if err := enforce(w, a.passwordChanges.Incr(strconv.Itoa(u.ID))); err != nil {
		return err
	}
	updated, err := auth.ChangePassword(r.Context(), a.db, a.hasher, u, req.CurrentPassword,
		req.NewPassword)
	if err != nil {
		return err
	}
	// The change bumped session_version, so the old cookie is dead; hand out a fresh one.
	if err := a.issueSession(w, updated); err != nil {
		return err
	}
	return respond(w, http.StatusOK, sessionResponse{User: updated.Session()})
}

// logout is unguarded so an expired or revoked session can still clear its cookie.
func (a *api) logout(w http.ResponseWriter, r *http.Request, _ Body) error {
	u, ok, err := a.readSession(r)
	if err != nil {
		return err
	}
	if ok {
		if err := auth.Logout(r.Context(), a.db, u); err != nil {
			return err
		}
	}
	w.Header().Add("Set-Cookie", auth.ClearSessionCookieHeader())
	w.WriteHeader(http.StatusNoContent)
	return nil
}
