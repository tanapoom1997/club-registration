package httpapi

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/auth"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
)

// Until the cutover the two apis could serve one database side by side (D3 in
// docs/go-migration.md keeps that open), so a session cookie and a password hash either one
// made must work on the other. This runs the Node api's real server (apps/api/src/server.ts
// through tsx, NODE_ENV=production, as club_app) next to the Go handler, on one database with
// one JWT_SECRET. Like the migrate interop test it needs Node 24 and `pnpm install`, which CI's
// check job has, so there it never skips.

const minNodeMajor = 24

var nodeAPIDir = filepath.Join("..", "..", "..", "api")

func nodeOrSkip(t *testing.T) (node, tsx string) {
	t.Helper()
	unavailable := func(reason string) {
		t.Helper()
		if os.Getenv("CI") != "" {
			t.Fatalf("the Node api cannot run in CI: %s", reason)
		}
		t.Skipf("Node api not available (%s); run through pnpm test with Node 24", reason)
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
	tsx = filepath.Join("node_modules", "tsx", "dist", "cli.mjs")
	if _, err := os.Stat(filepath.Join(nodeAPIDir, tsx)); err != nil {
		unavailable("apps/api has no tsx; run pnpm install")
	}
	return node, tsx
}

func freeAddr(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	l, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

// startNodeAPI runs the Node api until the test ends and returns its address. extraEnv are more
// NAME=value settings for it.
func startNodeAPI(t *testing.T, databaseURL, secret string, extraEnv ...string) string {
	t.Helper()
	node, tsx := nodeOrSkip(t)
	addr := freeAddr(t)
	_, port, _ := net.SplitHostPort(addr)
	//nolint:gosec // G204: node from PATH and the repo's own Node api, as pnpm runs them
	cmd := exec.CommandContext(t.Context(), node, tsx, "--conditions=@club-registration/source",
		filepath.Join("src", "server.ts"))
	// When the test ends, stop it as docker stop would: tsx passes SIGTERM on to the server it
	// started, where a kill would leave that one running.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	cmd.Dir = nodeAPIDir
	// Only what the server reads: nothing from the developer's shell or .env.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "NODE_ENV=production",
		"PORT=" + port, "DATABASE_URL=" + databaseURL, "JWT_SECRET=" + secret}
	cmd.Env = append(cmd.Env, extraEnv...)
	logs := &logBuffer{}
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Wait() // a server stopped by a signal may exit non-zero; nothing to check
	})

	deadline := time.Now().Add(60 * time.Second)
	for {
		if resp, err := interopDo(t, http.MethodGet, "http://"+addr+"/api/health", "", ""); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return addr
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the Node api did not come up:\n%s", logs)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func interopDo(t *testing.T, method, url, body, token string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Cookie", auth.SessionCookie+"="+token)
	}
	return http.DefaultClient.Do(req)
}

type interopAnswer struct {
	status    int
	setCookie string
	token     string
	user      auth.SessionUser
}

func interopCall(t *testing.T, method, url, body, token string) interopAnswer {
	t.Helper()
	resp, err := interopDo(t, method, url, body, token)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	a := interopAnswer{status: resp.StatusCode, setCookie: resp.Header.Get("Set-Cookie")}
	if m := sessionPattern.FindStringSubmatch(a.setCookie); m != nil {
		a.token = m[1]
	}
	if resp.StatusCode == http.StatusOK {
		var body sessionResponse
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		a.user = body.User
	}
	return a
}

func TestSessionsAndHashesWorkAcrossTheNodeAndGoApis(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	pool := newPool(t, pg.AppURL())
	secret := pgtest.RandomHex(t, 32)
	nodeURL := "http://" + startNodeAPI(t, pg.AppURL(), secret)
	app := newAppWith(t, Options{DB: pool, JWTSecret: secret}, nil)
	goURL := "http://" + startServer(t, app.handler)
	login := func(baseURL string, u testUser) interopAnswer {
		return interopCall(t, http.MethodPost, baseURL+"/api/auth/login",
			`{"loginId":"`+u.LoginID+`","password":"`+u.Password+`"}`, "")
	}
	me := func(baseURL, token string) interopAnswer {
		return interopCall(t, http.MethodGet, baseURL+"/api/auth/me", "", token)
	}

	t.Run("Node verifies a hash Go made, and Go accepts the cookie Node issued", func(t *testing.T) {
		user := createTestUser(t, pool, newHasher(t), auth.RoleStudent, false)

		onNode := login(nodeURL, user)
		onGo := me(goURL, onNode.token)

		if onNode.status != http.StatusOK || onGo.status != http.StatusOK || onGo.user.ID != user.ID {
			t.Errorf("Node login %d, Go /me %d (%+v)", onNode.status, onGo.status, onGo.user)
		}
	})

	t.Run("Node accepts the cookie Go issued, with the same attributes", func(t *testing.T) {
		user := createTestUser(t, pool, newHasher(t), auth.RoleAdmin, false)

		onGo := login(goURL, user)
		onNodeLogin := login(nodeURL, user)
		onNode := me(nodeURL, onGo.token)

		if onGo.status != http.StatusOK || onNode.status != http.StatusOK || onNode.user.ID != user.ID {
			t.Errorf("Go login %d, Node /me %d (%+v)", onGo.status, onNode.status, onNode.user)
		}
		scrub := func(s string) string { return jwtPattern.ReplaceAllString(s, "<token>") }
		if scrub(onGo.setCookie) != scrub(onNodeLogin.setCookie) {
			t.Errorf("Set-Cookie: Go %q, Node %q", onGo.setCookie, onNodeLogin.setCookie)
		}
	})

	t.Run("Go verifies a hash Node made, and a change on Node revokes the session on Go", func(t *testing.T) {
		user := createTestUser(t, pool, newHasher(t), auth.RoleStudent, true)
		goToken := login(goURL, user).token
		nodeToken := login(nodeURL, user).token

		changed := interopCall(t, http.MethodPost, nodeURL+"/api/auth/change-password",
			`{"currentPassword":"`+user.Password+`","newPassword":"fictional-node-made"}`, nodeToken)
		renamed := user
		renamed.Password = "fictional-node-made"
		onGo := login(goURL, renamed)

		if changed.status != http.StatusOK || onGo.status != http.StatusOK {
			t.Errorf("Node change %d, Go login with the new password %d", changed.status, onGo.status)
		}
		if got := me(goURL, goToken).status; got != http.StatusUnauthorized {
			t.Errorf("Go /me with the session from before the change: %d", got)
		}
		if got := me(goURL, changed.token).status; got != http.StatusOK {
			t.Errorf("Go /me with the session Node issued after the change: %d", got)
		}
	})

	t.Run("a logout on Go ends the session on Node", func(t *testing.T) {
		user := createTestUser(t, pool, newHasher(t), auth.RoleStudent, false)
		token := login(nodeURL, user).token

		out := interopCall(t, http.MethodPost, goURL+"/api/auth/logout", "", token)

		if out.status != http.StatusNoContent || me(nodeURL, token).status != http.StatusUnauthorized {
			t.Errorf("Go logout %d, then Node /me %d", out.status, me(nodeURL, token).status)
		}
	})
}
