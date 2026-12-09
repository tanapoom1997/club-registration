package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/concurrency"
)

// OWASP Password Storage Cheat Sheet minimum for argon2id (19 MiB, 2 passes, 1 lane), as
// apps/api/src/auth/password.ts.
const (
	argonMemoryKiB = 19_456
	argonPasses    = 2
	argonLanes     = 1
	argonVersion   = 19
	saltBytes      = 16
	tagBytes       = 32
	minTagBytes    = 16
)

// Limits on the parameters of a stored hash. Node's crypto.argon2 throws (a 500) for a nonce
// under 8 bytes or memory under 8 KiB per lane; Go's argon2 would silently raise the memory
// instead, so those are refused here. The other two are Go's own: x/crypto takes at most 255
// lanes, and a stored hash asking for more memory than the container has would end the process
// rather than fail one request. No hash this api writes comes near either.
const (
	minSaltBytes     = 8
	minMemoryPerLane = 8
	maxLanes         = 255
	maxMemoryKiB     = 256 << 10
)

// UnissuedPasswordHash is stored for an account that has no password yet (a student created by
// the Excel import, waiting for an admin to issue an initial one). It is not a PHC string, so
// Verify refuses every password against it (after the same Argon2 work as a wrong password) and
// nobody can sign in until a real hash replaces it.
const UnissuedPasswordHash = "!unissued"

// DefaultHashSlots is how many Argon2 computations run at once in the whole process. Node runs
// crypto.argon2 on libuv's thread pool, 4 threads by default, so the Node api never had more
// than 4 in flight however many logins arrived; the rest waited in turn. Go would run each on its
// own goroutine, and 450 logins at once would need 450 × 19 MiB.
const DefaultHashSlots = 4

// PHC string format, the layout libargon2 and the npm argon2 package also produce.
var phcPattern = regexp.MustCompile(
	`^\$argon2id\$v=(\d+)\$m=(\d+),t=(\d+),p=(\d+)\$([A-Za-z0-9+/]+)\$([A-Za-z0-9+/]+)$`)

// errStoredHash is a stored hash whose parameters no Argon2 call accepts: a damaged row, which is
// the server's problem (a 500), as Node's crypto.argon2 throwing is.
var errStoredHash = errors.New("stored password hash has unusable argon2 parameters")

// Hasher hashes and verifies passwords, at most a fixed number at once.
type Hasher struct {
	slots *concurrency.Limit
}

// NewHasher returns a hasher that runs at most slots Argon2 computations at once.
func NewHasher(slots int) (*Hasher, error) {
	limit, err := concurrency.NewLimit(slots)
	if err != nil {
		return nil, fmt.Errorf("hash slots: %w", err)
	}
	return &Hasher{slots: limit}, nil
}

// NewDefaultHasher is the process's hasher, with DefaultHashSlots.
func NewDefaultHasher() *Hasher {
	h, err := NewHasher(DefaultHashSlots)
	if err != nil {
		panic(err) // DefaultHashSlots is a positive constant
	}
	return h
}

type argonParams struct {
	memory uint32
	passes uint32
	lanes  uint8
}

var defaultParams = argonParams{memory: argonMemoryKiB, passes: argonPasses, lanes: argonLanes}

func (h *Hasher) derive(ctx context.Context, password string, salt []byte, p argonParams, tagLength uint32) ([]byte, error) {
	var tag []byte
	err := h.slots.Do(ctx, func() error {
		tag = argon2.IDKey([]byte(password), salt, p.passes, p.memory, p.lanes, tagLength)
		return nil
	})
	return tag, err
}

// randomBytes is n bytes from crypto/rand, whose Read never returns an error (since Go 1.24 it
// ends the program instead).
func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

// Hash returns password's argon2id hash as a PHC string.
func (h *Hasher) Hash(ctx context.Context, password string) (string, error) {
	salt := randomBytes(saltBytes)
	tag, err := h.derive(ctx, password, salt, defaultParams, tagBytes)
	if err != nil {
		return "", err
	}
	return strings.Join([]string{
		"",
		"argon2id",
		"v=" + strconv.Itoa(argonVersion),
		fmt.Sprintf("m=%d,t=%d,p=%d", argonMemoryKiB, argonPasses, argonLanes),
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(tag),
	}, "$"), nil
}

