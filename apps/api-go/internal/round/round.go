// Package round is the admin's rounds (apps/api/src/services/rounds.ts): listing them with their
// totals, creating one or a whole term's grades, editing a round's window and queue setting, and
// deleting an empty one. Every write is checked by the DB itself (UNIQUE (term, grade), the
// window CHECK, the foreign keys of everything attached to a round), and the violations a client
// can cause become business errors without echoing Postgres text back.
package round

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/jstime"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/queue"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/roundlock"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seat"
)

// grades are the grades a batch creates a round for (GRADES), fresh on each call.
func grades() []int16 { return []int16{1, 2, 3, 4, 5, 6} }

const (
	termGradeUnique = "rounds_term_grade_key"
	windowCheck     = "rounds_check"
)

// Round is a round as an admin sees it (roundSchema), in the schema's key order. Status is
// derived from the app clock when the answer is built, never stored. The student counts are of
// the students in the round's grade now (student_profiles holds only the current grade): right
// for an open or upcoming round, not for a closed round of an earlier term.
type Round struct {
	ID       int         `json:"id"`
	Term     string      `json:"term"`
	Grade    int         `json:"grade"`
	OpensAt  jstime.Time `json:"opensAt"`
	ClosesAt jstime.Time `json:"closesAt"`
	// MaxActive nil = the round has no queue.
	MaxActive           *int             `json:"maxActive"`
	Status              seat.RoundStatus `json:"status"`
	ClubCount           int              `json:"clubCount"`
	TotalCapacity       int              `json:"totalCapacity"`
	TotalRegistered     int              `json:"totalRegistered"`
	QueueWaiting        int              `json:"queueWaiting"`
	QueueAdmitted       int              `json:"queueAdmitted"`
	StudentCount        int              `json:"studentCount"`
	StudentsWithoutClub int              `json:"studentsWithoutClub"`
}

// Window is a round's window and queue setting as a create sends them. The times are the
// request's own text (validated, with its offset), handed to Postgres as they are, so the stored
// instant is Postgres's reading of them to the microsecond, as for the Node api.
type Window struct {
	OpensAt  string
	ClosesAt string
	// MaxActive nil = no queue. Always sent on a create, so a round never loses its queue by a
	// field left out.
	MaxActive *int
}

// Changes is a round edit (updateRoundRequestSchema): nil leaves a time as stored, and
// MaxActiveSet says whether maxActive was sent at all (MaxActive nil then turns the queue off).
type Changes struct {
	OpensAt      *string
	ClosesAt     *string
	MaxActiveSet bool
	MaxActive    *int
}

const roundColumns = "id, term, grade, opens_at, closes_at, max_active"

// selectWithTotals reads rounds from source with their totals. Totals are summed from clubs on
// every read instead of being cached on rounds, so they cannot drift from clubs.registered.
// Registrations of a round are only of its own grade (README Phase 1 item 5), so "no
// registration in this round" is "no club yet".
//
// The queue counts (Q4) are the round's live tickets by the DB clock, with the queue's own
// definition of live (queue.LiveTicket): a ticket past its idle timeout or its TTL is not counted
// even before a queue write marks it expired. idle and ttl are the placeholders of the settings
// in the caller's parameter list. source, the placeholders and filter are always constants of
// this package (a table or CTE name, placeholders, a WHERE clause), never input.
func selectWithTotals(source, idle, ttl, filter string) string {
	return `
  SELECT r.id, r.term, r.grade, r.opens_at, r.closes_at, r.max_active,
         totals.club_count, totals.total_capacity, totals.total_registered,
         queue.queue_waiting, queue.queue_admitted,
         students.student_count, students.students_without_club
  FROM ` + source + ` r
  CROSS JOIN LATERAL (
    SELECT count(*)::int AS club_count,
           COALESCE(sum(c.capacity), 0)::int AS total_capacity,
           COALESCE(sum(c.registered), 0)::int AS total_registered
    FROM clubs c
    WHERE c.round_id = r.id
  ) totals
  CROSS JOIN LATERAL (
    SELECT count(*) FILTER (WHERE q.status = 'waiting')::int AS queue_waiting,
           count(*) FILTER (WHERE q.status = 'admitted')::int AS queue_admitted
    FROM queue_tickets q
    WHERE q.round_id = r.id AND ` + queue.LiveTicket("q", idle, ttl) + `
  ) queue
  CROSS JOIN LATERAL (
    SELECT count(*)::int AS student_count,
           count(*) FILTER (WHERE NOT EXISTS (
             SELECT 1 FROM registrations reg
             WHERE reg.round_id = r.id AND reg.student_id = sp.user_id
           ))::int AS students_without_club
    FROM student_profiles sp
    WHERE sp.grade = r.grade
  ) students
  ` + filter + `
  ORDER BY r.term DESC, r.grade`
}

