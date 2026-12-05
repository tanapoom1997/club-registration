package migrate_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/migrate"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
	"github.com/tanapoom1997/club-registration/apps/api-go/migrations"
)

// Until the cutover both apis run against one schema, so whichever migrated a database, the other
// must find nothing to do. These tests run the Node api's real migrate command
// (apps/api/src/migrate.ts through tsx), which needs Node 24 and `pnpm install`; CI's check job
// has both, so there they never skip.

const minNodeMajor = 24

var nodeAPIDir = filepath.Join("..", "..", "..", "api")

// nodeMigrate returns a function that runs the Node migrate command against a database and
// returns its log lines, or skips the test outside CI when Node 24 or the install is missing.
func nodeMigrate(t *testing.T) func(t *testing.T, databaseURL string) []map[string]any {
	t.Helper()
	unavailable := func(reason string) {
		t.Helper()
		if os.Getenv("CI") != "" {
			t.Fatalf("the Node migrate command cannot run in CI: %s", reason)
		}
		t.Skipf("Node migrate command not available (%s); run through pnpm test with Node 24", reason)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		unavailable("no node on PATH")
	}
	version, err := exec.CommandContext(t.Context(), node, "--version").Output() //nolint:gosec // G204: node from PATH, as pnpm runs it
	if err != nil {
		unavailable("node --version failed")
	}
	major, err := strconv.Atoi(strings.SplitN(strings.TrimPrefix(string(version), "v"), ".", 2)[0])
	if err != nil || major < minNodeMajor {
		unavailable("node " + strings.TrimSpace(string(version)) + " is older than 24")
	}
	tsx := filepath.Join(nodeAPIDir, "node_modules", "tsx", "dist", "cli.mjs")
	if _, err := os.Stat(tsx); err != nil {
		unavailable("apps/api has no tsx; run pnpm install")
	}

	return func(t *testing.T, databaseURL string) []map[string]any {
		t.Helper()
		//nolint:gosec // G204: node from PATH and the repo's own Node api, as pnpm runs them
		cmd := exec.CommandContext(t.Context(), node, filepath.Join("node_modules", "tsx", "dist", "cli.mjs"),
			"--conditions=@club-registration/source", filepath.Join("src", "migrate.ts"))
		cmd.Dir = nodeAPIDir
		// Only what migrate reads: no APP_DB_PASSWORD from the developer's shell.
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"),
			"DATABASE_URL=" + databaseURL}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("node migrate: %v\n%s", err, out)
		}
		var entries []map[string]any
		for line := range strings.Lines(string(out)) {
			var entry map[string]any
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				t.Fatalf("node migrate printed %q: %v", line, err)
			}
			entries = append(entries, entry)
		}
		return entries
	}
}

func embedded(t *testing.T) []migrate.Migration {
	t.Helper()
	ms, err := migrate.Load(migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	return ms
}

// The owner and the run times differ by database; the rest of pg_dump's schema must not.
var dumpNoise = regexp.MustCompile(`(?m)^(--.*|\\(un)?restrict .*)$`)

func schemaDump(t *testing.T, pg *pgtest.Postgres, database string) string {
	t.Helper()
	dump := pg.Run(t, "pg_dump", "--schema-only", "--no-owner", "-U", "test", "-d", database)
	return dumpNoise.ReplaceAllString(dump, "")
}

func TestNodeAndGoMigrateTheSameSchema(t *testing.T) {
	runNode := nodeMigrate(t)
	pg := pgtest.Start(t)
	byNode := pg.CreateDatabase(t, "fictional_by_node")
	byGo := pg.CreateDatabase(t, "fictional_by_go")
	all := embedded(t)
	names := make([]string, len(all))
	for i, m := range all {
		names[i] = m.Name
	}

	t.Run("a database Node migrated is up to date for Go", func(t *testing.T) {
		entries := runNode(t, byNode)
		if len(entries) != 1 || entries[0]["msg"] != "migrations applied" {
			t.Fatalf("node migrate: %v", entries)
		}
		before := appliedRows(t, byNode)

		applied, err := migrate.Run(t.Context(), byNode, all)

		if err != nil || len(applied) != 0 {
			t.Fatalf("Go applied %v, %v", applied, err)
		}
		if after := appliedRows(t, byNode); !slices.Equal(after, before) || !slices.Equal(after, names) {
			t.Errorf("pgmigrations went from %v to %v", before, after)
		}
	})

	t.Run("a database Go migrated is up to date for Node", func(t *testing.T) {
		if _, err := migrate.Run(t.Context(), byGo, all); err != nil {
			t.Fatal(err)
		}

		entries := runNode(t, byGo)

		if len(entries) != 1 || entries[0]["msg"] != "no pending migrations" {
			t.Fatalf("node migrate: %v", entries)
		}
		if after := appliedRows(t, byGo); !slices.Equal(after, names) {
			t.Errorf("pgmigrations = %v", after)
		}
	})

	t.Run("both build the same schema", func(t *testing.T) {
		node, goSchema := schemaDump(t, pg, "fictional_by_node"), schemaDump(t, pg, "fictional_by_go")

		if !strings.Contains(goSchema, "CREATE TABLE public.registrations") {
			t.Fatalf("the dump has no schema:\n%s", goSchema)
		}
		if node != goSchema {
			t.Errorf("schemas differ\n--- node ---\n%s\n--- go ---\n%s", node, goSchema)
		}
	})
}
