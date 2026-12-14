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
)

// What a student sees of their own grade's round (student-round.ts). Every function takes the
// student id from the caller, which takes it from the session; nothing here accepts a grade or a
// round from a client. Club rows never carry advisors' contact columns (see advisorNamesJoin).

// RoundStatus is a round's status by the clock (roundStatusSchema).
type RoundStatus string

// The statuses.
const (
	Upcoming RoundStatus = "upcoming"
	Open     RoundStatus = "open"
	Closed   RoundStatus = "closed"
)

// StatusAt is the round's status at now, from its half-open window [opensAt, closesAt). The
// Node api compares millisecond Dates, so the three are compared at that precision.
func StatusAt(opensAt, closesAt, now time.Time) RoundStatus {
	now = now.Truncate(time.Millisecond)
	switch {
	case now.Before(opensAt.Truncate(time.Millisecond)):
		return Upcoming
	case now.Before(closesAt.Truncate(time.Millisecond)):
		return Open
	}
	return Closed
}

// Round is the round a student is shown (studentRoundSchema): the admin round minus what only
// admins need. HasQueue is all a student learns of the queue setting: false = max_active NULL.
type Round struct {
	ID       int         `json:"id"`
	Term     string      `json:"term"`
	Grade    int         `json:"grade"`
	OpensAt  jstime.Time `json:"opensAt"`
	ClosesAt jstime.Time `json:"closesAt"`
	Status   RoundStatus `json:"status"`
	HasQueue bool        `json:"hasQueue"`
}

// Club is a club of the round as a student sees it (studentClubSchema): advisors by name only.
type Club struct {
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

// RoundResponse is GET /api/student/round (studentRoundResponseSchema). Round nil = the student's
// grade has no round at all, and the rest is nil too.
type RoundResponse struct {
	Round        *Round        `json:"round"`
	Registration *Registration `json:"registration"`
	Waitlist     *Waitlist     `json:"waitlist"`
	AdminChange  *AdminChange  `json:"adminChange"`
}

// ClubsResponse is GET /api/student/clubs (studentClubsResponseSchema).
type ClubsResponse struct {
	RoundResponse
	Clubs []Club `json:"clubs"`
}

// FindStudentGrade is the student's grade. Every account the import creates gets a profile in
// the same transaction, so a student without one was made some other way. Such an account
// cannot register at all (registrations reference student_profiles), so it gets a distinct 403
// that tells the student to ask an admin, instead of round null, which would claim their grade
// simply has no round.
func FindStudentGrade(ctx context.Context, q db.Querier, studentID int) (int, error) {
	var grade int
	err := q.QueryRow(ctx, "SELECT grade FROM student_profiles WHERE user_id = $1", studentID).
		Scan(&grade)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return 0, apperr.New(apperr.StudentProfileMissing)
	case err != nil:
		return 0, fmt.Errorf("read grade of student %d: %w", studentID, err)
	}
	return grade, nil
}

// roundSelectionOrder picks exactly one round of the grade, or none: the one open at `at`; else
// the upcoming one that opens soonest; else the one that closed last, so a student can still see
// their result. Ties only happen when an admin lets two terms' windows overlap; then the open
// round closing soonest wins (the most urgent), and id keeps the choice stable. The window is
// half-open, as in StatusAt. `at` and `alias` are always constants in this package (a parameter
// placeholder or a DB clock function, and a table alias), never input. Writes use the same order
// with the DB clock, so a student can only write to the round they are shown.
func roundSelectionOrder(at, alias string) string {
	return `
  CASE
    WHEN ` + at + ` < ` + alias + `.opens_at THEN 1
    WHEN ` + at + ` < ` + alias + `.closes_at THEN 0
    ELSE 2
  END,
  CASE WHEN ` + at + ` < ` + alias + `.opens_at THEN ` + alias + `.opens_at END,
  CASE WHEN ` + at + ` >= ` + alias + `.closes_at THEN ` + alias + `.closes_at END DESC,
  ` + alias + `.closes_at,
  ` + alias + `.id`
}

var selectStudentRoundSQL = `SELECT r.id, r.term, r.grade, r.opens_at, r.closes_at,
            r.max_active IS NOT NULL AS has_queue
     FROM rounds r
     WHERE r.grade = $1
     ORDER BY ` + roundSelectionOrder("$2::timestamptz", "r") + `
     LIMIT 1`

// SelectStudentRound is the round of grade a student is shown at now, or nil. now is cut to the
// millisecond first: the Node api passes a millisecond Date as $2, and the pick at a window edge
// must be the same on both.
func SelectStudentRound(ctx context.Context, q db.Querier, grade int, now time.Time) (*Round, error) {
	now = now.Truncate(time.Millisecond)
	var r Round
	var opensAt, closesAt time.Time
	err := q.QueryRow(ctx, selectStudentRoundSQL, grade, now).
		Scan(&r.ID, &r.Term, &r.Grade, &opensAt, &closesAt, &r.HasQueue)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("select round of grade %d: %w", grade, err)
	}
	r.OpensAt, r.ClosesAt = jstime.Of(opensAt), jstime.Of(closesAt)
	r.Status = StatusAt(opensAt, closesAt, now)
	return &r, nil
}

