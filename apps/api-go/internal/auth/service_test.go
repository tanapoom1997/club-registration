package auth

import (
	"crypto/sha256"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
)

// Ported from apps/api/test/create-admin.test.ts, plus the services the HTTP tests in
// internal/httpapi reach only through a response.

func newAppPool(t *testing.T) (*pgtest.Postgres, *db.Pool) {
	t.Helper()
	pg := pgtest.StartMigrated(t)
	pool, err := db.NewPool(t.Context(), pg.AppURL(), config.DefaultPool)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pg, pool
}

type storedRow struct {
	Role               string
	PasswordHash       string
	MustChangePassword bool
}

func storedRows(t *testing.T, pool *db.Pool, loginID string) []storedRow {
	t.Helper()
	rows, err := pool.Query(t.Context(),
		"SELECT role, password_hash, must_change_password FROM users WHERE login_id = $1", loginID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []storedRow
	for rows.Next() {
		var r storedRow
		if err := rows.Scan(&r.Role, &r.PasswordHash, &r.MustChangePassword); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

var adminCounter atomic.Int32

func nextAdminID() string { return "admin-" + strconv.Itoa(int(adminCounter.Add(1))) }

func TestCreateAdmin(t *testing.T) {
	_, pool := newAppPool(t)
	h := newTestHasher(t)

	t.Run("creates an admin that must change its password and stores only a hash", func(t *testing.T) {
		loginID := nextAdminID()

		result, err := CreateAdmin(t.Context(), pool, h, loginID)

		if err != nil || result.Status != AdminCreated {
			t.Fatalf("CreateAdmin = %+v, %v", result, err)
		}
		if len(result.InitialPassword) != 16 {
			t.Errorf("initial password has %d characters", len(result.InitialPassword))
		}
		rows := storedRows(t, pool, loginID)
		if len(rows) != 1 || rows[0].Role != "admin" || !rows[0].MustChangePassword {
			t.Fatalf("rows = %+v", rows)
		}
		if !strings.HasPrefix(rows[0].PasswordHash, "$argon2id$") ||
			strings.Contains(rows[0].PasswordHash, result.InitialPassword) {
			t.Errorf("stored hash %q", rows[0].PasswordHash)
		}
		if !mustVerify(t, h, rows[0].PasswordHash, result.InitialPassword) {
			t.Error("the shown password does not match the stored hash")
		}
	})

	t.Run("does nothing on a rerun: no new row, no new password", func(t *testing.T) {
		loginID := nextAdminID()
		if _, err := CreateAdmin(t.Context(), pool, h, loginID); err != nil {
			t.Fatal(err)
		}
		before := storedRows(t, pool, loginID)

		rerun, err := CreateAdmin(t.Context(), pool, h, loginID)

		if err != nil || !reflect.DeepEqual(rerun, CreateAdminResult{Status: AdminExists}) {
			t.Fatalf("rerun = %+v, %v", rerun, err)
		}
		if after := storedRows(t, pool, loginID); !reflect.DeepEqual(after, before) {
			t.Errorf("rows went from %+v to %+v", before, after)
		}
	})

	t.Run("creates exactly one admin when two runs race", func(t *testing.T) {
		loginID := nextAdminID()
		var wg sync.WaitGroup
		statuses := make([]CreateAdminStatus, 2)
		for i := range statuses {
			wg.Go(func() {
				result, err := CreateAdmin(t.Context(), pool, h, loginID)
				if err != nil {
					t.Error(err)
				}
				statuses[i] = result.Status
			})
		}
		wg.Wait()

		slices.Sort(statuses)
		if !slices.Equal(statuses, []CreateAdminStatus{AdminCreated, AdminExists}) {
			t.Errorf("statuses = %v", statuses)
		}
		if rows := storedRows(t, pool, loginID); len(rows) != 1 {
			t.Errorf("%d rows", len(rows))
		}
	})

	t.Run("refuses to turn an existing student into an admin", func(t *testing.T) {
		student := createUser(t, pool, h, RoleStudent, false)

		result, err := CreateAdmin(t.Context(), pool, h, student.LoginID)

		if err != nil || !reflect.DeepEqual(result, CreateAdminResult{Status: AdminConflict, ExistingRole: RoleStudent}) {
			t.Fatalf("CreateAdmin = %+v, %v", result, err)
		}
		if rows := storedRows(t, pool, student.LoginID); rows[0].Role != "student" {
			t.Errorf("role became %q", rows[0].Role)
		}
	})
}

type testUser struct {
	User
	Password string
}

var userCounter atomic.Int32

func createUser(t *testing.T, pool *db.Pool, h *Hasher, role Role, mustChange bool) testUser {
	t.Helper()
	loginID := string(role) + "-" + strconv.Itoa(int(userCounter.Add(1))) + "-" + pgtest.RandomHex(t, 3)
	password := "pw-" + pgtest.RandomHex(t, 8)
	result, err := CreateUserIfMissing(t.Context(), pool, NewUser{
		LoginID: loginID, FullName: "Fictional User", Role: role,
		PasswordHash: mustHash(t, h, password), MustChangePassword: mustChange,
	})
	if err != nil || !result.Created {
		t.Fatalf("create user: %+v, %v", result, err)
	}
	return testUser{User: result.User, Password: password}
}

func appCode(err error) apperr.Code {
	var e *apperr.Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

func TestServices(t *testing.T) {
	_, pool := newAppPool(t)
	h := newTestHasher(t)
	ctx := t.Context()

	t.Run("login refuses a wrong password, an unknown id and an unissued account alike", func(t *testing.T) {
		u := createUser(t, pool, h, RoleStudent, false)
		if _, err := pool.Exec(ctx, `INSERT INTO users (login_id, full_name, role, password_hash)
			VALUES ('fictional-unissued', 'Fictional Student', 'student', $1)`, UnissuedPasswordHash); err != nil {
			t.Fatal(err)
		}

		for _, loginID := range []string{u.LoginID, "fictional-nobody", "fictional-unissued"} {
			if _, err := Login(ctx, pool, h, loginID, "wrong-password"); appCode(err) != apperr.InvalidCredentials {
				t.Errorf("Login(%s) = %v", loginID, err)
			}
		}
		got, err := Login(ctx, pool, h, u.LoginID, u.Password)
		if err != nil || got != u.User {
			t.Errorf("Login = %+v, %v", got, err)
		}
	})

	t.Run("a password change loses a race with a logout", func(t *testing.T) {
		u := createUser(t, pool, h, RoleStudent, true)
		if err := Logout(ctx, pool, u.User); err != nil {
			t.Fatal(err)
		}

		// The session still says version 0; the logout moved the row to 1.
		_, err := ChangePassword(ctx, pool, h, u.User, u.Password, "a-brand-new-password")

		if appCode(err) != apperr.Unauthorized {
			t.Errorf("ChangePassword = %v", err)
		}
	})

	t.Run("a password change of a user gone since is unauthorized", func(t *testing.T) {
		gone := User{ID: 999_999, Role: RoleStudent}

		_, err := ChangePassword(ctx, pool, h, gone, "whatever-1", "whatever-2")

		if appCode(err) != apperr.Unauthorized {
			t.Errorf("ChangePassword = %v", err)
		}
	})

	t.Run("a session of a user gone since does not read", func(t *testing.T) {
		sessions := NewSessions(testSecret, fixedClock)
		token, err := sessions.Issue(User{ID: 999_999, Role: RoleStudent})
		if err != nil {
			t.Fatal(err)
		}

		_, found, err := sessions.Read(ctx, pool, token)

		if found || err != nil {
			t.Errorf("Read = %v, %v", found, err)
		}
	})

	t.Run("a database that fails is an error, not a refusal", func(t *testing.T) {
		broken, err := db.NewPool(ctx, pgtest.UnreachableURL, config.DefaultPool)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(broken.Close)
		token, err := NewSessions(testSecret, fixedClock).Issue(User{ID: 1, Role: RoleStudent})
		if err != nil {
			t.Fatal(err)
		}

		checks := map[string]error{
			"login":        errOf(Login(ctx, broken, h, "fictional", "x")),
			"change":       errOf(ChangePassword(ctx, broken, h, User{ID: 1}, "a", "b")),
			"logout":       Logout(ctx, broken, User{ID: 1}),
			"create admin": errOf(CreateAdmin(ctx, broken, h, "fictional")),
			"read session": errOf3(NewSessions(testSecret, fixedClock).Read(ctx, broken, token)),
		}
		for name, err := range checks {
			if err == nil || appCode(err) != "" {
				t.Errorf("%s: %v", name, err)
			}
		}
	})

	t.Run("a signed id beyond int64 is an error, as the query is in Node", func(t *testing.T) {
		token := signRaw(hs256Header, `{"sub":"99999999999999999999","role":"student","sv":0}`, testSecret, sha256.New)

		_, _, err := NewSessions(testSecret, fixedClock).Read(ctx, pool, token)

		if !errors.Is(err, errSubjectRange) {
			t.Errorf("Read = %v", err)
		}
	})

	t.Run("an unknown role in a row fails loudly", func(t *testing.T) {
		_, err := scanUser(unknownRoleRow{})
		if err == nil {
			t.Error("scanUser accepted a bad row")
		}
		if _, err := ParseRole("teacher"); err == nil {
			t.Error("ParseRole accepted teacher")
		}
	})
}

func errOf[T any](_ T, err error) error { return err }

func errOf3[T, U any](_ T, _ U, err error) error { return err }

// unknownRoleRow is a users row whose role column holds a role the api does not know.
type unknownRoleRow struct{}

func (unknownRoleRow) Scan(dest ...any) error {
	*(dest[3].(*string)) = "teacher"
	return nil
}
