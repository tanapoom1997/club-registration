package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
)

func env(vars map[string]string) config.LookupFunc {
	return func(name string) (string, bool) {
		v, ok := vars[name]
		return v, ok
	}
}

// at keeps the credentials in a test's own directory: no test writes the repo's real file.
func at(path string) func() (string, error) {
	return func() (string, error) { return path, nil }
}

func TestRefusesAnythingButSeedDev(t *testing.T) {
	for _, args := range [][]string{nil, {"fictional"}, {"seed-dev", "--force"}, {"seed-dev", "--reset", "x"},
		{"seed-dev", "--reset=true"}} {
		err := run(t.Context(), args, env(nil), at(filepath.Join(t.TempDir(), "c")), &bytes.Buffer{}, &bytes.Buffer{})

		if err == nil || !strings.Contains(err.Error(), "usage") {
			t.Errorf("run(%v) = %v", args, err)
		}
	}
}

func TestRefusesToRunWithAppEnvProduction(t *testing.T) {
	var stderr bytes.Buffer
	path := filepath.Join(t.TempDir(), credentialsName)

	// No DATABASE_URL either: the refusal comes before any configuration is read.
	err := run(t.Context(), []string{"seed-dev"}, env(map[string]string{"APP_ENV": "production"}), at(path),
		&bytes.Buffer{}, &stderr)

	if !errors.Is(err, errReported) || stderr.String() != "seed-dev refuses to run with APP_ENV=production\n" {
		t.Errorf("%v, %q", err, stderr.String())
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the credentials file was touched: %v", err)
	}
}

func TestNeedsADatabaseURL(t *testing.T) {
	err := run(t.Context(), []string{"seed-dev"}, env(nil), at(filepath.Join(t.TempDir(), "c")),
		&bytes.Buffer{}, &bytes.Buffer{})

	var cfgErr *config.Error
	if !errors.As(err, &cfgErr) || !strings.Contains(err.Error(), "DATABASE_URL") {
		t.Errorf("error = %v", err)
	}
}

func TestCredentialsLiveAtTheRepoRoot(t *testing.T) {
	path, err := credentialsPath()
	if err != nil {
		t.Fatal(err)
	}

	root := filepath.Dir(path)
	if filepath.Base(path) != credentialsName {
		t.Errorf("path = %s", path)
	}
	if _, err := os.Stat(filepath.Join(root, repoMarker)); err != nil {
		t.Errorf("%s is not the repo root: %v", root, err)
	}

	t.Chdir(t.TempDir())
	if _, err := credentialsPath(); err == nil {
		t.Error("found a repo root outside the repo")
	}
}

var credentialLine = regexp.MustCompile(`^(\S+) +(admin|student) +([a-km-np-z2-9]{10})$`)

func readCredentials(t *testing.T, path string) map[string]string {
	t.Helper()
	text, err := os.ReadFile(path) //nolint:gosec // G304: a file in the test's own temp directory
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(text), "\n"), "\n")
	if lines[0] != header {
		t.Fatalf("first line %q", lines[0])
	}
	out := map[string]string{}
	for _, line := range lines[1:] {
		m := credentialLine.FindStringSubmatch(line)
		if m == nil {
			t.Fatalf("line %q", line)
		}
		out[m[1]] = m[3]
	}
	return out
}

