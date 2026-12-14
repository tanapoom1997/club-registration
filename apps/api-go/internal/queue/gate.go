// Package queue is the queue in front of a round (README Phase 3, apps/api/src/services/queue.ts).
// G3 of the Go rewrite brings only its gate: the plain read a seat write and the club list make
// to see whether the student holds a live admitted ticket. The queue's own writes (join,
// heartbeat, done under roundlock.Queue) come in G4.
package queue

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
)

// LiveTicket is "live by the DB clock": waiting or admitted, seen within the idle timeout, and
// (admitted) within the admission TTL. The one definition of a ticket that still counts, so a
// ticket past its time reads as expired even where no write has marked it so yet. alias, idle
// and ttl are always constants of the calling package (a table alias and parameter
// placeholders, the idle timeout and TTL in whole seconds), never input.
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
// callers decide when the round is open; this asks the queue. Its signature is seat.AdmissionGate
// (this package does not import seat, which the queue's writes will need in G4); the student
// routes, the only gated callers, build it.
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
	idle, ttl := int(s.IdleTimeout/time.Second), int(s.AdmissionTTL/time.Second)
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