// FindRegistration is the one source of a registration in every answer, reads and writes alike.
// promotedFromWaitlist comes from the event log: the student's latest event in the round that
// moved one of their seats (anything but a waitlist join or leave) is a waitlist_promote. Events
// are ordered by id, not created_at: a cancel and the promotions it causes share one transaction
// and so one now().
func FindRegistration(ctx context.Context, q db.Querier, roundID, studentID int) (*Registration, error) {
	var reg Registration
	var createdAt time.Time
	err := q.QueryRow(ctx,
		`SELECT c.id AS club_id, c.club_code, c.name AS club_name, r.created_at,
            COALESCE((
              SELECT e.event_type = 'waitlist_promote'
              FROM registration_events e
              WHERE e.round_id = r.round_id AND e.student_id = r.student_id
                AND e.event_type NOT IN ('waitlist_join', 'waitlist_leave')
              ORDER BY e.id DESC
              LIMIT 1
            ), false) AS promoted_from_waitlist
     FROM registrations r
     JOIN clubs c ON c.id = r.club_id
     WHERE r.round_id = $1 AND r.student_id = $2`, roundID, studentID).
		Scan(&reg.Club.ID, &reg.Club.ClubCode, &reg.Club.Name, &createdAt, &reg.PromotedFromWaitlist)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("read registration in round %d: %w", roundID, err)
	}
	reg.RegisteredAt = jstime.Of(createdAt)
	return &reg, nil
}

// FindWaitlist is the student's waitlist entry in the round, if any. Queue order is
// (created_at, id) everywhere (README Phase 2): position = 1 + the entries of the same club
// ordered before this one, read with the (club_id, round_id, created_at, id) index.
func FindWaitlist(ctx context.Context, q db.Querier, roundID, studentID int) (*Waitlist, error) {
	var w Waitlist
	var createdAt time.Time
	err := q.QueryRow(ctx,
		`SELECT c.id AS club_id, c.club_code, c.name AS club_name, w.created_at,
            1 + (
              SELECT count(*)::int FROM waitlist_entries a
              WHERE a.club_id = w.club_id AND a.round_id = w.round_id
                AND (a.created_at, a.id) < (w.created_at, w.id)
            ) AS position
     FROM waitlist_entries w
     JOIN clubs c ON c.id = w.club_id
     WHERE w.round_id = $1 AND w.student_id = $2`, roundID, studentID).
		Scan(&w.Club.ID, &w.Club.ClubCode, &w.Club.Name, &createdAt, &w.Position)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("read waitlist entry in round %d: %w", roundID, err)
	}
	w.JoinedAt = jstime.Of(createdAt)
	return &w, nil
}

// FindAdminChange is what an admin last did to the student in the round (README Phase 4, P3),
// from the event log like promotedFromWaitlist: the student's latest event in the round of any
// type, by id (one transaction's events share created_at), and only then whether it is an
// admin's seat, move, removal or waitlist removal. The order matters: picking the latest admin
// event instead would keep the notice after the student's own register, cancel, change, join or
// leave, by which time they know their state. A waitlist_promote is never one, whoever freed the
// seat: promotedFromWaitlist tells it. A waitlist_leave is the admin's only when someone other
// than the student wrote it; admin_* events always have an admin actor, but the check costs
// nothing. The actor is compared in SQL and never selected, so no admin id, name or login can
// reach the answer.
func FindAdminChange(ctx context.Context, q db.Querier, roundID, studentID int) (*AdminChange, error) {
	var eventType string
	var createdAt time.Time
	var club ClubRef
	var fromID *int
	var fromCode, fromName *string
	err := q.QueryRow(ctx,
		`SELECT e.event_type, e.created_at,
            c.id AS club_id, c.club_code, c.name AS club_name,
            f.id AS from_club_id, f.club_code AS from_club_code, f.name AS from_club_name
     FROM (
       SELECT event_type, club_id, from_club_id, actor_id, student_id, created_at
       FROM registration_events
       WHERE round_id = $1 AND student_id = $2
       ORDER BY id DESC
       LIMIT 1
     ) e
     JOIN clubs c ON c.id = e.club_id
     LEFT JOIN clubs f ON f.id = e.from_club_id
     WHERE e.actor_id <> e.student_id
       AND e.event_type IN ('admin_assign', 'admin_remove', 'waitlist_leave')`,
		roundID, studentID).
		Scan(&eventType, &createdAt, &club.ID, &club.ClubCode, &club.Name, &fromID, &fromCode,
			&fromName)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("read admin change in round %d: %w", roundID, err)
	}
	change := AdminChange{Club: club, At: jstime.Of(createdAt)}
	switch eventType {
	case "admin_assign":
		change.Kind = Assigned
		// The club an admin_assign moved the student from: all three set, or (a fresh seat) none.
		if fromID != nil && fromCode != nil && fromName != nil {
			change.Kind = Moved
			change.FromClub = &ClubRef{ID: *fromID, ClubCode: *fromCode, Name: *fromName}
		}
	case "admin_remove":
		change.Kind = Removed
	default: // waitlist_leave, the only other type the query lets through
		change.Kind = WaitlistRemoved
	}
	return &change, nil
}

