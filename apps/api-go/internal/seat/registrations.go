package seat

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/jstime"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/roundlock"
)

// Request is a student's write that names a club: register, change or waitlist join.
type Request struct {
	StudentID      int
	ClubID         int
	IdempotencyKey string
}

// replayRegistration answers a key used before by the same request: the registration as it
// stands now in the round the first request acted on, so a client that retries after the state
// moved on (e.g. a register replayed after a cancel) learns the truth instead of a stale copy.
func replayRegistration(ctx context.Context, q db.Querier, studentID int, prior *priorEvent,
	typ eventType, clubID *int,
) (RegistrationResult, error) {
	if err := assertSameRequest(prior, typ, clubID); err != nil {
		return RegistrationResult{}, err
	}
	reg, err := FindRegistration(ctx, q, prior.roundID, studentID)
	if err != nil {
		return RegistrationResult{}, err
	}
	return RegistrationResult{Outcome: Replayed, RoundID: prior.roundID, ClubID: prior.clubID,
		Registration: reg}, nil
}

type seatAttempt struct {
	roundID   int
	isOpen    bool
	createdAt *time.Time
}

var attemptSeatSQL = `WITH target AS (` + visibleClubTarget("$1", "$2") + `),
     inserted AS (
       INSERT INTO registrations (round_id, student_id, club_id)
       SELECT round_id, $2, club_id FROM target WHERE is_open
       ON CONFLICT (round_id, student_id) DO NOTHING
       RETURNING created_at
     )
     SELECT t.round_id, t.is_open, i.created_at
     FROM target t
     LEFT JOIN inserted i ON true`

// attemptSeat is one statement, one statement_timestamp(): the club must be in the round the
// student is shown (own grade, picked like the reads pick it) and that round must be open now;
// only then is the row inserted. nil = the student may not see this club, which answers 404
// exactly like a club that does not exist. ON CONFLICT DO NOTHING lets the UNIQUE decide
// "already registered" without aborting the transaction; the caller then reads which club the
// student holds.
func attemptSeat(ctx context.Context, q db.Querier, studentID, clubID int) (*seatAttempt, error) {
	var a seatAttempt
	err := q.QueryRow(ctx, attemptSeatSQL, clubID, studentID).Scan(&a.roundID, &a.isOpen, &a.createdAt)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("attempt seat in club %d: %w", clubID, err)
	}
	return &a, nil
}

// takeSeat is the seat itself. ok false = full, or free but with a waitlist; either way
// club_full, and the caller's error rolls back the registration inserted before it.
func takeSeat(ctx context.Context, q db.Querier, roundID, clubID int) (code, name string, ok bool, err error) {
	err = q.QueryRow(ctx,
		`UPDATE clubs SET registered = registered + 1
     WHERE id = $1 AND round_id = $2 AND registered < capacity AND `+noWaitlist+`
     RETURNING club_code, name`, clubID, roundID).Scan(&code, &name)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", "", false, nil
	case err != nil:
		return "", "", false, fmt.Errorf("take a seat in club %d: %w", clubID, err)
	}
	return code, name, true, nil
}

