package migrate_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/logging"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/migrate"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
	"github.com/tanapoom1997/club-registration/apps/api-go/migrations"
)

// A fictional row value a failing migration's error would carry (Postgres's detail field).
const duplicatedName = "Fictional Duplicate Person"

const peopleMigration = `-- Up Migration
CREATE TABLE fictional_people (name text NOT NULL);
INSERT INTO fictional_people (name) VALUES ('` + duplicatedName + `'), ('` + duplicatedName + `');
-- Down Migration
DROP TABLE fictional_people;
`

// Fails with 23505 and detail "Key (name)=(Fictional Duplicate Person) is duplicated."
const uniqueNameMigration = `-- Up Migration
CREATE UNIQUE INDEX fictional_people_name_key ON fictional_people (name);
-- Down Migration
DROP INDEX fictional_people_name_key;
`

func files(contents map[string]string) fstest.MapFS {
	fsys := fstest.MapFS{}
	for name, content := range contents {
		fsys[name] = &fstest.MapFile{Data: []byte(content)}
	}
	return fsys
}

func names(ms []migrate.Migration) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.Name
	}
	return out
}

func TestLoadOrdersByNumericPrefix(t *testing.T) {
	tests := []struct {
		name  string
		files []string
		want  []string
	}{
		{
			"numbers, not text",
			[]string{"10_b.sql", "2_a.sql", "1_c.sql"},
			[]string{"1_c", "2_a", "10_b"},
		},
		{
			"timestamps as the repo names them",
			[]string{"20261116100000_b.sql", "20261102000000_a.sql", "20261116000000_c.sql"},
			[]string{"20261102000000_a", "20261116000000_c", "20261116100000_b"},
		},
		{
			"17 digits read as a date with milliseconds",
			[]string{"20261102000000001_b.sql", "20261102000000000_a.sql"},
			[]string{"20261102000000000_a", "20261102000000001_b"},
		},
		{"only .sql files", []string{"1_a.sql", "2_b.txt", "README"}, []string{"1_a"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			contents := map[string]string{}
			for _, f := range tt.files {
				contents[f] = "SELECT 1"
			}

			got, err := migrate.Load(files(contents))
			if err != nil {
				t.Fatal(err)
			}

			if !slices.Equal(names(got), tt.want) {
				t.Errorf("order = %v, want %v", names(got), tt.want)
			}
		})
	}
}

func TestLoadRefusesANameWithoutNumericPrefix(t *testing.T) {
	_, err := migrate.Load(files(map[string]string{"fictional.sql": "SELECT 1"}))

	if err == nil || !strings.Contains(err.Error(), "numeric prefix") {
		t.Fatalf("error = %v", err)
	}
}

func TestLoadTakesTheUpPart(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{
			"up then down",
			"-- Up Migration\nCREATE TABLE a ();\n-- Down Migration\nDROP TABLE a;\n",
			"-- Up Migration\nCREATE TABLE a ();\n;",
		},
		{
			"no markers: the whole file",
			"CREATE TABLE a ();",
			"CREATE TABLE a ();",
		},
		{
			"down before up: up to the end",
			"-- Down Migration\nDROP TABLE a;\n-- Up Migration\nCREATE TABLE a ();",
			"-- Up Migration\nCREATE TABLE a ();",
		},
		{
			"markers in any case and spacing",
			"  --- up   migration\nSELECT 1;\n-- DOWN MIGRATION\nSELECT 2;",
			"  --- up   migration\nSELECT 1;\n;",
		},
		{
			"a comment mentioning migrations is no marker",
			"-- Up Migration\n-- the migration table\nSELECT 1;",
			"-- Up Migration\n-- the migration table\nSELECT 1;",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := migrate.Load(files(map[string]string{"1_a.sql": tt.content}))
			if err != nil {
				t.Fatal(err)
			}

			if got[0].Up != tt.want {
				t.Errorf("Up = %q, want %q", got[0].Up, tt.want)
			}
		})
	}
}

func TestLoadReadsTheEmbeddedMigrations(t *testing.T) {
	got, err := migrate.Load(migrations.FS)
	if err != nil {
		t.Fatal(err)
	}

	if len(got) == 0 || got[0].Name != "20261102000000_initial-schema" {
		t.Fatalf("migrations = %v", names(got))
	}
	for _, m := range got {
		if strings.Contains(m.Up, "-- Down Migration") {
			t.Errorf("%s runs its down part going up", m.Name)
		}
	}
}

