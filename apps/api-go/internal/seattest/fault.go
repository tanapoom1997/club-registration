package seattest

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
)

// Every statement of a write or a read can fail (a dropped connection, a statement timeout, a
// cancelled request), and a failure must reach the caller as an error, never as an answer, so
// the route's transaction rolls back. FailEveryStatement runs an operation once on real Postgres
// to count its statements, then again once per statement with that statement failing, and
// requires the injected failure back every time and the data untouched. Only the failure is
// injected; Postgres is not mocked. (seat and queue keep their own copy from before.)

// ErrInjected is the failure FailingQuerier injects.
var ErrInjected = errors.New("injected statement failure")

var errRolledBack = errors.New("rolled back on purpose")

// FailingQuerier runs statements on Q, except the FailAt-th (1-based; 0 = none), which fails.
type FailingQuerier struct {
	Q      db.Querier
	FailAt int
	n      int
}

func (f *FailingQuerier) fails() bool {
	f.n++
	return f.n == f.FailAt
}

// Exec runs sql unless it is the statement to fail.
func (f *FailingQuerier) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if f.fails() {
		return pgconn.CommandTag{}, ErrInjected
	}
	return f.Q.Exec(ctx, sql, args...)
}

// Query runs sql unless it is the statement to fail.
func (f *FailingQuerier) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if f.fails() {
		return nil, ErrInjected
	}
	return f.Q.Query(ctx, sql, args...)
}

// QueryRow runs sql unless it is the statement to fail.
func (f *FailingQuerier) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if f.fails() {
		return failedRow{}
	}
	return f.Q.QueryRow(ctx, sql, args...)
}

type failedRow struct{}

func (failedRow) Scan(...any) error { return ErrInjected }

// FailEveryStatement checks op as described above, in transactions on pool that it rolls back;
// snapshot describes the data op must leave as it was. It returns how many statements op ran.
func FailEveryStatement(t *testing.T, pool *db.Pool, snapshot func(t *testing.T) string,
	op func(ctx context.Context, q db.Querier) error,
) int {
	t.Helper()
	ctx := t.Context()
	before := snapshot(t)
	counter := &FailingQuerier{}
	err := db.WithTx(ctx, pool, func(tx pgx.Tx) error {
		counter.Q = tx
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
			return op(ctx, &FailingQuerier{Q: tx, FailAt: failAt})
		})
		if !errors.Is(err, ErrInjected) {
			t.Errorf("statement %d of %d failing: got %v", failAt, counter.n, err)
		}
	}
	if after := snapshot(t); after != before {
		t.Errorf("data changed:\n%s\n%s", before, after)
	}
	return counter.n
}
