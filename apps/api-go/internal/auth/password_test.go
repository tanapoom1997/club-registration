package auth

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/argon2"
)

// Ported from apps/api/test/password.test.ts.

// Half the time of a real verify: a refusal that skips Argon2 takes a few percent of it.
const (
	minTimeRatio = 0.5
	timingRounds = 7
)

func newTestHasher(t *testing.T) *Hasher {
	t.Helper()
	h, err := NewHasher(DefaultHashSlots)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func mustHash(t *testing.T, h *Hasher, password string) string {
	t.Helper()
	hash, err := h.Hash(t.Context(), password)
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

func mustVerify(t *testing.T, h *Hasher, stored, password string) bool {
	t.Helper()
	ok, err := h.Verify(t.Context(), stored, password)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// interleavedMedians is test/support/timing.ts: the median duration of each piece of work,
// measured in turns (a, b, a, b, ...) so a slow moment of the machine falls on every one alike.
func interleavedMedians(t *testing.T, rounds int, works ...func()) []time.Duration {
	t.Helper()
	samples := make([][]time.Duration, len(works))
	for range rounds {
		for i, work := range works {
			started := time.Now()
			work()
			samples[i] = append(samples[i], time.Since(started))
		}
	}
	medians := make([]time.Duration, len(works))
	for i, s := range samples {
		slices.Sort(s)
		medians[i] = s[len(s)/2]
	}
	return medians
}

func TestStoresArgon2idInPHCFormatWithTheOWASPMinimum(t *testing.T) {
	hash := mustHash(t, newTestHasher(t), "correct horse")

	pattern := regexp.MustCompile(`^\$argon2id\$v=19\$m=19456,t=2,p=1\$[A-Za-z0-9+/]{22}\$[A-Za-z0-9+/]{43}$`)
	if !pattern.MatchString(hash) {
		t.Errorf("hash = %q", hash)
	}
}

func TestSaltsEveryHash(t *testing.T) {
	h := newTestHasher(t)

	first, second := mustHash(t, h, "same"), mustHash(t, h, "same")

	if first == second {
		t.Error("equal passwords hashed alike")
	}
}

func TestVerifiesTheOriginalPassword(t *testing.T) {
	h := newTestHasher(t)

	if !mustVerify(t, h, mustHash(t, h, "correct horse"), "correct horse") {
		t.Error("the original password did not verify")
	}
}

func TestRejectsADifferentPassword(t *testing.T) {
	h := newTestHasher(t)

	if mustVerify(t, h, mustHash(t, h, "correct horse"), "correct horsf") {
		t.Error("a different password verified")
	}
}

func TestRejectsAHashWhoseTagWasTamperedWith(t *testing.T) {
	h := newTestHasher(t)
	hash := mustHash(t, h, "correct horse")
	replacement := "AA"
	if strings.HasSuffix(hash, "AA") {
		replacement = "BB"
	}

	if mustVerify(t, h, hash[:len(hash)-2]+replacement, "correct horse") {
		t.Error("a tampered hash verified")
	}
}

func TestRejectsStoredValuesThatAreNotArgon2idPHCStrings(t *testing.T) {
	h := newTestHasher(t)
	for _, stored := range []string{"not-a-real-hash", "$argon2i$v=19$m=19456,t=2,p=1$c2FsdHNhbHQ$dGFn"} {
		if mustVerify(t, h, stored, "anything") {
			t.Errorf("%q verified", stored)
		}
	}
}

// A stored value no password can match (an account still waiting for its initial password, or
// a malformed hash) must cost as much as a wrong password against a real hash: a quick refusal
// would tell anyone timing the login which student IDs exist without a password yet.
func TestTakesAsLongToRefuseAnUnusableHashAsAWrongPassword(t *testing.T) {
	tests := []struct{ name, stored string }{
		{"an account with no password issued yet", UnissuedPasswordHash},
		{"a value that is not a PHC string", "not-a-real-hash"},
		{"an argon2 variant other than argon2id", "$argon2i$v=19$m=19456,t=2,p=1$c2FsdHNhbHQ$dGFn"},
		{"another argon2 version", "$argon2id$v=16$m=19456,t=2,p=1$c2FsdHNhbHRzYWx0$dGFndGFndGFndGFndGFn"},
		{"a truncated tag", "$argon2id$v=19$m=19456,t=2,p=1$c2FsdHNhbHRzYWx0$dGFn"},
	}
	h := newTestHasher(t)
	realHash := mustHash(t, h, "correct horse")
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			medians := interleavedMedians(t, timingRounds,
				func() { mustVerify(t, h, realHash, "wrong horse") },
				func() { mustVerify(t, h, tt.stored, "wrong horse") },
			)

			if float64(medians[1]) <= float64(medians[0])*minTimeRatio {
				t.Errorf("refusal took %v, a wrong password %v", medians[1], medians[0])
			}
		})
	}
}

