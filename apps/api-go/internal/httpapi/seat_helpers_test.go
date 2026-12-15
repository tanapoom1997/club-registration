package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/auth"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seat"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seattest"
)

// The setting of the seat tests, as their Node files set it up: one Postgres per file (here per
// top-level test), connected as club_app; before each case every round (and with them clubs,
// seats, events, waitlists and tickets) is truncated and the app built afresh, so its rate
// limiter and log start empty; after each case the registration invariants must hold.

const (
	roundURL        = "/api/student/round"
	clubsURL        = "/api/student/clubs"
	registrationURL = "/api/student/registration"
	cancelURL       = "/api/student/registration/cancel"
	waitlistURL     = "/api/student/waitlist"
	leaveURL        = "/api/student/waitlist/leave"
	// unknownID is a club id no test creates.
	unknownID = 2_000_000_000
)

type seatEnv struct {
	pg     *pgtest.Postgres
	pool   *db.Pool
	secret string
	queue  config.Queue
	app    *testApp
	// queueChecks: the case also ends with the queue invariants (queue-gate, the queue's own).
	queueChecks bool
	// lowered: rounds whose max_active the case lowers under the admitted count on purpose, left
	// out of the queue invariants' max_active check (reset before each case).
	lowered []int
	// noInvariants: the file sets counters directly, as its Node file does (admin-rounds,
	// admin-clubs), and so, like that file, checks no invariant after a case.
	noInvariants bool
}

func newSeatEnv(t *testing.T) *seatEnv {
	t.Helper()
	return newSeatEnvWith(t, config.DefaultPool, config.DefaultQueue)
}

func newSeatEnvWith(t *testing.T, poolSettings config.Pool, queue config.Queue) *seatEnv {
	t.Helper()
	pg := pgtest.StartMigrated(t)
	pool, err := db.NewPool(t.Context(), pg.AppURL(), poolSettings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	secret := pgtest.RandomHex(t, 32)
	return &seatEnv{pg: pg, pool: pool, secret: secret, queue: queue}
}

// run is one case: a clean slate before, the invariants after.
func (e *seatEnv) run(t *testing.T, name string, fn func(t *testing.T)) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		e.pg.TruncateAsOwner(t, "rounds")
		e.lowered = nil
		e.app = newAppWith(t, Options{DB: e.pool, JWTSecret: e.secret, Queue: e.queue}, nil)
		fn(t)
		if t.Failed() || e.noInvariants {
			return
		}
		if v := seattest.InvariantViolations(t, e.pool); len(v) > 0 {
			t.Errorf("registration invariants broken:\n%s", strings.Join(v, "\n"))
		}
		if e.queueChecks {
			if v := seattest.QueueInvariantViolations(t, e.pool, e.lowered); len(v) > 0 {
				t.Errorf("queue invariants broken:\n%s", strings.Join(v, "\n"))
			}
		}
	})
}

