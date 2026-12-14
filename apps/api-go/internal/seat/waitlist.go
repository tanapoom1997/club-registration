package seat

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/roundlock"
)

// A student joining and leaving a club's waitlist (README Phase 2 "กติกา waitlist", waitlist.ts).
// Same shape as the registration writes: each runs inside the caller's transaction, takes the
// round lock first, then idempotency, then the rules, with the window decided by the DB clock of
// the writing statement. Neither frees a seat, so neither promotes anyone.
//
// Queue order is (created_at, id). created_at is clock_timestamp() taken by the INSERT, which
// runs after the round lock is held, so joins are ordered the way they took the lock: a join
// that waited for the lock behind another one gets a later time even though its transaction (and
// so now()) began first. id breaks a tie in the clock's resolution.

// replayWaitlist answers a replayed key with the entry as it is now in the round the first
// request acted on, like a replayed registration write.
func replayWaitlist(ctx context.Context, q db.Querier, studentID int, prior *priorEvent,
	typ eventType, clubID *int,
) (WaitlistResult, error) {
	if err := assertSameRequest(prior, typ, clubID); err != nil {
		return WaitlistResult{}, err
	}
	w, err := FindWaitlist(ctx, q, prior.roundID, studentID)
	if err != nil {
		return WaitlistResult{}, err
	}
	return WaitlistResult{Outcome: Replayed, RoundID: prior.roundID, ClubID: prior.clubID,
		Waitlist: w}, nil
}

type joinState struct {
	roundID       int
	isOpen        bool
	heldClubID    *int
	waitingClubID *int
	hasFreeSeat   bool
	// notAccepting: capacity 0, the club takes no one (README waitlist rule 9), so it has no
	// queue to join either.
	notAccepting bool
}

var readJoinStateSQL = `WITH target AS (` + visibleClubTarget("$1", "$2") + `)
     SELECT t.round_id, t.is_open,
            (SELECT reg.club_id FROM registrations reg
             WHERE reg.round_id = t.round_id AND reg.student_id = $2) AS held_club_id,
            (SELECT w.club_id FROM waitlist_entries w
             WHERE w.round_id = t.round_id AND w.student_id = $2) AS waiting_club_id,
            c.registered < c.capacity AND NOT EXISTS (
              SELECT 1 FROM waitlist_entries w WHERE w.club_id = c.id AND w.round_id = c.round_id
            ) AS has_free_seat,
            c.capacity = 0 AS not_accepting
     FROM target t
     JOIN clubs c ON c.id = t.club_id`

// readJoinState reads everything the answer order needs in one statement under the round lock.
// hasFreeSeat is exactly "a register would get a seat now": free, and nobody waiting (with the
// promote engine a club with waiters is always full until the round closes, but a free seat with
// waiters must not send the student round in circles between club_full and
// waitlist_not_needed).
func readJoinState(ctx context.Context, q db.Querier, studentID, clubID int) (*joinState, error) {
	var s joinState
	err := q.QueryRow(ctx, readJoinStateSQL, clubID, studentID).Scan(&s.roundID, &s.isOpen,
		&s.heldClubID, &s.waitingClubID, &s.hasFreeSeat, &s.notAccepting)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("read waitlist join state for club %d: %w", clubID, err)
	}
	return &s, nil
}

// deleteEntry gives up the old entry in a statement of its own before the insert: a DELETE and
// an INSERT of the same UNIQUE (round_id, student_id) slot in one statement have no defined order
// between them.
func deleteEntry(ctx context.Context, q db.Querier, roundID, studentID, clubID int) error {
	tag, err := q.Exec(ctx,
		"DELETE FROM waitlist_entries WHERE round_id = $1 AND student_id = $2 AND club_id = $3",
		roundID, studentID, clubID)
	switch {
	case err != nil:
		return fmt.Errorf("give up waitlist entry of club %d: %w", clubID, err)
	case tag.RowsAffected() != 1:
		return errors.New("waitlist entry read under the round lock is gone")
	}
	return nil
}

