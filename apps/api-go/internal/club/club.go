// Package club is the admin's clubs (apps/api/src/services/clubs.ts): a round's clubs with their
// advisors' contacts, and an admin's edit of a club's name, description and capacity. Responses
// carry advisors' contact details, so nothing here logs.
package club

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/round"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/roundlock"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seat"
)

// The unnamed table CHECK (registered >= 0 AND registered <= capacity) of the initial migration.
const registeredWithinCapacityCheck = "clubs_check"

// Advisor is a club's advisor with their contacts (clubAdvisorSchema): personal data, so only
// admin routes return it.
type Advisor struct {
	ID       int     `json:"id"`
	FullName string  `json:"fullName"`
	Phone    *string `json:"phone"`
	Email    *string `json:"email"`
	LineID   *string `json:"lineId"`
}

// Club is a club as an admin sees it (adminClubSchema), in the schema's key order. Description is
// plain text an admin wrote; the web app renders it as text, never as HTML.
type Club struct {
	ID          int    `json:"id"`
	RoundID     int    `json:"roundId"`
	ClubCode    string `json:"clubCode"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Capacity    int    `json:"capacity"`
	Registered  int    `json:"registered"`
	Remaining   int    `json:"remaining"`
	// WaitlistCount is how many wait for the club now; who they are is another route's (G6).
	WaitlistCount int       `json:"waitlistCount"`
	Advisors      []Advisor `json:"advisors"`
}

// RoundClubs is GET /api/admin/rounds/:roundId/clubs (roundClubsResponseSchema): the round comes
// along so a poll also refreshes its status and totals.
type RoundClubs struct {
	Round round.Round `json:"round"`
	Clubs []Club      `json:"clubs"`
}

// Changes is a club edit (updateClubRequestSchema, already trimmed and checked): nil leaves a
// field as stored.
type Changes struct {
	Name        *string
	Description *string
	Capacity    *int
}

// advisorRow is an advisor as json_build_object writes it.
type advisorRow struct {
	ID       int     `json:"id"`
	FullName string  `json:"full_name"`
	Phone    *string `json:"phone"`
	Email    *string `json:"email"`
	LineID   *string `json:"line_id"`
}

// selectWithAdvisors lists advisors in insertion order, which is the order of the imported file.
// filter is always a constant of this package, never input.
func selectWithAdvisors(filter string) string {
	return `
  SELECT c.id, c.round_id, c.club_code, c.name, c.description, c.capacity, c.registered,
         COALESCE(a.advisors, '[]'::json) AS advisors,
         (SELECT count(*)::int FROM waitlist_entries w
          WHERE w.club_id = c.id AND w.round_id = c.round_id) AS waitlist_count
  FROM clubs c
  LEFT JOIN LATERAL (
    SELECT json_agg(
             json_build_object(
               'id', ca.id, 'full_name', ca.full_name, 'phone', ca.phone,
               'email', ca.email, 'line_id', ca.line_id
             ) ORDER BY ca.id
           ) AS advisors
    FROM club_advisors ca
    WHERE ca.club_id = c.id
  ) a ON true
  ` + filter + `
  ORDER BY c.club_code, c.id`
}

var (
	roundClubsSQL = selectWithAdvisors("WHERE c.round_id = $1")
	oneClubSQL    = selectWithAdvisors("WHERE c.id = $1")
)

func readClubs(ctx context.Context, q db.Querier, sql string, arg int) ([]Club, error) {
	rows, err := q.Query(ctx, sql, arg)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Club, error) {
		var c Club
		var advisors []advisorRow
		err := row.Scan(&c.ID, &c.RoundID, &c.ClubCode, &c.Name, &c.Description, &c.Capacity,
			&c.Registered, &advisors, &c.WaitlistCount)
		c.Remaining = c.Capacity - c.Registered
		c.Advisors = make([]Advisor, len(advisors))
		for i, a := range advisors {
			// The same fields; only the JSON names differ (the row's are Postgres's).
			c.Advisors[i] = Advisor(a)
		}
		return c, err
	})
}

// ListOfRound is the round and its clubs by code, in one read-only snapshot, so the round totals
// always add up to the clubs listed with them.
func ListOfRound(ctx context.Context, pool *db.Pool, roundID int, now time.Time, s config.Queue) (RoundClubs, error) {
	var resp RoundClubs
	err := db.WithReadOnlySnapshot(ctx, pool, func(tx pgx.Tx) error {
		var err error
		resp, err = listOfRound(ctx, tx, roundID, now, s)
		return err
	})
	return resp, err
}

func listOfRound(ctx context.Context, q db.Querier, roundID int, now time.Time, s config.Queue) (RoundClubs, error) {
	r, err := round.Find(ctx, q, roundID, now, s)
	switch {
	case err != nil:
		return RoundClubs{}, err
	case r == nil:
		return RoundClubs{}, apperr.WithMessage(apperr.NotFound, "Round not found")
	}
	clubs, err := readClubs(ctx, q, roundClubsSQL, roundID)
	if err != nil {
		return RoundClubs{}, fmt.Errorf("list clubs of round %d: %w", roundID, err)
	}
	return RoundClubs{Round: *r, Clubs: clubs}, nil
}

// Update edits a club inside the caller's transaction q. An in-round write, so it first takes the
// round's advisory lock (CLAUDE.md rule 3, roundlock): it waits for any registration in flight in
// the round to commit, and registrations wait for it. The UPDATE then has no app-side check of
// registered: the clubs CHECK is evaluated against the row as it is when the UPDATE gets its row
// lock, so a registration committed a moment earlier is counted and the change is refused,
// whatever the admin's screen showed. The CHECK, not the lock, is what decides: a writer that
// skipped the lock would still meet the same row lock and the same CHECK.
//
// Raising capacity is allowed in any round, and it frees seats, so an edit that sends a capacity
// runs the promote engine in this same transaction, still under the round lock taken first, with
// the admin as the actor of every promotion. A lower or equal capacity frees nothing and the
// engine finds no one; an edit without a capacity cannot free a seat, so it does not run the
// engine at all (it would only ever find state another writer left, and must not promote in
// other clubs under this admin's name). After the round closed the engine promotes nobody by
// itself (DB clock). Promote failures are not mapped: a CHECK there is a bug, not a capacity the
// admin chose.
//
// The answer is the club as it is after the promotions, read again: a cascade can move holders of
// this very club out as well as waiters in, so its count cannot be derived from the promotions.
func Update(ctx context.Context, q db.Querier, clubID int, c Changes, actorID int) (Club, []seat.Promotion, error) {
	held, ok, err := roundlock.RoundOfClub(ctx, q, clubID)
	switch {
	case err != nil:
		return Club{}, nil, err
	case !ok:
		return Club{}, nil, apperr.WithMessage(apperr.NotFound, "Club not found")
	}
	_, err = q.Exec(ctx,
		`UPDATE clubs
     SET name = COALESCE($2::text, name),
         description = COALESCE($3::text, description),
         capacity = COALESCE($4::int, capacity)
     WHERE id = $1`, clubID, c.Name, c.Description, c.Capacity)
	switch {
	case db.IsPgError(err, db.CheckViolation, registeredWithinCapacityCheck):
		return Club{}, nil, apperr.New(apperr.CapacityBelowRegistered)
	case db.IsPgError(err, db.CheckViolation, ""):
		return Club{}, nil, apperr.New(apperr.ValidationError)
	case err != nil:
		return Club{}, nil, fmt.Errorf("update club %d: %w", clubID, err)
	}
	var promotions []seat.Promotion
	if c.Capacity != nil {
		if promotions, err = seat.Promote(ctx, q, held, actorID); err != nil {
			return Club{}, nil, err
		}
	}
	clubs, err := readClubs(ctx, q, oneClubSQL, clubID)
	switch {
	case err != nil:
		return Club{}, nil, fmt.Errorf("read club %d: %w", clubID, err)
	case len(clubs) == 0:
		// The lock found the club and the app cannot delete clubs, so this is a broken invariant.
		return Club{}, nil, errors.New("club vanished under its round lock")
	}
	return clubs[0], promotions, nil
}
