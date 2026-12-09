package demo

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/auth"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/httpapi"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
)

// Ported from apps/api/test/demo-accounts.test.ts.

type demoRow struct {
	LoginID            string
	Role               string
	PasswordHash       string
	MustChangePassword bool
	Grade              *int
}

func demoRows(t *testing.T, pool *db.Pool) []demoRow {
	t.Helper()
	rows, err := pool.Query(t.Context(), `SELECT u.login_id, u.role, u.password_hash, u.must_change_password, p.grade
       FROM users u LEFT JOIN student_profiles p ON p.user_id = u.id
       WHERE u.login_id LIKE 'demo%' ORDER BY u.login_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []demoRow
	for rows.Next() {
		var r demoRow
		if err := rows.Scan(&r.LoginID, &r.Role, &r.PasswordHash, &r.MustChangePassword, &r.Grade); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func loginIDs() []string {
	var ids []string
	for _, a := range Accounts() {
		ids = append(ids, a.LoginID)
	}
	return ids
}

func TestSeed(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	// seed-dev is a development tool and runs as the database owner (DATABASE_URL in .env), never
	// as club_app; the api image does not ship it.
	pool, err := db.NewPool(t.Context(), pg.OwnerURL(), config.DefaultPool)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	h, err := auth.NewHasher(auth.DefaultHashSlots)
	if err != nil {
		t.Fatal(err)
	}
	// Each test starts from a database without demo accounts, so order never matters.
	fresh := func(t *testing.T) {
		t.Helper()
		pg.ExecAsOwner(t, `DELETE FROM student_profiles WHERE user_id IN (SELECT id FROM users WHERE login_id LIKE 'demo%')`)
		pg.ExecAsOwner(t, `DELETE FROM users WHERE login_id LIKE 'demo%'`)
	}
	seed := func(t *testing.T, reset bool) SeedResult {
		t.Helper()
		result, err := Seed(t.Context(), pool, h, reset)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}

	t.Run("creates every demo account without a forced password change", func(t *testing.T) {
		fresh(t)

		result := seed(t, false)

		var issued []string
		for _, c := range result.Issued {
			issued = append(issued, c.LoginID)
		}
		if !slices.Equal(issued, loginIDs()) {
			t.Errorf("issued %v", issued)
		}
		rows := demoRows(t, pool)
		if len(rows) != len(Accounts()) {
			t.Fatalf("%d rows", len(rows))
		}
		for _, r := range rows {
			if r.MustChangePassword {
				t.Errorf("%s must change its password", r.LoginID)
			}
		}
	})

	t.Run("gives students a profile and the admin none", func(t *testing.T) {
		fresh(t)
		seed(t, false)

		byID := map[string]demoRow{}
		for _, r := range demoRows(t, pool) {
			byID[r.LoginID] = r
		}

		if admin := byID["demo-admin"]; admin.Role != "admin" || admin.Grade != nil {
			t.Errorf("demo-admin = %+v", admin)
		}
		if s := byID["demo2001"]; s.Role != "student" || s.Grade == nil || *s.Grade != 2 {
			t.Errorf("demo2001 = %+v", s)
		}
	})

	t.Run("issues passwords that log straight in to the home page", func(t *testing.T) {
		fresh(t)
		result := seed(t, false)
		admin := result.Issued[slices.IndexFunc(result.Issued, func(c Credential) bool { return c.LoginID == "demo-admin" })]
		handler := httpapi.NewHandler(httpapi.Options{DB: pool, Logger: slog.New(slog.DiscardHandler),
			JWTSecret: pgtest.RandomHex(t, 32), Hasher: h})

		rec := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/auth/login", strings.NewReader(
			`{"loginId":"`+admin.LoginID+`","password":"`+admin.Password+`"}`))
		req.Header.Set("Content-Type", "application/json")
		handler.ServeHTTP(rec, req)

		var body struct{ User auth.SessionUser }
		if err := json.NewDecoder(io.Reader(rec.Body)).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusOK || body.User.Role != auth.RoleAdmin || body.User.MustChangePassword {
			t.Errorf("%d %+v", rec.Code, body.User)
		}
	})

	t.Run("leaves existing accounts and their passwords alone on a rerun", func(t *testing.T) {
		fresh(t)
		seed(t, false)
		before := demoRows(t, pool)

		rerun := seed(t, false)

		if len(rerun.Issued) != 0 || len(rerun.Unchanged) != len(Accounts()) {
			t.Errorf("rerun = %+v", rerun)
		}
		if after := demoRows(t, pool); !reflect.DeepEqual(after, before) {
			t.Errorf("rows changed from %+v to %+v", before, after)
		}
	})

	t.Run("replaces every demo password when reset is asked for", func(t *testing.T) {
		fresh(t)
		seed(t, false)
		before := demoRows(t, pool)

		reset := seed(t, true)

		if len(reset.Issued) != len(Accounts()) {
			t.Errorf("issued %d", len(reset.Issued))
		}
		after := demoRows(t, pool)
		if len(after) != len(before) {
			t.Fatalf("%d rows, had %d", len(after), len(before))
		}
		for _, r := range after {
			if r.PasswordHash == before[0].PasswordHash {
				t.Errorf("%s kept a password from before the reset", r.LoginID)
			}
		}
	})

	// Go: a login ID taken by another role stops the seed instead of changing that account.
	t.Run("refuses an existing account with another role", func(t *testing.T) {
		fresh(t)
		pg.ExecAsOwner(t, `INSERT INTO users (login_id, full_name, role, password_hash)
       VALUES ('demo-admin', 'Fictional', 'student', $1)`, auth.UnissuedPasswordHash)

		_, err := Seed(t.Context(), pool, h, false)

		if err == nil || !strings.Contains(err.Error(), "exists with role student") {
			t.Errorf("Seed = %v", err)
		}
	})
}

func TestAccountsAreFictionalAndCopied(t *testing.T) {
	accounts := Accounts()
	accounts[0].LoginID = "changed"

	if Accounts()[0].LoginID != "demo-admin" {
		t.Error("a caller changed the demo accounts")
	}
	for _, a := range Accounts() {
		if !strings.HasPrefix(a.LoginID, "demo") || !strings.Contains(a.FullName, "สมมติ") {
			t.Errorf("%+v does not look fictional", a)
		}
	}
}

func TestSeedReportsADatabaseItCannotReach(t *testing.T) {
	pool, err := db.NewPool(t.Context(), pgtest.UnreachableURL, config.DefaultPool)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	if _, err := Seed(t.Context(), pool, auth.NewDefaultHasher(), false); err == nil {
		t.Error("Seed succeeded without a database")
	}
}
