package httpapi

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/auth"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/jstime"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seattest"
)

// What the admin round and club tests share: requests as an admin, views of the answers, and the
// fixtures of apps/api/test/admin-rounds.test.ts and admin-clubs.test.ts.

const (
	adminRoundsURL = "/api/admin/rounds"
	adminBatchURL  = "/api/admin/rounds/batch"
	day            = 24 * time.Hour
)

func adminRoundURL(id int) string      { return adminRoundsURL + "/" + strconv.Itoa(id) }
func adminRoundClubsURL(id int) string { return adminRoundURL(id) + "/clubs" }
func adminClubURL(id int) string       { return "/api/admin/clubs/" + strconv.Itoa(id) }

// isoIn is an instant d from now, as an admin's form would send it.
func isoIn(d time.Duration) string { return jstime.Of(time.Now().Add(d)).String() }

// asAdmin sends payload (nil = no body) as JSON as adminID.
func (e *seatEnv) asAdmin(t testing.TB, method, url string, adminID int, payload any) seatAnswer {
	t.Helper()
	return e.asRole(t, method, url, adminID, auth.RoleAdmin, payload)
}

// asRole sends payload (nil = no body) as JSON as userID (0 = no session) with role.
func (e *seatEnv) asRole(t testing.TB, method, url string, userID int, role auth.Role, payload any) seatAnswer {
	t.Helper()
	if payload == nil {
		return e.raw(t, method, url, userID, role, "", "")
	}
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return e.raw(t, method, url, userID, role, string(b), "application/json")
}

type adminRoundView struct {
	ID                  int    `json:"id"`
	Term                string `json:"term"`
	Grade               int    `json:"grade"`
	OpensAt             string `json:"opensAt"`
	ClosesAt            string `json:"closesAt"`
	MaxActive           *int   `json:"maxActive"`
	Status              string `json:"status"`
	ClubCount           int    `json:"clubCount"`
	TotalCapacity       int    `json:"totalCapacity"`
	TotalRegistered     int    `json:"totalRegistered"`
	QueueWaiting        int    `json:"queueWaiting"`
	QueueAdmitted       int    `json:"queueAdmitted"`
	StudentCount        int    `json:"studentCount"`
	StudentsWithoutClub int    `json:"studentsWithoutClub"`
}

type adminAdvisorView struct {
	ID       int     `json:"id"`
	FullName string  `json:"fullName"`
	Phone    *string `json:"phone"`
	Email    *string `json:"email"`
	LineID   *string `json:"lineId"`
}

type adminClubView struct {
	ID            int                `json:"id"`
	RoundID       int                `json:"roundId"`
	ClubCode      string             `json:"clubCode"`
	Name          string             `json:"name"`
	Description   string             `json:"description"`
	Capacity      int                `json:"capacity"`
	Registered    int                `json:"registered"`
	Remaining     int                `json:"remaining"`
	WaitlistCount int                `json:"waitlistCount"`
	Advisors      []adminAdvisorView `json:"advisors"`
}

type adminAnswerView struct {
	Round  *adminRoundView  `json:"round"`
	Rounds []adminRoundView `json:"rounds"`
	Club   *adminClubView   `json:"club"`
	Clubs  []adminClubView  `json:"clubs"`
}

func (a seatAnswer) admin(t testing.TB) adminAnswerView {
	t.Helper()
	var v adminAnswerView
	if err := json.Unmarshal([]byte(a.body), &v); err != nil {
		t.Fatalf("%d %s: %v", a.status, a.body, err)
	}
	return v
}

// roundOf is the answer's round, which must be there.
func roundOf(t testing.TB, a seatAnswer) adminRoundView {
	t.Helper()
	r := a.admin(t).Round
	if r == nil {
		t.Fatalf("no round in %d %s", a.status, a.body)
	}
	return *r
}

// clubOf is the answer's club, which must be there.
func clubOf(t testing.TB, a seatAnswer) adminClubView {
	t.Helper()
	c := a.admin(t).Club
	if c == nil {
		t.Fatalf("no club in %d %s", a.status, a.body)
	}
	return *c
}

