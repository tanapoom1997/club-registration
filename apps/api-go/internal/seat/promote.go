package seat

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/roundlock"
)

// The promote engine (README Phase 2 "กติกา waitlist" rules 4–6, waitlist-promote.ts). Whoever
// frees a seat in a round that has not closed calls it at the end of their own transaction,
// after their own event, while still holding the round lock they took first; it takes no lock of
// its own, and the roundlock.Held it requires is the proof. The callers: a student's cancel and
// change, an admin club edit that sends a capacity, an admin round edit (which may reopen a
// closed round), an admin's move or remove of a student, and the import commit, once per round
// it locked.
//
// One loop, until a pass promotes nobody:
//
//  1. Pick the oldest entry, by (created_at, id), among the round's clubs that have a free seat,
//     and delete it in the same statement. Only until the round closes by the DB clock
//     (statement_timestamp() of that statement; a closed round promotes nobody, rule 6) and
//     only an entry whose student is still in the round's grade. An upcoming round promotes too:
//     entries exist there only if an admin moved an opened round back to upcoming, and when it
//     opens by the clock no write runs the engine, so a free seat left beside a queue would stay
//     until the next cancel or admin edit (README open item 18). Every pass deletes the entry it
//     promotes, so the loop ends after at most as many passes as there are entries.
//  2. Take the seat (+1, guarded by registered < capacity).
//  3. A student who holds another club in the round is moved like a change: their old seat is
//     given back (-1) and their one registrations row moves to the new club. That old club now
//     has a free seat, so the next pass may promote its oldest waiter: the cascade (rule 5). A
//     student with no club gets a new registrations row.
//  4. One waitlist_promote event: club_id = the new club, from_club_id = the club left (or
//     NULL), actor_id = whoever freed the first seat (a cascade has no request of its own), and
//     no idempotency key: the request's own event carries it, and UNIQUE (actor_id,
//     idempotency_key) treats NULL keys as distinct.
//
// The grade check needs no row lock on student_profiles: an import commit that could move the
// student to another grade holds the lock of every round that has not closed yet, this round
// included until it closes, so it cannot run in between. It is a backstop: the import refuses to
// change the grade of a student with an entry in such a round, and a round edit refuses to
// reopen a closed round holding an entry of a student moved since, so in a round that has not
// closed every entry is in the round's grade.

type pickedEntry struct {
	studentID  int
	clubID     int
	heldClubID *int
}

// pickNextEntry: for each club with a free seat, the oldest eligible entry through the
// (club_id, round_id, created_at, id) index; then the oldest of those. A round has few clubs with
// free seats and waiters at once (normally the one just freed), so this reads a handful of rows.
func pickNextEntry(ctx context.Context, q db.Querier, roundID int) (*pickedEntry, error) {
	var e pickedEntry
	err := q.QueryRow(ctx,
		`WITH next AS (
       SELECT first.id
       FROM rounds r
       JOIN clubs c ON c.round_id = r.id AND c.registered < c.capacity
       CROSS JOIN LATERAL (
         SELECT w.id, w.created_at
         FROM waitlist_entries w
         JOIN student_profiles sp ON sp.user_id = w.student_id AND sp.grade = r.grade
         WHERE w.club_id = c.id AND w.round_id = c.round_id
         ORDER BY w.created_at, w.id
         LIMIT 1
       ) first
       WHERE r.id = $1
         AND statement_timestamp() < r.closes_at
       ORDER BY first.created_at, first.id
       LIMIT 1
     )
     DELETE FROM waitlist_entries w
     USING next
     WHERE w.id = next.id
     RETURNING w.student_id, w.club_id,
       (SELECT reg.club_id FROM registrations reg
        WHERE reg.round_id = w.round_id AND reg.student_id = w.student_id) AS held_club_id`,
		roundID).Scan(&e.studentID, &e.clubID, &e.heldClubID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("pick the next waitlist entry of round %d: %w", roundID, err)
	}
	return &e, nil
}

// takePromotedSeat has no waitlist condition, unlike register's seat: the student promoted is
// the head of this very queue. The pick saw the free seat under the round lock, so no row
// cannot happen.
func takePromotedSeat(ctx context.Context, q db.Querier, roundID, clubID int) error {
	tag, err := q.Exec(ctx,
		`UPDATE clubs SET registered = registered + 1
     WHERE id = $1 AND round_id = $2 AND registered < capacity`, clubID, roundID)
	switch {
	case err != nil:
		return fmt.Errorf("take a promoted seat in club %d: %w", clubID, err)
	case tag.RowsAffected() != 1:
		return errors.New("promoted into a club without a free seat")
	}
	return nil
}

func promoteOne(ctx context.Context, q db.Querier, roundID int, e *pickedEntry) (Promotion, error) {
	// Every writer keeps a student off the waitlist of the club they hold (join refuses it,
	// register and change refuse a club with waiters, and an admin's assign ends the entry of the
	// club it seats the student in), so this is a broken invariant, not a case.
	if e.heldClubID != nil && *e.heldClubID == e.clubID {
		return Promotion{}, errors.New("waitlist entry for the club the student holds")
	}
	if err := takePromotedSeat(ctx, q, roundID, e.clubID); err != nil {
		return Promotion{}, err
	}
	if e.heldClubID == nil {
		if _, err := q.Exec(ctx,
			"INSERT INTO registrations (round_id, student_id, club_id) VALUES ($1, $2, $3)",
			roundID, e.studentID, e.clubID); err != nil {
			return Promotion{}, fmt.Errorf("insert promoted registration: %w", err)
		}
	} else {
		if err := releaseSeat(ctx, q, roundID, *e.heldClubID); err != nil {
			return Promotion{}, err
		}
		if err := moveRegistration(ctx, q, roundID, e.studentID, *e.heldClubID, e.clubID); err != nil {
			return Promotion{}, err
		}
	}
	return Promotion{StudentID: e.studentID, ClubID: e.clubID, FromClubID: e.heldClubID}, nil
}

func insertPromoteEvent(ctx context.Context, q db.Querier, roundID, actorID int, p Promotion) error {
	if _, err := q.Exec(ctx,
		`INSERT INTO registration_events
       (round_id, student_id, club_id, from_club_id, event_type, actor_id, idempotency_key)
     VALUES ($1, $2, $3, $4, 'waitlist_promote', $5, NULL)`,
		roundID, p.StudentID, p.ClubID, p.FromClubID, actorID); err != nil {
		return fmt.Errorf("insert waitlist_promote event: %w", err)
	}
	return nil
}

// Promote hands every free seat of the held round to the head of its club's waitlist, cascading,
// with actorID as the actor of every promotion. It never locks: held proves the caller's
// transaction already holds the round's lock, and q must be that transaction.
func Promote(ctx context.Context, q db.Querier, held roundlock.Held, actorID int) ([]Promotion, error) {
	roundID := held.RoundID()
	var promotions []Promotion
	for {
		entry, err := pickNextEntry(ctx, q, roundID)
		if err != nil {
			return nil, err
		}
		if entry == nil {
			return promotions, nil
		}
		promotion, err := promoteOne(ctx, q, roundID, entry)
		if err != nil {
			return nil, err
		}
		if err := insertPromoteEvent(ctx, q, roundID, actorID, promotion); err != nil {
			return nil, err
		}
		promotions = append(promotions, promotion)
	}
}
