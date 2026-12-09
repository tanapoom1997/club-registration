// Package db opens the api's Postgres pool and runs transactions on it (apps/api/src/db.ts).
// Business logic takes a Querier, so it runs the same on the pool and inside a transaction.
package db

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
)

// Querier is what both the pool and a transaction (pgx.Tx) offer.
type Querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// idleConnTimeout closes a connection unused this long, node-postgres's default
// (idleTimeoutMillis), so an idle api holds no more connections than the Node one did.
const idleConnTimeout = 10 * time.Second

// Pool is the api's connection pool. Every way in (Exec, Query, QueryRow, transactions) waits
// for a connection at most the configured connection timeout, whether the pool must open one or
// is full and waits for one to come back: node-postgres's connectionTimeoutMillis bounds both,
// while pgxpool alone would wait as long as the request's context.
type Pool struct {
	pool           *pgxpool.Pool
	acquireTimeout time.Duration
}

var _ Querier = (*Pool)(nil)

// NewPool returns a pool for databaseURL. It opens no connection until the first query, so a
// database that is not up yet does not stop the server from starting.
func NewPool(ctx context.Context, databaseURL string, settings config.Pool) (*Pool, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		// pgconn masks the password in the connection string it quotes.
		return nil, fmt.Errorf("parse DATABASE_URL: %w", err)
	}
	maxConns, err := toInt32(settings.MaxConns)
	if err != nil {
		return nil, err
	}
	cfg.MaxConns = maxConns
	cfg.MinConns = 0
	cfg.MaxConnIdleTime = idleConnTimeout
	cfg.ConnConfig.ConnectTimeout = settings.ConnectionTimeout
	// Sent in the startup packet, as node-postgres does: every connection has them from the start.
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = millis(settings.StatementTimeout)
	cfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] =
		millis(settings.IdleInTransactionTimeout)

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create database pool: %w", err)
	}
	return &Pool{pool: pool, acquireTimeout: settings.ConnectionTimeout}, nil
}

func millis(d time.Duration) string { return strconv.FormatInt(d.Milliseconds(), 10) }

func toInt32(n int) (int32, error) {
	if n < 1 || n > 1<<31-1 {
		return 0, fmt.Errorf("pool size %d out of range", n)
	}
	return int32(n), nil
}

// Close closes every connection, waiting for those in use to come back.
func (p *Pool) Close() { p.pool.Close() }

// Acquire takes a connection for work that needs one connection throughout; Release it.
func (p *Pool) Acquire(ctx context.Context) (*pgxpool.Conn, error) {
	acquireCtx, cancel := context.WithTimeout(ctx, p.acquireTimeout)
	defer cancel()
	conn, err := p.pool.Acquire(acquireCtx)
	if err != nil {
		return nil, fmt.Errorf("acquire database connection: %w", err)
	}
	return conn, nil
}

// Exec runs sql on a connection of the pool.
func (p *Pool) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	conn, err := p.Acquire(ctx)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	defer conn.Release()
	return conn.Exec(ctx, sql, args...)
}

// Query runs sql on a connection of the pool, which goes back when the rows are closed or read
// to the end.
func (p *Pool) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	conn, err := p.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := conn.Query(ctx, sql, args...)
	if err != nil {
		conn.Release()
		return nil, err
	}
	return &connRows{Rows: rows, conn: conn}, nil
}

// QueryRow runs sql on a connection of the pool, which goes back when the row is scanned.
func (p *Pool) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	conn, err := p.Acquire(ctx)
	if err != nil {
		return errRow{err: err}
	}
	return &connRow{row: conn.QueryRow(ctx, sql, args...), conn: conn}
}

// Ping checks that the database answers a query.
func (p *Pool) Ping(ctx context.Context) error {
	_, err := p.Exec(ctx, "SELECT 1")
	return err
}

type connRows struct {
	pgx.Rows
	conn     *pgxpool.Conn
	released bool
}

func (r *connRows) Next() bool {
	if r.Rows.Next() {
		return true
	}
	r.Close()
	return false
}

func (r *connRows) Close() {
	r.Rows.Close()
	if !r.released {
		r.released = true
		r.conn.Release()
	}
}

type connRow struct {
	row  pgx.Row
	conn *pgxpool.Conn
}

func (r *connRow) Scan(dest ...any) error {
	defer r.conn.Release()
	return r.row.Scan(dest...)
}

type errRow struct{ err error }

func (r errRow) Scan(...any) error { return r.err }

// WithTx runs fn in a READ COMMITTED transaction (the default): each statement sees what
// committed before it started, which is what a transaction that first waits on an advisory lock
// needs. It commits when fn returns nil and rolls back otherwise. The connection always goes back
// to the pool; one whose rollback failed is closed by pgx rather than reused.
func WithTx(ctx context.Context, p *Pool, fn func(tx pgx.Tx) error) error {
	return runTx(ctx, p, pgx.TxOptions{}, fn)
}

// WithReadOnlySnapshot runs fn's reads against one consistent snapshot. READ ONLY makes Postgres
// itself refuse any write, so a dry run cannot change data even through a bug.
func WithReadOnlySnapshot(ctx context.Context, p *Pool, fn func(tx pgx.Tx) error) error {
	return runTx(ctx, p, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, fn)
}

func runTx(ctx context.Context, p *Pool, opts pgx.TxOptions, fn func(tx pgx.Tx) error) error {
	conn, err := p.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	tx, err := conn.BeginTx(ctx, opts)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	// After a commit this does nothing; otherwise it ends the transaction, and its own error
	// would only hide fn's, which is the one that says what went wrong.
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	return nil
}

// Postgres error codes the api tells apart.
const (
	ForeignKeyViolation = "23503"
	UniqueViolation     = "23505"
	CheckViolation      = "23514"
)

// IsPgError reports whether err is a Postgres error with code and, when constraint is not empty,
// on that constraint: matching on the name keeps an unrelated violation from being reported as
// this one.
func IsPgError(err error, code, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == code &&
		(constraint == "" || pgErr.ConstraintName == constraint)
}

// Now is the database clock (statement_timestamp()), which every window decision uses.
func Now(ctx context.Context, q Querier) (time.Time, error) {
	var now time.Time
	if err := q.QueryRow(ctx, "SELECT statement_timestamp()").Scan(&now); err != nil {
		return time.Time{}, fmt.Errorf("read database clock: %w", err)
	}
	return now, nil
}
