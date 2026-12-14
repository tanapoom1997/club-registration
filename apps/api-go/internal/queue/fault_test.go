package queue_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/queue"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seattest"
)

// Go: every statement of a queue write or read can fail (a dropped connection, a statement
// timeout, a cancelled request), and a failure must reach the caller as an error, never as an
// answer, so the route's transaction rolls back. As for the seat engine (seat/fault_test.go):
// each case runs once on real Postgres to count its statements, then again once per statement
// with that statement failing, and requires the injected failure back every time and the
// tickets untouched. Only the failure is injected; Postgres is not mocked.

var errInjected = errors.New("injected statement failure")

// failingQuerier runs statements on q, except the failAt-th (1-based; 0 = none), which fails.
type failingQuerier struct {
	q      db.Querier
	failAt int
	n      int
}

func (f *failingQuerier) fails() bool {
	f.n++
	return f.n == f.failAt
}

func (f *failingQuerier) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if f.fails() {
		return pgconn.CommandTag{}, errInjected
	}
	return f.q.Exec(ctx, sql, args...)
}

func (f *failingQuerier) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if f.fails() {
		return nil, errInjected
	}
	return f.q.Query(ctx, sql, args...)
}

func (f *failingQuerier) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if f.fails() {
		return failedRow{}
	}
	return f.q.QueryRow(ctx, sql, args...)
}

type failedRow struct{}

func (failedRow) Scan(...any) error { return errInjected }

var errRolledBack = errors.New("rolled back on purpose")

func failEveryStatement(t *testing.T, pool *db.Pool, op func(ctx context.Context, q db.Querier) error) {
	t.Helper()
	ctx := t.Context()
	before := snapshot(t, pool)
	counter := &failingQuerier{}
	err := db.WithTx(ctx, pool, func(tx pgx.Tx) error {
		counter.q = tx
		if err := op(ctx, counter); err != nil {
			return err
		}
		return errRolledBack
	})
	if !errors.Is(err, errRolledBack) {
		t.Fatalf("the operation fails without an injected failure: %v", err)
	}
	for failAt := 1; failAt <= counter.n; failAt++ {
		err := db.WithTx(ctx, pool, func(tx pgx.Tx) error {
			return op(ctx, &failingQuerier{q: tx, failAt: failAt})
		})
		if !errors.Is(err, errInjected) {
			t.Errorf("statement %d of %d failing: got %v", failAt, counter.n, err)
		}
	}
	if after := snapshot(t, pool); after != before {
		t.Errorf("tickets changed:\n%s\n%s", before, after)
	}
}

// snapshot is every ticket, as text.
func snapshot(t *testing.T, pool *db.Pool) string {
	t.Helper()
	var s *string
	if err := pool.QueryRow(t.Context(),
		`SELECT string_agg(q::text, ',' ORDER BY id) FROM queue_tickets q`).Scan(&s); err != nil {
		t.Fatal(err)
	}
	if s == nil {
		return ""
	}
	return *s
}

// want turns an answer that is not the expected one into an error, so the uninjected run fails.
func want(res queue.Result, err error, outcome queue.Outcome, status queue.TicketStatus) error {
	switch {
	case err != nil:
		return err
	case res.Outcome != outcome || res.Response.Ticket == nil || res.Response.Ticket.Status != status:
		return errors.New("unexpected answer " + string(res.Outcome))
	}
	return nil
}

func TestEveryStatementFailureIsReturned(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	pool, err := db.NewPool(t.Context(), pg.AppURL(), config.DefaultPool)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	s := config.DefaultQueue
	// stage is an open round of grade 1 with room for one: the first student admitted, the second
	// waiting, and a third whose admitted ticket went stale (marked expired by the next write).
	stage := func(t *testing.T) (first, second, stale int) {
		t.Helper()
		pg.TruncateAsOwner(t, "rounds")
		roundID := seattest.CreateOpenRound(t, pool, 1)
		seattest.SetMaxActive(t, pool, roundID, new(1))
		students := seattest.CreateStudents(t, pool, 3, seattest.StudentOptions{})
		first, second, stale = students[0], students[1], students[2]
		seattest.AdmitDirectly(t, pool, roundID, []int{stale})
		seattest.RewindTickets(t, pg.OwnerURL(), []int{stale}, 3_600, 0)
		seattest.AddWaitingTicket(t, pool, roundID, first)
		seattest.AddWaitingTicket(t, pool, roundID, second)
		return first, second, stale
	}

	t.Run("join, admitted at once", func(t *testing.T) {
		stage(t)
		fresh := seattest.CreateStudent(t, pool, 1)
		pg.ExecAsOwner(t, "UPDATE rounds SET max_active = 5")
		failEveryStatement(t, pool, func(ctx context.Context, q db.Querier) error {
			res, err := queue.Join(ctx, q, fresh, s)
			return want(res, err, queue.Queued, queue.Admitted)
		})
	})

	t.Run("join again, already queued", func(t *testing.T) {
		_, second, _ := stage(t)
		failEveryStatement(t, pool, func(ctx context.Context, q db.Querier) error {
			res, err := queue.Join(ctx, q, second, s)
			return want(res, err, queue.AlreadyQueued, queue.Waiting)
		})
	})

	t.Run("heartbeat", func(t *testing.T) {
		first, _, _ := stage(t)
		failEveryStatement(t, pool, func(ctx context.Context, q db.Querier) error {
			res, err := queue.Heartbeat(ctx, q, first, s)
			return want(res, err, queue.Seen, queue.Admitted)
		})
	})

	t.Run("done", func(t *testing.T) {
		_, second, _ := stage(t)
		failEveryStatement(t, pool, func(ctx context.Context, q db.Querier) error {
			res, err := queue.Release(ctx, q, second, s)
			return want(res, err, queue.Released, queue.Done)
		})
	})

	t.Run("the read", func(t *testing.T) {
		_, _, stale := stage(t)
		failEveryStatement(t, pool, func(ctx context.Context, q db.Querier) error {
			resp, err := queue.ReadOn(ctx, q, stale, s)
			if err == nil && (resp.Ticket == nil || resp.Ticket.Status != queue.Expired) {
				return errors.New("not expired")
			}
			return err
		})
	})

	t.Run("the read and HasAdmittedTicket fail when the database does", func(t *testing.T) {
		broken, err := db.NewPool(t.Context(), pgtest.UnreachableURL, config.DefaultPool)
		if err != nil {
			t.Fatal(err)
		}
		defer broken.Close()
		if _, err := queue.Read(t.Context(), broken, 1, s); err == nil {
			t.Error("Read: no error")
		}
		if _, err := queue.HasAdmittedTicket(t.Context(), broken, 1, 1, s); err == nil {
			t.Error("HasAdmittedTicket: no error")
		}
		if err := queue.RequireAdmittedTicket(1, s)(t.Context(), broken, 1); err == nil {
			t.Error("RequireAdmittedTicket: no error")
		}
	})
}
