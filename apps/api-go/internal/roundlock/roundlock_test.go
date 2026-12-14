package roundlock_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/roundlock"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seattest"
)

// Go: the lock keys and their order are what keeps the two apis (and every writer of one) out of
// each other's way, so they are checked here on their own, against the keys round-lock.ts takes.
// A lock that should not wait is taken with a short lock_timeout, which turns a wait into an
// error; one that should wait is seen waiting in pg_stat_activity.

func newPool(t *testing.T, url string) *db.Pool {
	t.Helper()
	pool, err := db.NewPool(t.Context(), url, config.DefaultPool)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// holding runs lock in a transaction of its own and keeps it open until the test ends.
func holding(t *testing.T, pool *db.Pool, lock func(ctx context.Context, tx pgx.Tx) error) {
	t.Helper()
	conn, err := pool.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	tx, err := conn.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = tx.Rollback(context.Background())
		conn.Release()
	})
	if err := lock(t.Context(), tx); err != nil {
		t.Fatal(err)
	}
}

// tryWithin runs lock in a transaction that gives up a lock wait after a moment; nil = it did not
// have to wait.
func tryWithin(t *testing.T, pool *db.Pool, lock func(ctx context.Context, tx pgx.Tx) error) error {
	t.Helper()
	return db.WithTx(t.Context(), pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), "SET LOCAL lock_timeout = '300ms'"); err != nil {
			return err
		}
		return lock(t.Context(), tx)
	})
}

func lockRound(id int) func(context.Context, pgx.Tx) error {
	return func(ctx context.Context, tx pgx.Tx) error {
		_, err := roundlock.Round(ctx, tx, id)
		return err
	}
}

func lockQueue(id int) func(context.Context, pgx.Tx) error {
	return func(ctx context.Context, tx pgx.Tx) error { return roundlock.Queue(ctx, tx, id) }
}

func lockImport(ctx context.Context, tx pgx.Tx) error { return roundlock.Import(ctx, tx) }

func isLockTimeout(err error) bool {
	return db.IsPgError(err, "55P03", "")
}

