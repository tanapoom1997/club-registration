package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"hash"
	"math"
	"strings"
	"testing"
	"time"
)

const testSecret = "fictional-test-secret-of-enough-length-0123"

var testNow = time.Unix(1_796_804_518, 250_000_000)

func fixedClock() time.Time { return testNow }

func b64(v string) string { return base64.RawURLEncoding.EncodeToString([]byte(v)) }

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// signRaw signs header and payload (JSON text) with key, as fast-jwt would for HS256 or HS512.
func signRaw(header, payload, key string, alg func() hash.Hash) string {
	input := b64(header) + "." + b64(payload)
	mac := hmac.New(alg, []byte(key))
	mac.Write([]byte(input))
	return input + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

const hs256Header = `{"alg":"HS256","typ":"JWT"}`

func TestIssueSignsTheTokenFastJWTSigns(t *testing.T) {
	sessions := NewSessions(testSecret, fixedClock)

	token, err := sessions.Issue(User{ID: 1, Role: RoleStudent, SessionVersion: 0})
	if err != nil {
		t.Fatal(err)
	}

	// The header and payload @fastify/jwt wrote for this user in the Node capture, with the same
	// iat, are byte for byte these; so is the whole token for the same secret.
	want := signRaw(hs256Header, `{"sub":"1","role":"student","sv":0,"iat":1796804518,"exp":1796811718}`,
		testSecret, sha256.New)
	if token != want {
		t.Errorf("token = %s\nwant    %s", token, want)
	}
}

func TestVerifyAcceptsWhatFastJWTAccepts(t *testing.T) {
	sessions := NewSessions(testSecret, fixedClock)
	now := testNow.Unix()
	claims := func(extra map[string]any) string {
		c := map[string]any{"sub": "1", "role": "student", "sv": 0, "iat": now, "exp": now + 7200}
		for k, v := range extra {
			if v == nil {
				delete(c, k)
			} else {
				c[k] = v
			}
		}
		return jsonOf(t, c)
	}
	sign := func(payload string) string { return signRaw(hs256Header, payload, testSecret, sha256.New) }

	tests := []struct {
		name  string
		token string
		ok    bool
	}{
		{"a token Issue signed", sign(claims(nil)), true},
		{"no exp (fast-jwt checks only a present one)", sign(claims(map[string]any{"exp": nil})), true},
		{"no typ", signRaw(`{"alg":"HS256"}`, claims(nil), testSecret, sha256.New), true},
		{"sv written as 0.0", sign(strings.Replace(claims(nil), `"sv":0`, `"sv":0.0`, 1)), true},
		{"expiring this very millisecond", sign(claims(map[string]any{"exp": float64(testNow.UnixMilli()) / 1000})), true},
		{"extra claims", sign(claims(map[string]any{"x": "y"})), true},

		{"another secret", signRaw(hs256Header, claims(nil), "another-secret-of-enough-length-000000", sha256.New), false},
		{"alg none", b64(`{"alg":"none","typ":"JWT"}`) + "." + b64(claims(nil)) + ".", false},
		{"HS512 with the right secret", signRaw(`{"alg":"HS512","typ":"JWT"}`, claims(nil), testSecret, sha512.New), false},
		{"expired", sign(claims(map[string]any{"iat": now - 9000, "exp": now - 1800})), false},
		{"expired a millisecond ago", sign(claims(map[string]any{"exp": float64(testNow.UnixMilli()-1) / 1000})), false},
		{"not yet valid", sign(claims(map[string]any{"nbf": now + 600})), false},
		{"exp as a string", sign(claims(map[string]any{"exp": "9999999999"})), false},
		{"nbf as null", sign(strings.Replace(claims(nil), `"iat"`, `"nbf":null,"iat"`, 1)), false},
		{"crit header", signRaw(`{"alg":"HS256","typ":"JWT","crit":["x"],"x":1}`, claims(nil), testSecret, sha256.New), false},
		{"crit false is falsy", signRaw(`{"alg":"HS256","crit":false}`, claims(nil), testSecret, sha256.New), true},
		{"sv as a string", sign(claims(map[string]any{"sv": "0"})), false},
		{"sv negative", sign(claims(map[string]any{"sv": -1})), false},
		{"sv not an integer", sign(claims(map[string]any{"sv": 1.5})), false},
		{"sv beyond safe integers", sign(claims(map[string]any{"sv": 9007199254740992})), false},
		{"sv missing", sign(claims(map[string]any{"sv": nil})), false},
		{"sub zero", sign(claims(map[string]any{"sub": "0"})), false},
		{"sub with a leading zero", sign(claims(map[string]any{"sub": "01"})), false},
		{"sub as a number", sign(claims(map[string]any{"sub": 1})), false},
		{"unknown role", sign(claims(map[string]any{"role": "teacher"})), false},
		{"padded segment", sign(claims(nil)) + "=", false},
		{"empty", "", false},
		{"garbage", "garbage", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := sessions.Verify(tt.token)

			if (err == nil) != tt.ok {
				t.Errorf("Verify = %v, want ok %v", err, tt.ok)
			}
		})
	}
}

