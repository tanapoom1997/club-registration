package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/auth"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/roundlock"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seattest"
)

// The queue across the two apis on one database, as the seat interop test does for seats (D3 in
// docs/go-migration.md): a ticket either one writes is the other's to read, keep alive and end,
// an admission either one makes opens the other's queue gate, and the two keep max_active
// together because they take the same queue lock (roundlock.Queue) and decide by the same DB
// clock. Both run with the same queue settings, an idle timeout of an hour (the most Node
// accepts), so that neither expires a ticket the race left waiting while the other still counts
// it as live. Skipped without Node 24, except in CI.

var interopQueue = config.Queue{IdleTimeout: time.Hour, AdmissionTTL: config.DefaultQueue.AdmissionTTL}

func TestQueueAcrossTheNodeAndGoApis(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	pool, err := db.NewPool(t.Context(), pg.AppURL(), concurrencyPool)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	secret := pgtest.RandomHex(t, 32)
	nodeURL := "http://" + startNodeAPI(t, pg.AppURL(), secret, "DB_CONNECTION_TIMEOUT_MS=120000",
		"QUEUE_IDLE_TIMEOUT_SECONDS="+strconv.Itoa(int(interopQueue.IdleTimeout/time.Second)),
		"QUEUE_ADMISSION_TTL_SECONDS="+strconv.Itoa(int(interopQueue.AdmissionTTL/time.Second)))
	app := newAppWith(t, Options{DB: pool, JWTSecret: secret, Queue: interopQueue}, nil)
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
	openQueue := func(t *testing.T, maxActive int) int {
		t.Helper()
		pg.TruncateAsOwner(t, "rounds")
		roundID := seattest.CreateOpenRound(t, pool, 1)
		seattest.SetMaxActive(t, pool, roundID, &maxActive)
		return roundID
	}
	checkInvariants := func(t *testing.T) {
		t.Helper()
		if v := seattest.InvariantViolations(t, pool); len(v) > 0 {
			t.Errorf("registration invariants broken:\n%s", strings.Join(v, "\n"))
		}
		if v := seattest.QueueInvariantViolations(t, pool, nil); len(v) > 0 {
			t.Errorf("queue invariants broken:\n%s", strings.Join(v, "\n"))
		}
	}
	ticket := func(t *testing.T, a interopSeat) string {
		t.Helper()
		var v queueView
		if a.status != http.StatusOK || json.Unmarshal([]byte(a.body), &v) != nil {
			return strconv.Itoa(a.status) + " " + a.body
		}
		switch {
		case v.Ticket == nil:
			return "null"
		case v.Ticket.Status == "waiting":
			return waitingAt(*v.Ticket.Position)
		}
		return v.Ticket.Status
	}

	t.Run("a ticket written through one api is read, kept alive and ended through the other", func(t *testing.T) {
		roundID := openQueue(t, 1)
		clubID := seattest.CreateClub(t, pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		students := seattest.CreateStudents(t, pool, 2, seattest.StudentOptions{})
		first, second := token(t, students[0]), token(t, students[1])

		joinedOnGo := interopSend(t, http.MethodPost, goURL+joinURL, "{}", first)
		joinedOnNode := interopSend(t, http.MethodPost, nodeURL+joinURL, "{}", second)
		readOnGo := interopSend(t, http.MethodGet, goURL+queueURL, "", second)
		readOnNode := interopSend(t, http.MethodGet, nodeURL+queueURL, "", second)
		firstOnNode := interopSend(t, http.MethodGet, nodeURL+queueURL, "", first)
		firstOnGo := interopSend(t, http.MethodGet, goURL+queueURL, "", first)
		doneOnNode := interopSend(t, http.MethodPost, nodeURL+doneURL, "{}", first)
		beatOnGo := interopSend(t, http.MethodPost, goURL+heartbeatURL, "{}", second)
		registeredOnNode := interopSend(t, http.MethodPost, nodeURL+registrationURL,
			clubKey(clubID, seattest.NewKey(t)), second)
		lateBeatOnGo := interopSend(t, http.MethodPost, goURL+heartbeatURL, "{}", first)

		got := []string{ticket(t, joinedOnGo), ticket(t, joinedOnNode), ticket(t, readOnGo),
			ticket(t, firstOnNode), ticket(t, doneOnNode), ticket(t, beatOnGo)}
		if want := []string{"admitted", waitingAt(1), waitingAt(1), "admitted", "done", "admitted"}; !slices.Equal(got, want) {
			t.Errorf("tickets %q, want %q", got, want)
		}
		if readOnGo.body != readOnNode.body {
			t.Errorf("Go read %s\nNode read %s", readOnGo.body, readOnNode.body)
		}
		// An admitted turn reads the same on both, down to the millisecond of admittedUntil
		// (secondsLeft may differ by the second between the two reads).
		var onNode, onGo queueView
		if json.Unmarshal([]byte(firstOnNode.body), &onNode) != nil || json.Unmarshal([]byte(firstOnGo.body), &onGo) != nil ||
			onNode.Ticket == nil || onGo.Ticket == nil || onNode.Ticket.AdmittedUntil == nil ||
			onGo.Ticket.AdmittedUntil == nil || *onNode.Ticket.AdmittedUntil != *onGo.Ticket.AdmittedUntil ||
			!isoTime.MatchString(*onGo.Ticket.AdmittedUntil) {
			t.Errorf("admitted turn on Node %s\non Go %s", firstOnNode.body, firstOnGo.body)
		}
		if registeredOnNode.status != http.StatusOK {
			t.Errorf("Node register after a Go admission: %d %s", registeredOnNode.status, registeredOnNode.body)
		}
		if lateBeatOnGo.status != http.StatusConflict || !strings.Contains(lateBeatOnGo.body, `"not_in_queue"`) {
			t.Errorf("Go heartbeat after a Node done: %d %s", lateBeatOnGo.status, lateBeatOnGo.body)
		}
		checkInvariants(t)
	})

	t.Run("a Node join waits for the queue lock Go's roundlock takes", func(t *testing.T) {
		roundID := openQueue(t, 5)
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
		if err := roundlock.Queue(t.Context(), tx, roundID); err != nil {
			t.Fatal(err)
		}

		pending := make(chan interopSeat, 1)
		go func() { pending <- interopSend(t, http.MethodPost, nodeURL+joinURL, "{}", tok) }()
		seattest.WaitForAdvisoryLockWaiter(t, pool)
		if n := seattest.Count(t, pool, "SELECT count(*)::int FROM queue_tickets"); n != 0 {
			t.Errorf("%d tickets while the lock is held", n)
		}
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}

		if got := <-pending; ticket(t, got) != "admitted" {
			t.Errorf("Node join after the lock: %d %s", got.status, got.body)
		}
		checkInvariants(t)
	})

	t.Run("concurrent joins split across both apis never admit more than max_active", func(t *testing.T) {
		const maxActive, count = 30, 300
		roundID := openQueue(t, maxActive)
		students := seattest.CreateStudents(t, pool, count, seattest.StudentOptions{})
		tokens := make([]string, len(students))
		for i, id := range students {
			tokens[i] = token(t, id)
		}

		var answers []interopSeat
		highest := sampling(t, pg.AppURL(), roundID, func() {
			answers = all(len(students), func(i int) interopSeat {
				base := goURL
				if i%2 == 0 {
					base = nodeURL
				}
				return interopSend(t, http.MethodPost, base+joinURL, "{}", tokens[i])
			})
		})

		counts := map[string]int{}
		admittedBy := map[string]int{}
		for i, a := range answers {
			got := ticket(t, a)
			if strings.HasPrefix(got, "waiting ") {
				got = "waiting"
			}
			counts[got]++
			if got == "admitted" {
				admittedBy[map[bool]string{true: "node", false: "go"}[i%2 == 0]]++
			}
		}
		wantCounts(t, counts, map[string]int{"admitted": maxActive, "waiting": count - maxActive})
		// Equal, not just at most: as in TestQueueUnderConcurrency, a sampler that never read
		// anything would pass any bound.
		if highest != maxActive {
			t.Errorf("highest admitted count seen %d, want %d", highest, maxActive)
		}
		positions := make([]int, 0, count)
		for i, a := range all(len(students), func(i int) interopSeat {
			base := nodeURL
			if i%2 == 0 {
				base = goURL
			}
			return interopSend(t, http.MethodGet, base+queueURL, "", tokens[i])
		}) {
			var v queueView
			if err := json.Unmarshal([]byte(a.body), &v); err != nil {
				t.Fatalf("read %d: %d %s", i, a.status, a.body)
			}
			if v.Ticket != nil && v.Ticket.Status == "waiting" {
				positions = append(positions, *v.Ticket.Position)
			}
		}
		slices.Sort(positions)
		wantInts(t, "positions", positions, oneTo(count-maxActive))
		t.Logf("admitted through Node %d, through Go %d; highest admitted count seen %d",
			admittedBy["node"], admittedBy["go"], highest)
		checkInvariants(t)
	})
}
