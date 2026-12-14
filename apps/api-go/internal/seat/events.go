package seat

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
)

// EventKeyUnique is the table's UNIQUE (actor_id, idempotency_key) from the initial migration.
const EventKeyUnique = "registration_events_actor_id_idempotency_key_key"

// eventType is a registration_events.event_type a student's own request writes, always with its
// idempotency key.
type eventType string

const (
	eventRegister      eventType = "register"
	eventCancel        eventType = "cancel"
	eventChange        eventType = "change"
	eventWaitlistJoin  eventType = "waitlist_join"
	eventWaitlistLeave eventType = "waitlist_leave"
)

// priorEvent is the event an idempotency key already left.
type priorEvent struct {
	eventType string
	roundID   int
	clubID    *int
}

func findPriorEvent(ctx context.Context, q db.Querier, studentID int, key string) (*priorEvent, error) {
	var p priorEvent
	err := q.QueryRow(ctx,
		`SELECT event_type, round_id, club_id
     FROM registration_events
     WHERE actor_id = $1 AND idempotency_key = $2`, studentID, key).
		Scan(&p.eventType, &p.roundID, &p.clubID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("find event of idempotency key: %w", err)
	}
	return &p, nil
}

// assertSameRequest: same request = same type and, for the requests that name a club (register,
// change, waitlist join), the same club; a cancel or a waitlist leave names none (clubID nil).
// Anything else that reuses the key is 409 idempotency_key_reused.
func assertSameRequest(prior *priorEvent, typ eventType, clubID *int) error {
	same := prior.eventType == string(typ) &&
		(clubID == nil || (prior.clubID != nil && *prior.clubID == *clubID))
	if !same {
		return apperr.New(apperr.IdempotencyKeyReused)
	}
	return nil
}

type eventInput struct {
	roundID   int
	studentID int
	clubID    int
	// fromClubID: the club a change left, or the waitlist a join gave up; nil for every other
	// event.
	fromClubID *int
	eventType  eventType
	key        string
}

// insertEvent writes the student's own event: the student is the actor (admin_* events have an
// admin actor; a waitlist_promote the actor who freed the seat, with no key).
func insertEvent(ctx context.Context, q db.Querier, in eventInput) error {
	_, err := q.Exec(ctx,
		`INSERT INTO registration_events
         (round_id, student_id, club_id, from_club_id, event_type, actor_id, idempotency_key)
       VALUES ($1, $2, $3, $4, $5, $2, $6)`,
		in.roundID, in.studentID, in.clubID, in.fromClubID, string(in.eventType), in.key)
	switch {
	case db.IsPgError(err, db.UniqueViolation, EventKeyUnique):
		return apperr.New(apperr.IdempotencyKeyReused)
	case err != nil:
		return fmt.Errorf("insert %s event: %w", in.eventType, err)
	}
	return nil
}

// lockStudentProfile: FOR SHARE holds the student's grade still until commit: an import that is
// moving the student to another grade either commits first (and the insert after this sees the
// new grade) or waits for this transaction. For an import of this round's term the round lock
// already orders the two (the import commit holds every round lock of its term); this row lock
// also covers an import of another term, which does not. Missing profile = 403, as on the reads.
func lockStudentProfile(ctx context.Context, q db.Querier, studentID int) error {
	tag, err := q.Exec(ctx, "SELECT 1 FROM student_profiles WHERE user_id = $1 FOR SHARE", studentID)
	switch {
	case err != nil:
		return fmt.Errorf("lock profile of student %d: %w", studentID, err)
	case tag.RowsAffected() == 0:
		return apperr.New(apperr.StudentProfileMissing)
	}
	return nil
}

// visibleClubTarget is the club $club as the student $student may see it: in their own grade's
// round, and that round the one picked like the reads pick it, with the DB clock of the
// statement this is part of. No row = the student may not see the club, which every caller
// answers 404 exactly like a club that does not exist. is_open is the window by the same clock.
// The parameters are always placeholder constants of this package, never input.
func visibleClubTarget(club, student string) string {
	return `
  SELECT c.id AS club_id, c.round_id,
         statement_timestamp() >= r.opens_at
           AND statement_timestamp() < r.closes_at AS is_open
  FROM clubs c
  JOIN rounds r ON r.id = c.round_id
  JOIN student_profiles sp ON sp.user_id = ` + student + ` AND sp.grade = r.grade
  WHERE c.id = ` + club + `
    AND r.id = (
      SELECT s.id FROM rounds s
      WHERE s.grade = sp.grade
      ORDER BY ` + roundSelectionOrder("statement_timestamp()", "s") + `
      LIMIT 1
    )`
}

// noWaitlist: no jumping the queue (README Phase 2, waitlist rule 2): a club with anyone on its
// waitlist has no seat for a register or a change, even a free one, until the promote engine
// hands it on.
const noWaitlist = `NOT EXISTS (
  SELECT 1 FROM waitlist_entries w WHERE w.club_id = clubs.id AND w.round_id = clubs.round_id
)`

// errClubNotFound is the 404 of a club the student may not see or that does not exist.
func errClubNotFound() error { return apperr.WithMessage(apperr.NotFound, "Club not found") }

// releaseSeat gives back a seat (a change and a promotion; both run under the round lock their
// caller holds). The clubs CHECK (registered >= 0) is the backstop; a missing row would mean a
// registration pointing at no club, which the composite foreign key already rules out.
func releaseSeat(ctx context.Context, q db.Querier, roundID, clubID int) error {
	tag, err := q.Exec(ctx,
		"UPDATE clubs SET registered = registered - 1 WHERE id = $1 AND round_id = $2",
		clubID, roundID)
	switch {
	case err != nil:
		return fmt.Errorf("give back a seat of club %d: %w", clubID, err)
	case tag.RowsAffected() != 1:
		return errors.New("gave back a seat whose club row is missing")
	}
	return nil
}

// moveRegistration moves the student's one row instead of DELETE + INSERT: the row never leaves
// the UNIQUE (round_id, student_id) slot, and the api needs UPDATE on these two columns only
// (migration 20261120000000). created_at becomes the column default, the clock register's INSERT
// uses, so registeredAt is when the current club was obtained. Matching the old club too means
// exactly one row, or something moved under the round lock, which cannot happen.
func moveRegistration(ctx context.Context, q db.Querier, roundID, studentID, fromClubID, clubID int) error {
	rows, err := q.Query(ctx,
		`UPDATE registrations SET club_id = $4, created_at = DEFAULT
     WHERE round_id = $1 AND student_id = $2 AND club_id = $3
     RETURNING created_at`, roundID, studentID, fromClubID, clubID)
	if err != nil {
		return fmt.Errorf("move registration to club %d: %w", clubID, err)
	}
	moved, err := pgx.CollectRows(rows, pgx.RowTo[time.Time])
	switch {
	case err != nil:
		return fmt.Errorf("move registration to club %d: %w", clubID, err)
	case len(moved) != 1:
		return errors.New("found no single registration to move")
	}
	return nil
}