// Register takes a seat in a club. The order of answers, each decided under the round lock: 404
// unknown club → replay (200) / 409 idempotency_key_reused → 403 student_profile_missing → 404
// club the student is not shown → 200 already_held → 409 round_not_open → 403 queue_required
// (the gate) → 409 already_registered → 409 club_full.
func Register(ctx context.Context, q db.Querier, in Request, gate AdmissionGate) (RegistrationResult, error) {
	held, ok, err := roundlock.RoundOfClub(ctx, q, in.ClubID)
	if err != nil {
		return RegistrationResult{}, err
	}
	if !ok {
		return RegistrationResult{}, errClubNotFound()
	}
	roundID := held.RoundID()

	prior, err := findPriorEvent(ctx, q, in.StudentID, in.IdempotencyKey)
	if err != nil {
		return RegistrationResult{}, err
	}
	if prior != nil {
		return replayRegistration(ctx, q, in.StudentID, prior, eventRegister, intPtr(in.ClubID))
	}

	if err := lockStudentProfile(ctx, q, in.StudentID); err != nil {
		return RegistrationResult{}, err
	}
	attempt, err := attemptSeat(ctx, q, in.StudentID, in.ClubID)
	if err != nil {
		return RegistrationResult{}, err
	}
	if attempt == nil {
		return RegistrationResult{}, errClubNotFound()
	}

	// Nothing inserted: the window is closed, or the student already holds a seat in the round.
	var current *Registration
	if attempt.createdAt == nil {
		if current, err = FindRegistration(ctx, q, roundID, in.StudentID); err != nil {
			return RegistrationResult{}, err
		}
	}
	// The same club again (a retry with a new key): the README's idempotent same-club case. It
	// writes nothing, so it is answered even outside the window.
	if current != nil && current.Club.ID == in.ClubID {
		return RegistrationResult{Outcome: AlreadyHeld, RoundID: roundID, ClubID: intPtr(in.ClubID),
			Registration: current}, nil
	}
	if !attempt.isOpen {
		return RegistrationResult{}, apperr.New(apperr.RoundNotOpen)
	}
	if err := gate(ctx, q, roundID); err != nil {
		return RegistrationResult{}, err
	}
	if attempt.createdAt == nil {
		if current != nil {
			return RegistrationResult{}, apperr.New(apperr.AlreadyRegistered)
		}
		// Under the round lock the insert can only skip a row that is there to be read.
		return RegistrationResult{}, errors.New("registration insert skipped without a conflicting row")
	}

	code, name, seated, err := takeSeat(ctx, q, roundID, in.ClubID)
	if err != nil {
		return RegistrationResult{}, err
	}
	if !seated {
		return RegistrationResult{}, apperr.New(apperr.ClubFull)
	}
	if err := insertEvent(ctx, q, eventInput{roundID: roundID, studentID: in.StudentID,
		clubID: in.ClubID, eventType: eventRegister, key: in.IdempotencyKey}); err != nil {
		return RegistrationResult{}, err
	}
	return RegistrationResult{
		Outcome: Registered,
		RoundID: roundID,
		ClubID:  intPtr(in.ClubID),
		// Built from what the statements returned rather than read again: this is the hot path,
		// and a seat just taken by the student's own register was not a promotion.
		Registration: &Registration{
			Club:         ClubRef{ID: in.ClubID, ClubCode: code, Name: name},
			RegisteredAt: jstime.Of(*attempt.createdAt),
		},
	}, nil
}

