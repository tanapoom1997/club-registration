package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/golang-jwt/jwt/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/logging"
)

// The session is a JWT (HS256) in a cookie, as apps/api/src/auth/session.ts issues it with
// @fastify/jwt (fast-jwt) and @fastify/cookie, so a cookie either api issued works on the other
// with the same JWT_SECRET.
const (
	// SessionCookie is the cookie's name.
	SessionCookie = "session"
	// SessionTTL is short on purpose: a registration visit takes minutes, and a leaked token
	// should die quickly.
	SessionTTL = 2 * time.Hour
)

// SameSite=Strict plus JSON-only write endpoints is the CSRF defence: a cross-site form cannot
// send the cookie, and it cannot send application/json without a CORS preflight we never grant.
// Upload routes take multipart, which a form can send, so they also check the origin. The
// attributes are written in the order cookie@2's stringifySetCookie writes them.
const (
	cookieAttributes = "; Path=/api; HttpOnly; Secure; SameSite=Strict"
	expiredAttribute = "; Path=/api; Expires=Thu, 01 Jan 1970 00:00:00 GMT; HttpOnly; Secure; SameSite=Strict"
)

// SessionCookieHeader is the Set-Cookie value that hands out token.
func SessionCookieHeader(token string) string {
	return SessionCookie + "=" + token + "; Max-Age=" + strconv.Itoa(int(SessionTTL.Seconds())) +
		cookieAttributes
}

// ClearSessionCookieHeader is the Set-Cookie value that removes the session cookie
// (@fastify/cookie's clearCookie: an empty value, Max-Age=0 and an Expires in 1970).
func ClearSessionCookieHeader() string {
	return SessionCookie + "=; Max-Age=0" + expiredAttribute
}

// SessionToken is the session cookie's value in a Cookie header, read as cookie@2's parseCookie
// reads it: pairs split at ";", spaces and tabs trimmed around name and value, the first pair
// with the name wins, quotes are kept, and a value with "%" is URI-decoded when it decodes.
// net/http's Cookie would drop quotes and refuse some values, so the apis would disagree.
func SessionToken(header string) (string, bool) {
	for pair := range strings.SplitSeq(header, ";") {
		name, value, ok := strings.Cut(pair, "=")
		if !ok || trimSpaceTab(name) != SessionCookie {
			continue
		}
		return decodeCookieValue(trimSpaceTab(value)), true
	}
	return "", false
}

func trimSpaceTab(s string) string { return strings.Trim(s, " \t") }

// decodeCookieValue is decodeURIComponent, keeping the value as it was when that would throw.
func decodeCookieValue(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	decoded, err := url.PathUnescape(s)
	if err != nil || !utf8.ValidString(decoded) {
		return s
	}
	return decoded
}

// Sessions signs and checks session tokens.
type Sessions struct {
	secret []byte
	now    func() time.Time
}

// NewSessions returns sessions signed with secret (JWT_SECRET), on the clock now.
func NewSessions(secret string, now func() time.Time) *Sessions {
	return &Sessions{secret: []byte(secret), now: now}
}

// tokenClaims is the payload in fast-jwt's order (the payload, then iat and exp), so a token
// either api signs in the same second for the same user is byte for byte the same.
type tokenClaims struct {
	Sub  string `json:"sub"`
	Role Role   `json:"role"`
	SV   int    `json:"sv"`
	Iat  int64  `json:"iat"`
	Exp  int64  `json:"exp"`
}

// The library validates nothing of the claims (Verify does, as fast-jwt does), so the
// registered claims it would ask for are all absent.

func (tokenClaims) GetExpirationTime() (*jwt.NumericDate, error) { return nil, nil }
func (tokenClaims) GetIssuedAt() (*jwt.NumericDate, error)       { return nil, nil }
func (tokenClaims) GetNotBefore() (*jwt.NumericDate, error)      { return nil, nil }
func (tokenClaims) GetIssuer() (string, error)                   { return "", nil }
func (tokenClaims) GetSubject() (string, error)                  { return "", nil }
func (tokenClaims) GetAudience() (jwt.ClaimStrings, error)       { return nil, nil }

