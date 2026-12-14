package httpapi

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/roundlock"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seattest"
)

// Ported case by case from apps/api/test/queue-concurrency.test.ts: however many students press
// at once, no more than max_active of a round are admitted, in join order, with one live ticket
// each. Requests go through the whole handler, every one started on its own goroutine before any
// is waited for, so they contend for the pool and the queue lock as concurrent HTTP requests
// would. A connection of its own samples the committed admitted count the whole time, so a
// moment above max_active fails the test even if the end state looks right. All of it runs under
// -race, and every case ends with the queue invariants.

const (
	raceMaxActive = 30
	raceStudents  = 500
)

// raceQueue: the joins of the race are serialized by the queue lock, and -race slows each one
// down, so the waiting tickets must not idle out while the race runs: this file tests the lock,
// not expiry.
var raceQueue = config.Queue{IdleTimeout: time.Hour, AdmissionTTL: config.DefaultQueue.AdmissionTTL}

// sampling runs work while polling the round's committed admitted count on a connection of its
// own; it returns the highest count seen.
func sampling(t *testing.T, databaseURL string, roundID int, work func()) int {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	var running atomic.Bool
	running.Store(true)
	var highest, reads int
	var wg sync.WaitGroup
	wg.Go(func() {
		for running.Load() {
			var admitted int
			if err := conn.QueryRow(context.Background(), `SELECT count(*)::int FROM queue_tickets
         WHERE round_id = $1 AND status = 'admitted'`, roundID).Scan(&admitted); err != nil {
				t.Error(err)
				return
			}
			highest = max(highest, admitted)
			reads++
		}
	})
	work()
	running.Store(false)
	wg.Wait()
	t.Logf("sampled the admitted count %d times", reads)
	return highest
}

// queueOrder is the round's students with status, in queue order.
func (e *seatEnv) queueOrder(t testing.TB, roundID int, status string) []int {
	t.Helper()
	return seattest.IntColumn(t, e.pool, `SELECT student_id FROM queue_tickets
     WHERE round_id = $1 AND status = $2 ORDER BY created_at, id`, roundID, status)
}

// waitingPositions is every waiting student's place, read back through the API, sorted.
func (e *seatEnv) waitingPositions(t *testing.T, students []int) []int {
	t.Helper()
	// Parsed here, not in the goroutines: queueOf may stop the test, which only this one can do.
	answers := all(len(students), func(i int) seatAnswer { return e.readQueue(t, students[i]) })
	var positions []int
	for _, a := range answers {
		if ticket := queueOf(t, a).Ticket; ticket != nil && ticket.Status == "waiting" {
			positions = append(positions, *ticket.Position)
		}
	}
	slices.Sort(positions)
	return positions
}

func oneTo(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i + 1
	}
	return out
}

func wantAllOK(t *testing.T, answers []seatAnswer) {
	t.Helper()
	wantCounts(t, countCodes(t, answers), map[string]int{"ok": len(answers)})
}

