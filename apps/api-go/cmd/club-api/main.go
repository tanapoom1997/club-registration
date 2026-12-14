// Command club-api is the api of the club registration system: one binary with a subcommand per
// job, so the production image needs nothing else (docs/go-migration.md).
//
//	club-api serve                    run the HTTP api (APP_ENV, DATABASE_URL, JWT_SECRET, ...)
//	club-api migrate                  apply the schema migrations as the database owner
//	club-api healthcheck              ask the local server's /api/health; exit 0 when it answers 2xx
//	club-api create-admin <login_id>  create an admin and print its initial password once
//
// Development-only commands (seed-dev) are in cmd/club-dev, which the image does not build.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/auth"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/httpapi"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/logging"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/migrate"
	"github.com/tanapoom1997/club-registration/apps/api-go/migrations"
)

const (
	usage            = "usage: club-api serve | migrate | healthcheck | create-admin <login_id>"
	createAdminUsage = "usage: club-api create-admin <login_id>"
	// shutdownTimeout lets requests in flight finish, well inside docker stop's 10 s grace.
	shutdownTimeout = 8 * time.Second
	// healthcheckTimeout stays under the image HEALTHCHECK's 5 s timeout.
	healthcheckTimeout = 4 * time.Second
)

// errReported is a failure the command already wrote to its log; main only sets the exit code.
var errReported = errors.New("failed (see the log above)")

// exitError is a failure the command already reported that exits with its own code.
type exitError struct{ code int }

func (e *exitError) Error() string { return "exit status " + strconv.Itoa(e.code) }

// errUsage is wrong arguments to a command that printed its own usage (exit 2, as Node's
// create-admin).
var errUsage = &exitError{code: 2}

func main() {
	// SIGTERM is docker stop; SIGINT is Ctrl-C in development.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	err := run(ctx, os.Args[1:], os.LookupEnv, os.Stdout, os.Stderr)
	stop()
	os.Exit(exitCode(err, os.Stderr))
}

// exitCode is the process's exit status after run returned err, which it writes to stderr unless
// the command reported it already.
func exitCode(err error, stderr io.Writer) int {
	var exit *exitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit):
		return exit.code
	case !errors.Is(err, errReported):
		_, _ = fmt.Fprintln(stderr, "club-api:", err) // a failed write to stderr has nowhere to go
	}
	return 1
}

// run runs the subcommand args names, with the environment read through lookup.
func run(ctx context.Context, args []string, lookup config.LookupFunc, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	if args[0] == "create-admin" {
		return createAdmin(ctx, args[1:], lookup, stdout, stderr)
	}
	if len(args) != 1 {
		return errors.New(usage)
	}
	switch args[0] {
	case "serve":
		cfg, err := config.Load(lookup)
		if err != nil {
			return err
		}
		return serve(ctx, cfg, stdout)
	case "migrate":
		cfg, err := config.LoadMigrate(lookup)
		if err != nil {
			return err
		}
		return runMigrate(ctx, cfg, logging.NewSplit(stdout, stderr, slog.LevelInfo))
	case "healthcheck":
		port, err := config.ParsePort(lookup)
		if err != nil {
			return err
		}
		return healthcheck(ctx, "http://127.0.0.1:"+strconv.Itoa(port)+"/api/health")
	default:
		return fmt.Errorf("unknown command %q; %s", args[0], usage)
	}
}

func serve(ctx context.Context, cfg config.Config, stdout io.Writer) error {
	level := slog.LevelDebug
	if cfg.Env == config.EnvProduction {
		level = slog.LevelInfo
	}
	log := logging.New(stdout, level)

	pool, err := db.NewPool(ctx, cfg.DatabaseURL, cfg.Pool)
	if err != nil {
		return err
	}
	defer pool.Close()

	// Development runs the api as the database owner (one DATABASE_URL in .env), so only
	// production insists on club_app. Checked before listening: an api that could rewrite the
	// schema never serves.
	if cfg.Env == config.EnvProduction {
		err := db.WaitForLeastPrivilege(ctx, pool, func(err error) {
			log.LogAttrs(ctx, slog.LevelWarn, "database not reachable yet; checking its role again",
				logging.Err(err))
		})
		switch {
		case ctx.Err() != nil:
			// Told to stop while waiting for the database: nothing was served, nothing failed.
			log.InfoContext(ctx, "shutting down", slog.String("signal", context.Cause(ctx).Error()))
			return nil
		case err != nil:
			log.LogAttrs(ctx, logging.LevelFatal, "refusing to start", logging.Err(err))
			return errReported
		}
	}

	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, "tcp", ":"+strconv.Itoa(cfg.Port))
	if err != nil {
		return fmt.Errorf("listen on port %d: %w", cfg.Port, err)
	}
	srv := httpapi.NewServer("", httpapi.NewHandler(httpapi.Options{
		DB:         pool,
		Logger:     log,
		TrustProxy: cfg.TrustProxy,
		JWTSecret:  cfg.JWTSecret,
		Hasher:     auth.NewDefaultHasher(),
		Queue:      cfg.Queue,
	}), log)

	served := make(chan error, 1)
	go func() { served <- srv.Serve(listener) }()
	log.InfoContext(ctx, "server listening", slog.String("address", listener.Addr().String()))

	select {
	case err := <-served:
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}
	log.InfoContext(ctx, "shutting down", slog.String("signal", context.Cause(ctx).Error()))
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.LogAttrs(ctx, slog.LevelError, "shutdown failed", logging.Err(err))
		return errReported
	}
	// Serve returns http.ErrServerClosed once Shutdown begins; waiting for it means no goroutine
	// outlives run.
	if err := <-served; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}