// attemptCancel is one statement, one statement_timestamp(), as for register: the row is
// deleted only while the round is open. A round that is gone reads as not open.
func attemptCancel(ctx context.Context, q db.Querier, roundID, studentID int) (isOpen bool, clubID *int, err error) {
	err = q.QueryRow(ctx,
		`WITH target AS (
       SELECT statement_timestamp() >= opens_at
                AND statement_timestamp() < closes_at AS is_open
       FROM rounds
       WHERE id = $1
     ),
     deleted AS (
       DELETE FROM registrations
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
		return false, nil, fmt.Errorf("attempt cancel in round %d: %w", roundID, err)
	}
	return isOpen, clubID, nil
}

// lockShownRound picks the round the student is shown with the DB clock, like the window check,
// so both use one clock, and locks it. The pick happens before the lock (its id is the lock
// key), and the window is checked again by the writing statement once the lock is held. ok false
// = the grade has no round at all (nothing locked).
func lockShownRound(ctx context.Context, q db.Querier, studentID int) (held roundlock.Held, ok bool, err error) {
	grade, err := FindStudentGrade(ctx, q, studentID)
	if err != nil {
		return roundlock.Held{}, false, err
	}
	now, err := db.Now(ctx, q)
	if err != nil {
		return roundlock.Held{}, false, err
	}
	round, err := SelectStudentRound(ctx, q, grade, now)
	if err != nil || round == nil {
		return roundlock.Held{}, false, err
	}
	held, err = roundlock.Round(ctx, q, round.ID)
	if err != nil {
		return roundlock.Held{}, false, err
	}
	return held, true, nil
}

// Cancel gives back the student's seat in the round they are shown. Order: 403
// student_profile_missing (the round pick needs the grade) → replay (200) / 409
// idempotency_key_reused → 409 round_not_open (no round at all, or outside the window) → 409
// not_registered → delete, then promote the freed seat.
func Cancel(ctx context.Context, q db.Querier, studentID int, key string) (RegistrationResult, error) {
	held, hasRound, err := lockShownRound(ctx, q, studentID)
	if err != nil {
		return RegistrationResult{}, err
	}

	prior, err := findPriorEvent(ctx, q, studentID, key)
	if err != nil {
		return RegistrationResult{}, err
	}
	if prior != nil {
		return replayRegistration(ctx, q, studentID, prior, eventCancel, nil)
	}

	// No round at all for the grade: nothing can be open.
	if !hasRound {
		return RegistrationResult{}, apperr.New(apperr.RoundNotOpen)
	}
	roundID := held.RoundID()
	isOpen, clubID, err := attemptCancel(ctx, q, roundID, studentID)
	switch {
	case err != nil:
		return RegistrationResult{}, err
	case !isOpen:
		return RegistrationResult{}, apperr.New(apperr.RoundNotOpen)
	case clubID == nil:
		return RegistrationResult{}, apperr.New(apperr.NotRegistered)
	}

	if err := releaseSeat(ctx, q, roundID, *clubID); err != nil {
		return RegistrationResult{}, err
	}
	if err := insertEvent(ctx, q, eventInput{roundID: roundID, studentID: studentID,
		clubID: *clubID, eventType: eventCancel, key: key}); err != nil {
		return RegistrationResult{}, err
	}
	promotions, err := Promote(ctx, q, held, studentID)
	if err != nil {
		return RegistrationResult{}, err
	}
	// Usually nil; a cascade may have handed the student the club they were waiting for.
	reg, err := FindRegistration(ctx, q, roundID, studentID)
	if err != nil {
		return RegistrationResult{}, err
	}
	return RegistrationResult{Outcome: Cancelled, RoundID: roundID, ClubID: clubID,
		Registration: reg, Promotions: promotions}, nil
}

type changeAttempt struct {
	roundID    int
	isOpen     bool
	fromClubID *int
	seated     bool
}

var attemptChangeSQL = `WITH target AS (` + visibleClubTarget("$1", "$2") + `),
     held AS (
       SELECT reg.club_id
       FROM registrations reg
       JOIN target t ON reg.round_id = t.round_id
       WHERE reg.student_id = $2
     ),
     seated AS (
       UPDATE clubs SET registered = registered + 1
       FROM target t
       WHERE clubs.id = t.club_id
         AND clubs.round_id = t.round_id
         AND t.is_open
         AND EXISTS (SELECT 1 FROM held h WHERE h.club_id <> t.club_id)
         AND clubs.registered < clubs.capacity
         AND ` + noWaitlist + `
       RETURNING clubs.id
     )
     SELECT t.round_id, t.is_open, h.club_id AS from_club_id, s.id IS NOT NULL AS seated
     FROM target t
     LEFT JOIN held h ON true
     LEFT JOIN seated s ON true`

// attemptChange is one statement, one statement_timestamp(), like attemptSeat: the club must be
// in the round the student is shown, the round open, the student registered there in another
// club, and the club with a free seat and nobody on its waitlist (no jumping the queue, as for
// register). Only then is the seat taken. nil = 404, as for register. The other columns say
// which condition failed when no seat was taken.
func attemptChange(ctx context.Context, q db.Querier, studentID, clubID int) (*changeAttempt, error) {
	var a changeAttempt
	err := q.QueryRow(ctx, attemptChangeSQL, clubID, studentID).
		Scan(&a.roundID, &a.isOpen, &a.fromClubID, &a.seated)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("attempt change to club %d: %w", clubID, err)
	}
	return &a, nil
}

// Change moves the student's seat to another club (README Phase 2 "เปลี่ยนชุมนุมแบบ atomic"):
// one transaction that takes the new seat, gives back the old one, moves the registration row
// and logs one change event. The order of answers, each decided under the round lock:
//
//	404 unknown club → replay (200) / 409 idempotency_key_reused → 403 student_profile_missing
//	→ 404 club the student is not shown → 200 already_held (the club they hold; written nothing,
//	so answered even outside the window, like register) → 409 round_not_open → 403
//	queue_required (the gate) → 409 not_registered → 409 club_full.
//
// round_not_open before not_registered and club_full matches register and cancel: outside the
// window the answer is always "not open", whatever the student holds.
//
// The new seat is taken before the old one is given back, so the student never stands without a
// seat. The cost: two students in two full clubs who want to swap both get club_full, because
// neither seat is free at the moment the other asks. That is the README rule "the new club full
// = stay where you are"; a swap is a cancel and a register (or the waitlist).
func Change(ctx context.Context, q db.Querier, in Request, gate AdmissionGate) (RegistrationResult, error) {
	held, ok, err := roundlock.RoundOfClub(ctx, q, in.ClubID)
	if err != nil {
		return RegistrationResult{}, err
	}
	if !ok {
		return RegistrationResult{}, errClubNotFound()
	}
	roundID := held.RoundID()

	prior, err := findPriorEvent(ctx, q, in.StudentID, in.IdempotencyKey)
	if err != nil {
		return RegistrationResult{}, err
	}
	if prior != nil {
		return replayRegistration(ctx, q, in.StudentID, prior, eventChange, intPtr(in.ClubID))
	}

	if err := lockStudentProfile(ctx, q, in.StudentID); err != nil {
		return RegistrationResult{}, err
	}
	attempt, err := attemptChange(ctx, q, in.StudentID, in.ClubID)
	if err != nil {
		return RegistrationResult{}, err
	}
	if attempt == nil {
		return RegistrationResult{}, errClubNotFound()
	}

	if attempt.fromClubID != nil && *attempt.fromClubID == in.ClubID {
		reg, err := FindRegistration(ctx, q, roundID, in.StudentID)
		if err != nil {
			return RegistrationResult{}, err
		}
		return RegistrationResult{Outcome: AlreadyHeld, RoundID: roundID, ClubID: intPtr(in.ClubID),
			Registration: reg}, nil
	}
	if !attempt.isOpen {
		return RegistrationResult{}, apperr.New(apperr.RoundNotOpen)
	}
	// The statement may have taken the new seat already; a refusal rolls it back.
	if err := gate(ctx, q, roundID); err != nil {
		return RegistrationResult{}, err
	}
	if attempt.fromClubID == nil {
		return RegistrationResult{}, apperr.New(apperr.NotRegistered)
	}
	if !attempt.seated {
		return RegistrationResult{}, apperr.New(apperr.ClubFull)
	}

	fromClubID := *attempt.fromClubID
	if err := releaseSeat(ctx, q, roundID, fromClubID); err != nil {
		return RegistrationResult{}, err
	}
	if err := moveRegistration(ctx, q, roundID, in.StudentID, fromClubID, in.ClubID); err != nil {
		return RegistrationResult{}, err
	}
	if err := insertEvent(ctx, q, eventInput{roundID: roundID, studentID: in.StudentID,
		clubID: in.ClubID, fromClubID: intPtr(fromClubID), eventType: eventChange,
		key: in.IdempotencyKey}); err != nil {
		return RegistrationResult{}, err
	}
	// The old club has a free seat now; its waiters (and, through a cascade, maybe the student's
	// own waitlist entry) move up in this same transaction.
	promotions, err := Promote(ctx, q, held, in.StudentID)
	if err != nil {
		return RegistrationResult{}, err
	}
	reg, err := FindRegistration(ctx, q, roundID, in.StudentID)
	if err != nil {
		return RegistrationResult{}, err
	}
	return RegistrationResult{Outcome: Changed, RoundID: roundID, ClubID: intPtr(in.ClubID),
		FromClubID: intPtr(fromClubID), Registration: reg, Promotions: promotions}, nil
}