// insertEntry decides the window again by its own clock, and the club must still take students
// and have no seat for a register: under the round lock only the clock can have moved since
// readJoinState (capacity changes take the same lock), so false means the round closed in
// between. The caller's error rolls back the delete before it.
func insertEntry(ctx context.Context, q db.Querier, roundID, studentID, clubID int) (bool, error) {
	tag, err := q.Exec(ctx,
		`INSERT INTO waitlist_entries (round_id, student_id, club_id, created_at)
     SELECT c.round_id, $2, c.id, clock_timestamp()
     FROM clubs c
     JOIN rounds r ON r.id = c.round_id
     WHERE c.id = $3 AND c.round_id = $1
       AND statement_timestamp() >= r.opens_at
       AND statement_timestamp() < r.closes_at
       AND c.capacity > 0
       AND NOT (
         c.registered < c.capacity AND NOT EXISTS (
           SELECT 1 FROM waitlist_entries w WHERE w.club_id = c.id AND w.round_id = c.round_id
         )
       )`, roundID, studentID, clubID)
	if err != nil {
		return false, fmt.Errorf("insert waitlist entry for club %d: %w", clubID, err)
	}
	return tag.RowsAffected() == 1, nil
}

func currentWaitlist(ctx context.Context, q db.Querier, roundID, studentID int) (*Waitlist, error) {
	w, err := FindWaitlist(ctx, q, roundID, studentID)
	if err != nil {
		return nil, err
	}
	if w == nil {
		return nil, errors.New("waitlist entry missing right after it was read or written")
	}
	return w, nil
}

// JoinWaitlist puts the student on a full club's waitlist. The order of answers, each decided
// under the round lock:
//
//	404 unknown club → replay (200) / 409 idempotency_key_reused → 403 student_profile_missing
//	→ 404 club the student is not shown → 200 already waiting for this club (written nothing,
//	so answered even outside the window, like register's already_held) → 409 round_not_open →
//	403 queue_required (the gate, as for register) → 409 already_in_club → 409
//	club_not_accepting (capacity 0) → 409 waitlist_not_needed → write.
//
// round_not_open comes before the rest, as for register, change and cancel: outside the window
// the answer is always "not open". A student who holds another club may join (README Phase 2
// decision 1: promotion moves them like a change); so may one with no club. Waiting for another
// club = that entry is deleted and a new one inserted at the back of this queue, one
// waitlist_join event with from_club_id = the club given up (UNIQUE (actor_id, idempotency_key)
// allows one keyed event per request).
func JoinWaitlist(ctx context.Context, q db.Querier, in Request, gate AdmissionGate) (WaitlistResult, error) {
	held, ok, err := roundlock.RoundOfClub(ctx, q, in.ClubID)
	if err != nil {
		return WaitlistResult{}, err
	}
	if !ok {
		return WaitlistResult{}, errClubNotFound()
	}
	roundID := held.RoundID()

	prior, err := findPriorEvent(ctx, q, in.StudentID, in.IdempotencyKey)
	if err != nil {
		return WaitlistResult{}, err
	}
	if prior != nil {
		return replayWaitlist(ctx, q, in.StudentID, prior, eventWaitlistJoin, intPtr(in.ClubID))
	}

	if err := lockStudentProfile(ctx, q, in.StudentID); err != nil {
		return WaitlistResult{}, err
	}
	state, err := readJoinState(ctx, q, in.StudentID, in.ClubID)
	if err != nil {
		return WaitlistResult{}, err
	}
	if state == nil {
		return WaitlistResult{}, errClubNotFound()
	}

	if state.waitingClubID != nil && *state.waitingClubID == in.ClubID {
		w, err := currentWaitlist(ctx, q, roundID, in.StudentID)
		if err != nil {
			return WaitlistResult{}, err
		}
		return WaitlistResult{Outcome: AlreadyWaiting, RoundID: roundID, ClubID: intPtr(in.ClubID),
			Waitlist: w}, nil
	}
	if !state.isOpen {
		return WaitlistResult{}, apperr.New(apperr.RoundNotOpen)
	}
	// A read said open; the insert below decides the window again by its own clock, so a round
	// that was not open here never reaches the write.
	if err := gate(ctx, q, roundID); err != nil {
		return WaitlistResult{}, err
	}
	switch {
	case state.heldClubID != nil && *state.heldClubID == in.ClubID:
		return WaitlistResult{}, apperr.New(apperr.AlreadyInClub)
	case state.notAccepting:
		return WaitlistResult{}, apperr.New(apperr.ClubNotAccepting)
	case state.hasFreeSeat:
		return WaitlistResult{}, apperr.New(apperr.WaitlistNotNeeded)
	}

	fromClubID := state.waitingClubID
	if fromClubID != nil {
		if err := deleteEntry(ctx, q, roundID, in.StudentID, *fromClubID); err != nil {
			return WaitlistResult{}, err
		}
	}
	inserted, err := insertEntry(ctx, q, roundID, in.StudentID, in.ClubID)
	if err != nil {
		return WaitlistResult{}, err
	}
	if !inserted {
		return WaitlistResult{}, apperr.New(apperr.RoundNotOpen)
	}
	if err := insertEvent(ctx, q, eventInput{roundID: roundID, studentID: in.StudentID,
		clubID: in.ClubID, fromClubID: fromClubID, eventType: eventWaitlistJoin,
		key: in.IdempotencyKey}); err != nil {
		return WaitlistResult{}, err
	}
	w, err := currentWaitlist(ctx, q, roundID, in.StudentID)
	if err != nil {
		return WaitlistResult{}, err
	}
	return WaitlistResult{Outcome: Waitlisted, RoundID: roundID, ClubID: intPtr(in.ClubID),
		FromClubID: fromClubID, Waitlist: w}, nil
}