var (
	listSQL   = selectWithTotals("rounds", "$2", "$3", "WHERE $1::text IS NULL OR r.term = $1")
	findSQL   = selectWithTotals("rounds", "$2", "$3", "WHERE r.id = $1")
	createSQL = `WITH created AS (
       INSERT INTO rounds (term, grade, opens_at, closes_at, max_active)
       VALUES ($1, $2, $3, $4, $5)
       RETURNING ` + roundColumns + `
     )
     ` + selectWithTotals("created", "$6", "$7", "")
	// One INSERT statement is atomic on its own: if any grade already exists for the term, the
	// unique violation aborts the whole statement and no grade is created.
	createBatchSQL = `WITH created AS (
       INSERT INTO rounds (term, grade, opens_at, closes_at, max_active)
       SELECT $1::text, grade, $2::timestamptz, $3::timestamptz, $4::int FROM unnest($5::smallint[]) AS grade
       RETURNING ` + roundColumns + `
     )
     ` + selectWithTotals("created", "$6", "$7", "")
)

// readRounds runs a statement of selectWithTotals and builds the rounds, their status at now.
func readRounds(ctx context.Context, q db.Querier, now time.Time, sql string, args ...any) ([]Round, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Round, error) {
		var r Round
		var opensAt, closesAt time.Time
		err := row.Scan(&r.ID, &r.Term, &r.Grade, &opensAt, &closesAt, &r.MaxActive,
			&r.ClubCount, &r.TotalCapacity, &r.TotalRegistered, &r.QueueWaiting, &r.QueueAdmitted,
			&r.StudentCount, &r.StudentsWithoutClub)
		r.OpensAt, r.ClosesAt = jstime.Of(opensAt), jstime.Of(closesAt)
		r.Status = seat.StatusAt(opensAt, closesAt, now)
		return r, err
	})
}

// writeError turns the violations a client can cause into business errors; anything else is
// returned wrapped, never as a validation error.
func writeError(err error, what string) error {
	switch {
	case db.IsPgError(err, db.UniqueViolation, termGradeUnique):
		return apperr.New(apperr.RoundExists)
	case db.IsPgError(err, db.CheckViolation, windowCheck):
		return apperr.WithMessage(apperr.ValidationError, "closesAt must be after opensAt")
	case db.IsPgError(err, db.CheckViolation, ""):
		return apperr.New(apperr.ValidationError)
	}
	return fmt.Errorf("%s: %w", what, err)
}

// List is every round of term (nil = every term), newest term first, then by grade.
func List(ctx context.Context, q db.Querier, term *string, now time.Time, s config.Queue) ([]Round, error) {
	idle, ttl := queue.Seconds(s)
	rounds, err := readRounds(ctx, q, now, listSQL, term, idle, ttl)
	if err != nil {
		return nil, fmt.Errorf("list rounds: %w", err)
	}
	return rounds, nil
}

// Find is the round with id, or nil.
func Find(ctx context.Context, q db.Querier, id int, now time.Time, s config.Queue) (*Round, error) {
	idle, ttl := queue.Seconds(s)
	rounds, err := readRounds(ctx, q, now, findSQL, id, idle, ttl)
	switch {
	case err != nil:
		return nil, fmt.Errorf("read round %d: %w", id, err)
	case len(rounds) == 0:
		return nil, nil
	}
	return &rounds[0], nil
}

// Create makes the round of term and grade. The UNIQUE (term, grade) constraint decides
// duplicates, so two admins racing cannot both win. A new round has no tickets, so its queue
// counts are 0; they are read the same way as everywhere else rather than written as constants.
// It takes no advisory lock: a new round has no clubs, so no seats or waiters.
func Create(ctx context.Context, q db.Querier, term string, grade int, w Window, now time.Time,
	s config.Queue,
) (Round, error) {
	idle, ttl := queue.Seconds(s)
	rounds, err := readRounds(ctx, q, now, createSQL, term, grade, w.OpensAt, w.ClosesAt,
		w.MaxActive, idle, ttl)
	switch {
	case err != nil:
		return Round{}, writeError(err, "create round")
	case len(rounds) == 0:
		return Round{}, errors.New("round insert returned no row")
	}
	return rounds[0], nil
}

// CreateBatch makes a round of every grade for term, all with the same window. Staggering grades
// is done by editing rounds afterwards.
func CreateBatch(ctx context.Context, q db.Querier, term string, w Window, now time.Time,
	s config.Queue,
) ([]Round, error) {
	idle, ttl := queue.Seconds(s)
	rounds, err := readRounds(ctx, q, now, createBatchSQL, term, w.OpensAt, w.ClosesAt,
		w.MaxActive, grades(), idle, ttl)
	if err != nil {
		return nil, writeError(err, "create rounds of a term")
	}
	return rounds, nil
}

