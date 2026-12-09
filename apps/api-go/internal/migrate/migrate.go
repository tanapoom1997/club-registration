// Package migrate applies the schema migrations exactly as node-pg-migrate 9 (the Node api's
// runner) does, so a database migrated by one is up to date for the other:
//
//   - the same table, public.pgmigrations (id SERIAL PRIMARY KEY, name varchar(255), run_on
//     timestamp), where name is the file name without its extension;
//   - the same session advisory lock (pg_try_advisory_lock(7241865325823964)), refused rather
//     than waited for, so two migrators never run at once, whichever language each is;
//   - files ordered by their numeric prefix, and a refusal to run when a migration not applied
//     yet comes before one that is (checkOrder);
//   - each migration's "-- Up Migration" part in a transaction of its own, together with its
//     pgmigrations row, so a failure leaves the migrations before it applied and nothing of it.
package migrate

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math/big"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/logging"
)

const (
	// Table is node-pg-migrate's migrations table, which the schema already has.
	Table = "pgmigrations"
	// lockID is node-pg-migrate's PG_MIGRATE_LOCK_ID, shared by every instance of it.
	lockID int64 = 7241865325823964
	// dateMillisDigits is the prefix length node-pg-migrate reads as a UTC date with milliseconds.
	dateMillisDigits = 17
)

var (
	// ErrLocked is another migrator holding the lock.
	ErrLocked = errors.New("another migration is already running")

	upMarker      = regexp.MustCompile(`(?im)^\s*--[\s-]*up\s+migration`)
	downMarker    = regexp.MustCompile(`(?im)^\s*--[\s-]*down\s+migration`)
	numericPrefix = regexp.MustCompile(`^\d+`)
)

// Migration is one file: its name (the file name without extension) and the SQL it applies.
type Migration struct {
	Name string
	Up   string
	// order is the numeric prefix, compared first.
	order *big.Float
}

// Load reads the .sql files at the root of fsys in the order they run.
func Load(fsys fs.FS) ([]Migration, error) {
	files, err := fs.Glob(fsys, "*.sql")
	if err != nil {
		return nil, fmt.Errorf("list migrations: %w", err)
	}
	migrations := make([]Migration, 0, len(files))
	for _, file := range files {
		content, err := fs.ReadFile(fsys, file)
		if err != nil {
			return nil, fmt.Errorf("read migration %s: %w", file, err)
		}
		name := strings.TrimSuffix(file, path.Ext(file))
		order, err := prefixOrder(name)
		if err != nil {
			return nil, err
		}
		migrations = append(migrations, Migration{Name: name, Up: upSQL(string(content)), order: order})
	}
	slices.SortStableFunc(migrations, func(a, b Migration) int {
		// node-pg-migrate breaks a tie of prefixes with a locale-aware compare of the whole name;
		// the files here never share a prefix, so a plain compare is enough.
		return cmp.Or(a.order.Cmp(b.order), strings.Compare(a.Name, b.Name))
	})
	return migrations, nil
}

// prefixOrder is node-pg-migrate's getNumericPrefix: the leading digits as a number, read as a
// UTC date with milliseconds when there are 17 of them.
func prefixOrder(name string) (*big.Float, error) {
	digits := numericPrefix.FindString(name)
	if digits == "" {
		return nil, fmt.Errorf("cannot determine numeric prefix for %q", name)
	}
	if len(digits) == dateMillisDigits {
		t, err := time.Parse("20060102150405.000", digits[:14]+"."+digits[14:])
		if err != nil {
			return nil, fmt.Errorf("cannot determine numeric prefix for %q: %w", name, err)
		}
		return new(big.Float).SetInt64(t.UnixMilli()), nil
	}
	order, _, err := big.ParseFloat(digits, 10, 64, big.ToNearestEven)
	if err != nil {
		return nil, fmt.Errorf("cannot determine numeric prefix for %q: %w", name, err)
	}
	return order, nil
}

// upSQL is the part of a file node-pg-migrate runs going up: from the "-- Up Migration" line to
// the "-- Down Migration" line after it, or the whole file when it has no up marker. It ends with
// a semicolon, as node-pg-migrate's pgm.sql() adds one.
func upSQL(content string) string {
	up := content
	if loc := upMarker.FindStringIndex(content); loc != nil {
		up = content[loc[0]:]
		if down := downMarker.FindStringIndex(content); down != nil && down[0] >= loc[0] {
			up = content[loc[0]:down[0]]
		}
	}
	if !strings.HasSuffix(up, ";") {
		up += ";"
	}
	return up
}

// Run applies every migration that is not applied yet and returns their names, in order.
func Run(ctx context.Context, databaseURL string, migrations []Migration) (applied []string, err error) {
	conn, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	// Closing ends the session, which also drops the lock if the unlock below failed.
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()

	var locked bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", lockID).Scan(&locked); err != nil {
		return nil, fmt.Errorf("take the migration lock: %w", err)
	}
	if !locked {
		return nil, ErrLocked
	}
	defer func() {
		// Best effort: the session ends right after, which releases the lock anyway.
		_, _ = conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", lockID)
	}()

	if err := ensureTable(ctx, conn); err != nil {
		return nil, err
	}
	runNames, err := appliedInOrder(ctx, conn)
	if err != nil {
		return nil, err
	}
	if err := checkOrder(runNames, migrations); err != nil {
		return nil, err
	}

	done := make(map[string]bool, len(runNames))
	for _, name := range runNames {
		done[name] = true
	}
	applied = []string{}
	for _, m := range migrations {
		if done[m.Name] {
			continue
		}
		if err := apply(ctx, conn, m); err != nil {
			return applied, fmt.Errorf("migration %s: %w", m.Name, err)
		}
		applied = append(applied, m.Name)
	}
	return applied, nil
}