// attemptLeave is one statement, one statement_timestamp(), like a cancel: the entry is deleted
// only while the round is open.
func attemptLeave(ctx context.Context, q db.Querier, roundID, studentID int) (isOpen bool, clubID *int, err error) {
	err = q.QueryRow(ctx,
		`WITH target AS (
       SELECT statement_timestamp() >= opens_at
                AND statement_timestamp() < closes_at AS is_open
       FROM rounds
       WHERE id = $1
     ),
     deleted AS (
       DELETE FROM waitlist_entries
       WHERE round_id = $1 AND student_id = $2 AND (SELECT is_open FROM target)
       RETURNING club_id
     )
     SELECT t.is_open, d.club_id
     FROM target t
     LEFT JOIN deleted d ON true`, roundID, studentID).Scan(&isOpen, &clubID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return false, nil, nil
	case err != nil:
		return false, nil, fmt.Errorf("attempt waitlist leave in round %d: %w", roundID, err)
	}
	return isOpen, clubID, nil
}

// LeaveWaitlist removes the student's entry in the round they are shown, picked like Cancel picks
// it. Order: 403 student_profile_missing (the round pick needs the grade) → replay (200) / 409
// idempotency_key_reused → 409 round_not_open (no round at all, or outside the window) → 409
// not_waitlisted → delete. Nobody moves up: no seat was freed.
func LeaveWaitlist(ctx context.Context, q db.Querier, studentID int, key string) (WaitlistResult, error) {
	held, hasRound, err := lockShownRound(ctx, q, studentID)
	if err != nil {
		return WaitlistResult{}, err
	}

	prior, err := findPriorEvent(ctx, q, studentID, key)
	if err != nil {
		return WaitlistResult{}, err
	}
	if prior != nil {
		return replayWaitlist(ctx, q, studentID, prior, eventWaitlistLeave, nil)
	}

	if !hasRound {
		return WaitlistResult{}, apperr.New(apperr.RoundNotOpen)
	}
	roundID := held.RoundID()
	isOpen, clubID, err := attemptLeave(ctx, q, roundID, studentID)
	switch {
	case err != nil:
		return WaitlistResult{}, err
	case !isOpen:
		return WaitlistResult{}, apperr.New(apperr.RoundNotOpen)
	case clubID == nil:
		return WaitlistResult{}, apperr.New(apperr.NotWaitlisted)
	}

	if err := insertEvent(ctx, q, eventInput{roundID: roundID, studentID: studentID,
		clubID: *clubID, eventType: eventWaitlistLeave, key: key}); err != nil {
		return WaitlistResult{}, err
	}
	return WaitlistResult{Outcome: LeftWaitlist, RoundID: roundID, ClubID: clubID}, nil
}
