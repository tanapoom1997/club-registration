package seattest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/queue"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/roundlock"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seat"
)

// Queue tickets for the seat tests (apps/api/test/support/queue.ts). The queue's own endpoints
// come in G4, so where the Node tests join, release or expire through the queue service these
// write the same rows with SQL: an admission writes status admitted with admitted_at and
// last_seen_at by the DB clock, done and expiry only move status.

// SetMaxActive sets the round's max_active; nil = the round has no queue (Q4).
func SetMaxActive(t testing.TB, q db.Querier, roundID int, maxActive *int) {
	t.Helper()
	exec(t, q, "UPDATE rounds SET max_active = $2 WHERE id = $1", roundID, maxActive)
}

// AdmitDirectly writes admitted tickets for the students straight to the table, with room made
// in max_active first so the queue's invariants hold. In a round without a queue the setting is
// left NULL (GREATEST would skip the NULL and turn the queue on).
func AdmitDirectly(t testing.TB, q db.Querier, roundID int, studentIDs []int) {
	t.Helper()
	exec(t, q, `UPDATE rounds SET max_active = GREATEST(max_active, $2::int + (
       SELECT count(*)::int FROM queue_tickets WHERE round_id = $1 AND status = 'admitted'
     ))
     WHERE id = $1 AND max_active IS NOT NULL`, roundID, len(studentIDs))
	exec(t, q, `INSERT INTO queue_tickets (round_id, student_id, status, created_at, last_seen_at, admitted_at)
     SELECT $1, id, 'admitted', clock_timestamp(), statement_timestamp(), statement_timestamp()
     FROM unnest($2::int[]) WITH ORDINALITY AS v(id, ord)
     ORDER BY ord`, roundID, studentIDs)
}

// AddWaitingTicket writes a waiting ticket for the student, as a join behind a full max_active
// leaves one.
func AddWaitingTicket(t testing.TB, q db.Querier, roundID, studentID int) {
	t.Helper()
	exec(t, q, `INSERT INTO queue_tickets (round_id, student_id, status, created_at, last_seen_at)
     VALUES ($1, $2, 'waiting', clock_timestamp(), statement_timestamp())`, roundID, studentID)
}

// ReleaseTicket ends the student's live tickets as done, which is what the queue's done writes.
func ReleaseTicket(t testing.TB, q db.Querier, studentID int) {
	t.Helper()
	exec(t, q, `UPDATE queue_tickets SET status = 'done'
     WHERE student_id = $1 AND status IN ('waiting', 'admitted')`, studentID)
}

// ExpireTicket marks the student's live tickets expired, as a later queue write's expiry does to
// a ticket past its time.
func ExpireTicket(t testing.TB, q db.Querier, studentID int) {
	t.Helper()
	exec(t, q, `UPDATE queue_tickets SET status = 'expired'
     WHERE student_id = $1 AND status IN ('waiting', 'admitted')`, studentID)
}

// RewindTickets moves the live tickets of these students back in time, as if their last
// heartbeat or their admission happened that many seconds earlier: the queue decides by the DB
// clock, so tests rewind the rows instead of waiting a minute. As the owner (ownerURL), with
// triggers off for this session only, because the forward-only trigger (rightly) refuses any
// change of an admission time.
func RewindTickets(t testing.TB, ownerURL string, studentIDs []int, lastSeenSeconds, admittedSeconds int) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, ownerURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(ctx) }()
	exec(t, conn, "SET session_replication_role = replica")
	exec(t, conn, `UPDATE queue_tickets
     SET last_seen_at = last_seen_at - $2::int * interval '1 second',
         admitted_at = admitted_at - $3::int * interval '1 second'
     WHERE student_id = ANY ($1::int[]) AND status IN ('waiting', 'admitted')`,
		studentIDs, lastSeenSeconds, admittedSeconds)
}