func TestQueueUnderConcurrency(t *testing.T) {
	e := newSeatEnvWith(t, concurrencyPool, raceQueue)
	e.queueChecks = true
	openQueue := func(t *testing.T, maxActive, students int) (int, []int) {
		t.Helper()
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		seattest.SetMaxActive(t, e.pool, roundID, &maxActive)
		return roundID, seattest.CreateStudents(t, e.pool, students, seattest.StudentOptions{})
	}

	e.run(t, "admits exactly max_active of 500 students joining at once, the rest in order", func(t *testing.T) {
		roundID, students := openQueue(t, raceMaxActive, raceStudents)

		var answers []seatAnswer
		start := time.Now()
		highest := sampling(t, e.pg.AppURL(), roundID, func() {
			answers = all(len(students), func(i int) seatAnswer { return e.queueJoin(t, students[i]) })
		})
		t.Logf("%d joins in %v", len(students), time.Since(start))

		wantAllOK(t, answers)
		// Equal, not just at most: the first admissions commit long before the last join, so a
		// sampler that never read anything (and would pass any bound) fails here too.
		if highest != raceMaxActive {
			t.Errorf("highest admitted count seen %d, want %d", highest, raceMaxActive)
		}
		wantStatusCounts(t, e.statusCounts(t, roundID),
			map[string]int{"admitted": raceMaxActive, "waiting": raceStudents - raceMaxActive})
		wantInts(t, "positions", e.waitingPositions(t, students), oneTo(raceStudents-raceMaxActive))
		// Each join's own answer was its place at its moment: the admitted ones said so.
		admittedNow := 0
		for _, a := range answers {
			if queueOf(t, a).Ticket.Status == "admitted" {
				admittedNow++
			}
		}
		if admittedNow != raceMaxActive {
			t.Errorf("%d joins answered admitted, want %d", admittedNow, raceMaxActive)
		}
	})

	e.run(t, "admits everyone when fewer students than max_active join at once", func(t *testing.T) {
		roundID, students := openQueue(t, raceMaxActive, raceMaxActive-10)

		wantAllOK(t, all(len(students), func(i int) seatAnswer { return e.queueJoin(t, students[i]) }))

		wantStatusCounts(t, e.statusCounts(t, roundID), map[string]int{"admitted": raceMaxActive - 10})
	})

	e.run(t, "fills only the freed slots, in queue order, while dones and heartbeats race", func(t *testing.T) {
		roundID, students := openQueue(t, raceMaxActive, raceStudents)
		for _, id := range students {
			if a := e.queueJoin(t, id); a.status != http.StatusOK {
				t.Fatalf("join %d: %d %s", id, a.status, a.body)
			}
		}
		admitted := e.queueOrder(t, roundID, "admitted")
		waitingBefore := e.queueOrder(t, roundID, "waiting")
		leaving := admitted[:10]
		type request struct {
			url       string
			studentID int
		}
		var requests []request
		for _, id := range leaving {
			requests = append(requests, request{doneURL, id})
		}
		for _, id := range waitingBefore {
			requests = append(requests, request{heartbeatURL, id})
		}
		for _, id := range admitted[10:] {
			requests = append(requests, request{heartbeatURL, id})
		}

		var answers []seatAnswer
		highest := sampling(t, e.pg.AppURL(), roundID, func() {
			answers = all(len(requests), func(i int) seatAnswer {
				return e.queuePost(t, requests[i].url, requests[i].studentID)
			})
		})
		// A done that committed after the last heartbeat leaves its slot for the next one.
		e.heartbeat(t, waitingBefore[len(waitingBefore)-1])

		wantAllOK(t, answers)
		if highest > raceMaxActive {
			t.Errorf("highest admitted count seen %d, above %d", highest, raceMaxActive)
		}
		wantStatusCounts(t, e.statusCounts(t, roundID), map[string]int{
			"admitted": raceMaxActive, "done": 10, "waiting": raceStudents - raceMaxActive - 10,
		})
		wantInts(t, "admitted in order", e.queueOrder(t, roundID, "admitted"),
			append(slices.Clone(admitted[10:]), waitingBefore[:10]...))
		wantInts(t, "positions", e.waitingPositions(t, students), oneTo(raceStudents-raceMaxActive-10))
	})

	e.run(t, "gives a student who presses join many times at once one ticket", func(t *testing.T) {
		roundID, students := openQueue(t, 1, 2)
		e.queueJoin(t, students[0])

		answers := all(20, func(int) seatAnswer { return e.queueJoin(t, students[1]) })

		for _, a := range answers {
			if got := ticketOf(t, a); got != waitingAt(1) {
				t.Errorf("answer %s", got)
			}
		}
		wantStatusCounts(t, e.statusCounts(t, roundID), map[string]int{"admitted": 1, "waiting": 1})
	})

	// Go: rule 3 says a queue write takes exactly the round's queue lock and no other. So it waits
	// for a transaction holding that lock, and goes straight through one holding every other lock
	// of the round (the import lock and the round lock, as an admin's round edit holds them).

	holding := func(t *testing.T, lock func(ctx context.Context, tx pgx.Tx) error) (commit func()) {
		t.Helper()
		conn, err := e.pool.Acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		tx, err := conn.Begin(t.Context())
		if err != nil {
			conn.Release()
			t.Fatal(err)
		}
		if err := lock(t.Context(), tx); err != nil {
			_ = tx.Rollback(context.Background())
			conn.Release()
			t.Fatal(err)
		}
		var once sync.Once
		commit = func() {
			once.Do(func() {
				if err := tx.Commit(context.Background()); err != nil {
					t.Error(err)
				}
				conn.Release()
			})
		}
		t.Cleanup(commit)
		return commit
	}

	for _, url := range queueWriteURLs {
		e.run(t, url+" waits for the round's queue lock", func(t *testing.T) {
			roundID, students := openQueue(t, raceMaxActive, 1)
			if url != joinURL {
				e.queueJoin(t, students[0])
			}
			commit := holding(t, func(ctx context.Context, tx pgx.Tx) error { return roundlock.Queue(ctx, tx, roundID) })

			pending := make(chan seatAnswer, 1)
			go func() { pending <- e.queuePost(t, url, students[0]) }()
			seattest.WaitForAdvisoryLockWaiter(t, e.pool)
			commit()

			if a := <-pending; a.status != http.StatusOK {
				t.Errorf("after the lock: %d %s", a.status, a.body)
			}
		})

		e.run(t, url+" takes no lock but the queue's: it passes the import and round locks held", func(t *testing.T) {
			roundID, students := openQueue(t, raceMaxActive, 1)
			if url != joinURL {
				e.queueJoin(t, students[0])
			}
			commit := holding(t, func(ctx context.Context, tx pgx.Tx) error {
				if err := roundlock.Import(ctx, tx); err != nil {
					return err
				}
				_, err := roundlock.Round(ctx, tx, roundID)
				return err
			})
			defer commit()

			if a, ok := within(30*time.Second, func() seatAnswer { return e.queuePost(t, url, students[0]) }); !ok {
				t.Error("still waiting with the other locks held")
			} else if a.status != http.StatusOK {
				t.Errorf("with the other locks held: %d %s", a.status, a.body)
			}
		})
	}

	e.run(t, "a queue write of one round never waits for another round's queue lock", func(t *testing.T) {
		other := seattest.CreateOpenRound(t, e.pool, 2)
		_, students := openQueue(t, raceMaxActive, 1)
		commit := holding(t, func(ctx context.Context, tx pgx.Tx) error { return roundlock.Queue(ctx, tx, other) })
		defer commit()

		if a, ok := within(30*time.Second, func() seatAnswer { return e.queueJoin(t, students[0]) }); !ok {
			t.Error("still waiting for the other round's lock")
		} else if a.status != http.StatusOK {
			t.Errorf("%d %s", a.status, a.body)
		}
	})
}

// within runs request and waits at most d for its answer; ok is false if it did not come. A
// request still waiting goes on in the background until whatever holds it up ends.
func within(d time.Duration, request func() seatAnswer) (seatAnswer, bool) {
	answer := make(chan seatAnswer, 1)
	go func() { answer <- request() }()
	select {
	case a := <-answer:
		return a, true
	case <-time.After(d):
		return seatAnswer{}, false
	}
}