// assertNoMovedStudents: a later term's import may move a student who holds a seat or an entry
// in a closed round of an earlier term up a grade. Such a round must stay closed: reopened, it
// would give a seat or a queue place to someone outside its grade, and the engine (which skips
// that entry) and a register (which counts it as a waiter) would leave the club with a free seat
// and a queue. Checked after the UPDATE, by the same clock and under the same locks: the import
// lock keeps any import from moving a student in between, and the error rolls the edit back. A
// round that was not closed cannot have such a student (the import refuses to move them), so this
// only ever refuses a reopen.
func assertNoMovedStudents(ctx context.Context, q db.Querier, roundID int) error {
	var moved bool
	err := q.QueryRow(ctx,
		`SELECT EXISTS (
       SELECT 1
       FROM rounds ro
       JOIN (
         SELECT round_id, student_id FROM registrations WHERE round_id = $1
         UNION ALL
         SELECT round_id, student_id FROM waitlist_entries WHERE round_id = $1
       ) h ON h.round_id = ro.id
       JOIN student_profiles sp ON sp.user_id = h.student_id
       WHERE ro.id = $1 AND ro.closes_at > statement_timestamp() AND sp.grade <> ro.grade
     ) AS moved`, roundID).Scan(&moved)
	switch {
	case err != nil:
		return fmt.Errorf("check for moved students in round %d: %w", roundID, err)
	case moved:
		return apperr.New(apperr.RoundStudentsMoved)
	}
	return nil
}

// Update edits a round's window and queue setting inside the caller's transaction q. Only those
// are updatable; term and grade identify the round. A half-given window is checked against the
// stored half by the CHECK (closes_at > opens_at) constraint.
//
// An in-round write (CLAUDE.md rule 3), because a new window can reopen a closed round: after a
// close an admin may raise a capacity (the engine promotes nobody in a closed round) and then
// reopen the round, open or upcoming, which would leave a club with both a free seat and waiters
// in a round that has not closed. So the edit promotes in the same transaction, under the round
// lock, with the admin as actor. The engine decides by the DB clock, so an edit that leaves the
// round closed promotes nobody.
//
// Locks in the global order of roundlock: the import lock first, then the round lock, then the
// UPDATE. The import holds FOR SHARE on every rounds row and then waits for round locks, so an
// edit that took the round lock and then waited for that row would deadlock with it; holding the
// import lock makes the edit and the import run one after the other instead.
//
// max_active (Q4): left out keeps the stored value, nil turns the queue off, a number sets it.
// COALESCE cannot tell null from "not given", so $5 says whether the field was sent. The change
// is written under the round lock, which is what keeps the queue gate of the seat writes
// race-free (queue.RequireAdmittedTicket). It takes no queue lock: admitted students are never
// removed (a lower max_active admits nobody until the count is below it), and tickets left when
// the queue goes off simply expire.
func Update(ctx context.Context, q db.Querier, id int, c Changes, actorID int, now time.Time,
	s config.Queue,
) (Round, []seat.Promotion, error) {
	if err := roundlock.Import(ctx, q); err != nil {
		return Round{}, nil, err
	}
	held, err := roundlock.Round(ctx, q, id)
	if err != nil {
		return Round{}, nil, err
	}
	var updated int
	err = q.QueryRow(ctx,
		`UPDATE rounds
     SET opens_at = COALESCE($2::timestamptz, opens_at),
         closes_at = COALESCE($3::timestamptz, closes_at),
         max_active = CASE WHEN $5::boolean THEN $4::int ELSE max_active END
     WHERE id = $1
     RETURNING id`, id, c.OpensAt, c.ClosesAt, c.MaxActive, c.MaxActiveSet).Scan(&updated)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Round{}, nil, apperr.WithMessage(apperr.NotFound, "Round not found")
	case err != nil:
		return Round{}, nil, writeError(err, fmt.Sprintf("update round %d", id))
	}
	if err := assertNoMovedStudents(ctx, q, id); err != nil {
		return Round{}, nil, err
	}
	// Outside writeError's mapping: a fault in the engine is never a validation error.
	promotions, err := seat.Promote(ctx, q, held, actorID)
	if err != nil {
		return Round{}, nil, err
	}
	// Read after promoting: each waiter promoted without a club of their own adds to the totals.
	r, err := Find(ctx, q, id, now, s)
	switch {
	case err != nil:
		return Round{}, nil, err
	case r == nil:
		// The UPDATE found the row under its round lock and the delete cannot remove a round
		// mid-edit (it waits for this row), so this is a broken invariant.
		return Round{}, nil, errors.New("round vanished after its update")
	}
	return *r, promotions, nil
}

// Delete removes a round. No pre-check for clubs: a club inserted concurrently would slip past
// it. The foreign keys from clubs (and every other per-round table) make the DELETE itself fail
// while anything is attached. It takes no advisory lock: a round it can delete has no clubs, so
// no seats or waiters, and it locks only its one row, so it waits for an import holding that row
// and never the other way round.
func Delete(ctx context.Context, q db.Querier, id int) error {
	tag, err := q.Exec(ctx, "DELETE FROM rounds WHERE id = $1", id)
	switch {
	case db.IsPgError(err, db.ForeignKeyViolation, ""):
		return apperr.New(apperr.RoundNotEmpty)
	case err != nil:
		return fmt.Errorf("delete round %d: %w", id, err)
	case tag.RowsAffected() == 0:
		return apperr.WithMessage(apperr.NotFound, "Round not found")
	}
	return nil
}
