package db_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
)

const (
	queryCanceled          = "57014"
	readOnlySQLTransaction = "25006"
)

func newPool(t *testing.T, databaseURL string, settings config.Pool) *db.Pool {
	t.Helper()
	pool, err := db.NewPool(t.Context(), databaseURL, settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func insertStudent(ctx context.Context, q db.Querier, loginID string) error {
	_, err := q.Exec(ctx, `INSERT INTO users (login_id, full_name, role, password_hash)
		VALUES ($1, 'Fictional Student', 'student', 'not-a-real-hash')`, loginID)
	return err
}

func countUsers(t *testing.T, q db.Querier, loginID string) int {
	t.Helper()
	var n int
	if err := q.QueryRow(t.Context(), "SELECT count(*) FROM users WHERE login_id = $1",
		loginID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPool(t *testing.T) {
	pg := pgtest.StartMigrated(t)

	t.Run("sets the session timeouts on every connection", func(t *testing.T) {
		pool := newPool(t, pg.AppURL(), config.Pool{
			MaxConns:                 2,
			ConnectionTimeout:        8 * time.Second,
			StatementTimeout:         15 * time.Second,
			IdleInTransactionTimeout: 12 * time.Second,
		})

		var statement, idle string
		err := pool.QueryRow(t.Context(), `SELECT current_setting('statement_timeout'),
			current_setting('idle_in_transaction_session_timeout')`).Scan(&statement, &idle)

		if err != nil || statement != "15s" || idle != "12s" {
			t.Fatalf("statement_timeout %q, idle_in_transaction_session_timeout %q, %v",
				statement, idle, err)
		}
	})

	t.Run("cancels a statement that runs past statement_timeout", func(t *testing.T) {
		settings := config.DefaultPool
		settings.StatementTimeout = 100 * time.Millisecond
		pool := newPool(t, pg.AppURL(), settings)

		_, err := pool.Exec(t.Context(), "SELECT pg_sleep(2)")

		if !db.IsPgError(err, queryCanceled, "") {
			t.Fatalf("error = %v, want %s", err, queryCanceled)
		}
	})

	t.Run("waits for a free connection no longer than the connection timeout", func(t *testing.T) {
		settings := config.DefaultPool
		settings.MaxConns = 1
		settings.ConnectionTimeout = 200 * time.Millisecond
		pool := newPool(t, pg.AppURL(), settings)
		held, err := pool.Acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer held.Release()

		started := time.Now()
		err = pool.Ping(t.Context())

		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want a timeout", err)
		}
		if waited := time.Since(started); waited > 2*time.Second {
			t.Errorf("waited %v", waited)
		}
	})

	t.Run("gives every connection back, however the rows end", func(t *testing.T) {
		settings := config.DefaultPool
		settings.MaxConns = 1
		settings.ConnectionTimeout = time.Second
		pool := newPool(t, pg.AppURL(), settings)
		ctx := t.Context()

		rows, err := pool.Query(ctx, "SELECT generate_series(1, 3)")
		if err != nil {
			t.Fatal(err)
		}
		numbers, err := pgx.CollectRows(rows, pgx.RowTo[int])
		if err != nil || len(numbers) != 3 {
			t.Fatalf("rows %v, %v", numbers, err)
		}
		rows, err = pool.Query(ctx, "SELECT generate_series(1, 3)")
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
		}
		rows, err = pool.Query(ctx, "SELECT generate_series(1, 3)")
		if err != nil {
			t.Fatal(err)
		}
		rows.Close()
		rows.Close()
		if rows, err := pool.Query(ctx, "SELECT nonexistent_column FROM users"); err == nil {
			rows.Close()
			t.Fatal("a failing query returned rows")
		}
		var one int
		if err := pool.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil || one != 1 {
			t.Fatalf("QueryRow: %d, %v", one, err)
		}

		if err := pool.Ping(ctx); err != nil {
			t.Fatalf("a connection was not given back: %v", err)
		}
	})

	t.Run("reports a failed acquire through each way in", func(t *testing.T) {
		settings := config.DefaultPool
		settings.ConnectionTimeout = time.Second
		pool := newPool(t, pgtest.UnreachableURL, settings)
		ctx := t.Context()

		rows, queryErr := pool.Query(ctx, "SELECT 1")
		if queryErr == nil {
			rows.Close()
		}
		scanErr := pool.QueryRow(ctx, "SELECT 1").Scan(new(int))
		txErr := db.WithTx(ctx, pool, func(pgx.Tx) error { return nil })

		for _, err := range []error{queryErr, scanErr, txErr} {
			if err == nil || !strings.Contains(err.Error(), "acquire database connection") {
				t.Errorf("error = %v", err)
			}
		}
	})

	t.Run("refuses a DATABASE_URL it cannot parse without quoting the password", func(t *testing.T) {
		_, err := db.NewPool(t.Context(), "postgres://fictional:fictional-secret-pw@[::1", config.DefaultPool)

		if err == nil || strings.Contains(err.Error(), "fictional-secret-pw") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("refuses a pool size out of range", func(t *testing.T) {
		settings := config.DefaultPool
		settings.MaxConns = 0

		if _, err := db.NewPool(t.Context(), pg.AppURL(), settings); err == nil {
			t.Fatal("no error")
		}
	})
}

func TestWithTx(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	pool := newPool(t, pg.AppURL(), config.DefaultPool)
	errFictional := errors.New("fictional failure")

	t.Run("commits when the work succeeds", func(t *testing.T) {
		err := db.WithTx(t.Context(), pool, func(tx pgx.Tx) error {
			return insertStudent(t.Context(), tx, "tx-commit")
		})

		if err != nil || countUsers(t, pool, "tx-commit") != 1 {
			t.Fatalf("error %v, rows %d", err, countUsers(t, pool, "tx-commit"))
		}
	})

	t.Run("rolls back and returns the work's error", func(t *testing.T) {
		err := db.WithTx(t.Context(), pool, func(tx pgx.Tx) error {
			if err := insertStudent(t.Context(), tx, "tx-rollback"); err != nil {
				return err
			}
			return errFictional
		})

		if !errors.Is(err, errFictional) || countUsers(t, pool, "tx-rollback") != 0 {
			t.Fatalf("error %v, rows %d", err, countUsers(t, pool, "tx-rollback"))
		}
	})

	t.Run("reports a commit Postgres refuses", func(t *testing.T) {
		err := db.WithTx(t.Context(), pool, func(tx pgx.Tx) error {
			// A failed statement the work chose to ignore leaves the transaction aborted.
			_ = insertStudent(t.Context(), tx, "NOT A VALID LOGIN")
			return nil
		})

		if err == nil || !strings.Contains(err.Error(), "commit") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("runs a read-only snapshot that refuses writes", func(t *testing.T) {
		err := db.WithReadOnlySnapshot(t.Context(), pool, func(tx pgx.Tx) error {
			return insertStudent(t.Context(), tx, "tx-read-only")
		})

		if !db.IsPgError(err, readOnlySQLTransaction, "") {
			t.Fatalf("error = %v, want %s", err, readOnlySQLTransaction)
		}
	})

	t.Run("refuses to begin on a cancelled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		conn, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		conn.Release()
		cancel()

		if err := db.WithTx(ctx, pool, func(pgx.Tx) error { return nil }); err == nil {
			t.Fatal("no error")
		}
	})
}

func TestIsPgError(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	pool := newPool(t, pg.AppURL(), config.DefaultPool)
	if err := insertStudent(t.Context(), pool, "duplicate-probe"); err != nil {
		t.Fatal(err)
	}
	err := insertStudent(t.Context(), pool, "duplicate-probe")

	tests := []struct {
		name       string
		err        error
		code       string
		constraint string
		want       bool
	}{
		{"code and constraint", err, db.UniqueViolation, "users_login_id_key", true},
		{"code alone", err, db.UniqueViolation, "", true},
		{"another constraint", err, db.UniqueViolation, "fictional_constraint", false},
		{"another code", err, db.CheckViolation, "", false},
		{"not a Postgres error", errors.New("fictional"), db.UniqueViolation, "", false},
		{"wrapped", errors.Join(errors.New("context"), &pgconn.PgError{Code: db.ForeignKeyViolation}),
			db.ForeignKeyViolation, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := db.IsPgError(tt.err, tt.code, tt.constraint); got != tt.want {
				t.Errorf("IsPgError = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNow(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	pool := newPool(t, pg.AppURL(), config.DefaultPool)

	now, err := db.Now(t.Context(), pool)

	if err != nil || time.Since(now).Abs() > time.Minute {
		t.Fatalf("Now() = %v, %v", now, err)
	}
	if _, err := db.Now(t.Context(), newPool(t, pgtest.UnreachableURL, config.DefaultPool)); err == nil {
		t.Fatal("no error from an unreachable database")
	}
}
