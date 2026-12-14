package httpapi

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/auth"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/roundlock"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seattest"
)

// Until the cutover the two apis could serve one database side by side (D3 in
// docs/go-migration.md), so a seat either one writes must be the other's to read and give back,
// and the two must keep capacity together: they take the same advisory lock of the round
// (roundlock) and meet the same DB constraints. This runs the Node api's real server next to the
// Go handler, on one database, as the auth interop test does (skipped without Node 24, except in
// CI). The rounds have no queue (max_active NULL), so no ticket is needed on either side.

type interopSeat struct {
	status int
	body   string
}

func interopSend(t *testing.T, method, url, body string, token string) interopSeat {
	t.Helper()
	resp, err := interopDo(t, method, url, body, token)
	if err != nil {
		return interopSeat{body: err.Error()}
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return interopSeat{body: err.Error()}
	}
	return interopSeat{status: resp.StatusCode, body: string(raw)}
}

func TestSeatsAcrossTheNodeAndGoApis(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	pool, err := db.NewPool(t.Context(), pg.AppURL(), concurrencyPool)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	secret := pgtest.RandomHex(t, 32)
	// A long wait for a connection on both sides, as the concurrency test sets for Go: the race
	// below queues on the round lock, not on the pool.
	nodeURL := "http://" + startNodeAPI(t, pg.AppURL(), secret, "DB_CONNECTION_TIMEOUT_MS=120000")
	app := newAppWith(t, Options{DB: pool, JWTSecret: secret}, nil)
	goURL := "http://" + startServer(t, app.handler)
	sessions := auth.NewSessions(secret, time.Now)
	token := func(t *testing.T, studentID int) string {
		t.Helper()
		tok, err := sessions.Issue(auth.User{ID: studentID, Role: auth.RoleStudent})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	openRound := func(t *testing.T) int {
		t.Helper()
		pg.TruncateAsOwner(t, "rounds")
		roundID := seattest.CreateOpenRound(t, pool, 1)
		seattest.SetMaxActive(t, pool, roundID, nil)
		return roundID
	}
	checkInvariants := func(t *testing.T) {
		t.Helper()
		if v := seattest.InvariantViolations(t, pool); len(v) > 0 {
			t.Errorf("registration invariants broken:\n%s", strings.Join(v, "\n"))
		}
	}

	t.Run("a seat taken through Node is read and given back through Go, and the other way round", func(t *testing.T) {
		roundID := openRound(t)
		clubID := seattest.CreateClub(t, pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		studentID := seattest.CreateStudent(t, pool, 1)
		tok := token(t, studentID)
		key := seattest.NewKey(t)

		registered := interopSend(t, http.MethodPost, nodeURL+registrationURL, clubKey(clubID, key), tok)
		onGo := interopSend(t, http.MethodGet, goURL+roundURL, "", tok)
		onNode := interopSend(t, http.MethodGet, nodeURL+roundURL, "", tok)
		replayedOnGo := interopSend(t, http.MethodPost, goURL+registrationURL, clubKey(clubID, key), tok)
		reusedOnGo := interopSend(t, http.MethodPost, goURL+registrationURL,
			clubKey(seattest.CreateClub(t, pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{}), key), tok)
		cancelled := interopSend(t, http.MethodPost, goURL+cancelURL, onlyKey(seattest.NewKey(t)), tok)
		afterOnNode := interopSend(t, http.MethodGet, nodeURL+roundURL, "", tok)
		again := interopSend(t, http.MethodPost, goURL+registrationURL, clubKey(clubID, seattest.NewKey(t)), tok)
		cancelledOnNode := interopSend(t, http.MethodPost, nodeURL+cancelURL, onlyKey(seattest.NewKey(t)), tok)

		if registered.status != http.StatusOK || !strings.Contains(registered.body, `"registration":{"club":{"id":`) {
			t.Fatalf("Node register %d %s", registered.status, registered.body)
		}
		if onGo.status != http.StatusOK || onGo.body != onNode.body {
			t.Errorf("Go read %d %s\nNode read %s", onGo.status, onGo.body, onNode.body)
		}
		if replayedOnGo.status != http.StatusOK || replayedOnGo.body != registered.body {
			t.Errorf("Go replay %d %s\nNode answer %s", replayedOnGo.status, replayedOnGo.body, registered.body)
		}
		if reusedOnGo.status != http.StatusConflict || !strings.Contains(reusedOnGo.body, "idempotency_key_reused") {
			t.Errorf("Go reuse %d %s", reusedOnGo.status, reusedOnGo.body)
		}
		if cancelled.status != http.StatusOK || !strings.HasPrefix(afterOnNode.body, `{"round":`) ||
			!strings.Contains(afterOnNode.body, `"registration":null`) {
			t.Errorf("Go cancel %d %s, then Node read %s", cancelled.status, cancelled.body, afterOnNode.body)
		}
		if again.status != http.StatusOK || cancelledOnNode.status != http.StatusOK ||
			!strings.HasPrefix(cancelledOnNode.body, `{"registration":null`) {
			t.Errorf("Go register %d, then Node cancel %d %s", again.status, cancelledOnNode.status, cancelledOnNode.body)
		}
		wantSeats(t, seattest.StoredSeats(t, pool, clubID), 0, 0)
		checkInvariants(t)
	})

	t.Run("a waiter who joined through Go is promoted by a cancel through Node", func(t *testing.T) {
		roundID := openRound(t)
		clubID := seattest.CreateClub(t, pool, roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Capacity: seattest.Capacity(1)})
		students := seattest.CreateStudents(t, pool, 2, seattest.StudentOptions{})
		holder, waiter := token(t, students[0]), token(t, students[1])

		seated := interopSend(t, http.MethodPost, goURL+registrationURL, clubKey(clubID, seattest.NewKey(t)), holder)
		joined := interopSend(t, http.MethodPost, goURL+waitlistURL, clubKey(clubID, seattest.NewKey(t)), waiter)
		cancelled := interopSend(t, http.MethodPost, nodeURL+cancelURL, onlyKey(seattest.NewKey(t)), holder)
		onGo := interopSend(t, http.MethodGet, goURL+roundURL, "", waiter)

		if seated.status != http.StatusOK || joined.status != http.StatusOK || cancelled.status != http.StatusOK {
			t.Fatalf("Go register %d, Go join %d %s, Node cancel %d %s", seated.status, joined.status,
				joined.body, cancelled.status, cancelled.body)
		}
		if !strings.Contains(onGo.body, `"promotedFromWaitlist":true},"waitlist":null`) {
			t.Errorf("Go read after the promotion: %s", onGo.body)
		}
		wantInts(t, "held", seattest.HeldClubs(t, pool, students[1]), []int{clubID})
		checkInvariants(t)
	})

	t.Run("a Node register waits for the round lock Go's roundlock takes", func(t *testing.T) {
		roundID := openRound(t)
		clubID := seattest.CreateClub(t, pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		tok := token(t, seattest.CreateStudent(t, pool, 1))
		conn, err := pool.Acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		tx, err := conn.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		if _, err := roundlock.Round(t.Context(), tx, roundID); err != nil {
			t.Fatal(err)
		}

		pending := make(chan interopSeat, 1)
		go func() {
			pending <- interopSend(t, http.MethodPost, nodeURL+registrationURL, clubKey(clubID, seattest.NewKey(t)), tok)
		}()
		seattest.WaitForAdvisoryLockWaiter(t, pool)
		wantSeats(t, seattest.StoredSeats(t, pool, clubID), 0, 0)
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}

		if got := <-pending; got.status != http.StatusOK {
			t.Errorf("Node register after the lock: %d %s", got.status, got.body)
		}
		checkInvariants(t)
	})

	t.Run("concurrent registrations split across both apis never exceed capacity", func(t *testing.T) {
		roundID := openRound(t)
		clubID := seattest.CreateClub(t, pool, roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Capacity: seattest.Capacity(30)})
		students := seattest.CreateStudents(t, pool, 300, seattest.StudentOptions{})
		tokens := make([]string, len(students))
		for i, id := range students {
			tokens[i] = token(t, id)
		}

		answers := all(len(students), func(i int) interopSeat {
			base := goURL
			if i%2 == 0 {
				base = nodeURL
			}
			return interopSend(t, http.MethodPost, base+registrationURL, clubKey(clubID, seattest.NewKey(t)), tokens[i])
		})

		counts := map[string]int{}
		byAPI := map[string]int{}
		for i, a := range answers {
			switch {
			case a.status == http.StatusOK:
				counts["ok"]++
				if i%2 == 0 {
					byAPI["node"]++
				} else {
					byAPI["go"]++
				}
			case a.status == http.StatusConflict && strings.Contains(a.body, `"club_full"`):
				counts["club_full"]++
			default:
				counts[a.body]++
			}
		}
		wantCounts(t, counts, map[string]int{"ok": 30, "club_full": 270})
		if s := seattest.StoredSeats(t, pool, clubID); s != (seattest.Seats{Registered: 30, Capacity: 30, Rows: 30}) {
			t.Errorf("seats %+v", s)
		}
		t.Logf("seats taken through Node %d, through Go %d", byAPI["node"], byAPI["go"])
		checkInvariants(t)
	})
}
