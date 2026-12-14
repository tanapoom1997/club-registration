package queue

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
)

// LiveTicket is "live by the DB clock": waiting or admitted, seen within the idle timeout, and
// (admitted) within the admission TTL. The one definition of a ticket that still counts, used by
// the expiry, the read, the position, HasAdmittedTicket and the gate alike, so a ticket past its
// time reads as expired even where no write has marked it so yet. alias, idle and ttl are always
// constants of the calling package (a table alias and parameter placeholders, the idle timeout
// and TTL in whole seconds), never input.
func LiveTicket(alias, idle, ttl string) string {
	return `
  ` + alias + `.status IN ('waiting', 'admitted')
  AND ` + alias + `.last_seen_at >= statement_timestamp() - ` + idle + `::int * interval '1 second'
  AND (
    ` + alias + `.status = 'waiting'
    OR ` + alias + `.admitted_at >= statement_timestamp() - ` + ttl + `::int * interval '1 second'
  )`
}

var allowedSQL = `SELECT r.max_active IS NULL OR EXISTS (
         SELECT 1 FROM queue_tickets t
         WHERE t.round_id = r.id AND t.student_id = $2 AND t.status = 'admitted'
           AND ` + LiveTicket("t", "$3", "$4") + `
       ) AS allowed
       FROM rounds r
       WHERE r.id = $1`

// RequireAdmittedTicket is the gate of a student's own seat-taking request and of their club
// list (README Phase 3, Q2): in an open round, no live admitted ticket = 403 queue_required. The
// callers decide when the round is open; this asks the queue. Its signature is
// seat.AdmissionGate, though this package does not name it: package seat does not import queue
// (the queue's writes import seat for the round a student is shown); the student routes, the
// only gated callers, build it.
//
// A round without a queue (max_active NULL, Q4) lets everyone through. One statement reads both,
// with a plain read and no lock (rule 3: a seat write holds its round lock only). It is race-free
// against the admin turning the queue on or off because every caller holds what orders it with
// that edit: register, change and the waitlist join call it after their round lock, and the
// round edit writes max_active under the same round lock, so this READ COMMITTED statement sees
// the setting the edit committed before the lock was granted, and no edit can commit until the
// write does; the club list calls it in its REPEATABLE READ snapshot, the one its answer's
// hasQueue was read in.
func RequireAdmittedTicket(studentID int, s config.Queue) func(ctx context.Context, q db.Querier, roundID int) error {
	idle, ttl := seconds(s)
	return func(ctx context.Context, q db.Querier, roundID int) error {
		var allowed bool
		err := q.QueryRow(ctx, allowedSQL, roundID, studentID, idle, ttl).Scan(&allowed)
		switch {
		case err != nil && !errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("read queue ticket in round %d: %w", roundID, err)
		case !allowed:
			return apperr.New(apperr.QueueRequired)
		}
		return nil
	}
}

var hasAdmittedSQL = `SELECT EXISTS (
       SELECT 1 FROM queue_tickets t
       WHERE t.round_id = $1 AND t.student_id = $2 AND t.status = 'admitted'
         AND ` + LiveTicket("t", "$3", "$4") + `
     ) AS admitted`

// HasAdmittedTicket reports whether the student holds a live admitted ticket in the round now
// (DB clock). A plain read with no lock, so a transaction holding the round lock may call it
// without joining the queue's lock order (roundlock).
func HasAdmittedTicket(ctx context.Context, q db.Querier, roundID, studentID int, s config.Queue) (bool, error) {
	idle, ttl := seconds(s)
	var admitted bool
	if err := q.QueryRow(ctx, hasAdmittedSQL, roundID, studentID, idle, ttl).Scan(&admitted); err != nil {
		return false, fmt.Errorf("read admitted ticket in round %d: %w", roundID, err)
	}
	return admitted, nil
}
