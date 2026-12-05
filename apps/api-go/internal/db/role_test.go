package db_test

import (
	"context"
	"errors"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/migrate"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
	"github.com/tanapoom1997/club-registration/apps/api-go/migrations"
)

const (
	permissionDenied = "42501"
	invalidPassword  = "28P01"
)

var tablePrivileges = []string{"SELECT", "INSERT", "UPDATE", "DELETE", "TRUNCATE", "REFERENCES", "TRIGGER"}

// expectedPrivileges is every table in public and what club_app may do with it: the whole list,
// so a new table without grants, or a grant nobody meant, fails here. Change it together with the
// migration's GRANTs (and EXPECTED_PRIVILEGES in apps/api/test/db-role.test.ts until the
// cutover). has_table_privilege sees table-level grants only; column-level ones are below.
var expectedPrivileges = map[string][]string{
	"club_advisors":       {"SELECT", "INSERT", "DELETE"},
	"clubs":               {"SELECT", "INSERT", "UPDATE"},
	"password_issuances":  {"SELECT", "INSERT"},
	"password_resets":     {"SELECT", "INSERT"},
	"pgmigrations":        {},
	"queue_tickets":       {"SELECT", "INSERT"},
	"registration_events": {"SELECT", "INSERT"},
	"registrations":       {"SELECT", "INSERT", "DELETE"},
	"rounds":              {"SELECT", "INSERT", "UPDATE", "DELETE"},
	"student_profiles":    {"SELECT", "INSERT", "UPDATE"},
	"users":               {"SELECT", "INSERT", "UPDATE"},
	"waitlist_entries":    {"SELECT", "INSERT", "DELETE"},
}

var columnPrivileges = []string{"SELECT", "INSERT", "UPDATE", "REFERENCES"}

// expectedColumnPrivileges is what club_app holds on single columns of a table it lacks them on
// as a whole: the change of club moves a registration to another club and re-dates it, and
// nothing else of the row (round_id, student_id) may ever be rewritten by the api. The queue
// moves a ticket's status, heartbeat and admission time only: its place (created_at), student and
// round stay as joined.
var expectedColumnPrivileges = map[string]map[string][]string{
	"queue_tickets": {"UPDATE": {"status", "last_seen_at", "admitted_at"}},
	"registrations": {"UPDATE": {"club_id", "created_at"}},
}

func connect(t *testing.T, databaseURL string) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