// advisorNamesJoin joins the names of club c's advisors, in insertion order as on the admin
// list, as advisor_names.names (NULL when there are none). The contact columns are deliberately
// not selected, so they cannot leak into a student's list even through a later change to its
// mapping.
const advisorNamesJoin = `
  LEFT JOIN LATERAL (
    SELECT array_agg(ca.full_name ORDER BY ca.id) AS names
    FROM club_advisors ca
    WHERE ca.club_id = c.id
  ) advisor_names ON true`

func listClubs(ctx context.Context, q db.Querier, roundID int) ([]Club, error) {
	rows, err := q.Query(ctx,
		`SELECT c.id, c.club_code, c.name, c.description, c.capacity, c.registered,
            COALESCE(advisor_names.names, '{}') AS advisor_names,
            (SELECT count(*)::int FROM waitlist_entries w
             WHERE w.club_id = c.id AND w.round_id = c.round_id) AS waitlist_count
     FROM clubs c
     `+advisorNamesJoin+`
     WHERE c.round_id = $1
     ORDER BY c.club_code, c.id`, roundID)
	if err != nil {
		return nil, fmt.Errorf("list clubs of round %d: %w", roundID, err)
	}
	clubs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Club, error) {
		var c Club
		err := row.Scan(&c.ID, &c.ClubCode, &c.Name, &c.Description, &c.Capacity, &c.Registered,
			&c.AdvisorNames, &c.WaitlistCount)
		c.Remaining = c.Capacity - c.Registered
		if c.AdvisorNames == nil {
			c.AdvisorNames = []string{}
		}
		return c, err
	})
	if err != nil {
		return nil, fmt.Errorf("list clubs of round %d: %w", roundID, err)
	}
	return clubs, nil
}

func readSelection(ctx context.Context, q db.Querier, studentID int, now time.Time) (RoundResponse, error) {
	grade, err := FindStudentGrade(ctx, q, studentID)
	if err != nil {
		return RoundResponse{}, err
	}
	round, err := SelectStudentRound(ctx, q, grade, now)
	if err != nil || round == nil {
		return RoundResponse{}, err
	}
	resp := RoundResponse{Round: round}
	if resp.Registration, err = FindRegistration(ctx, q, round.ID, studentID); err != nil {
		return RoundResponse{}, err
	}
	if resp.Waitlist, err = FindWaitlist(ctx, q, round.ID, studentID); err != nil {
		return RoundResponse{}, err
	}
	if resp.AdminChange, err = FindAdminChange(ctx, q, round.ID, studentID); err != nil {
		return RoundResponse{}, err
	}
	return resp, nil
}

// ReadStudentRound runs in one read-only snapshot, so the round, the student's registration,
// their waitlist place and what an admin last did all describe the same moment, even while
// others write. The round is picked, and its status decided, by the DB clock, as the writes and
// the queue's join pick it: the web joins the queue when this says open, and the club list's
// gate asks for a ticket when it says open, so the three must never disagree about "open" at a
// window edge.
func ReadStudentRound(ctx context.Context, pool *db.Pool, studentID int) (RoundResponse, error) {
	var resp RoundResponse
	err := db.WithReadOnlySnapshot(ctx, pool, func(tx pgx.Tx) error {
		now, err := db.Now(ctx, tx)
		if err != nil {
			return err
		}
		resp, err = readSelection(ctx, tx, studentID, now)
		return err
	})
	return resp, err
}

// ListStudentClubs is what a queue turn is for (README Phase 3, decision 1): while the round is
// open by that same DB clock, gate must pass (403 queue_required without a live admitted
// ticket). An upcoming or closed round, or none at all, is listed to anyone: nothing can be taken
// from it. So is a round without a queue (max_active NULL): hasQueue comes from the same
// REPEATABLE READ snapshot as the gate's own read of max_active, so the answer's hasQueue and
// whether the list was gated always agree, whatever an admin commits meanwhile.
func ListStudentClubs(ctx context.Context, pool *db.Pool, studentID int, gate AdmissionGate) (ClubsResponse, error) {
	var resp ClubsResponse
	err := db.WithReadOnlySnapshot(ctx, pool, func(tx pgx.Tx) error {
		now, err := db.Now(ctx, tx)
		if err != nil {
			return err
		}
		selection, err := readSelection(ctx, tx, studentID, now)
		if err != nil {
			return err
		}
		resp = ClubsResponse{RoundResponse: selection, Clubs: []Club{}}
		if selection.Round == nil {
			return nil
		}
		if selection.Round.Status == Open && selection.Round.HasQueue {
			if err := gate(ctx, tx, selection.Round.ID); err != nil {
				return err
			}
		}
		resp.Clubs, err = listClubs(ctx, tx, selection.Round.ID)
		return err
	})
	return resp, err
}