// runMigrate applies the migrations, then gives club_app its login from APP_DB_PASSWORD (after
// the migrations, which create the role). Without APP_DB_PASSWORD (development) the role keeps
// whatever login it had, and the api keeps connecting with DATABASE_URL as before.
func runMigrate(ctx context.Context, cfg config.Migrate, log *slog.Logger) error {
	if !migrate.RunWithReport(ctx, cfg.DatabaseURL, migrations.FS, log) {
		return errReported
	}
	if cfg.AppDBPassword == "" {
		return nil
	}
	if err := db.EnableAppRoleLogin(ctx, cfg.DatabaseURL, cfg.AppDBPassword); err != nil {
		log.LogAttrs(ctx, slog.LevelError, "setting the club_app login failed", logging.Err(err))
		return errReported
	}
	log.InfoContext(ctx, "club_app login set from APP_DB_PASSWORD")
	return nil
}

// createAdmin creates an admin that must change its password at first login (create-admin.ts).
// In production it runs as club_app, like the api, so it needs only DATABASE_URL.
func createAdmin(ctx context.Context, args []string, lookup config.LookupFunc, stdout, stderr io.Writer) error {
	loginID, ok := createAdminLoginID(args)
	if !ok {
		if _, err := io.WriteString(stderr, createAdminUsage+"\nlogin_id: 1-64 characters of a-z 0-9 . _ -\n"); err != nil {
			return err
		}
		return errUsage
	}
	cfg, err := config.LoadDatabase(lookup)
	if err != nil {
		return err
	}
	pool, err := db.NewPool(ctx, cfg.DatabaseURL, cfg.Pool)
	if err != nil {
		return err
	}
	defer pool.Close()

	result, err := auth.CreateAdmin(ctx, pool, auth.NewDefaultHasher(), loginID)
	if err != nil {
		return err
	}
	quoted := `"` + loginID + `"`
	switch result.Status {
	case auth.AdminCreated:
		// stdout only, never a log or file: this is the single time the password is visible.
		_, err = fmt.Fprintf(stdout, "Created admin %s. It must change this password at first login.\n"+
			"Initial password (shown once, not stored): %s\n", quoted, result.InitialPassword)
		return err
	case auth.AdminExists:
		_, err = fmt.Fprintf(stdout, "Admin %s already exists; nothing changed.\n", quoted)
		return err
	default:
		if _, err := fmt.Fprintf(stderr, "%s already exists as a %s; nothing changed.\n", quoted,
			result.ExistingRole); err != nil {
			return err
		}
		return errReported
	}
}

// createAdminLoginID is the one positional argument, normalized as loginIdSchema. Options are
// refused (Node's parseArgs throws on one it does not know), and "--" ends them.
func createAdminLoginID(args []string) (string, bool) {
	var positionals []string
	for i, arg := range args {
		if arg == "--" {
			positionals = append(positionals, args[i+1:]...)
			break
		}
		if len(arg) > 1 && arg[0] == '-' {
			return "", false
		}
		positionals = append(positionals, arg)
	}
	if len(positionals) != 1 {
		return "", false
	}
	loginID, err := auth.NormalizeLoginID(positionals[0])
	return loginID, err == nil
}

// healthcheck is the image's HEALTHCHECK: distroless has no shell or curl, so the binary asks
// itself. A 503 (database down) is unhealthy too.
func healthcheck(ctx context.Context, url string) error {
	ctx, cancel := context.WithTimeout(ctx, healthcheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("health check: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("health check: status %d", resp.StatusCode)
	}
	return nil
}
