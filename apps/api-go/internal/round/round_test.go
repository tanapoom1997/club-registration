package round_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/round"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seattest"
)

// Go: the round service's statements one at a time (seattest.FailEveryStatement). The HTTP
// behaviour is ported from admin-rounds.test.ts and admin-promote.test.ts in package httpapi.

// snapshotOf is every row the round writes can touch, as text.
func snapshotOf(t *testing.T, q db.Querier) string {
	t.Helper()
	var s string
	err := q.QueryRow(t.Context(), `SELECT concat_ws(' | ',
       (SELECT string_agg(r::text, ',' ORDER BY id) FROM rounds r),
       (SELECT string_agg(c::text, ',' ORDER BY id) FROM clubs c),
       (SELECT string_agg(g::text, ',' ORDER BY round_id, student_id) FROM registrations g),
       (SELECT string_agg(w::text, ',' ORDER BY id) FROM waitlist_entries w),
       (SELECT string_agg(e::text, ',' ORDER BY id) FROM registration_events e))`).Scan(&s)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// closedRoundWithWaiters is a closed round of grade 1 whose one club has two free seats and two
// students waiting for it, as an admin raising the capacity after the close leaves it.
func closedRoundWithWaiters(t *testing.T, pool *db.Pool) (roundID int) {
	t.Helper()
	roundID = seattest.CreateClosedRound(t, pool, 1, 60)
	clubID := seattest.CreateClub(t, pool, roundID, seattest.UniqueCode(t),
		seattest.ClubOptions{Capacity: seattest.Capacity(3)})
	students := seattest.CreateStudents(t, pool, 3, seattest.StudentOptions{})
	seattest.RegisterDirectly(t, pool, roundID, students[0], clubID)
	for _, waiter := range students[1:] {
		if _, err := pool.Exec(t.Context(), `INSERT INTO waitlist_entries (round_id, student_id, club_id, created_at)
       VALUES ($1, $2, $3, clock_timestamp())`, roundID, waiter, clubID); err != nil {
			t.Fatal(err)
		}
	}
	return roundID
}

func TestEveryStatementFailureIsReturned(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	pool, err := db.NewPool(t.Context(), pg.AppURL(), config.DefaultPool)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	adminID := seattest.CreateUser(t, pool, "admin")
	closed := closedRoundWithWaiters(t, pool)
	empty := seattest.CreateUpcomingRound(t, pool, 2)
	var term string
	if err := pool.QueryRow(t.Context(), "SELECT term FROM rounds WHERE id = $1", closed).Scan(&term); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	s := config.DefaultQueue
	window := round.Window{OpensAt: "2030-06-01T08:00:00+07:00", ClosesAt: "2030-06-01T16:00:00+07:00",
		MaxActive: nil}
	reopen := "2099-01-01T00:00:00Z"
	snapshot := func(t *testing.T) string { return snapshotOf(t, pool) }

	for _, tc := range []struct {
		name string
		op   func(ctx context.Context, q db.Querier) error
	}{
		{"list every round", func(ctx context.Context, q db.Querier) error {
			rounds, err := round.List(ctx, q, nil, now, s)
			if err == nil && len(rounds) != 2 {
				return fmt.Errorf("%d rounds", len(rounds))
			}
			return err
		}},
		{"list a term", func(ctx context.Context, q db.Querier) error {
			_, err := round.List(ctx, q, &term, now, s)
			return err
		}},
		{"find a round", func(ctx context.Context, q db.Querier) error {
			r, err := round.Find(ctx, q, closed, now, s)
			if err == nil && r == nil {
				return errors.New("no round")
			}
			return err
		}},
		{"create a round", func(ctx context.Context, q db.Querier) error {
			_, err := round.Create(ctx, q, "t-fault", 3, window, now, s)
			return err
		}},
		{"create a term's rounds", func(ctx context.Context, q db.Querier) error {
			rounds, err := round.CreateBatch(ctx, q, "t-fault", window, now, s)
			if err == nil && len(rounds) != 6 {
				return fmt.Errorf("%d rounds", len(rounds))
			}
			return err
		}},
		{"reopen a round and promote", func(ctx context.Context, q db.Querier) error {
			_, promotions, err := round.Update(ctx, q, closed, round.Changes{ClosesAt: &reopen}, adminID, now, s)
			if err == nil && len(promotions) != 2 {
				return fmt.Errorf("%d promotions", len(promotions))
			}
			return err
		}},
		{"delete a round", func(ctx context.Context, q db.Querier) error {
			return round.Delete(ctx, q, empty)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seattest.FailEveryStatement(t, pool, snapshot, tc.op)
		})
	}
}

// The business errors do not depend on the request path: the service gives them to any caller.
func TestBusinessErrors(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	pool, err := db.NewPool(t.Context(), pg.AppURL(), config.DefaultPool)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	now := time.Now()
	s := config.DefaultQueue
	code := func(err error) apperr.Code {
		var appErr *apperr.Error
		if errors.As(err, &appErr) {
			return appErr.Code
		}
		return ""
	}

	t.Run("a refused write is a business error and the round stays", func(t *testing.T) {
		closesAt := "2000-01-01T00:00:00Z"
		w := round.Window{OpensAt: "2030-06-01T08:00:00Z", ClosesAt: "2030-06-01T16:00:00Z"}
		r, err := round.Create(t.Context(), pool, "t-errors", 1, w, now, s)
		if err != nil {
			t.Fatal(err)
		}
		_, again := round.Create(t.Context(), pool, "t-errors", 1, w, now, s)
		_, batch := round.CreateBatch(t.Context(), pool, "t-errors", w, now, s)
		window := db.WithTx(t.Context(), pool, func(tx pgx.Tx) error {
			_, _, err := round.Update(t.Context(), tx, r.ID, round.Changes{ClosesAt: &closesAt}, 1, now, s)
			return err
		})
		missing := db.WithTx(t.Context(), pool, func(tx pgx.Tx) error {
			_, _, err := round.Update(t.Context(), tx, 2_000_000_000, round.Changes{ClosesAt: &closesAt}, 1, now, s)
			return err
		})
		gone := round.Delete(t.Context(), pool, 2_000_000_000)
		_, grade := round.Create(t.Context(), pool, "t-errors", 7, w, now, s)

		for name, got := range map[string]apperr.Code{"again": code(again), "batch": code(batch),
			"window": code(window), "missing": code(missing), "gone": code(gone), "grade": code(grade)} {
			want := map[string]apperr.Code{"again": apperr.RoundExists, "batch": apperr.RoundExists,
				"window": apperr.ValidationError, "missing": apperr.NotFound, "gone": apperr.NotFound,
				"grade": apperr.ValidationError}[name]
			if got != want {
				t.Errorf("%s: %s, want %s", name, got, want)
			}
		}
	})
}