func TestSeedDev(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	// seed-dev runs as the database owner, as the developer's .env has it.
	vars := map[string]string{"DATABASE_URL": pg.OwnerURL(), "APP_ENV": "development"}
	path := filepath.Join(t.TempDir(), credentialsName)
	seedDev := func(t *testing.T, args ...string) string {
		t.Helper()
		var stdout bytes.Buffer
		if err := run(t.Context(), append([]string{"seed-dev"}, args...), env(vars), at(path), &stdout,
			&bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		return stdout.String()
	}

	t.Run("creates the accounts and keeps their passwords in an owner-only file", func(t *testing.T) {
		stdout := seedDev(t)

		known := readCredentials(t, path)
		if len(known) != 4 {
			t.Fatalf("file has %v", known)
		}
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("mode %v, %v", info.Mode().Perm(), err)
		}
		want := "Demo accounts (also in " + path + "):\n" +
			"  demo-admin   admin    " + known["demo-admin"] + "\n" +
			"  demo1001     student  " + known["demo1001"] + "\n" +
			"  demo1002     student  " + known["demo1002"] + "\n" +
			"  demo2001     student  " + known["demo2001"] + "\n"
		if stdout != want {
			t.Errorf("stdout = %q\nwant %q", stdout, want)
		}
	})

	t.Run("keeps the passwords on a rerun and tightens the file's mode", func(t *testing.T) {
		before := readCredentials(t, path)
		if err := os.Chmod(path, 0o644); err != nil { //nolint:gosec // G302: loosened on purpose, to see it tightened
			t.Fatal(err)
		}

		stdout := seedDev(t)

		if after := readCredentials(t, path); len(after) != 4 || after["demo1001"] != before["demo1001"] {
			t.Errorf("passwords went from %v to %v", before, after)
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("mode %v", info.Mode().Perm())
		}
		if strings.Contains(stdout, "unknown") {
			t.Errorf("stdout = %q", stdout)
		}
	})

	t.Run("reads the file as Node does and says which passwords it lost", func(t *testing.T) {
		known := readCredentials(t, path)
		// demo1001 kept (with whitespace Node's split(/\s+/) takes), demo1002 behind a leading space
		// (an empty first field to Node, so not read), the rest gone; comments and other IDs ignored.
		text := "# a comment\n\n" +
			"demo1001\t student\u00A0" + known["demo1001"] + "\r\n" +
			" demo1002 student " + known["demo1002"] + "\n" +
			"fictional-other student pw\n"
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}

		stdout := seedDev(t)

		if !strings.Contains(stdout, "  demo1001     student  "+known["demo1001"]+"\n") ||
			!strings.Contains(stdout, "  demo1002     student  (unknown)\n") ||
			!strings.HasSuffix(stdout, "Password unknown for demo-admin, demo1002, demo2001: go run ./cmd/club-dev seed-dev --reset\n") {
			t.Errorf("stdout = %q", stdout)
		}
		if got := readCredentials(t, path); len(got) != 1 || got["demo1001"] != known["demo1001"] {
			t.Errorf("file = %v", got)
		}
	})

	t.Run("gives every account a new password with --reset", func(t *testing.T) {
		before := readCredentials(t, path)

		seedDev(t, "--reset")

		after := readCredentials(t, path)
		if len(after) != 4 || after["demo1001"] == before["demo1001"] {
			t.Errorf("passwords went from %v to %v", before, after)
		}
	})

	t.Run("fails on a file it cannot read", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "a-directory")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}

		err := run(t.Context(), []string{"seed-dev"}, env(vars), at(dir), &bytes.Buffer{}, &bytes.Buffer{})

		if err == nil {
			t.Error("a directory was read as the credentials file")
		}
	})
}

func TestExitCode(t *testing.T) {
	tests := []struct {
		err    error
		code   int
		stderr string
	}{
		{nil, 0, ""},
		{errReported, 1, ""},
		{errors.New("fictional failure"), 1, "club-dev: fictional failure\n"},
	}
	for _, tt := range tests {
		var stderr bytes.Buffer

		if code := exitCode(tt.err, &stderr); code != tt.code || stderr.String() != tt.stderr {
			t.Errorf("exitCode(%v) = %d, %q", tt.err, code, stderr.String())
		}
	}
}

func TestReportsADatabaseItCannotReach(t *testing.T) {
	err := run(t.Context(), []string{"seed-dev"}, env(map[string]string{"DATABASE_URL": pgtest.UnreachableURL}),
		at(filepath.Join(t.TempDir(), credentialsName)), &bytes.Buffer{}, &bytes.Buffer{})

	if err == nil || errors.Is(err, errReported) {
		t.Errorf("error = %v", err)
	}
}