// errorCode is the answer's error code, whatever its status.
func (a seatAnswer) errorCode(t testing.TB) string {
	t.Helper()
	var e errorResponse
	if err := json.Unmarshal([]byte(a.body), &e); err != nil {
		t.Fatalf("%d %s: %v", a.status, a.body, err)
	}
	return string(e.Code)
}

// createRound is a round made through the API: a fresh term, grade 1, a window tomorrow and a
// queue of 150, unless overrides say otherwise.
func (e *seatEnv) createRound(t testing.TB, adminID int, overrides map[string]any) adminRoundView {
	t.Helper()
	body := map[string]any{"term": seattest.UniqueTerm(t), "grade": 1, "opensAt": isoIn(day),
		"closesAt": isoIn(2 * day), "maxActive": 150}
	maps.Copy(body, overrides)
	a := e.asAdmin(t, http.MethodPost, adminRoundsURL, adminID, body)
	if a.status != http.StatusCreated {
		t.Fatalf("create round: %d %s", a.status, a.body)
	}
	return roundOf(t, a)
}

func (e *seatEnv) listRoundsOf(t testing.TB, adminID int, term string) []adminRoundView {
	t.Helper()
	a := e.asAdmin(t, http.MethodGet, adminRoundsURL+"?term="+url.QueryEscape(term), adminID, nil)
	if a.status != http.StatusOK {
		t.Fatalf("list rounds: %d %s", a.status, a.body)
	}
	return a.admin(t).Rounds
}

func (e *seatEnv) countRounds(t testing.TB, term string) int {
	t.Helper()
	return seattest.Count(t, e.pool, "SELECT count(*)::int FROM rounds WHERE term = $1", term)
}

func (e *seatEnv) storedMaxActive(t testing.TB, roundID int) *int {
	t.Helper()
	var maxActive *int
	if err := e.pool.QueryRow(t.Context(), "SELECT max_active FROM rounds WHERE id = $1", roundID).
		Scan(&maxActive); err != nil {
		t.Fatal(err)
	}
	return maxActive
}

// auditLines are the app's "admin change" lines of action.
func (e *seatEnv) auditLines(t *testing.T, action string) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, entry := range e.logEntries(t) {
		if entry["audit"] == action {
			lines = append(lines, entry)
		}
	}
	return lines
}

// wantAuditLine: exactly one line of action, holding every field of want.
func (e *seatEnv) wantAuditLine(t *testing.T, action string, want map[string]any) map[string]any {
	t.Helper()
	lines := e.auditLines(t, action)
	if len(lines) != 1 || !hasLogEntry(lines, want) {
		t.Fatalf("%s lines %v, want one with %v", action, lines, want)
	}
	return lines[0]
}

// ticketSpec is a queue ticket written straight to the table: how long ago it was last seen and
// (admitted) let in decides whether the queue counts it as live, so no test waits for the clock.
type ticketSpec struct {
	status             string
	seenSecondsAgo     int
	admittedSecondsAgo int
}

// insertTickets gives each spec its own new student of the grade.
func (e *seatEnv) insertTickets(t testing.TB, roundID, grade int, specs []ticketSpec) {
	t.Helper()
	students := seattest.CreateStudents(t, e.pool, len(specs), seattest.StudentOptions{Grade: grade})
	for i, spec := range specs {
		mustExec(t, e.pool, `INSERT INTO queue_tickets
         (round_id, student_id, status, created_at, last_seen_at, admitted_at)
       VALUES ($1, $2, $3, clock_timestamp(),
               statement_timestamp() - $4::int * interval '1 second',
               CASE WHEN $3 = 'waiting' THEN NULL
                    ELSE statement_timestamp() - $5::int * interval '1 second' END)`,
			roundID, students[i], spec.status, spec.seenSecondsAgo, spec.admittedSecondsAgo)
	}
}

// insertClub is a club of the round with its counter set directly, as the Node fixture writes it.
func (e *seatEnv) insertClub(t testing.TB, roundID, capacity, registered int) int {
	t.Helper()
	return seattest.Count(t, e.pool, `INSERT INTO clubs (round_id, club_code, name, capacity, registered)
     VALUES ($1, $2, 'Fictional Club', $3, $4) RETURNING id`,
		roundID, seattest.UniqueCode(t), capacity, registered)
}