// SpendVerifyWork does the work of one verify with this package's parameters, for a refusal
// that needs no Argon2 to decide: a stored value that is not a usable hash
// (UnissuedPasswordHash, a corrupted row) or a login ID with no account. Refusing those at once
// would be measurably quicker than refusing a wrong password, and timing the login would then
// tell which IDs exist and which still wait for an initial password.
func (h *Hasher) SpendVerifyWork(ctx context.Context, password string) error {
	_, err := h.derive(ctx, password, randomBytes(saltBytes), defaultParams, tagBytes)
	return err
}

func (h *Hasher) refuseAfterVerifyWork(ctx context.Context, password string) (bool, error) {
	return false, h.SpendVerifyWork(ctx, password)
}

// Verify reports whether password matches storedHash, with the parameters the hash names.
func (h *Hasher) Verify(ctx context.Context, storedHash, password string) (bool, error) {
	match := phcPattern.FindStringSubmatch(storedHash)
	if match == nil {
		return h.refuseAfterVerifyWork(ctx, password)
	}
	// "v=019" is 19 to Node's Number(); a number too large for Atoi is not 19 either.
	if version, err := strconv.Atoi(match[1]); err != nil || version != argonVersion {
		return h.refuseAfterVerifyWork(ctx, password)
	}
	expected := decodeBase64Leniently(match[6])
	if len(expected) < minTagBytes {
		return h.refuseAfterVerifyWork(ctx, password)
	}
	params, err := storedParams(match[2], match[3], match[4])
	if err != nil {
		return false, err
	}
	salt := decodeBase64Leniently(match[5])
	if len(salt) < minSaltBytes {
		return false, errStoredHash
	}
	actual, err := h.derive(ctx, password, salt, params, uint32(len(expected))) //nolint:gosec // G115: a tag decoded from a row, far below 4 GiB
	if err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare(actual, expected) == 1, nil
}

func storedParams(memory, passes, lanes string) (argonParams, error) {
	m, errM := strconv.ParseUint(memory, 10, 32)
	t, errT := strconv.ParseUint(passes, 10, 32)
	p, errP := strconv.ParseUint(lanes, 10, 32)
	if err := errors.Join(errM, errT, errP); err != nil {
		return argonParams{}, errStoredHash
	}
	if t < 1 || p < 1 || p > maxLanes || m < minMemoryPerLane*p || m > maxMemoryKiB {
		return argonParams{}, errStoredHash
	}
	return argonParams{memory: uint32(m), passes: uint32(t), lanes: uint8(p)}, nil
}

// decodeBase64Leniently decodes unpadded standard base64 the way Node's Buffer.from(s, 'base64')
// does for the alphabet the PHC pattern allows: a lone last character, which encodes no whole
// byte, is dropped, and unused bits of the last character are ignored.
func decodeBase64Leniently(s string) []byte {
	if len(s)%4 == 1 {
		s = s[:len(s)-1]
	}
	b, err := base64.RawStdEncoding.DecodeString(s)
	if err != nil {
		return nil // unreachable: the pattern allows only the alphabet, and the length is fixed above
	}
	return b
}

// passwordAlphabet has no 0/o, 1/l/i: initial passwords are handed out on paper and typed by
// hand.
const passwordAlphabet = "abcdefghjkmnpqrstuvwxyz23456789"

// GeneratePassword returns length characters drawn uniformly from passwordAlphabet.
func GeneratePassword(length int) string {
	// The largest multiple of the alphabet's size that fits a byte: bytes at or above it are
	// drawn again, so every character is equally likely.
	const limit = 256 - 256%len(passwordAlphabet)
	out := make([]byte, 0, length)
	for len(out) < length {
		for _, b := range randomBytes(length) {
			if int(b) < limit && len(out) < length {
				out = append(out, passwordAlphabet[int(b)%len(passwordAlphabet)])
			}
		}
	}
	return string(out)
}