func TestLocks(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	pool := newPool(t, pg.AppURL())
	other := newPool(t, pg.AppURL())

	t.Run("a round lock makes a second taker of the same round wait, and only that round", func(t *testing.T) {
		holding(t, pool, lockRound(7))

		if err := tryWithin(t, other, lockRound(7)); !isLockTimeout(err) {
			t.Errorf("same round: %v", err)
		}
		if err := tryWithin(t, other, lockRound(8)); err != nil {
			t.Errorf("another round: %v", err)
		}
	})

	t.Run("the import, queue and round locks live in separate key spaces", func(t *testing.T) {
		holding(t, pool, lockRound(1))
		holding(t, pool, lockQueue(9))

		// Import is (1, 1) and a queue lock (2, id): neither is round 1 or the other.
		if err := tryWithin(t, other, lockImport); err != nil {
			t.Errorf("import beside round 1: %v", err)
		}
		if err := tryWithin(t, other, lockQueue(1)); err != nil {
			t.Errorf("queue of round 1 beside its round lock: %v", err)
		}
		if err := tryWithin(t, other, lockRound(9)); err != nil {
			t.Errorf("round 9 beside its queue lock: %v", err)
		}
		if err := tryWithin(t, other, lockQueue(9)); !isLockTimeout(err) {
			t.Errorf("a second queue lock of round 9: %v", err)
		}
	})

	t.Run("the import lock makes a second import wait", func(t *testing.T) {
		holding(t, pool, lockImport)

		if err := tryWithin(t, other, lockImport); !isLockTimeout(err) {
			t.Errorf("second import: %v", err)
		}
	})

	t.Run("a writer waits for the round lock of the club it names", func(t *testing.T) {
		pg.TruncateAsOwner(t, "rounds")
		roundID := seattest.CreateOpenRound(t, pool, 1)
		clubID := seattest.CreateClub(t, pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		conn, err := pool.Acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		holder, err := conn.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holder.Rollback(context.Background()) }()
		if _, err := roundlock.Round(t.Context(), holder, roundID); err != nil {
			t.Fatal(err)
		}

		type result struct {
			held roundlock.Held
			ok   bool
		}
		done := make(chan result, 1)
		failed := make(chan error, 1)
		go func() {
			var r result
			failed <- db.WithTx(context.Background(), other, func(tx pgx.Tx) error {
				var err error
				r.held, r.ok, err = roundlock.RoundOfClub(context.Background(), tx, clubID)
				return err
			})
			done <- r
		}()
		seattest.WaitForLockWaiter(t, pool, func(w seattest.LockWaiter) bool {
			return w.WaitEvent == "advisory" && strings.Contains(w.Query, "FROM clubs WHERE id = $1")
		})
		if err := holder.Rollback(t.Context()); err != nil {
			t.Fatal(err)
		}

		if err := <-failed; err != nil {
			t.Fatal(err)
		}
		if r := <-done; !r.ok || r.held.RoundID() != roundID {
			t.Errorf("held %d, ok %v", r.held.RoundID(), r.ok)
		}
	})

	t.Run("RoundOfClub locks nothing for a club that does not exist", func(t *testing.T) {
		err := db.WithTx(t.Context(), pool, func(tx pgx.Tx) error {
			held, ok, err := roundlock.RoundOfClub(t.Context(), tx, 2_000_000_000)
			if ok || held.RoundID() != 0 {
				t.Errorf("held %d, ok %v", held.RoundID(), ok)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("RoundsForImport takes the term's rounds and others not closed yet, in ascending id", func(t *testing.T) {
		pg.TruncateAsOwner(t, "rounds")
		insert := func(term string, grade, opensIn, closesIn int) int {
			return seattest.Count(t, pool, `INSERT INTO rounds (term, grade, opens_at, closes_at)
         VALUES ($1, $2, now() + $3::int * interval '1 second', now() + $4::int * interval '1 second')
         RETURNING id`, term, grade, opensIn, closesIn)
		}
		closedOfTerm := insert("t-import", 1, -7_200, -3_600)
		closedElsewhere := insert("t-earlier", 2, -7_200, -3_600)
		openElsewhere := insert("t-earlier", 3, -3_600, 3_600)
		upcomingOfTerm := insert("t-import", 4, 3_600, 7_200)
		upcomingElsewhere := insert("t-later", 5, 3_600, 7_200)

		var locked []int
		err := db.WithTx(t.Context(), pool, func(tx pgx.Tx) error {
			if err := roundlock.Import(t.Context(), tx); err != nil {
				return err
			}
			held, err := roundlock.RoundsForImport(t.Context(), tx, "t-import")
			for _, h := range held {
				locked = append(locked, h.RoundID())
			}
			if err != nil {
				return err
			}
			// While they are held, each is taken and the closed round of another term is not.
			for _, id := range locked {
				if err := tryWithin(t, other, lockRound(id)); !isLockTimeout(err) {
					t.Errorf("round %d not held: %v", id, err)
				}
			}
			if err := tryWithin(t, other, lockRound(closedElsewhere)); err != nil {
				t.Errorf("closed round of another term held: %v", err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

		want := []int{closedOfTerm, openElsewhere, upcomingOfTerm, upcomingElsewhere}
		if !slices.Equal(locked, want) {
			t.Errorf("locked %v, want %v", locked, want)
		}
	})

	t.Run("each lock reports a failed statement as an error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		err := db.WithTx(t.Context(), pool, func(tx pgx.Tx) error {
			// An aborted transaction refuses every statement after the failure.
			if _, err := tx.Exec(ctx, "SELECT 1/0"); err == nil {
				t.Fatal("division by zero went through")
			}
			cancel()
			_, roundErr := roundlock.Round(t.Context(), tx, 1)
			_, _, clubErr := roundlock.RoundOfClub(t.Context(), tx, 1)
			_, importRoundsErr := roundlock.RoundsForImport(t.Context(), tx, "t")
			for name, err := range map[string]error{
				"Round": roundErr, "RoundOfClub": clubErr, "RoundsForImport": importRoundsErr,
				"Import": roundlock.Import(t.Context(), tx), "Queue": roundlock.Queue(t.Context(), tx, 1),
			} {
				if err == nil {
					t.Errorf("%s: no error", name)
				}
			}
			return errAborted
		})
		if !errors.Is(err, errAborted) {
			t.Fatal(err)
		}
	})
}

var errAborted = errors.New("the transaction was aborted on purpose")
