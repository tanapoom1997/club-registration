// Package auth is accounts and sessions: argon2id passwords, the login and password change, the
// signed session token, and the admin and demo accounts the commands create
// (apps/api/src/auth/).
package auth

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
)

// Role is a user's role (ROLES in packages/shared).
type Role string

// The roles.
const (
	RoleStudent Role = "student"
	RoleAdmin   Role = "admin"
)

// ParseRole accepts only a known role, so a bad row fails loudly instead of granting anything.
func ParseRole(s string) (Role, error) {
	switch r := Role(s); r {
	case RoleStudent, RoleAdmin:
		return r, nil
	}
	return "", fmt.Errorf("unknown role %q", s)
}

// User is the server's view of a user: what the client sees plus the token version a session
// must match.
type User struct {
	ID                 int
	LoginID            string
	FullName           string
	Role               Role
	MustChangePassword bool
	SessionVersion     int
}

// SessionUser is what the client sees of a user (sessionUserSchema).
type SessionUser struct {
	ID                 int    `json:"id"`
	LoginID            string `json:"loginId"`
	FullName           string `json:"fullName"`
	Role               Role   `json:"role"`
	MustChangePassword bool   `json:"mustChangePassword"`
}

// Session is u as the client sees it.
func (u User) Session() SessionUser {
	return SessionUser{
		ID:                 u.ID,
		LoginID:            u.LoginID,
		FullName:           u.FullName,
		Role:               u.Role,
		MustChangePassword: u.MustChangePassword,
	}
}

const userColumns = "id, login_id, full_name, role, must_change_password, session_version"

// scanUser is the one place a users row becomes a User.
func scanUser(row pgx.Row, extra ...any) (User, error) {
	var u User
	var role string
	dest := append([]any{&u.ID, &u.LoginID, &u.FullName, &role, &u.MustChangePassword,
		&u.SessionVersion}, extra...)
	if err := row.Scan(dest...); err != nil {
		return User{}, err
	}
	r, err := ParseRole(role)
	if err != nil {
		return User{}, err
	}
	u.Role = r
	return u, nil
}

// findUserWithHashByLoginID returns the user and stored hash, or found false.
func findUserWithHashByLoginID(ctx context.Context, q db.Querier, loginID string) (User, string, bool, error) {
	var hash string
	u, err := scanUser(q.QueryRow(ctx,
		"SELECT "+userColumns+", password_hash FROM users WHERE login_id = $1", loginID), &hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, "", false, nil
	}
	if err != nil {
		return User{}, "", false, fmt.Errorf("find user by login id: %w", err)
	}
	return u, hash, true, nil
}

// FindUserByID returns the user with id, or found false.
func FindUserByID(ctx context.Context, q db.Querier, id int64) (User, bool, error) {
	u, err := scanUser(q.QueryRow(ctx, "SELECT "+userColumns+" FROM users WHERE id = $1", id))
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, false, nil
	}
	if err != nil {
		return User{}, false, fmt.Errorf("find user %d: %w", id, err)
	}
	return u, true, nil
}

func findPasswordHashByID(ctx context.Context, q db.Querier, id int) (string, bool, error) {
	var hash string
	err := q.QueryRow(ctx, "SELECT password_hash FROM users WHERE id = $1", id).Scan(&hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("find password hash of user %d: %w", id, err)
	}
	return hash, true, nil
}

// replacePassword is a compare-and-set on session_version: a request racing a logout or another
// password change finds no row and must not succeed.
func replacePassword(ctx context.Context, q db.Querier, id int, passwordHash string, expectedVersion int) (User, bool, error) {
	u, err := scanUser(q.QueryRow(ctx, `UPDATE users
     SET password_hash = $2, must_change_password = false, session_version = session_version + 1
     WHERE id = $1 AND session_version = $3
     RETURNING `+userColumns, id, passwordHash, expectedVersion))
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, false, nil
	}
	if err != nil {
		return User{}, false, fmt.Errorf("replace password of user %d: %w", id, err)
	}
	return u, true, nil
}

func bumpSessionVersion(ctx context.Context, q db.Querier, id, expectedVersion int) error {
	if _, err := q.Exec(ctx,
		"UPDATE users SET session_version = session_version + 1 WHERE id = $1 AND session_version = $2",
		id, expectedVersion); err != nil {
		return fmt.Errorf("bump session version of user %d: %w", id, err)
	}
	return nil
}

// NewUser is a user to create.
type NewUser struct {
	LoginID            string
	FullName           string
	Role               Role
	PasswordHash       string
	MustChangePassword bool
}

// CreateUserResult is CreateUserIfMissing's outcome: the new user, or the role of the one that
// already had the login ID.
type CreateUserResult struct {
	Created      bool
	User         User
	ExistingRole Role
}

// CreateUserIfMissing inserts nu unless its login ID is taken. ON CONFLICT keeps reruns from
// creating duplicates even if two run at once.
func CreateUserIfMissing(ctx context.Context, q db.Querier, nu NewUser) (CreateUserResult, error) {
	u, err := scanUser(q.QueryRow(ctx,
		`INSERT INTO users (login_id, full_name, role, password_hash, must_change_password)
     VALUES ($1, $2, $3, $4, $5)
     ON CONFLICT (login_id) DO NOTHING
     RETURNING `+userColumns,
		nu.LoginID, nu.FullName, string(nu.Role), nu.PasswordHash, nu.MustChangePassword))
	if err == nil {
		return CreateUserResult{Created: true, User: u}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return CreateUserResult{}, fmt.Errorf("insert user: %w", err)
	}

	var role string
	err = q.QueryRow(ctx, "SELECT role FROM users WHERE login_id = $1", nu.LoginID).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return CreateUserResult{}, errors.New("user vanished between insert and lookup")
	}
	if err != nil {
		return CreateUserResult{}, fmt.Errorf("read existing user's role: %w", err)
	}
	existing, err := ParseRole(role)
	if err != nil {
		return CreateUserResult{}, err
	}
	return CreateUserResult{ExistingRole: existing}, nil
}
