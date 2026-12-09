// Command club-dev holds the Go api's development-only commands. The api image builds only
// cmd/club-api, so nothing here reaches production (Dockerfile; scripts/smoke-images.sh checks).
//
//	club-dev seed-dev [--reset]   create the demo accounts (DATABASE_URL, the owner's in development)
//	                              and keep their passwords in .dev-credentials.txt at the repo root
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/auth"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/demo"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/jsstring"
)

const (
	usage = "usage: club-dev seed-dev [--reset]"
	// credentialsName is gitignored at the repo root; Node's seed-dev writes the same file.
	credentialsName = ".dev-credentials.txt"
	ownerOnly       = 0o600
	header          = "# Fictional local demo accounts written by seed-dev. Never commit this file."
	// repoMarker is the file that marks the repo root.
	repoMarker = "pnpm-workspace.yaml"
)

// errReported is a failure the command already explained; main only sets the exit code.
var errReported = errors.New("failed (see above)")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	err := run(ctx, os.Args[1:], os.LookupEnv, credentialsPath, os.Stdout, os.Stderr)
	stop()
	os.Exit(exitCode(err, os.Stderr))
}

// exitCode is the process's exit status after run returned err, which it writes to stderr unless
// the command reported it already.
func exitCode(err error, stderr io.Writer) int {
	switch {
	case err == nil:
		return 0
	case !errors.Is(err, errReported):
		_, _ = fmt.Fprintln(stderr, "club-dev:", err) // a failed write to stderr has nowhere to go
	}
	return 1
}

// run runs the subcommand args names. credentials says where the demo passwords are kept, so
// tests never touch the real file.
func run(ctx context.Context, args []string, lookup config.LookupFunc, credentials func() (string, error),
	stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] != "seed-dev" {
		return errors.New(usage)
	}
	reset, err := seedArgs(args[1:])
	if err != nil {
		return err
	}
	// The raw variable, before any config is read: a production environment never gets as far as
	// a connection.
	if env, _ := lookup("APP_ENV"); env == string(config.EnvProduction) {
		if _, err := io.WriteString(stderr, "seed-dev refuses to run with APP_ENV=production\n"); err != nil {
			return err
		}
		return errReported
	}
	path, err := credentials()
	if err != nil {
		return err
	}
	cfg, err := config.LoadDatabase(lookup)
	if err != nil {
		return err
	}
	return seedDev(ctx, cfg, reset, path, stdout)
}

// seedArgs is Node's parseArgs with one boolean option: --reset or nothing.
func seedArgs(args []string) (bool, error) {
	switch {
	case len(args) == 0:
		return false, nil
	case len(args) == 1 && args[0] == "--reset":
		return true, nil
	}
	return false, errors.New(usage)
}

// credentialsPath is .dev-credentials.txt at the repo root, found from the working directory up
// (Node finds it from its source file; the Go binary has no source file to go by).
func credentialsPath() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, repoMarker)); err == nil {
			return filepath.Join(dir, credentialsName), nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("no %s above the working directory; run seed-dev inside the repo", repoMarker)
		}
		dir = parent
	}
}

func seedDev(ctx context.Context, cfg config.Database, reset bool, path string, stdout io.Writer) error {
	pool, err := db.NewPool(ctx, cfg.DatabaseURL, cfg.Pool)
	if err != nil {
		return err
	}
	defer pool.Close()

	result, err := demo.Seed(ctx, pool, auth.NewDefaultHasher(), reset)
	if err != nil {
		return err
	}
	known, err := readKnownPasswords(path)
	if err != nil {
		return err
	}
	for _, c := range result.Issued {
		known[c.LoginID] = c.Password
	}
	if err := writeKnownPasswords(path, known); err != nil {
		return err
	}

	var out strings.Builder
	fmt.Fprintf(&out, "Demo accounts (also in %s):\n", path)
	for _, a := range demo.Accounts() {
		password, ok := known[a.LoginID]
		if !ok {
			password = "(unknown)"
		}
		fmt.Fprintf(&out, "  %-12s %-8s %s\n", a.LoginID, a.Role, password)
	}
	var lost []string
	for _, id := range result.Unchanged {
		if _, ok := known[id]; !ok {
			lost = append(lost, id)
		}
	}
	if len(lost) > 0 {
		fmt.Fprintf(&out, "Password unknown for %s: go run ./cmd/club-dev seed-dev --reset\n",
			strings.Join(lost, ", "))
	}
	_, err = io.WriteString(stdout, out.String())
	return err
}

// jsWhitespace is JavaScript's \s, which Node splits the file's lines with.
var jsWhitespace = regexp.MustCompile(
	`[\t\n\v\f\r \x{00A0}\x{1680}\x{2000}-\x{200A}\x{2028}\x{2029}\x{202F}\x{205F}\x{3000}\x{FEFF}]+`)

// readKnownPasswords reads the file as Node's seed-dev does: lines that are not blank or a
// comment, split at whitespace into login ID, role and password. A missing file knows nothing.
func readKnownPasswords(path string) (map[string]string, error) {
	known := map[string]string{}
	text, err := os.ReadFile(path) //nolint:gosec // G304: the repo's own credentials file
	if errors.Is(err, fs.ErrNotExist) {
		return known, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", credentialsName, err)
	}
	for _, line := range strings.Split(string(text), "\n") {
		if jsstring.Trim(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := jsWhitespace.Split(line, -1)
		if len(fields) >= 3 && fields[0] != "" && fields[2] != "" {
			known[fields[0]] = fields[2]
		}
	}
	return known, nil
}

// writeKnownPasswords writes the demo accounts' passwords, owner-only: the file is for this
// machine's developer alone.
func writeKnownPasswords(path string, known map[string]string) error {
	var lines []string
	for _, a := range demo.Accounts() {
		if password, ok := known[a.LoginID]; ok && password != "" {
			lines = append(lines, fmt.Sprintf("%-12s %-8s %s", a.LoginID, a.Role, password))
		}
	}
	content := header + "\n" + strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), ownerOnly); err != nil {
		return fmt.Errorf("write %s: %w", credentialsName, err)
	}
	// The mode applies only when the file is created; tighten an existing file too.
	if err := os.Chmod(path, ownerOnly); err != nil {
		return fmt.Errorf("chmod %s: %w", credentialsName, err)
	}
	return nil
}
