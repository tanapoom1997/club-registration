// Package seattest is the fixtures and checks of the seat tests (apps/api/test/support/
// registration.ts, queue.ts, lock-waiter.ts and the parts of import-db.ts they use): rounds,
// clubs and students set up with SQL, since the admin endpoints come later in the Go rewrite,
// and the invariant queries every seat test ends with. Only _test.go files import it, and
// test-coverage.sh leaves it out of the count, as it does pgtest. Every value is made up.
package seattest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seat"
)

// StudentName is the full name of every student these fixtures create.
const StudentName = "นักเรียนสมมติ ทดสอบลงทะเบียน"

func randomHex(t testing.TB, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// NewKey is a fresh idempotency key, as the web app makes one per click.
func NewKey(t testing.TB) string {
	t.Helper()
	return randomHex(t, 16)
}

// UniqueTerm is a fresh term. It, UniqueCode and UniqueLoginID are fresh per call, so tests never
// see each other's data.
func UniqueTerm(t testing.TB) string { t.Helper(); return "t-" + randomHex(t, 4) }

// UniqueCode is a fresh club code.
func UniqueCode(t testing.TB) string { t.Helper(); return "C" + strings.ToUpper(randomHex(t, 3)) }

// UniqueLoginID is a fresh student login ID.
func UniqueLoginID(t testing.TB) string { t.Helper(); return "s" + randomHex(t, 5) }

func exec(t testing.TB, q db.Querier, sql string, args ...any) {
	t.Helper()
	if _, err := q.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func queryInt(t testing.TB, q db.Querier, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := q.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// StudentOptions are the optional settings of CreateStudents.
type StudentOptions struct {
	Grade              int // 1 when zero
	MustChangePassword bool
}

// CreateStudents makes count students who can hold a session, in one statement, so a test can
// have hundreds without spending seconds on Argon2: their sessions are signed directly, never
// logged in. Each has a profile in the grade.
func CreateStudents(t testing.TB, q db.Querier, count int, opts StudentOptions) []int {
	t.Helper()
	if opts.Grade == 0 {
		opts.Grade = 1
	}
	loginIDs := make([]string, count)
	for i := range loginIDs {
		loginIDs[i] = UniqueLoginID(t)
	}
	ctx := context.Background()
	rows, err := q.Query(ctx,
		`INSERT INTO users (login_id, full_name, role, password_hash, must_change_password)
     SELECT login_id, $2, 'student', 'not-a-real-hash', $3
     FROM unnest($1::text[]) WITH ORDINALITY AS v(login_id, ord)
     ORDER BY ord
     RETURNING id`, loginIDs, StudentName, opts.MustChangePassword)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		t.Fatal(err)
	}
	exec(t, q, `INSERT INTO student_profiles (user_id, grade, classroom, seat_no)
     SELECT id, $2, '1', ord FROM unnest($1::int[]) WITH ORDINALITY AS v(id, ord)`, ids, opts.Grade)
	return ids
}

// CreateStudent is one student of the grade.
func CreateStudent(t testing.TB, q db.Querier, grade int) int {
	t.Helper()
	return CreateStudents(t, q, 1, StudentOptions{Grade: grade})[0]
}

// CreateUser is an account of role with no student profile (a student account made some other
// way than the import, or an admin).
func CreateUser(t testing.TB, q db.Querier, role string) int {
	t.Helper()
	return queryInt(t, q,
		`INSERT INTO users (login_id, full_name, role, password_hash, must_change_password)
     VALUES ($1, 'Fictional User', $2, 'not-a-real-hash', false) RETURNING id`,
		role+"-"+randomHex(t, 5), role)
}

// CreateRoundAt is a round of grade with its window edges relative to the DB clock, which is the
// clock registration decides by.
func CreateRoundAt(t testing.TB, q db.Querier, grade, opensInSeconds, closesInSeconds int) int {
	t.Helper()
	return queryInt(t, q,
		`INSERT INTO rounds (term, grade, opens_at, closes_at)
     VALUES ($1, $2, now() + $3::int * interval '1 second', now() + $4::int * interval '1 second')
     RETURNING id`, UniqueTerm(t), grade, opensInSeconds, closesInSeconds)
}

const hour = 3_600

// CreateOpenRound is open for an hour either side of now.
func CreateOpenRound(t testing.TB, q db.Querier, grade int) int {
	t.Helper()
	return CreateRoundAt(t, q, grade, -hour, hour)
}

// CreateUpcomingRound opens in an hour.
func CreateUpcomingRound(t testing.TB, q db.Querier, grade int) int {
	t.Helper()
	return CreateRoundAt(t, q, grade, hour, 2*hour)
}

// CreateClosedRound closed closedSecondsAgo.
func CreateClosedRound(t testing.TB, q db.Querier, grade, closedSecondsAgo int) int {
	t.Helper()
	return CreateRoundAt(t, q, grade, -closedSecondsAgo-hour, -closedSecondsAgo)
}

// MoveWindow closes (or re-opens) a round after the fact, relative to the DB clock.
func MoveWindow(t testing.TB, q db.Querier, roundID, opensInSeconds, closesInSeconds int) {
	t.Helper()
	exec(t, q, `UPDATE rounds
     SET opens_at = now() + $2::int * interval '1 second',
         closes_at = now() + $3::int * interval '1 second'
     WHERE id = $1`, roundID, opensInSeconds, closesInSeconds)
}

// ClubOptions are the optional settings of CreateClub.
type ClubOptions struct {
	Name        string // "ชุมนุมสมมติ" when empty
	Capacity    *int   // 30 when nil
	Description string
}

// Capacity is a club's capacity for ClubOptions.
func Capacity(n int) *int { return &n }

// CreateClub is a club of the round.
func CreateClub(t testing.TB, q db.Querier, roundID int, code string, opts ClubOptions) int {
	t.Helper()
	if opts.Name == "" {
		opts.Name = "ชุมนุมสมมติ"
	}
	capacity := 30
	if opts.Capacity != nil {
		capacity = *opts.Capacity
	}
	return queryInt(t, q,
		`INSERT INTO clubs (round_id, club_code, name, capacity, description)
     VALUES ($1, $2, $3, $4, $5) RETURNING id`, roundID, code, opts.Name, capacity, opts.Description)
}

// RegisterDirectly seats a student with SQL alone, keeping clubs.registered equal to the
// registrations but writing no event: for the read tests, which run no invariant check.
func RegisterDirectly(t testing.TB, q db.Querier, roundID, studentID, clubID int) {
	t.Helper()
	exec(t, q, "INSERT INTO registrations (round_id, student_id, club_id) VALUES ($1, $2, $3)",
		roundID, studentID, clubID)
	exec(t, q, "UPDATE clubs SET registered = registered + 1 WHERE id = $1", clubID)
}

// Ungated lets everyone through: for fixtures that call the seat services directly to set the
// stage, not to test the queue (the student routes always pass the real gate).
func Ungated(context.Context, db.Querier, int) error { return nil }

// SeatStudent seats a student through the real service, so the event log stays consistent with
// the seats and the invariant check holds for seeded data too.
func SeatStudent(t testing.TB, pool *db.Pool, studentID, clubID int) {
	t.Helper()
	err := db.WithTx(context.Background(), pool, func(tx pgx.Tx) error {
		_, err := seat.Register(context.Background(), tx, seat.Request{StudentID: studentID,
			ClubID: clubID, IdempotencyKey: NewKey(t)}, Ungated)
		return err
	})
	if err != nil {
		t.Fatalf("seat student %d in club %d: %v", studentID, clubID, err)
	}
}

// AddWaitingDirectly writes a waitlist entry with its waitlist_join event straight to the tables,
// because the API only lets a student join a club that is full: this builds the state no request
// leaves behind, a free seat with a queue in a round that has not closed. That state breaks the
// free-seat invariant on purpose, so a test that uses it ends by having the student leave
// through the API, or promotes them, which brings the log and the tables back in step.
func AddWaitingDirectly(t testing.TB, pool *db.Pool, roundID, clubID, studentID int) {
	t.Helper()
	err := db.WithTx(context.Background(), pool, func(tx pgx.Tx) error {
		ctx := context.Background()
		if _, err := tx.Exec(ctx,
			`INSERT INTO waitlist_entries (round_id, student_id, club_id, created_at)
       VALUES ($1, $2, $3, clock_timestamp())`, roundID, studentID, clubID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`INSERT INTO registration_events
         (round_id, student_id, club_id, event_type, actor_id, idempotency_key)
       VALUES ($1, $2, $3, 'waitlist_join', $2, $4)`, roundID, studentID, clubID, NewKey(t))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// Seats is a club's counter, capacity and real registration rows.
type Seats struct {
	Registered, Capacity, Rows int
}

// StoredSeats reads a club's Seats.
func StoredSeats(t testing.TB, q db.Querier, clubID int) Seats {
	t.Helper()
	var s Seats
	err := q.QueryRow(context.Background(),
		`SELECT c.registered, c.capacity,
            (SELECT count(*)::int FROM registrations r WHERE r.club_id = c.id) AS rows
     FROM clubs c WHERE c.id = $1`, clubID).Scan(&s.Registered, &s.Capacity, &s.Rows)
	if err != nil {
		t.Fatalf("club %d: %v", clubID, err)
	}
	return s
}

// Event is a registration_events row as the tests compare it.
type Event struct {
	EventType  string
	RoundID    int
	StudentID  int
	ClubID     *int
	FromClubID *int
	ActorID    int
	Key        *string
}

func collectEvents(t testing.TB, q db.Querier, where string, arg any) []Event {
	t.Helper()
	rows, err := q.Query(context.Background(),
		`SELECT event_type, round_id, student_id, club_id, from_club_id, actor_id, idempotency_key
     FROM registration_events WHERE `+where+` ORDER BY id`, arg)
	if err != nil {
		t.Fatal(err)
	}
	events, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Event, error) {
		var e Event
		err := row.Scan(&e.EventType, &e.RoundID, &e.StudentID, &e.ClubID, &e.FromClubID,
			&e.ActorID, &e.Key)
		return e, err
	})
	if err != nil {
		t.Fatal(err)
	}
	return events
}

// EventsOf is the student's events, oldest first.
func EventsOf(t testing.TB, q db.Querier, studentID int) []Event {
	t.Helper()
	return collectEvents(t, q, "student_id = $1", studentID)
}

// EventsOfType is every event of the type, oldest first.
func EventsOfType(t testing.TB, q db.Querier, eventType string) []Event {
	t.Helper()
	return collectEvents(t, q, "event_type = $1", eventType)
}

// Types is the event types of events, in order.
func Types(events []Event) []string {
	types := make([]string, len(events))
	for i, e := range events {
		types[i] = e.EventType
	}
	return types
}

// IntColumn reads one int column of every row.
func IntColumn(t testing.TB, q db.Querier, sql string, args ...any) []int {
	t.Helper()
	rows, err := q.Query(context.Background(), sql, args...)
	if err != nil {
		t.Fatal(err)
	}
	values, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		t.Fatal(err)
	}
	return values
}

// HeldClubs is the clubs the student holds a seat in, in any round.
func HeldClubs(t testing.TB, q db.Querier, studentID int) []int {
	t.Helper()
	return IntColumn(t, q, "SELECT club_id FROM registrations WHERE student_id = $1", studentID)
}

// QueueOf is the club's waitlist, front first.
func QueueOf(t testing.TB, q db.Querier, clubID int) []int {
	t.Helper()
	return IntColumn(t, q,
		"SELECT student_id FROM waitlist_entries WHERE club_id = $1 ORDER BY created_at, id", clubID)
}

// Count is a count(*)::int query.
func Count(t testing.TB, q db.Querier, sql string, args ...any) int {
	t.Helper()
	return queryInt(t, q, sql, args...)
}

const (
	pollInterval = 25 * time.Millisecond
	maxPolls     = 200
)

// WaitForAdvisoryLockWaiter waits until some backend is blocked on an advisory lock, i.e. on a
// round lock.
func WaitForAdvisoryLockWaiter(t testing.TB, q db.Querier) {
	t.Helper()
	for range maxPolls {
		if queryInt(t, q, `SELECT count(*)::int FROM pg_stat_activity
       WHERE wait_event_type = 'Lock' AND wait_event = 'advisory'`) > 0 {
			return
		}
		time.Sleep(pollInterval)
	}
	t.Fatal("nothing ever waited for the round advisory lock")
}

// LockWaiter is a backend blocked on a lock.
type LockWaiter struct {
	PID       int
	WaitEvent string
	Query     string
}

// WaitForLockWaiter polls pg_stat_activity until a backend matching matches is blocked on a
// lock, and returns it. pg_stat_activity takes query from a snapshot of each backend's status but
// reads wait_event live from the process, so a single row can pair the statement a backend just
// finished with the lock its next statement already waits on. A backend blocked on a lock stays
// where it is, so a waiter is returned only once two polls in a row read the same wait and
// statement for its pid.
func WaitForLockWaiter(t testing.TB, q db.Querier, matches func(LockWaiter) bool) LockWaiter {
	t.Helper()
	previous := map[int]LockWaiter{}
	for range maxPolls {
		rows, err := q.Query(context.Background(),
			`SELECT pid, wait_event, query FROM pg_stat_activity
       WHERE wait_event_type = 'Lock' AND datname = current_database()`)
		if err != nil {
			t.Fatal(err)
		}
		current, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (LockWaiter, error) {
			var w LockWaiter
			err := row.Scan(&w.PID, &w.WaitEvent, &w.Query)
			return w, err
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range current {
			if before, ok := previous[w.PID]; ok && matches(w) && before == w {
				return w
			}
		}
		previous = map[int]LockWaiter{}
		for _, w := range current {
			previous[w.PID] = w
		}
		time.Sleep(pollInterval)
	}
	t.Fatal("no backend ever waited for the expected lock")
	return LockWaiter{}
}

// violations runs each named query and names those that return rows, with up to five of them, so
// a failure explains itself.
func violations(t testing.TB, q db.Querier, checks []check) []string {
	t.Helper()
	var broken []string
	for _, c := range checks {
		var rows *string
		err := q.QueryRow(context.Background(),
			`SELECT json_agg(v)::text FROM (SELECT * FROM (`+c.sql+`) w LIMIT 5) v`, c.args...).Scan(&rows)
		if err != nil {
			t.Fatalf("invariant %q: %v", c.name, err)
		}
		if rows != nil {
			broken = append(broken, fmt.Sprintf("%s: %s", c.name, *rows))
		}
	}
	slices.Sort(broken)
	return broken
}

type check struct {
	name string
	sql  string
	args []any
}
