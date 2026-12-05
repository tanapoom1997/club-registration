// Package pgtest starts a real Postgres for tests (CLAUDE.md rule 4: never a mock), as
// apps/api/test/support/postgres.ts does for the Node api. Only _test.go files import it.
package pgtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	tcexec "github.com/testcontainers/testcontainers-go/exec"
	tclog "github.com/testcontainers/testcontainers-go/log"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/migrate"
	"github.com/tanapoom1997/club-registration/apps/api-go/migrations"
)

// Image is the same Postgres as the Node tests and the smoke scripts use.
const Image = "postgres:18-alpine"

// UnreachableURL points at port 1 on loopback, where nothing listens, so a connection really
// fails. The password is fictional; tests check it never reaches a log.
//
//nolint:gosec // G101: a fictional password that tests look for in their output
const UnreachableURL = "postgres://fictional_user:fictional-secret-pw@127.0.0.1:1/none"

// Postgres is one container. Its superuser is the owner, like migrate in production.
type Postgres struct {
	container   *tcpostgres.PostgresContainer
	ownerURL    string
	appPassword string
}

// Start starts an empty Postgres, stopped when the test ends.
func Start(t testing.TB) *Postgres {
	t.Helper()
	ctx := context.Background()
	ctr, err := tcpostgres.Run(ctx, Image,
		tcpostgres.WithDatabase("test"),
		tcpostgres.WithUsername("test"),
		tcpostgres.WithPassword("test"),
		tcpostgres.BasicWaitStrategies(),
		// Through t.Log: shown for a failing test or with -v, not on every run.
		testcontainers.WithLogger(tclog.TestLogger(t)),
	)
	testcontainers.CleanupContainer(t, ctr)
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	ownerURL, err := ctr.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatalf("postgres connection string: %v", err)
	}
	return &Postgres{container: ctr, ownerURL: ownerURL}
}

// StartMigrated starts Postgres, migrates it as the owner and gives club_app a login with a
// random password the way the migrate command does.
func StartMigrated(t testing.TB) *Postgres {
	t.Helper()
	p := Start(t)
	ctx := context.Background()
	all, err := migrate.Load(migrations.FS)
	if err != nil {
		t.Fatalf("load migrations: %v", err)
	}
	if _, err := migrate.Run(ctx, p.ownerURL, all); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	p.appPassword = RandomHex(t, 24)
	if err := db.EnableAppRoleLogin(ctx, p.ownerURL, p.appPassword); err != nil {
		t.Fatalf("enable club_app login: %v", err)
	}
	return p
}

// OwnerURL connects as the owner. Fixture work the api never does (TRUNCATE) uses it.
func (p *Postgres) OwnerURL() string { return p.ownerURL }

// AppURL connects as club_app, as the api does in production, so a statement the migrations do
// not grant fails in the tests too.
func (p *Postgres) AppURL() string {
	return WithUser(p.ownerURL, db.AppRole, p.appPassword)
}

// DatabaseURL is the owner's URL for another database of the same server.
func (p *Postgres) DatabaseURL(name string) string {
	u, err := url.Parse(p.ownerURL)
	if err != nil {
		panic(err) // the container's own URL always parses
	}
	u.Path = "/" + name
	return u.String()
}

// CreateDatabase creates an empty database on the same server and returns the owner's URL of it.
func (p *Postgres) CreateDatabase(t testing.TB, name string) string {
	t.Helper()
	p.ExecAsOwner(t, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize())
	return p.DatabaseURL(name)
}

// ExecAsOwner runs sql as the owner on the container's database.
func (p *Postgres) ExecAsOwner(t testing.TB, sql string, args ...any) {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, p.ownerURL)
	if err != nil {
		t.Fatalf("connect as owner: %v", err)
	}
	defer func() { _ = conn.Close(ctx) }()
	if _, err := conn.Exec(ctx, sql, args...); err != nil {
		t.Fatalf("exec as owner: %v", err)
	}
}

// TruncateAsOwner empties tables between tests: fixture work the api never does, so club_app has
// no grant for it.
func (p *Postgres) TruncateAsOwner(t testing.TB, tables ...string) {
	t.Helper()
	quoted := make([]string, len(tables))
	for i, table := range tables {
		quoted[i] = pgx.Identifier{table}.Sanitize()
	}
	p.ExecAsOwner(t, "TRUNCATE "+strings.Join(quoted, ", ")+" CASCADE")
}

// Run runs a command inside the container (e.g. pg_dump) and returns its output.
func (p *Postgres) Run(t testing.TB, cmd ...string) string {
	t.Helper()
	code, reader, err := p.container.Exec(context.Background(), cmd, tcexec.Multiplexed())
	if err != nil {
		t.Fatalf("exec %v: %v", cmd, err)
	}
	out, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read output of %v: %v", cmd, err)
	}
	if code != 0 {
		t.Fatalf("%v exited %d: %s", cmd, code, out)
	}
	return string(out)
}

// WithUser returns databaseURL with another user and password.
func WithUser(databaseURL, user, password string) string {
	u, err := url.Parse(databaseURL)
	if err != nil {
		panic(err) // only called with URLs from this package
	}
	u.User = url.UserPassword(user, password)
	return u.String()
}

// RandomHex is n random bytes in hex, for test secrets: random per run, like every test secret.
func RandomHex(t testing.TB, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}