// phc builds a PHC string with argon2id from x/crypto directly, for parameters this package
// would never choose.
func phc(t *testing.T, password string, salt []byte, memory, passes uint32, lanes uint8, tagLength uint32) string {
	t.Helper()
	tag := argon2.IDKey([]byte(password), salt, passes, memory, lanes, tagLength)
	enc := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s", memory, passes, lanes,
		enc.EncodeToString(salt), enc.EncodeToString(tag))
}

// Node's verifyPassword derives with the parameters and tag length the stored hash names, so a
// hash made with other settings keeps working after the defaults change.
func TestVerifiesWithTheParametersTheHashNames(t *testing.T) {
	h := newTestHasher(t)
	salt := []byte("fictional-salt-16")
	stored := phc(t, "correct horse", salt, 64, 1, 2, 24)

	if !mustVerify(t, h, stored, "correct horse") || mustVerify(t, h, stored, "wrong horse") {
		t.Error("a hash with its own parameters did not verify as it should")
	}
}

func TestReadsPHCNumbersAndBase64AsNodeDoes(t *testing.T) {
	h := newTestHasher(t)
	stored := phc(t, "correct horse", []byte("fictional-salt-16"), 64, 1, 1, 32)

	t.Run("leading zeros in a parameter", func(t *testing.T) {
		zeros := strings.Replace(strings.Replace(stored, "v=19", "v=019", 1), "m=64", "m=0064", 1)
		if !mustVerify(t, h, zeros, "correct horse") {
			t.Error("v=019 and m=0064 were not read as 19 and 64")
		}
	})
	t.Run("a lone last base64 character", func(t *testing.T) {
		// A 30-byte tag is 40 characters; Buffer.from drops a 41st, which encodes no whole byte.
		stored := phc(t, "correct horse", []byte("fictional-salt-16"), 64, 1, 1, 30)
		if !mustVerify(t, h, stored+"Q", "correct horse") {
			t.Error("the stray character was not dropped")
		}
	})
}

// Node's crypto.argon2 throws for parameters no Argon2 accepts, so a damaged row is a server
// error rather than a wrong password (and in Go, never a panic or an allocation that ends the
// process).
func TestRefusesUnusableParametersAsAnError(t *testing.T) {
	h := newTestHasher(t)
	tag := strings.Repeat("dGFn", 6)
	salt := "c2FsdHNhbHRzYWx0"
	for _, stored := range []string{
		"$argon2id$v=19$m=19456,t=0,p=1$" + salt + "$" + tag,
		"$argon2id$v=19$m=19456,t=2,p=0$" + salt + "$" + tag,
		"$argon2id$v=19$m=7,t=2,p=1$" + salt + "$" + tag,
		"$argon2id$v=19$m=19456,t=2,p=256$" + salt + "$" + tag,
		"$argon2id$v=19$m=4294967295,t=2,p=1$" + salt + "$" + tag,
		"$argon2id$v=19$m=4294967296,t=2,p=1$" + salt + "$" + tag,
		"$argon2id$v=19$m=19456,t=2,p=1$c2FsdA$" + tag,
	} {
		ok, err := h.Verify(t.Context(), stored, "anything")

		if !errors.Is(err, errStoredHash) || ok {
			t.Errorf("Verify(%q) = %v, %v; want errStoredHash", stored, ok, err)
		}
	}
}

func TestHashingStopsForACancelledRequest(t *testing.T) {
	h, err := NewHasher(1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewHasher(0); err == nil {
		t.Error("NewHasher(0) succeeded")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	release := make(chan struct{})
	held := make(chan struct{})
	go func() {
		_ = h.slots.Do(t.Context(), func() error { close(held); <-release; return nil })
	}()
	<-held
	defer close(release)

	if _, err := h.Hash(ctx, "x"); !errors.Is(err, context.Canceled) {
		t.Errorf("Hash = %v", err)
	}
	if _, err := h.Verify(ctx, UnissuedPasswordHash, "x"); !errors.Is(err, context.Canceled) {
		t.Errorf("Verify = %v", err)
	}
}

func TestGeneratePassword(t *testing.T) {
	t.Run("produces the requested length without look-alike characters", func(t *testing.T) {
		password := GeneratePassword(200)

		if len(password) != 200 || !regexp.MustCompile(`^[a-km-np-z2-9]+$`).MatchString(password) {
			t.Errorf("password = %q", password)
		}
	})
	t.Run("does not repeat itself", func(t *testing.T) {
		seen := map[string]bool{}
		for range 100 {
			seen[GeneratePassword(10)] = true
		}

		if len(seen) != 100 {
			t.Errorf("%d distinct passwords of 100", len(seen))
		}
	})
}