func TestAppRole(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	owner := connect(t, pg.OwnerURL())
	app := connect(t, pg.AppURL())

	t.Run("has exactly the table privileges the api needs", func(t *testing.T) {
		rows, err := owner.Query(t.Context(), `SELECT t.tablename,
			  array(SELECT p FROM unnest($2::text[]) WITH ORDINALITY AS u(p, n)
			        WHERE has_table_privilege($1, format('public.%I', t.tablename), p)
			        ORDER BY n)
			FROM pg_tables t WHERE t.schemaname = 'public' ORDER BY t.tablename`,
			db.AppRole, tablePrivileges)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string][]string{}
		var table string
		var privileges []string
		_, err = pgx.ForEachRow(rows, []any{&table, &privileges}, func() error {
			got[table] = privileges
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

		if !reflect.DeepEqual(got, expectedPrivileges) {
			t.Errorf("privileges = %v\nwant %v", got, expectedPrivileges)
		}
	})

	t.Run("has exactly the column privileges the api needs beyond its table privileges", func(t *testing.T) {
		rows, err := owner.Query(t.Context(), `SELECT c.relname, p.privilege,
			  array_agg(a.attname::text ORDER BY a.attnum)
			FROM pg_class c
			JOIN pg_namespace n ON n.oid = c.relnamespace AND n.nspname = 'public'
			JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
			CROSS JOIN unnest($2::text[]) AS p(privilege)
			WHERE c.relkind = 'r'
			  AND has_column_privilege($1, c.oid, a.attnum, p.privilege)
			  AND NOT has_table_privilege($1, c.oid, p.privilege)
			GROUP BY c.relname, p.privilege
			ORDER BY c.relname, p.privilege`, db.AppRole, columnPrivileges)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]map[string][]string{}
		var table, privilege string
		var columns []string
		_, err = pgx.ForEachRow(rows, []any{&table, &privilege, &columns}, func() error {
			if got[table] == nil {
				got[table] = map[string][]string{}
			}
			got[table][privilege] = columns
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

		if !reflect.DeepEqual(got, expectedColumnPrivileges) {
			t.Errorf("column privileges = %v\nwant %v", got, expectedColumnPrivileges)
		}
	})

	t.Run("is no superuser and cannot create roles, databases or objects in public", func(t *testing.T) {
		var attrs [7]bool
		err := owner.QueryRow(t.Context(), `SELECT rolsuper, rolcreaterole, rolcreatedb,
			  rolreplication, rolbypassrls, rolcanlogin, has_schema_privilege($1, 'public', 'CREATE')
			FROM pg_roles WHERE rolname = $1`, db.AppRole).Scan(
			&attrs[0], &attrs[1], &attrs[2], &attrs[3], &attrs[4], &attrs[5], &attrs[6])
		if err != nil {
			t.Fatal(err)
		}

		if want := [7]bool{false, false, false, false, false, true, false}; attrs != want {
			t.Errorf("superuser, createrole, createdb, replication, bypassrls, login, create = %v", attrs)
		}
	})

	cannot := []struct {
		action string
		sql    string
	}{
		{"change the schema", "CREATE TABLE fictional_table (id integer)"},
		{"alter a table", "ALTER TABLE users ADD COLUMN fictional_column text"},
		{"rewrite the event log", "UPDATE registration_events SET club_id = NULL"},
		{"delete from the event log", "DELETE FROM registration_events"},
		{"empty a table", "TRUNCATE registrations"},
		{"move a registration to another student", "UPDATE registrations SET student_id = student_id"},
		{"move a registration to another round", "UPDATE registrations SET round_id = round_id"},
		// Moving to another waitlist is a delete and an insert, never a rewrite of a place.
		{"reorder a waitlist", "UPDATE waitlist_entries SET created_at = created_at"},
		{"move a waitlist entry to another club", "UPDATE waitlist_entries SET club_id = club_id"},
		// A ticket ends as expired or done and stays; rejoining is a new ticket at the back.
		{"delete a queue ticket", "DELETE FROM queue_tickets"},
		{"move a queue ticket up the queue", "UPDATE queue_tickets SET created_at = created_at"},
		{"hand a queue ticket to another student", "UPDATE queue_tickets SET student_id = student_id"},
		{"move a queue ticket to another round", "UPDATE queue_tickets SET round_id = round_id"},
		{"delete a user", "DELETE FROM users"},
		{"read the migration table", "SELECT name FROM pgmigrations"},
		{"run a program on the database server", "COPY (SELECT 1) TO PROGRAM 'true'"},
		{"read a file on the database server", "SELECT pg_read_file('postgresql.conf')"},
	}
	for _, tt := range cannot {
		t.Run("cannot "+tt.action, func(t *testing.T) {
			_, err := app.Exec(t.Context(), tt.sql)

			if !db.IsPgError(err, permissionDenied, "") {
				t.Errorf("error = %v, want %s", err, permissionDenied)
			}
		})
	}

	t.Run("stores a SCRAM verifier, never the password", func(t *testing.T) {
		var stored string
		if err := owner.QueryRow(t.Context(), "SELECT rolpassword FROM pg_authid WHERE rolname = $1",
			db.AppRole).Scan(&stored); err != nil {
			t.Fatal(err)
		}

		if !strings.HasPrefix(stored, "SCRAM-SHA-256$4096:") {
			t.Errorf("rolpassword = %q", stored)
		}
	})

	t.Run("logs in only with the current password, and a rerun replaces it", func(t *testing.T) {
		next := pgtest.RandomHex(t, 24)
		nextURL := pgtest.WithUser(pg.AppURL(), db.AppRole, next)
		if _, err := pgx.Connect(t.Context(), nextURL); !db.IsPgError(err, invalidPassword, "") {
			t.Fatalf("new password before the change: %v", err)
		}

		if err := db.EnableAppRoleLogin(t.Context(), pg.OwnerURL(), next); err != nil {
			t.Fatal(err)
		}

		var role string
		if err := connect(t, nextURL).QueryRow(t.Context(), "SELECT current_user").Scan(&role); err != nil ||
			role != db.AppRole {
			t.Errorf("current_user = %q, %v", role, err)
		}
		if _, err := pgx.Connect(t.Context(), pg.AppURL()); !db.IsPgError(err, invalidPassword, "") {
			t.Errorf("old password after the change: %v", err)
		}
	})

	t.Run("refuses a password that would not survive in DATABASE_URL", func(t *testing.T) {
		err := db.EnableAppRoleLogin(t.Context(), pg.OwnerURL(), "Not-Hex@and:short")

		if err == nil || !strings.Contains(err.Error(), "APP_DB_PASSWORD") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("reports a database it cannot reach", func(t *testing.T) {
		err := db.EnableAppRoleLogin(t.Context(), pgtest.UnreachableURL, strings.Repeat("ab", 16))

		if err == nil || strings.Contains(err.Error(), "fictional-secret-pw") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("migrates a second database of the same server, where the role already exists", func(t *testing.T) {
		drill := pg.CreateDatabase(t, "fictional_drill")
		all, err := migrate.Load(migrations.FS)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := migrate.Run(t.Context(), drill, all); err != nil {
			t.Fatal(err)
		}

		var granted bool
		if err := connect(t, drill).QueryRow(t.Context(),
			"SELECT has_table_privilege($1, 'public.registration_events', 'INSERT')",
			db.AppRole).Scan(&granted); err != nil || !granted {
			t.Errorf("granted = %v, %v", granted, err)
		}
	})
}

func TestScramSHA256Verifier(t *testing.T) {
	// Computed by scramSha256Verifier in apps/api/src/db-role.ts with the same inputs.
	tests := []struct {
		password   string
		salt       []byte
		iterations int
		want       string
	}{
		{
			"0123456789abcdef0123456789abcdef", []byte("fictional-salt-1"), 4096,
			"SCRAM-SHA-256$4096:ZmljdGlvbmFsLXNhbHQtMQ==$CIY6QhM2EnU+bV0Z1t7HjxBoIUxwFbkrQWkYbZO/xoY=" +
				":44hWSbO3OX3ok9rrmJ7/9ej653EMU8YB0+ZqIedR5UQ=",
		},
		{
			"fedcba9876543210fedcba9876543210ff", []byte(strings.Repeat("\x07", 16)), 10,
			"SCRAM-SHA-256$10:BwcHBwcHBwcHBwcHBwcHBw==$+eQ8s1Cq1D827IhvV6XCe10MhfLwDXkQ2yNQzKBnPdU=" +
				":+1bB8hYQ7PAr9HlRmqLHMuH0pBAUKn3D2Q/9NDPE7fQ=",
		},
	}
	for _, tt := range tests {
		got, err := db.ScramSHA256Verifier(tt.password, tt.salt, tt.iterations)
		if err != nil || got != tt.want {
			t.Errorf("ScramSHA256Verifier(%q) = %q, %v\nwant %q", tt.password, got, err, tt.want)
		}
	}
}

func TestLeastPrivilege(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	appPool := newPool(t, pg.AppURL(), config.DefaultPool)
	ownerPool := newPool(t, pg.OwnerURL(), config.DefaultPool)
	ownerMessage := regexp.MustCompile(`can change the schema; the api must connect as club_app`)

	t.Run("accepts a club_app connection", func(t *testing.T) {
		if err := db.AssertLeastPrivilege(t.Context(), appPool); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("refuses the owner connection the api used before club_app", func(t *testing.T) {
		err := db.AssertLeastPrivilege(t.Context(), ownerPool)

		var unsafe *db.UnsafeRoleError
		if !errors.As(err, &unsafe) || unsafe.Role != "test" || !ownerMessage.MatchString(err.Error()) {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("waiting refuses the owner at once, without treating it as unreachable", func(t *testing.T) {
		var unreachable []error

		err := db.WaitForLeastPrivilege(t.Context(), ownerPool, func(err error) {
			unreachable = append(unreachable, err)
		})

		var unsafe *db.UnsafeRoleError
		if !errors.As(err, &unsafe) || len(unreachable) != 0 {
			t.Fatalf("error = %v, unreachable = %v", err, unreachable)
		}
	})

	t.Run("waiting accepts club_app", func(t *testing.T) {
		if err := db.WaitForLeastPrivilege(t.Context(), appPool, func(error) {}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("keeps trying a database that does not answer until it is told to stop", func(t *testing.T) {
		settings := config.DefaultPool
		settings.ConnectionTimeout = 500 * time.Millisecond
		deadPool := newPool(t, pgtest.UnreachableURL, settings)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		var unreachable []error

		err := db.WaitForLeastPrivilege(ctx, deadPool, func(err error) {
			unreachable = append(unreachable, err)
			stop()
		})

		if !errors.Is(err, context.Canceled) || len(unreachable) != 1 {
			t.Fatalf("error = %v, unreachable = %v", err, unreachable)
		}
	})

	t.Run("does not start waiting when already told to stop", func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		stop()

		if err := db.WaitForLeastPrivilege(ctx, appPool, func(error) {}); !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v", err)
		}
	})
}