func TestVerifyReadsTheSession(t *testing.T) {
	sessions := NewSessions(testSecret, fixedClock)
	token, err := sessions.Issue(User{ID: 42, Role: RoleAdmin, SessionVersion: 3})
	if err != nil {
		t.Fatal(err)
	}

	got, err := sessions.Verify(token)

	if err != nil || got != (Session{UserID: "42", Role: RoleAdmin, SessionVersion: 3}) {
		t.Errorf("Verify = %+v, %v", got, err)
	}
}

func TestTokensExpireAfterTheSessionTTL(t *testing.T) {
	issuedAt := testNow
	clock := issuedAt
	sessions := NewSessions(testSecret, func() time.Time { return clock })
	token, err := sessions.Issue(User{ID: 1, Role: RoleStudent})
	if err != nil {
		t.Fatal(err)
	}

	// exp is the issuing second plus 2 h; the token holds through that second's first millisecond.
	clock = time.Unix(issuedAt.Unix()+int64(SessionTTL.Seconds()), 0)
	if _, err := sessions.Verify(token); err != nil {
		t.Errorf("at exp: %v", err)
	}
	clock = clock.Add(time.Millisecond)
	if _, err := sessions.Verify(token); !errors.Is(err, errTokenTime) {
		t.Errorf("a millisecond after exp: %v", err)
	}
}

// The values @fastify/cookie wrote in the Node capture.
func TestCookieHeadersAreNodesBytes(t *testing.T) {
	if got, want := SessionCookieHeader("T"), "session=T; Max-Age=7200; Path=/api; HttpOnly; Secure; SameSite=Strict"; got != want {
		t.Errorf("issue: %q", got)
	}
	if got, want := ClearSessionCookieHeader(), "session=; Max-Age=0; Path=/api; Expires=Thu, 01 Jan 1970 00:00:00 GMT; HttpOnly; Secure; SameSite=Strict"; got != want {
		t.Errorf("clear: %q", got)
	}
}

// cookie@2's parseCookie, as the Node capture saw it read these headers.
func TestSessionTokenReadsTheCookieHeaderAsCookie2(t *testing.T) {
	tests := []struct {
		header, want string
		found        bool
	}{
		{"session=a.b.c", "a.b.c", true},
		{"a=1; theme=dark; session=a.b.c", "a.b.c", true},
		{"session=garbage; session=a.b.c", "garbage", true},
		{"session=a.b.c; session=garbage", "a.b.c", true},
		{`session="a.b.c"`, `"a.b.c"`, true},
		{"session=a%2Eb%2Ec", "a.b.c", true},
		{"session =  a.b.c  ", "a.b.c", true},
		{"session=", "", true},
		{"session=a=b", "a=b", true},
		{"session=%zz", "%zz", true},
		{"session=%FF", "%FF", true},
		{"flag; session=a.b.c", "a.b.c", true},
		{"sessions=a.b.c", "", false},
		{"", "", false},
	}
	for _, tt := range tests {
		got, found := SessionToken(tt.header)

		if got != tt.want || found != tt.found {
			t.Errorf("SessionToken(%q) = %q, %v", tt.header, got, found)
		}
	}
}

// The claims hand the library nothing to validate; Verify checks them as fast-jwt does.
func TestTokenClaimsGiveTheLibraryNothingToValidate(t *testing.T) {
	var c tokenClaims
	exp, errExp := c.GetExpirationTime()
	iat, errIat := c.GetIssuedAt()
	nbf, errNbf := c.GetNotBefore()
	iss, errIss := c.GetIssuer()
	sub, errSub := c.GetSubject()
	aud, errAud := c.GetAudience()

	if exp != nil || iat != nil || nbf != nil || iss != "" || sub != "" || aud != nil ||
		errors.Join(errExp, errIat, errNbf, errIss, errSub, errAud) != nil {
		t.Error("the claims gave the library something to check")
	}
}

func TestTruthyIsJavaScripts(t *testing.T) {
	tests := []struct {
		v    any
		want bool
	}{
		{nil, false}, {false, false}, {true, true}, {"", false}, {"x", true}, {0.0, false},
		{1.0, true}, {math.NaN(), false}, {[]any{}, true}, {map[string]any{}, true},
	}
	for _, tt := range tests {
		if got := truthy(tt.v); got != tt.want {
			t.Errorf("truthy(%#v) = %v", tt.v, got)
		}
	}
}
