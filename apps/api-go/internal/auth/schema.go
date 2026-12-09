package auth

import (
	"errors"
	"regexp"
	"unicode/utf8"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/jsstring"
)

// The request rules of packages/shared/src/auth.ts. Zod measures a string's length in code
// points (a surrogate pair counts once), which for a decoded Go string is its rune count.
const (
	PasswordMinLength = 8
	// PasswordMaxLength bounds the work an attacker can force into each Argon2 call.
	PasswordMaxLength = 128
)

// ErrInvalidLoginID is a login ID outside loginIdSchema.
var ErrInvalidLoginID = errors.New("login id: 1-64 characters of a-z 0-9 . _ -")

var loginIDPattern = regexp.MustCompile(`^[a-z0-9._-]{1,64}$`)

// NormalizeLoginID is loginIdSchema: trimmed and lower-cased as JavaScript's trim and
// toLowerCase do, then 1-64 characters of a-z 0-9 . _ -. Lower-cased so "Admin" and "admin"
// can never become two accounts.
func NormalizeLoginID(s string) (string, error) {
	id := jsstring.ToLower(jsstring.Trim(s))
	if !loginIDPattern.MatchString(id) {
		return "", ErrInvalidLoginID
	}
	return id, nil
}

// CodePoints is a string's length as Zod's min and max count it.
func CodePoints(s string) int { return utf8.RuneCountInString(s) }