// Issue signs a token for u that expires after SessionTTL.
func (s *Sessions) Issue(u User) (string, error) {
	iat := s.now().Unix()
	claims := tokenClaims{
		Sub:  strconv.Itoa(u.ID),
		Role: u.Role,
		SV:   u.SessionVersion,
		Iat:  iat,
		Exp:  iat + int64(SessionTTL.Seconds()),
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(s.secret)
	if err != nil {
		return "", fmt.Errorf("sign session token: %w", err)
	}
	return token, nil
}

// Session is what a verified token says: who, in which role, at which session version.
type Session struct {
	UserID         string
	Role           Role
	SessionVersion int
}

var (
	errTokenCrit   = errors.New("token header has crit")
	errTokenClaims = errors.New("token claims do not match the session schema")
	errTokenTime   = errors.New("token is expired or not yet valid")
	// A signed sub beyond int64; the message leaves the value out of the log.
	errSubjectRange = errors.New("session user id out of range")
	// Zod's int() accepts only safe integers.
	maxSafeInteger = float64(1<<53 - 1)
	subjectPattern = regexp.MustCompile(`^[1-9]\d*$`)
)

// Verify checks token as @fastify/jwt does with algorithms pinned to HS256 (so a token cannot
// choose "none" or another algorithm), then its payload against the Node api's token schema.
// The error says why a token was refused; it never quotes the token.
func (s *Sessions) Verify(token string) (Session, error) {
	parser := jwt.NewParser(
		jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}),
		// fast-jwt checks exp and nbf only when present and only as numbers; done below.
		jwt.WithoutClaimsValidation(),
		jwt.WithJSONNumber(),
	)
	parsed, err := parser.Parse(token, func(t *jwt.Token) (any, error) {
		if t.Method != jwt.SigningMethodHS256 {
			return nil, jwt.ErrTokenSignatureInvalid
		}
		return s.secret, nil
	})
	if err != nil {
		return Session{}, err
	}
	if truthy(parsed.Header["crit"]) {
		// fast-jwt refuses every critical extension it is not told about, and it is told of none.
		return Session{}, errTokenCrit
	}
	// Parse always decodes the claims into a MapClaims.
	claims := parsed.Claims.(jwt.MapClaims)
	nowMS := float64(s.now().UnixMilli())
	if !dateClaimHolds(claims, "exp", func(at float64) bool { return nowMS <= at }) ||
		!dateClaimHolds(claims, "nbf", func(at float64) bool { return nowMS >= at }) {
		return Session{}, errTokenTime
	}
	return sessionOf(claims)
}

// truthy is JavaScript's truthiness for a decoded JSON value.
func truthy(v any) bool {
	switch v := v.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case float64:
		return v != 0 && !math.IsNaN(v)
	}
	return true
}

// dateClaimHolds is fast-jwt's date check: an absent claim passes, a present one must be a
// number, and holds compares now (ms) with it in seconds × 1000.
func dateClaimHolds(claims jwt.MapClaims, name string, holds func(atMS float64) bool) bool {
	v, present := claims[name]
	if !present {
		return true
	}
	n, ok := v.(json.Number)
	if !ok {
		return false
	}
	at, err := n.Float64()
	return err == nil && holds(at*1000)
}

// sessionOf is tokenPayloadSchema: sub a decimal id without leading zeros, a known role, and sv
// a non-negative safe integer.
func sessionOf(claims jwt.MapClaims) (Session, error) {
	sub, _ := claims["sub"].(string)
	role, _ := claims["role"].(string)
	sv, isNumber := claims["sv"].(json.Number)
	if !subjectPattern.MatchString(sub) || !isNumber {
		return Session{}, errTokenClaims
	}
	r, err := ParseRole(role)
	if err != nil {
		return Session{}, errTokenClaims
	}
	version, err := sv.Float64()
	if err != nil || version != math.Trunc(version) || version < 0 || version > maxSafeInteger {
		return Session{}, errTokenClaims
	}
	return Session{UserID: sub, Role: r, SessionVersion: int(version)}, nil
}

// Read returns the user a session token stands for. Role and identity come only from the
// server-signed token; the lookup then confirms the token has not been revoked (session_version)
// and the role has not changed since it was issued. found is false for any token that does not
// hold; err is only for the database.
func (s *Sessions) Read(ctx context.Context, q db.Querier, token string) (User, bool, error) {
	session, err := s.Verify(token)
	if err != nil {
		// Expired or tampered tokens are routine; debug level keeps them out of production logs.
		logging.FromContext(ctx).LogAttrs(ctx, slog.LevelDebug, "rejected session token",
			logging.Err(err))
		return User{}, false, nil
	}
	// Node passes Number(sub) to the query: beyond int4 the database refuses it (a 500), and so
	// does pgx here; beyond int64 there is no query to make.
	id, err := strconv.ParseInt(session.UserID, 10, 64)
	if err != nil {
		return User{}, false, errSubjectRange
	}
	u, found, err := FindUserByID(ctx, q, id)
	if err != nil || !found {
		return User{}, false, err
	}
	if u.SessionVersion != session.SessionVersion || u.Role != session.Role {
		return User{}, false, nil
	}
	return u, true, nil
}