type logEntry struct {
	Level                  string          `json:"level"`
	Msg                    string          `json:"msg"`
	Applied                []string        `json:"applied"`
	FirstNotApplied        string          `json:"firstNotApplied"`
	FirstNotAppliedUnknown json.RawMessage `json:"firstNotAppliedUnknown"`
	Err                    struct {
		Code string `json:"code"`
	} `json:"err"`
}

func runWithReport(t *testing.T, databaseURL string, fsys fstest.MapFS) (bool, []logEntry, string) {
	t.Helper()
	var out bytes.Buffer
	ok := migrate.RunWithReport(t.Context(), databaseURL, fsys, logging.New(&out, slog.LevelInfo))
	var entries []logEntry
	for line := range strings.Lines(out.String()) {
		var e logEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		entries = append(entries, e)
	}
	return ok, entries, out.String()
}

func appliedRows(t *testing.T, databaseURL string) []string {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	rows, err := conn.Query(t.Context(), "SELECT name FROM pgmigrations ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestRunWithReport(t *testing.T) {
	pg := pgtest.Start(t)
	databases := 0
	// A database of its own per test, so each starts with nothing applied.
	freshDatabase := func(t *testing.T) string {
		t.Helper()
		databases++
		return pg.CreateDatabase(t, fmt.Sprintf("fictional_migrate_%d", databases))
	}
	people := files(map[string]string{"1_fictional-people.sql": peopleMigration})

	t.Run("names every migration it applied, in order", func(t *testing.T) {
		databaseURL := freshDatabase(t)

		ok, entries, _ := runWithReport(t, databaseURL, files(map[string]string{
			"1_fictional-people.sql": peopleMigration,
			"2_fictional-second.sql": "-- Up Migration\nCREATE TABLE fictional_second ();",
		}))

		if !ok || len(entries) != 1 || entries[0].Level != "info" ||
			entries[0].Msg != "migrations applied" ||
			!slices.Equal(entries[0].Applied, []string{"1_fictional-people", "2_fictional-second"}) {
			t.Fatalf("ok = %v, entries = %+v", ok, entries)
		}
	})

	t.Run("says so when there is nothing to apply", func(t *testing.T) {
		databaseURL := freshDatabase(t)
		runWithReport(t, databaseURL, people)

		ok, entries, output := runWithReport(t, databaseURL, people)

		if !ok || len(entries) != 1 || entries[0].Msg != "no pending migrations" ||
			!strings.Contains(output, `"applied":[]`) {
			t.Fatalf("ok = %v, output = %s", ok, output)
		}
	})

	t.Run("names the migration that failed and logs its error without the row values", func(t *testing.T) {
		databaseURL := freshDatabase(t)

		ok, entries, output := runWithReport(t, databaseURL, files(map[string]string{
			"1_fictional-people.sql":      peopleMigration,
			"2_fictional-unique-name.sql": uniqueNameMigration,
		}))

		if ok || len(entries) != 1 {
			t.Fatalf("ok = %v, entries = %+v", ok, entries)
		}
		e := entries[0]
		if e.Level != "error" || e.Msg != "migration failed" ||
			e.FirstNotApplied != "2_fictional-unique-name" || e.Err.Code != "23505" {
			t.Errorf("entry = %+v", e)
		}
		if strings.Contains(output, duplicatedName) {
			t.Errorf("the log quotes a row value: %s", output)
		}
	})

	t.Run("keeps the migrations before a failed one and nothing of the failed one", func(t *testing.T) {
		databaseURL := freshDatabase(t)

		runWithReport(t, databaseURL, files(map[string]string{
			"1_fictional-people.sql": peopleMigration,
			"2_fictional-partly.sql": "CREATE TABLE fictional_partly (); SELECT 1/0;",
		}))

		if got := appliedRows(t, databaseURL); !slices.Equal(got, []string{"1_fictional-people"}) {
			t.Errorf("applied = %v", got)
		}
		var exists bool
		conn, err := pgx.Connect(t.Context(), databaseURL)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close(context.Background()) }()
		if err := conn.QueryRow(t.Context(),
			"SELECT to_regclass('fictional_partly') IS NOT NULL").Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if exists {
			t.Error("the failed migration's first statement stayed")
		}
	})

	t.Run("logs a database it cannot reach as an error, without the connection string", func(t *testing.T) {
		ok, entries, output := runWithReport(t, pgtest.UnreachableURL, people)

		if ok || len(entries) != 1 || entries[0].Msg != "migration failed" ||
			entries[0].Err.Code != "ECONNREFUSED" || entries[0].FirstNotAppliedUnknown == nil {
			t.Fatalf("ok = %v, output = %s", ok, output)
		}
		if strings.Contains(output, "fictional-secret-pw") {
			t.Errorf("the log has the password: %s", output)
		}
	})

	t.Run("refuses a migration that sorts before one already applied", func(t *testing.T) {
		databaseURL := freshDatabase(t)
		later := map[string]string{"1_a.sql": "SELECT 1", "3_c.sql": "SELECT 3"}
		if _, err := migrate.Run(t.Context(), databaseURL, mustLoad(t, files(later))); err != nil {
			t.Fatal(err)
		}
		later["2_b.sql"] = "SELECT 2"

		_, err := migrate.Run(t.Context(), databaseURL, mustLoad(t, files(later)))

		want := "not run migration 2_b is preceding already run migration 3_c"
		if err == nil || err.Error() != want {
			t.Fatalf("error = %v, want %q", err, want)
		}
	})

	t.Run("refuses to run while another migrator holds the lock", func(t *testing.T) {
		databaseURL := freshDatabase(t)
		holder, err := pgx.Connect(t.Context(), databaseURL)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holder.Close(context.Background()) }()
		if _, err := holder.Exec(t.Context(), "SELECT pg_advisory_lock(7241865325823964)"); err != nil {
			t.Fatal(err)
		}

		_, err = migrate.Run(t.Context(), databaseURL, mustLoad(t, people))

		if !errors.Is(err, migrate.ErrLocked) {
			t.Fatalf("error = %v, want ErrLocked", err)
		}
	})

	t.Run("creates node-pg-migrate's table", func(t *testing.T) {
		databaseURL := freshDatabase(t)
		if _, err := migrate.Run(t.Context(), databaseURL, mustLoad(t, people)); err != nil {
			t.Fatal(err)
		}

		got := columns(t, databaseURL)

		want := []string{
			"id integer NO nextval('pgmigrations_id_seq'::regclass)",
			"name character varying NO ",
			"run_on timestamp without time zone NO ",
		}
		if !slices.Equal(got, want) {
			t.Errorf("columns = %q, want %q", got, want)
		}
	})

	t.Run("gives an existing table without a primary key one, as node-pg-migrate does", func(t *testing.T) {
		databaseURL := freshDatabase(t)
		conn, err := pgx.Connect(t.Context(), databaseURL)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close(context.Background()) }()
		if _, err := conn.Exec(t.Context(), `CREATE TABLE pgmigrations
			(id serial, name varchar(255) NOT NULL, run_on timestamp NOT NULL)`); err != nil {
			t.Fatal(err)
		}

		if _, err := migrate.Run(t.Context(), databaseURL, mustLoad(t, people)); err != nil {
			t.Fatal(err)
		}

		var keys int
		if err := conn.QueryRow(t.Context(), `SELECT count(*) FROM information_schema.table_constraints
			WHERE table_name = 'pgmigrations' AND constraint_type = 'PRIMARY KEY'`).Scan(&keys); err != nil {
			t.Fatal(err)
		}
		if keys != 1 {
			t.Errorf("primary keys = %d", keys)
		}
	})
}

func mustLoad(t *testing.T, fsys fstest.MapFS) []migrate.Migration {
	t.Helper()
	ms, err := migrate.Load(fsys)
	if err != nil {
		t.Fatal(err)
	}
	return ms
}

func columns(t *testing.T, databaseURL string) []string {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	rows, err := conn.Query(t.Context(), `SELECT column_name || ' ' || data_type || ' ' ||
		is_nullable || ' ' || coalesce(column_default, '')
		FROM information_schema.columns WHERE table_name = 'pgmigrations' ORDER BY ordinal_position`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return got
}