func ensureTable(ctx context.Context, conn *pgx.Conn) error {
	var tables int
	err := conn.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables
		WHERE table_schema = 'public' AND table_name = $1`, Table).Scan(&tables)
	if err != nil {
		return fmt.Errorf("ensure migrations table: %w", err)
	}
	if tables == 0 {
		_, err := conn.Exec(ctx, `CREATE TABLE "public"."pgmigrations"
			(id SERIAL PRIMARY KEY, name varchar(255) NOT NULL, run_on timestamp NOT NULL)`)
		if err != nil {
			return fmt.Errorf("create migrations table: %w", err)
		}
		return nil
	}
	var keys int
	err = conn.QueryRow(ctx, `SELECT count(*) FROM information_schema.table_constraints
		WHERE table_schema = 'public' AND table_name = $1 AND constraint_type = 'PRIMARY KEY'`,
		Table).Scan(&keys)
	if err != nil {
		return fmt.Errorf("ensure migrations table: %w", err)
	}
	if keys != 1 {
		if _, err := conn.Exec(ctx, `ALTER TABLE "public"."pgmigrations" ADD PRIMARY KEY (id)`); err != nil {
			return fmt.Errorf("add migrations table primary key: %w", err)
		}
	}
	return nil
}

func appliedInOrder(ctx context.Context, conn *pgx.Conn) ([]string, error) {
	rows, err := conn.Query(ctx, `SELECT name FROM "public"."pgmigrations" ORDER BY run_on, id`)
	if err != nil {
		return nil, fmt.Errorf("read applied migrations: %w", err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("read applied migrations: %w", err)
	}
	return names, nil
}

// checkOrder refuses a migration on disk that is not applied yet but sorts before one that is:
// running it now would apply the schema in a different order than everywhere else.
func checkOrder(runNames []string, migrations []Migration) error {
	for i := range min(len(runNames), len(migrations)) {
		if runNames[i] != migrations[i].Name {
			return fmt.Errorf("not run migration %s is preceding already run migration %s",
				migrations[i].Name, runNames[i])
		}
	}
	return nil
}

func apply(ctx context.Context, conn *pgx.Conn, m Migration) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	// After a commit this does nothing; after a failure the migration's own error is the one to
	// report.
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	// The simple query protocol: a file holds many statements, which run in this transaction.
	if _, err := tx.Conn().PgConn().Exec(ctx, m.Up).ReadAll(); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO "public"."pgmigrations" (name, run_on) VALUES ($1, NOW())`,
		m.Name); err != nil {
		return fmt.Errorf("record migration: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// RunWithReport runs the migrations of fsys and writes one log entry: what was applied, or where
// it stopped and the error through logging.Err (code, constraint, table, never Postgres's detail
// with row values). It reports whether it succeeded, so the caller decides the exit code.
func RunWithReport(ctx context.Context, databaseURL string, fsys fs.FS, log *slog.Logger) bool {
	migrations, err := Load(fsys)
	if err == nil {
		var applied []string
		applied, err = Run(ctx, databaseURL, migrations)
		if err == nil {
			msg := "migrations applied"
			if len(applied) == 0 {
				msg = "no pending migrations"
			}
			log.InfoContext(ctx, msg, slog.Any("applied", applied))
			return true
		}
	}
	attrs := append(firstNotApplied(ctx, databaseURL, fsys), logging.Err(err))
	log.LogAttrs(ctx, slog.LevelError, "migration failed", attrs...)
	return false
}

// firstNotApplied is the first migration on disk still not applied after a failed run: normally
// the one that failed (the run may also have stopped earlier, e.g. on a connection or lock error,
// which the entry's err tells). A lookup that fails itself is reported next to the run's error.
func firstNotApplied(ctx context.Context, databaseURL string, fsys fs.FS) []slog.Attr {
	applied, err := appliedNames(ctx, databaseURL)
	if err != nil {
		return []slog.Attr{{Key: "firstNotAppliedUnknown", Value: logging.Err(err).Value}}
	}
	files, err := fs.Glob(fsys, "*.sql")
	if err != nil {
		return []slog.Attr{{Key: "firstNotAppliedUnknown", Value: logging.Err(err).Value}}
	}
	names := make([]string, 0, len(files))
	for _, file := range files {
		names = append(names, strings.TrimSuffix(file, ".sql"))
	}
	slices.Sort(names)
	for _, name := range names {
		if !applied[name] {
			return []slog.Attr{slog.String("firstNotApplied", name)}
		}
	}
	return nil
}

func appliedNames(ctx context.Context, databaseURL string) (map[string]bool, error) {
	conn, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	var exists bool
	if err := conn.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", Table).Scan(&exists); err != nil {
		return nil, fmt.Errorf("look for the migrations table: %w", err)
	}
	applied := map[string]bool{}
	if !exists {
		return applied, nil
	}
	rows, err := conn.Query(ctx, `SELECT name FROM "public"."pgmigrations"`)
	if err != nil {
		return nil, fmt.Errorf("read applied migrations: %w", err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("read applied migrations: %w", err)
	}
	for _, name := range names {
		applied[name] = true
	}
	return applied, nil
}
