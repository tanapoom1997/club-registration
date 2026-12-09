// Package demo creates the fictional accounts of local development (apps/api/src/dev/
// demo-accounts.ts). Only cmd/club-dev imports it, so the api image never carries it.
package demo

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/auth"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
)

// Profile is a demo student's place in the school.
type Profile struct {
	Grade     int
	Classroom string
	SeatNo    int
}

// Account is one demo account.
type Account struct {
	LoginID  string
	FullName string
	Role     auth.Role
	Profile  *Profile
}

// Accounts are fictional accounts for local development only. The repo is public, so names and
// IDs here must never resemble real people. A function, not a variable, so nothing can change
// them.
func Accounts() []Account {
	return []Account{
		{LoginID: "demo-admin", FullName: "ผู้ดูแลสมมติ", Role: auth.RoleAdmin},
		{LoginID: "demo1001", FullName: "นักเรียนสมมติ หนึ่ง", Role: auth.RoleStudent,
			Profile: &Profile{Grade: 1, Classroom: "1", SeatNo: 1}},
		{LoginID: "demo1002", FullName: "นักเรียนสมมติ สอง", Role: auth.RoleStudent,
			Profile: &Profile{Grade: 1, Classroom: "1", SeatNo: 2}},
		{LoginID: "demo2001", FullName: "นักเรียนสมมติ สาม", Role: auth.RoleStudent,
			Profile: &Profile{Grade: 2, Classroom: "1", SeatNo: 1}},
	}
}

const passwordLength = 10

// Credential is a demo account's password, issued by this run.
type Credential struct {
	LoginID  string
	Role     auth.Role
	Password string
}

// SeedResult says which accounts got a password this run. Passwords exist only here; the
// caller decides where they are shown or saved.
type SeedResult struct {
	Issued    []Credential
	Unchanged []string
}

// Seed creates the demo accounts that are missing. Existing accounts keep their password unless
// reset is asked for, so a password changed in the UI survives the next run.
func Seed(ctx context.Context, pool *db.Pool, h *auth.Hasher, reset bool) (SeedResult, error) {
	var result SeedResult
	for _, account := range Accounts() {
		password := auth.GeneratePassword(passwordLength)
		hash, err := h.Hash(ctx, password)
		if err != nil {
			return SeedResult{}, err
		}
		var created bool
		err = db.WithTx(ctx, pool, func(tx pgx.Tx) error {
			var insertErr error
			created, insertErr = insertAccount(ctx, tx, account, hash)
			if insertErr != nil || created || !reset {
				return insertErr
			}
			return resetPassword(ctx, tx, account, hash)
		})
		if err != nil {
			return SeedResult{}, err
		}
		if created || reset {
			result.Issued = append(result.Issued,
				Credential{LoginID: account.LoginID, Role: account.Role, Password: password})
		} else {
			result.Unchanged = append(result.Unchanged, account.LoginID)
		}
	}
	return result, nil
}

func insertAccount(ctx context.Context, tx pgx.Tx, account Account, hash string) (bool, error) {
	result, err := auth.CreateUserIfMissing(ctx, tx, auth.NewUser{
		LoginID:      account.LoginID,
		FullName:     account.FullName,
		Role:         account.Role,
		PasswordHash: hash,
		// Demo accounts exist to click around immediately; the forced-change flow is still
		// testable with an account from create-admin.
		MustChangePassword: false,
	})
	if err != nil {
		return false, err
	}
	if !result.Created {
		if result.ExistingRole != account.Role {
			return false, fmt.Errorf("%s exists with role %s", account.LoginID, result.ExistingRole)
		}
		return false, nil
	}
	if p := account.Profile; p != nil {
		if _, err := tx.Exec(ctx,
			"INSERT INTO student_profiles (user_id, grade, classroom, seat_no) VALUES ($1, $2, $3, $4)",
			result.User.ID, p.Grade, p.Classroom, p.SeatNo); err != nil {
			return false, fmt.Errorf("insert profile of %s: %w", account.LoginID, err)
		}
	}
	return true, nil
}

// resetPassword bumps session_version too, which logs out anyone still holding the old demo
// password's session.
func resetPassword(ctx context.Context, tx pgx.Tx, account Account, hash string) error {
	tag, err := tx.Exec(ctx, `UPDATE users
     SET password_hash = $2, must_change_password = false, session_version = session_version + 1
     WHERE login_id = $1 AND role = $3`, account.LoginID, hash, string(account.Role))
	if err != nil {
		return fmt.Errorf("reset password of %s: %w", account.LoginID, err)
	}
	if tag.RowsAffected() != 1 {
		return errors.New(account.LoginID + " is missing or has another role")
	}
	return nil
}