// TakeTurn lets the student into their turn in the round they are shown, as the web page does
// before it offers the clubs: an admitted ticket, unless the student already has a live one. A
// round that is not open, or has no queue (max_active NULL), or a student without a profile,
// gets nothing, and the request under test then answers for itself, as it would on the page.
// A ticket left live but past its time is marked expired first, as the queue's own expiry would.
func TakeTurn(t testing.TB, pool *db.Pool, studentID int, settings config.Queue) {
	t.Helper()
	ctx := context.Background()
	var grade int
	if err := pool.QueryRow(ctx, "SELECT grade FROM student_profiles WHERE user_id = $1",
		studentID).Scan(&grade); err != nil {
		return // no profile: student_profile_missing answers
	}
	now, err := db.Now(ctx, pool)
	if err != nil {
		t.Error(err)
		return
	}
	round, err := seat.SelectStudentRound(ctx, pool, grade, now)
	if err != nil {
		t.Error(err)
		return
	}
	if round == nil || round.Status != seat.Open || !round.HasQueue {
		return
	}
	idle, ttl := int(settings.IdleTimeout/time.Second), int(settings.AdmissionTTL/time.Second)
	// Under the round's queue lock, as a join takes it, so turns taken at once for one student
	// (a test's concurrent requests) end with one live ticket.
	err = db.WithTx(ctx, pool, func(tx pgx.Tx) error {
		if err := roundlock.Queue(ctx, tx, round.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE queue_tickets t SET status = 'expired'
       WHERE t.round_id = $1 AND t.student_id = $2 AND t.status IN ('waiting', 'admitted')
         AND NOT (`+queue.LiveTicket("t", "$3", "$4")+`)`, round.ID, studentID, idle, ttl); err != nil {
			return err
		}
		var live bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM queue_tickets
       WHERE round_id = $1 AND student_id = $2 AND status = 'admitted')`, round.ID, studentID).
			Scan(&live); err != nil || live {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE rounds SET max_active = GREATEST(max_active, 1 + (
         SELECT count(*)::int FROM queue_tickets WHERE round_id = $1 AND status = 'admitted'
       ))
       WHERE id = $1 AND max_active IS NOT NULL`, round.ID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO queue_tickets
         (round_id, student_id, status, created_at, last_seen_at, admitted_at)
       VALUES ($1, $2, 'admitted', clock_timestamp(), statement_timestamp(), statement_timestamp())`,
			round.ID, studentID)
		return err
	})
	if err != nil {
		t.Errorf("take the turn of student %d: %v", studentID, err)
	}
}

// gatedPaths are the student endpoints behind the queue gate (README Phase 3, decision 1): the
// club list, register and change, and the waitlist join. Cancel and leave are other paths.
var gatedPaths = map[string]bool{
	"/api/student/clubs":        true,
	"/api/student/registration": true,
	"/api/student/waitlist":     true,
}

// TakeTurnFor is TakeTurn before a request to a gated path, as the page would have; nothing for
// other paths.
func TakeTurnFor(t testing.TB, pool *db.Pool, studentID int, url string) {
	t.Helper()
	path, _, _ := strings.Cut(url, "?")
	if gatedPaths[path] {
		TakeTurn(t, pool, studentID, config.DefaultQueue)
	}
}

// QueueInvariantViolations names each broken queue invariant (rounds in lowered are left out of
// the max_active check: an admin may lower max_active under the admitted count on purpose; so
// are rounds without a queue).
func QueueInvariantViolations(t testing.TB, q db.Querier, lowered []int) []string {
	t.Helper()
	if lowered == nil {
		lowered = []int{}
	}
	return violations(t, q, []check{
		{name: "one live ticket per student and round", sql: `
      SELECT round_id, student_id, count(*)::int AS live FROM queue_tickets
       WHERE status IN ('waiting', 'admitted')
       GROUP BY round_id, student_id HAVING count(*) > 1`},
		{name: "admitted tickets carry their admission time and waiting ones none", sql: `
      SELECT id, status, admitted_at FROM queue_tickets
       WHERE (status = 'admitted' AND admitted_at IS NULL)
          OR (status = 'waiting' AND admitted_at IS NOT NULL)`},
		{name: "admitted tickets never above max_active", sql: `
      SELECT r.id, r.max_active, count(t.id)::int AS admitted
       FROM rounds r JOIN queue_tickets t ON t.round_id = r.id AND t.status = 'admitted'
       WHERE r.id <> ALL ($1::int[]) AND r.max_active IS NOT NULL
       GROUP BY r.id, r.max_active HAVING count(t.id) > r.max_active`, args: []any{lowered}},
		{name: "admission in queue order: no waiting ticket ahead of an admitted one", sql: `
      SELECT w.id AS waiting_id, a.id AS admitted_id
       FROM queue_tickets w
       JOIN queue_tickets a ON a.round_id = w.round_id AND a.status = 'admitted'
       WHERE w.status = 'waiting' AND (w.created_at, w.id) < (a.created_at, a.id)`},
		{name: "tickets only in a round of the student grade", sql: `
      SELECT t.id, t.round_id, p.grade, r.grade AS round_grade
       FROM queue_tickets t
       JOIN student_profiles p ON p.user_id = t.student_id
       JOIN rounds r ON r.id = t.round_id
       WHERE p.grade <> r.grade`},
	})
}
