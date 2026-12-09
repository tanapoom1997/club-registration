package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
)

// syncBuffer collects a command's output, written from the server's goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func env(vars map[string]string) config.LookupFunc {
	return func(name string) (string, bool) {
		v, ok := vars[name]
		return v, ok
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	var lc net.ListenConfig
	l, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

type running struct {
	out    *syncBuffer
	cancel context.CancelFunc
	done   chan error
	port   int
}

// startServe runs `club-api serve` until stop.
func startServe(t *testing.T, vars map[string]string) *running {
	t.Helper()
	port := freePort(t)
	vars["PORT"] = strconv.Itoa(port)
	vars["JWT_SECRET"] = pgtest.RandomHex(t, 32)
	ctx, cancel := context.WithCancel(t.Context())
	r := &running{out: &syncBuffer{}, cancel: cancel, done: make(chan error, 1), port: port}
	go func() { r.done <- run(ctx, []string{"serve"}, env(vars), r.out, r.out) }()
	t.Cleanup(func() {
		cancel()
		if err := <-r.done; err != nil {
			t.Logf("serve returned %v", err)
		}
	})
	return r
}

func (r *running) stop(t *testing.T) error {
	t.Helper()
	r.cancel()
	select {
	case err := <-r.done:
		r.done <- err // for the cleanup
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("serve did not stop")
		return nil
	}
}

func (r *running) waitFor(t *testing.T, text string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !strings.Contains(r.out.String(), text) {
		if time.Now().After(deadline) {
			t.Fatalf("no %q in the output:\n%s", text, r.out)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (r *running) healthURL() string {
	return "http://127.0.0.1:" + strconv.Itoa(r.port) + "/api/health"
}

func TestRunRefusesAnUnknownCommand(t *testing.T) {
	for _, args := range [][]string{nil, {"fictional"}, {"serve", "extra"}} {
		err := run(t.Context(), args, env(nil), &bytes.Buffer{}, &bytes.Buffer{})

		if err == nil || !strings.Contains(err.Error(), "usage") {
			t.Errorf("run(%v) = %v", args, err)
		}
	}
}

func TestRunFailsFastOnABadEnvironment(t *testing.T) {
	tests := []struct {
		command string
		vars    map[string]string
		want    string
	}{
		{"serve", map[string]string{"DATABASE_URL": "postgres://fictional"}, "JWT_SECRET"},
		{"migrate", map[string]string{"DATABASE_URL": "postgres://fictional", "APP_DB_PASSWORD": "short"}, "APP_DB_PASSWORD"},
		{"healthcheck", map[string]string{"PORT": "0"}, "PORT"},
	}
	for _, tt := range tests {
		t.Run(tt.command, func(t *testing.T) {
			err := run(t.Context(), []string{tt.command}, env(tt.vars), &bytes.Buffer{}, &bytes.Buffer{})

			var cfgErr *config.Error
			if !errors.As(err, &cfgErr) || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestServe(t *testing.T) {
	pg := pgtest.StartMigrated(t)

	t.Run("serves, answers its own healthcheck and stops cleanly when told to", func(t *testing.T) {
		r := startServe(t, map[string]string{"DATABASE_URL": pg.AppURL()})
		r.waitFor(t, "server listening")

		if err := healthcheck(t.Context(), r.healthURL()); err != nil {
			t.Fatalf("healthcheck: %v\n%s", err, r.out)
		}
		lookup := env(map[string]string{"PORT": strconv.Itoa(r.port)})
		if err := run(t.Context(), []string{"healthcheck"}, lookup, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
			t.Fatalf("club-api healthcheck: %v", err)
		}

		if err := r.stop(t); err != nil {
			t.Fatalf("serve returned %v", err)
		}
		if !strings.Contains(r.out.String(), `"msg":"shutting down"`) {
			t.Errorf("no shutdown line:\n%s", r.out)
		}
	})

	t.Run("in production, serves as club_app", func(t *testing.T) {
		r := startServe(t, map[string]string{"DATABASE_URL": pg.AppURL(), "APP_ENV": "production"})
		r.waitFor(t, "server listening")

		if err := healthcheck(t.Context(), r.healthURL()); err != nil {
			t.Fatal(err)
		}
		if err := r.stop(t); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("in production, refuses to start as the database owner", func(t *testing.T) {
		r := startServe(t, map[string]string{"DATABASE_URL": pg.OwnerURL(), "APP_ENV": "production"})

		var err error
		select {
		case err = <-r.done:
			r.done <- err
		case <-time.After(15 * time.Second):
			t.Fatal("serve did not refuse")
		}

		if !errors.Is(err, errReported) {
			t.Fatalf("error = %v", err)
		}
		out := r.out.String()
		if !strings.Contains(out, `"level":"fatal"`) || !strings.Contains(out, "the api must connect as club_app") {
			t.Errorf("output:\n%s", out)
		}
		if strings.Contains(out, "server listening") {
			t.Error("it listened before refusing")
		}
	})

	t.Run("in production, waits for an unreachable database until told to stop", func(t *testing.T) {
		r := startServe(t, map[string]string{"DATABASE_URL": pgtest.UnreachableURL, "APP_ENV": "production",
			"DB_CONNECTION_TIMEOUT_MS": "500"})
		r.waitFor(t, "database not reachable yet")

		if err := r.stop(t); err != nil {
			t.Fatalf("serve returned %v", err)
		}
		if strings.Contains(r.out.String(), "server listening") || strings.Contains(r.out.String(), "fictional-secret-pw") {
			t.Errorf("output:\n%s", r.out)
		}
	})

	t.Run("reports a port it cannot listen on", func(t *testing.T) {
		var lc net.ListenConfig
		taken, err := lc.Listen(t.Context(), "tcp", ":0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = taken.Close() }()
		vars := map[string]string{"DATABASE_URL": pg.AppURL(), "JWT_SECRET": pgtest.RandomHex(t, 32),
			"PORT": strconv.Itoa(taken.Addr().(*net.TCPAddr).Port)}

		err = run(t.Context(), []string{"serve"}, env(vars), &bytes.Buffer{}, &bytes.Buffer{})

		if err == nil || !strings.Contains(err.Error(), "listen") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("reports a DATABASE_URL it cannot parse", func(t *testing.T) {
		vars := map[string]string{"DATABASE_URL": "postgres://x:y@[::1", "JWT_SECRET": pgtest.RandomHex(t, 32)}

		if err := run(t.Context(), []string{"serve"}, env(vars), &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
			t.Fatal("no error")
		}
	})
}

func TestHealthcheck(t *testing.T) {
	tests := []struct {
		name   string
		status int
		ok     bool
	}{
		{"healthy", http.StatusOK, true},
		{"database down", http.StatusServiceUnavailable, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := &http.Server{
				Handler:           http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tt.status) }),
				ReadHeaderTimeout: time.Second,
			}
			var lc net.ListenConfig
			l, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			go func() { _ = srv.Serve(l) }()
			t.Cleanup(func() { _ = srv.Close() })

			err = healthcheck(t.Context(), "http://"+l.Addr().String()+"/api/health")

			if (err == nil) != tt.ok {
				t.Errorf("healthcheck = %v", err)
			}
		})
	}

	t.Run("nothing listening", func(t *testing.T) {
		if err := healthcheck(t.Context(), "http://127.0.0.1:"+strconv.Itoa(freePort(t))+"/api/health"); err == nil {
			t.Error("no error")
		}
	})

	t.Run("a URL it cannot request", func(t *testing.T) {
		if err := healthcheck(t.Context(), "http://[::1"); err == nil {
			t.Error("no error")
		}
	})
}

func TestMigrateCommand(t *testing.T) {
	pg := pgtest.Start(t)
	password := pgtest.RandomHex(t, 16)
	vars := map[string]string{"DATABASE_URL": pg.OwnerURL(), "APP_DB_PASSWORD": password}

	t.Run("migrates and gives club_app its login", func(t *testing.T) {
		var out, errOut bytes.Buffer

		if err := run(t.Context(), []string{"migrate"}, env(vars), &out, &errOut); err != nil {
			t.Fatalf("migrate: %v\n%s", err, errOut.String())
		}

		if !strings.Contains(out.String(), `"msg":"migrations applied"`) ||
			!strings.Contains(out.String(), "club_app login set from APP_DB_PASSWORD") || errOut.Len() != 0 {
			t.Errorf("stdout:\n%s\nstderr:\n%s", out.String(), errOut.String())
		}
		if strings.Contains(out.String(), password) {
			t.Error("the password is in the output")
		}
		conn, err := pgx.Connect(t.Context(), pgtest.WithUser(pg.OwnerURL(), db.AppRole, password))
		if err != nil {
			t.Fatalf("club_app cannot log in: %v", err)
		}
		_ = conn.Close(context.Background())
	})

	t.Run("finds nothing to do the second time, without APP_DB_PASSWORD", func(t *testing.T) {
		var out bytes.Buffer
		lookup := env(map[string]string{"DATABASE_URL": pg.OwnerURL(), "APP_DB_PASSWORD": ""})

		if err := run(t.Context(), []string{"migrate"}, lookup, &out, &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}

		if !strings.Contains(out.String(), "no pending migrations") || strings.Contains(out.String(), "club_app login") {
			t.Errorf("stdout:\n%s", out.String())
		}
	})

	t.Run("writes a failure to stderr and fails", func(t *testing.T) {
		var out, errOut bytes.Buffer
		lookup := env(map[string]string{"DATABASE_URL": pgtest.UnreachableURL})

		err := run(t.Context(), []string{"migrate"}, lookup, &out, &errOut)

		if !errors.Is(err, errReported) || !strings.Contains(errOut.String(), "migration failed") || out.Len() != 0 {
			t.Fatalf("error %v\nstdout:\n%s\nstderr:\n%s", err, out.String(), errOut.String())
		}
	})

	t.Run("fails when club_app cannot be given its login", func(t *testing.T) {
		var errOut bytes.Buffer
		// A database migrated by a role that may not ALTER club_app.
		pg.ExecAsOwner(t, "CREATE ROLE fictional_migrator LOGIN PASSWORD 'fictional' CREATEDB")
		pg.ExecAsOwner(t, "GRANT ALL ON SCHEMA public TO fictional_migrator")
		pg.ExecAsOwner(t, "GRANT ALL ON ALL TABLES IN SCHEMA public TO fictional_migrator")
		pg.ExecAsOwner(t, "GRANT ALL ON ALL SEQUENCES IN SCHEMA public TO fictional_migrator")
		lookup := env(map[string]string{
			"DATABASE_URL":    pgtest.WithUser(pg.OwnerURL(), "fictional_migrator", "fictional"),
			"APP_DB_PASSWORD": password,
		})

		err := run(t.Context(), []string{"migrate"}, lookup, &bytes.Buffer{}, &errOut)

		if !errors.Is(err, errReported) || !strings.Contains(errOut.String(), "setting the club_app login failed") {
			t.Fatalf("error %v\nstderr:\n%s", err, errOut.String())
		}
	})
}

// Ported from what apps/api/src/create-admin.ts does as a command (its service is tested in
// internal/auth).
func TestCreateAdminCommand(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	// In production it runs as club_app, like the api.
	vars := map[string]string{"DATABASE_URL": pg.AppURL()}
	createAdmin := func(t *testing.T, args ...string) (string, string, error) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		err := run(t.Context(), append([]string{"create-admin"}, args...), env(vars), &stdout, &stderr)
		return stdout.String(), stderr.String(), err
	}

	t.Run("refuses anything but one valid login ID with the usage and exit code 2", func(t *testing.T) {
		for _, args := range [][]string{nil, {"a", "b"}, {"bad id"}, {"-x"}, {"--reset", "admin"}, {strings.Repeat("a", 65)}} {
			_, stderr, err := createAdmin(t, args...)

			var exit *exitError
			if !errors.As(err, &exit) || exit.code != 2 || !strings.Contains(stderr, "usage: club-api create-admin <login_id>") {
				t.Errorf("create-admin %v: %v, %q", args, err, stderr)
			}
		}
	})

	t.Run("needs DATABASE_URL and nothing else", func(t *testing.T) {
		err := run(t.Context(), []string{"create-admin", "fictional"}, env(nil), &bytes.Buffer{}, &bytes.Buffer{})

		var cfgErr *config.Error
		if !errors.As(err, &cfgErr) || !strings.Contains(err.Error(), "DATABASE_URL") || strings.Contains(err.Error(), "JWT_SECRET") {
			t.Errorf("error = %v", err)
		}
	})

	t.Run("creates the admin, shows its password once and forces a change", func(t *testing.T) {
		stdout, stderr, err := createAdmin(t, "--", "  Fictional-Admin  ")

		if err != nil || stderr != "" {
			t.Fatalf("err %v, stderr %q", err, stderr)
		}
		lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
		if len(lines) != 2 || lines[0] != `Created admin "fictional-admin". It must change this password at first login.` ||
			!regexp.MustCompile(`^Initial password \(shown once, not stored\): [a-km-np-z2-9]{16}$`).MatchString(lines[1]) {
			t.Errorf("stdout = %q", stdout)
		}
		var role string
		var mustChange bool
		conn, err := pgx.Connect(t.Context(), pg.OwnerURL())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close(t.Context()) }()
		if err := conn.QueryRow(t.Context(), "SELECT role, must_change_password FROM users WHERE login_id = 'fictional-admin'").
			Scan(&role, &mustChange); err != nil || role != "admin" || !mustChange {
			t.Errorf("row: %s %v %v", role, mustChange, err)
		}
	})

	t.Run("says an existing admin is left alone", func(t *testing.T) {
		if _, _, err := createAdmin(t, "fictional-again"); err != nil {
			t.Fatal(err)
		}

		stdout, _, err := createAdmin(t, "fictional-again")

		if err != nil || stdout != "Admin \"fictional-again\" already exists; nothing changed.\n" {
			t.Errorf("%v, %q", err, stdout)
		}
	})

	t.Run("refuses a login ID a student has, with exit code 1", func(t *testing.T) {
		pg.ExecAsOwner(t, `INSERT INTO users (login_id, full_name, role, password_hash)
       VALUES ('fictional-student', 'Fictional', 'student', '!unissued')`)

		stdout, stderr, err := createAdmin(t, "fictional-student")

		if !errors.Is(err, errReported) || stdout != "" ||
			stderr != "\"fictional-student\" already exists as a student; nothing changed.\n" {
			t.Errorf("%v, %q, %q", err, stdout, stderr)
		}
	})

	t.Run("reports a database it cannot reach", func(t *testing.T) {
		err := run(t.Context(), []string{"create-admin", "fictional"},
			env(map[string]string{"DATABASE_URL": pgtest.UnreachableURL}), &bytes.Buffer{}, &bytes.Buffer{})

		if err == nil || errors.Is(err, errReported) {
			t.Errorf("error = %v", err)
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
		{errUsage, 2, ""},
		{errReported, 1, ""},
		{errors.New("fictional failure"), 1, "club-api: fictional failure\n"},
	}
	for _, tt := range tests {
		var stderr bytes.Buffer

		if code := exitCode(tt.err, &stderr); code != tt.code || stderr.String() != tt.stderr {
			t.Errorf("exitCode(%v) = %d, %q", tt.err, code, stderr.String())
		}
	}
	if errUsage.Error() != "exit status 2" {
		t.Errorf("errUsage = %q", errUsage.Error())
	}
}