// token is a session as the login route would issue it (session_version 0 = never revoked). The
// guard still checks it against the users row on every request.
func (e *seatEnv) token(t testing.TB, userID int, role auth.Role) string {
	t.Helper()
	token, err := auth.NewSessions(e.secret, time.Now).Issue(auth.User{ID: userID, Role: role})
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// seatAnswer is a response as the tests read it.
type seatAnswer struct {
	status int
	body   string
	header http.Header
}

// code is "ok" for a 200, else the error code; an answer that is neither says so in the code, so
// a comparison fails without stopping the goroutine that read it (workers of the races call it).
func (a seatAnswer) code(t testing.TB) string {
	t.Helper()
	if a.status == http.StatusOK {
		return "ok"
	}
	var e errorResponse
	if err := json.Unmarshal([]byte(a.body), &e); err != nil || e.Code == "" {
		return fmt.Sprintf("unexpected answer %d %s", a.status, a.body)
	}
	return string(e.Code)
}

// raw sends a request as userID (0 = no session) with role, the body as it is and its content
// type (none when empty).
func (e *seatEnv) raw(t testing.TB, method, url string, userID int, role auth.Role, body, contentType string) seatAnswer {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	if userID != 0 {
		r.Header.Set("Cookie", auth.SessionCookie+"="+e.token(t, userID, role))
	}
	rec := httptest.NewRecorder()
	e.app.handler.ServeHTTP(rec, r)
	return seatAnswer{status: rec.Code, body: rec.Body.String(), header: rec.Header()}
}

// send sends payload (nil = no body) as JSON as the student, with no queue turn taken.
func (e *seatEnv) send(t testing.TB, method, url string, studentID int, payload any) seatAnswer {
	t.Helper()
	if payload == nil {
		return e.raw(t, method, url, studentID, auth.RoleStudent, "", "")
	}
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return e.raw(t, method, url, studentID, auth.RoleStudent, string(b), "application/json")
}

// sendInTurn takes the student's queue turn first for a gated path, as the web page would have.
func (e *seatEnv) sendInTurn(t testing.TB, method, url string, studentID int, payload any) seatAnswer {
	t.Helper()
	seattest.TakeTurnFor(t, e.pool, studentID, url, e.queue)
	return e.send(t, method, url, studentID, payload)
}

func clubBody(clubID int, key string) map[string]any {
	return map[string]any{"clubId": clubID, "idempotencyKey": key}
}

func keyBody(key string) map[string]any { return map[string]any{"idempotencyKey": key} }

// The writes through the gate, each with a turn taken and a fresh key unless one is given.
func (e *seatEnv) register(t testing.TB, studentID, clubID int, key ...string) seatAnswer {
	t.Helper()
	return e.sendInTurn(t, http.MethodPost, registrationURL, studentID, clubBody(clubID, keyOr(t, key)))
}

func (e *seatEnv) change(t testing.TB, studentID, clubID int, key ...string) seatAnswer {
	t.Helper()
	return e.sendInTurn(t, http.MethodPut, registrationURL, studentID, clubBody(clubID, keyOr(t, key)))
}

func (e *seatEnv) cancel(t testing.TB, studentID int, key ...string) seatAnswer {
	t.Helper()
	return e.sendInTurn(t, http.MethodPost, cancelURL, studentID, keyBody(keyOr(t, key)))
}

func (e *seatEnv) join(t testing.TB, studentID, clubID int, key ...string) seatAnswer {
	t.Helper()
	return e.sendInTurn(t, http.MethodPost, waitlistURL, studentID, clubBody(clubID, keyOr(t, key)))
}

func (e *seatEnv) leave(t testing.TB, studentID int, key ...string) seatAnswer {
	t.Helper()
	return e.sendInTurn(t, http.MethodPost, leaveURL, studentID, keyBody(keyOr(t, key)))
}

func keyOr(t testing.TB, key []string) string {
	t.Helper()
	if len(key) > 0 {
		return key[0]
	}
	return seattest.NewKey(t)
}

// Views of the answers, for the cases that look inside them.
type clubRefView struct {
	ID       int    `json:"id"`
	ClubCode string `json:"clubCode"`
	Name     string `json:"name"`
}

type registrationView struct {
	Club                 clubRefView `json:"club"`
	RegisteredAt         string      `json:"registeredAt"`
	PromotedFromWaitlist bool        `json:"promotedFromWaitlist"`
}

type waitlistView struct {
	Club     clubRefView `json:"club"`
	Position int         `json:"position"`
	JoinedAt string      `json:"joinedAt"`
}

type roundView struct {
	ID       int    `json:"id"`
	Term     string `json:"term"`
	Grade    int    `json:"grade"`
	OpensAt  string `json:"opensAt"`
	ClosesAt string `json:"closesAt"`
	Status   string `json:"status"`
	HasQueue bool   `json:"hasQueue"`
}

type clubView struct {
	ID            int      `json:"id"`
	ClubCode      string   `json:"clubCode"`
	Name          string   `json:"name"`
	Description   string   `json:"description"`
	Capacity      int      `json:"capacity"`
	Registered    int      `json:"registered"`
	Remaining     int      `json:"remaining"`
	AdvisorNames  []string `json:"advisorNames"`
	WaitlistCount int      `json:"waitlistCount"`
}

type studentView struct {
	Round        *roundView        `json:"round"`
	Registration *registrationView `json:"registration"`
	Waitlist     *waitlistView     `json:"waitlist"`
	AdminChange  json.RawMessage   `json:"adminChange"`
	Clubs        []clubView        `json:"clubs"`
}

func (a seatAnswer) view(t testing.TB) studentView {
	t.Helper()
	var v studentView
	if err := json.Unmarshal([]byte(a.body), &v); err != nil {
		t.Fatalf("%d %s: %v", a.status, a.body, err)
	}
	return v
}

func (e *seatEnv) readRound(t testing.TB, studentID int) studentView {
	t.Helper()
	return e.sendInTurn(t, http.MethodGet, roundURL, studentID, nil).view(t)
}

func (e *seatEnv) readClubs(t testing.TB, studentID int) studentView {
	t.Helper()
	return e.sendInTurn(t, http.MethodGet, clubsURL, studentID, nil).view(t)
}

// logEntries is the app's log lines, decoded.
func (e *seatEnv) logEntries(t *testing.T) []map[string]any {
	t.Helper()
	return e.app.logs.entries(t)
}

// hasLogEntry: some line has every field of want (numbers as JSON gives them, float64).
func hasLogEntry(entries []map[string]any, want map[string]any) bool {
	for _, entry := range entries {
		match := true
		for k, v := range want {
			got, ok := entry[k]
			if !ok || !jsonEqual(got, v) {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func jsonEqual(a, b any) bool {
	ja, errA := json.Marshal(a)
	jb, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(ja) == string(jb)
}

// registrationOf is the seatAnswer's registration, which must be there.
func registrationOf(t testing.TB, a seatAnswer) registrationView {
	t.Helper()
	reg := a.view(t).Registration
	if reg == nil {
		t.Fatalf("no registration in %d %s", a.status, a.body)
	}
	return *reg
}

// waitlistOf is the seatAnswer's waitlist entry, or nil.
func waitlistOf(t testing.TB, a seatAnswer) *waitlistView {
	t.Helper()
	return a.view(t).Waitlist
}

func seatRegister(t testing.TB, q db.Querier, studentID, clubID int) (seat.RegistrationResult, error) {
	t.Helper()
	return seat.Register(t.Context(), q, seat.Request{StudentID: studentID, ClubID: clubID,
		IdempotencyKey: seattest.NewKey(t)}, seattest.Ungated)
}

func seatChange(t testing.TB, q db.Querier, studentID, clubID int) (seat.RegistrationResult, error) {
	t.Helper()
	return seat.Change(t.Context(), q, seat.Request{StudentID: studentID, ClubID: clubID,
		IdempotencyKey: seattest.NewKey(t)}, seattest.Ungated)
}

func seatCancel(t testing.TB, q db.Querier, studentID int) (seat.RegistrationResult, error) {
	t.Helper()
	return seat.Cancel(t.Context(), q, studentID, seattest.NewKey(t))
}

func stringColumn(t testing.TB, q db.Querier, sql string, args ...any) []string {
	t.Helper()
	rows, err := q.Query(t.Context(), sql, args...)
	if err != nil {
		t.Fatal(err)
	}
	values, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return values
}

func mustExec(t testing.TB, q db.Querier, sql string, args ...any) {
	t.Helper()
	if _, err := q.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}
