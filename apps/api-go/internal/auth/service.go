package auth

import (
	"context"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
)

// Login returns the user whose login ID and password match, or invalid_credentials.
func Login(ctx context.Context, q db.Querier, h *Hasher, loginID, password string) (User, error) {
	u, hash, found, err := findUserWithHashByLoginID(ctx, q, loginID)
	if err != nil {
		return User{}, err
	}
	if !found {
		// Unknown IDs pay for one verify too, so response time does not reveal which IDs exist.
		if err := h.SpendVerifyWork(ctx, password); err != nil {
			return User{}, err
		}
		return User{}, apperr.New(apperr.InvalidCredentials)
	}
	ok, err := h.Verify(ctx, hash, password)
	if err != nil {
		return User{}, err
	}
	if !ok {
		return User{}, apperr.New(apperr.InvalidCredentials)
	}
	return u, nil
}

// ChangePassword replaces u's password after checking the current one, and returns u with the
// session version the change moved on: every session issued before it is dead.
func ChangePassword(ctx context.Context, q db.Querier, h *Hasher, u User, current, next string) (User, error) {
	hash, found, err := findPasswordHashByID(ctx, q, u.ID)
	if err != nil {
		return User{}, err
	}
	if !found {
		return User{}, apperr.New(apperr.Unauthorized)
	}
	ok, err := h.Verify(ctx, hash, current)
	if err != nil {
		return User{}, err
	}
	if !ok {
		return User{}, apperr.New(apperr.InvalidCurrentPassword)
	}

	nextHash, err := h.Hash(ctx, next)
	if err != nil {
		return User{}, err
	}
	updated, found, err := replacePassword(ctx, q, u.ID, nextHash, u.SessionVersion)
	if err != nil {
		return User{}, err
	}
	if !found {
		return User{}, apperr.New(apperr.Unauthorized)
	}
	return updated, nil
}

// Logout ends every session of the user, not only this browser: on shared lab computers a
// forgotten tab elsewhere is the risk, and per-device sessions would need a sessions table.
func Logout(ctx context.Context, q db.Querier, u User) error {
	return bumpSessionVersion(ctx, q, u.ID, u.SessionVersion)
}

// Longer than the paper-slip student passwords: an admin account can do far more damage.
const (
	adminPasswordLength = 16
	adminFullName       = "Administrator"
)

// CreateAdminStatus is what CreateAdmin did.
type CreateAdminStatus int

// CreateAdmin's outcomes.
const (
	AdminCreated CreateAdminStatus = iota
	AdminExists
	AdminConflict
)

// CreateAdminResult is CreateAdmin's outcome. InitialPassword is set only for AdminCreated and
// ExistingRole only for AdminConflict.
type CreateAdminResult struct {
	Status          CreateAdminStatus
	User            User
	InitialPassword string
	ExistingRole    Role
}

// CreateAdmin creates an admin that must change its password at first login. The initial
// password exists only in the result; the caller shows it once and drops it.
func CreateAdmin(ctx context.Context, q db.Querier, h *Hasher, loginID string) (CreateAdminResult, error) {
	initialPassword := GeneratePassword(adminPasswordLength)
	hash, err := h.Hash(ctx, initialPassword)
	if err != nil {
		return CreateAdminResult{}, err
	}
	result, err := CreateUserIfMissing(ctx, q, NewUser{
		LoginID:            loginID,
		FullName:           adminFullName,
		Role:               RoleAdmin,
		PasswordHash:       hash,
		MustChangePassword: true,
	})
	switch {
	case err != nil:
		return CreateAdminResult{}, err
	case result.Created:
		return CreateAdminResult{Status: AdminCreated, User: result.User, InitialPassword: initialPassword}, nil
	case result.ExistingRole == RoleAdmin:
		return CreateAdminResult{Status: AdminExists}, nil
	default:
		return CreateAdminResult{Status: AdminConflict, ExistingRole: result.ExistingRole}, nil
	}
}
