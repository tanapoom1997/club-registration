package httpapi

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/queue"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/roundlock"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seat"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seattest"
)

// Ported case by case from apps/api/test/registration-concurrency.test.ts: many students pressing
// the button at once against a real Postgres (README "Testing"). Requests go through the whole
// handler (guard, validation, transaction), every one started on its own goroutine before any is
// waited for, so they contend for the pool, the round advisory lock and the club row exactly as
// concurrent HTTP requests would. All of it runs under -race.
//
// Where the Node file calls later steps of the rewrite, the same writes are made directly: a
// release of the queue turn is the done status (G4), an admin's round edit of max_active is
// import lock → round lock → UPDATE → promote (G5's updateRound takes these steps), and an admin's
// club edit is round lock → UPDATE capacity → promote (G5's updateClub).

// concurrencyQueue: tickets are admitted before each race and must outlast it: this file tests
// the round lock, not ticket expiry, so a race slowed down by -race must not idle them out.
var concurrencyQueue = config.Queue{IdleTimeout: time.Hour, AdmissionTTL: config.DefaultQueue.AdmissionTTL}

// concurrencyPool proves what the round lock and the DB decide, not how long a request may wait
// for a connection: 500 requests on 20 connections, serialized by the round lock, can pass the
// 5 s production wait under -race and fail with internal_error. Same pool size, a wait no machine
// reaches. The production wait is an O5 load-test question.
var concurrencyPool = config.Pool{
	MaxConns:                 config.DefaultPool.MaxConns,
	ConnectionTimeout:        2 * time.Minute,
	StatementTimeout:         config.DefaultPool.StatementTimeout,
	IdleInTransactionTimeout: config.DefaultPool.IdleInTransactionTimeout,
}

// all runs n requests at once, each on its own goroutine, and returns their answers in order.
func all[T any](n int, request func(i int) T) []T {
	results := make([]T, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { results[i] = request(i) })
	}
	wg.Wait()
	return results
}

func countCodes(t *testing.T, answers []seatAnswer) map[string]int {
	t.Helper()
	counts := map[string]int{}
	for _, a := range answers {
		counts[a.code(t)]++
	}
	return counts
}

func wantCounts(t *testing.T, got, want map[string]int) {
	t.Helper()
	if !maps.Equal(got, want) {
		t.Errorf("answers %v, want %v", got, want)
	}
}

// shuffled is ids in a random order (crypto/rand: the order only has to be unpredictable).
func shuffled(t *testing.T, ids []int) []int {
	t.Helper()
	out := slices.Clone(ids)
	for i := len(out) - 1; i > 0; i-- {
		j, err := rand.Int(rand.Reader, big.NewInt(int64(i+1)))
		if err != nil {
			t.Fatal(err)
		}
		out[i], out[j.Int64()] = out[j.Int64()], out[i]
	}
	return out
}

// studentsInTurn are students let into their queue turn before the race (a seat write needs one
// since Q2), so the race is the round lock's.
func (e *seatEnv) studentsInTurn(t *testing.T, roundID, count int) []int {
	t.Helper()
	ids := seattest.CreateStudents(t, e.pool, count, seattest.StudentOptions{})
	seattest.AdmitDirectly(t, e.pool, roundID, ids)
	return ids
}

// setMaxActiveAsAdmin is the admin round edit's write of max_active: the import lock, the round
// lock, the UPDATE, then the promote engine with the admin as actor.
func setMaxActiveAsAdmin(ctx context.Context, pool *db.Pool, roundID int, maxActive *int, adminID int) error {
	return db.WithTx(ctx, pool, func(tx pgx.Tx) error {
		if err := roundlock.Import(ctx, tx); err != nil {
			return err
		}
		held, err := roundlock.Round(ctx, tx, roundID)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE rounds SET max_active = $2 WHERE id = $1", roundID, maxActive); err != nil {
			return err
		}
		_, err = seat.Promote(ctx, tx, held, adminID)
		return err
	})
}

// setCapacityAsAdmin is the admin club edit's write of a capacity: the round lock of the club,
// the UPDATE, then the promote engine with the admin as actor.
func setCapacityAsAdmin(ctx context.Context, pool *db.Pool, clubID, capacity, adminID int) error {
	return db.WithTx(ctx, pool, func(tx pgx.Tx) error {
		held, ok, err := roundlock.RoundOfClub(ctx, tx, clubID)
		if err != nil || !ok {
			return errors.Join(err, errors.New("no such club"))
		}
		if _, err := tx.Exec(ctx, "UPDATE clubs SET capacity = $2 WHERE id = $1", clubID, capacity); err != nil {
			return err
		}
		_, err = seat.Promote(ctx, tx, held, adminID)
		return err
	})
}

func TestRegistrationUnderConcurrency(t *testing.T) {
	e := newSeatEnvWith(t, concurrencyPool, concurrencyQueue)
	e.queueChecks = true

	registrationOfStudent := func(t *testing.T, studentID int) []int {
		t.Helper()
		return seattest.HeldClubs(t, e.pool, studentID)
	}
	changeEventCount := func(t *testing.T, clubID int) int {
		t.Helper()
		return seattest.Count(t, e.pool, `SELECT count(*)::int FROM registration_events
       WHERE club_id = $1 AND event_type = 'change'`, clubID)
	}
	full := func(registered, capacity, rows int) seattest.Seats {
		return seattest.Seats{Registered: registered, Capacity: capacity, Rows: rows}
	}

	e.run(t, "seats exactly capacity out of 500 students racing for one club", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Capacity: seattest.Capacity(30)})
		students := e.studentsInTurn(t, roundID, 500)

		started := time.Now()
		responses := all(len(students), func(i int) seatAnswer {
			return e.send(t, http.MethodPost, registrationURL, students[i], clubBody(clubID, seattest.NewKey(t)))
		})
		elapsed := time.Since(started)

		wantCounts(t, countCodes(t, responses), map[string]int{"ok": 30, "club_full": 470})
		if s := seattest.StoredSeats(t, e.pool, clubID); s != full(30, 30, 30) {
			t.Errorf("seats %+v", s)
		}
		if n := seattest.Count(t, e.pool, `SELECT count(*)::int FROM registration_events
       WHERE club_id = $1 AND event_type = 'register'`, clubID); n != 30 {
			t.Errorf("%d register events", n)
		}
		// Logged so a number quoted anywhere comes from a real run (with -race), not an estimate.
		t.Logf("500 concurrent registrations for 30 seats: %d ms for all requests (%.1f ms per request "+
			"on average, pool of %d, race detector on)", elapsed.Milliseconds(),
			float64(elapsed.Milliseconds())/500, concurrencyPool.MaxConns)
	})

	e.run(t, "gives one student exactly one of several clubs requested at once", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		clubs := make([]int, 10)
		for i := range clubs {
			clubs[i] = seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		}
		studentID := e.studentsInTurn(t, roundID, 1)[0]

		responses := all(len(clubs), func(i int) seatAnswer {
			return e.send(t, http.MethodPost, registrationURL, studentID, clubBody(clubs[i], seattest.NewKey(t)))
		})

		wantCounts(t, countCodes(t, responses), map[string]int{"ok": 1, "already_registered": 9})
		winner := responses[slices.IndexFunc(responses, func(a seatAnswer) bool { return a.status == http.StatusOK })]
		wantInts(t, "held", registrationOfStudent(t, studentID), []int{registrationOf(t, winner).Club.ID})
		if n := len(seattest.EventsOf(t, e.pool, studentID)); n != 1 {
			t.Errorf("%d events", n)
		}
	})

	e.run(t, "carries out a request once when it is sent many times at once with one key", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		studentID := e.studentsInTurn(t, roundID, 1)[0]
		key := seattest.NewKey(t)

		responses := all(20, func(int) seatAnswer {
			return e.send(t, http.MethodPost, registrationURL, studentID, clubBody(clubID, key))
		})

		wantCounts(t, countCodes(t, responses), map[string]int{"ok": 20})
		for _, r := range responses {
			if r.body != responses[0].body {
				t.Errorf("bodies differ: %s and %s", r.body, responses[0].body)
			}
		}
		if n := len(seattest.EventsOf(t, e.pool, studentID)); n != 1 {
			t.Errorf("%d events", n)
		}
		wantSeats(t, seattest.StoredSeats(t, e.pool, clubID), 1, 1)
	})

	e.run(t, "answers 409 to the requests that reuse a key for another club, whichever wins", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		first := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		second := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		studentID := e.studentsInTurn(t, roundID, 1)[0]
		key := seattest.NewKey(t)
		clubOf := func(i int) int {
			if i%2 == 0 {
				return first
			}
			return second
		}

		responses := all(20, func(i int) seatAnswer {
			return e.send(t, http.MethodPost, registrationURL, studentID, clubBody(clubOf(i), key))
		})

		wantCounts(t, countCodes(t, responses), map[string]int{"ok": 10, "idempotency_key_reused": 10})
		winner := registrationOfStudent(t, studentID)[0]
		for i, r := range responses {
			want := "idempotency_key_reused"
			if clubOf(i) == winner {
				want = "ok"
			}
			if got := r.code(t); got != want {
				t.Errorf("request %d: %s, want %s", i, got, want)
			}
		}
		if n := len(seattest.EventsOf(t, e.pool, studentID)); n != 1 {
			t.Errorf("%d events", n)
		}
	})

	e.run(t, "cancels once when one cancel is sent many times at once", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		studentID := seattest.CreateStudent(t, e.pool, 1)
		seattest.SeatStudent(t, e.pool, studentID, clubID)
		key := seattest.NewKey(t)

		responses := all(20, func(int) seatAnswer {
			return e.send(t, http.MethodPost, cancelURL, studentID, keyBody(key))
		})

		wantCounts(t, countCodes(t, responses), map[string]int{"ok": 20})
		for _, r := range responses {
			if r.view(t).Registration != nil {
				t.Errorf("answer %s", r.body)
			}
		}
		if got := seattest.Types(seattest.EventsOf(t, e.pool, studentID)); !slices.Equal(got, []string{"register", "cancel"}) {
			t.Errorf("events %v", got)
		}
		wantSeats(t, seattest.StoredSeats(t, e.pool, clubID), 0, 0)
	})

	e.run(t, "keeps each student consistent when their cancel races their register elsewhere", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		from := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		to := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		students := e.studentsInTurn(t, roundID, 20)
		for _, studentID := range students {
			seattest.SeatStudent(t, e.pool, studentID, from)
		}

		type race struct{ cancelled, registered seatAnswer }
		races := all(len(students), func(i int) race {
			pair := all(2, func(j int) seatAnswer {
				if j == 0 {
					return e.send(t, http.MethodPost, cancelURL, students[i], keyBody(seattest.NewKey(t)))
				}
				return e.send(t, http.MethodPost, registrationURL, students[i], clubBody(to, seattest.NewKey(t)))
			})
			return race{pair[0], pair[1]}
		})

		moved := 0
		for i, r := range races {
			// The cancel always wins its seat back; the register only succeeds if it ran after it.
			if r.cancelled.status != http.StatusOK {
				t.Errorf("cancel %d %s", r.cancelled.status, r.cancelled.body)
			}
			outcome := r.registered.code(t)
			var want []int
			switch outcome {
			case "ok":
				want = []int{to}
				moved++
			case "already_registered":
			default:
				t.Errorf("register: %s", outcome)
			}
			wantInts(t, "held", registrationOfStudent(t, students[i]), want)
		}
		wantSeats(t, seattest.StoredSeats(t, e.pool, from), 0, 0)
		wantSeats(t, seattest.StoredSeats(t, e.pool, to), moved, moved)
	})

	e.run(t, "hands seats freed by cancels to students racing for them, never above capacity", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Capacity: seattest.Capacity(30)})
		holders := seattest.CreateStudents(t, e.pool, 30, seattest.StudentOptions{})
		for _, studentID := range holders {
			seattest.SeatStudent(t, e.pool, studentID, clubID)
		}
		leaving := holders[:10]
		newcomers := e.studentsInTurn(t, roundID, 60)

		answers := all(len(leaving)+len(newcomers), func(i int) seatAnswer {
			if i < len(leaving) {
				return e.send(t, http.MethodPost, cancelURL, leaving[i], keyBody(seattest.NewKey(t)))
			}
			return e.send(t, http.MethodPost, registrationURL, newcomers[i-len(leaving)],
				clubBody(clubID, seattest.NewKey(t)))
		})
		cancels, registers := answers[:len(leaving)], answers[len(leaving):]

		wantCounts(t, countCodes(t, cancels), map[string]int{"ok": 10})
		counts := countCodes(t, registers)
		seated := counts["ok"]
		if seated > 10 || counts["club_full"] != 60-seated || len(counts) > 2 {
			t.Errorf("registers %v", counts)
		}
		if s := seattest.StoredSeats(t, e.pool, clubID); s != full(20+seated, 30, 20+seated) {
			t.Errorf("seats %+v with %d seated", s, seated)
		}
	})

	// The queue gate (README Phase 3, Q2) under the same race: only a student in their turn may
	// take a seat, whoever reaches the round lock first.
	e.run(t, "queue gate: seats only students in their turn when they race students without one", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Capacity: seattest.Capacity(30)})
		inTurn := e.studentsInTurn(t, roundID, 100)
		outOfTurn := seattest.CreateStudents(t, e.pool, 100, seattest.StudentOptions{})
		racers := shuffled(t, append(slices.Clone(inTurn), outOfTurn...))

		responses := all(len(racers), func(i int) seatAnswer {
			return e.send(t, http.MethodPost, registrationURL, racers[i], clubBody(clubID, seattest.NewKey(t)))
		})

		inTurnCodes, outCodes := map[string]int{}, map[string]int{}
		for i, r := range responses {
			if slices.Contains(inTurn, racers[i]) {
				inTurnCodes[r.code(t)]++
			} else {
				outCodes[r.code(t)]++
			}
		}
		wantCounts(t, outCodes, map[string]int{"queue_required": 100})
		wantCounts(t, inTurnCodes, map[string]int{"ok": 30, "club_full": 70})
		if s := seattest.StoredSeats(t, e.pool, clubID); s != full(30, 30, 30) {
			t.Errorf("seats %+v", s)
		}
		for _, id := range seattest.IntColumn(t, e.pool, "SELECT student_id FROM registrations WHERE club_id = $1", clubID) {
			if !slices.Contains(inTurn, id) {
				t.Errorf("student %d out of turn holds a seat", id)
			}
		}
		if n := seattest.Count(t, e.pool, "SELECT count(*)::int FROM registration_events WHERE student_id = ANY($1)",
			outOfTurn); n != 0 {
			t.Errorf("%d events of students out of turn", n)
		}
	})

	e.run(t, "queue gate: keeps seats and tickets consistent when students give up the turn while registering", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Capacity: seattest.Capacity(100)})
		students := e.studentsInTurn(t, roundID, 40)

		codes := all(len(students), func(i int) string {
			pair := all(2, func(j int) seatAnswer {
				if j == 0 {
					// The queue's done (G4): the ticket ends, which is all a gate read can see.
					if _, err := e.pool.Exec(context.Background(), `UPDATE queue_tickets SET status = 'done'
             WHERE student_id = $1 AND status IN ('waiting', 'admitted')`, students[i]); err != nil {
						return seatAnswer{body: err.Error()}
					}
					return seatAnswer{status: http.StatusOK}
				}
				return e.send(t, http.MethodPost, registrationURL, students[i], clubBody(clubID, seattest.NewKey(t)))
			})
			if pair[0].status != http.StatusOK {
				return "release failed: " + pair[0].body
			}
			return pair[1].code(t)
		})

		// Either order is fine: a register that read the ticket before the release committed took
		// its seat, one after it was refused. Never anything else, and never a seat without an ok.
		seated := 0
		for i, code := range codes {
			var want []int
			switch code {
			case "ok":
				want = []int{clubID}
				seated++
			case "queue_required":
			default:
				t.Errorf("register: %s", code)
			}
			wantInts(t, "held", registrationOfStudent(t, students[i]), want)
		}
		wantSeats(t, seattest.StoredSeats(t, e.pool, clubID), seated, seated)
		if n := seattest.Count(t, e.pool, `SELECT count(*)::int FROM queue_tickets
       WHERE round_id = $1 AND status IN ('waiting', 'admitted')`, roundID); n != 0 {
			t.Errorf("%d live tickets", n)
		}
	})

	// Q4 (README Phase 3 decision 6): an admin turns the queue off (max_active NULL) and on again
	// while students register, change club and join a waitlist. Each request runs the student
	// route's real gate, wrapped to record the max_active its own transaction sees at that moment
	// (after the round lock, like the gate itself). The round edit writes max_active under the
	// same round lock, so whatever a request saw there is the setting it was decided by: no queue
	// = it went through to the seat rules, a queue = only a student in their turn did.
	e.run(t, "decides each seat request by the queue setting it ran under while an admin toggles it", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		target := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Capacity: seattest.Capacity(60)})
		held := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Capacity: seattest.Capacity(50)})
		fullClub := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Capacity: seattest.Capacity(1)})
		seattest.SeatStudent(t, e.pool, seattest.CreateStudent(t, e.pool, 1), fullClub)
		inTurn := e.studentsInTurn(t, roundID, 40)
		outOfTurn := seattest.CreateStudents(t, e.pool, 160, seattest.StudentOptions{})
		everyone := append(slices.Clone(inTurn), outOfTurn...)
		// A quarter change from a club they hold, a quarter join the full club's waitlist, the
		// rest register.
		kindOf := func(index int) string { return []string{"change", "join", "register", "register"}[index%4] }
		for index, studentID := range everyone {
			if kindOf(index) == "change" {
				seattest.SeatStudent(t, e.pool, studentID, held)
			}
		}
		adminID := seattest.CreateUser(t, e.pool, "admin")

		type result struct {
			studentID int
			kind      string
			seen      *int
			sawRound  bool
			code      string
		}
		runRequest := func(studentID, index int) result {
			ctx := context.Background()
			res := result{studentID: studentID, kind: kindOf(index), code: "ok"}
			realGate := queue.RequireAdmittedTicket(studentID, concurrencyQueue)
			gate := func(ctx context.Context, q db.Querier, gatedRoundID int) error {
				res.sawRound = true
				res.seen = nil
				if err := q.QueryRow(ctx, "SELECT max_active FROM rounds WHERE id = $1", gatedRoundID).
					Scan(&res.seen); err != nil {
					return err
				}
				return realGate(ctx, q, gatedRoundID)
			}
			err := db.WithTx(ctx, e.pool, func(tx pgx.Tx) error {
				in := seat.Request{StudentID: studentID, IdempotencyKey: seattest.NewKey(t)}
				var err error
				switch res.kind {
				case "register":
					in.ClubID = target
					_, err = seat.Register(ctx, tx, in, gate)
				case "change":
					in.ClubID = target
					_, err = seat.Change(ctx, tx, in, gate)
				default:
					in.ClubID = fullClub
					_, err = seat.JoinWaitlist(ctx, tx, in, gate)
				}
				return err
			})
			var appErr *apperr.Error
			switch {
			case errors.As(err, &appErr):
				res.code = string(appErr.Code)
			case err != nil:
				res.code = "error: " + err.Error()
			}
			return res
		}

		// The admin's own connection, as another request would have: on the students' pool the
		// edits would only get a connection once the race had drained it.
		adminPool, err := db.NewPool(t.Context(), e.pg.AppURL(), config.Pool{MaxConns: 1,
			ConnectionTimeout: time.Minute, StatementTimeout: time.Minute, IdleInTransactionTimeout: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		defer adminPool.Close()
		var racing atomic.Bool
		racing.Store(true)
		var settings []*int
		toggled := make(chan error, 1)
		go func() {
			// Alternates until every request has its answer, then leaves the queue on.
			for racing.Load() || (len(settings) > 0 && settings[len(settings)-1] == nil) {
				var maxActive *int
				if len(settings) > 0 && settings[len(settings)-1] == nil {
					maxActive = ptr(500)
				}
				if err := setMaxActiveAsAdmin(context.Background(), adminPool, roundID, maxActive, adminID); err != nil {
					toggled <- err
					return
				}
				settings = append(settings, maxActive)
			}
			toggled <- nil
		}()
		order := shuffled(t, func() []int {
			indexes := make([]int, len(everyone))
			for i := range indexes {
				indexes[i] = i
			}
			return indexes
		}())
		results := all(len(order), func(i int) result { return runRequest(everyone[order[i]], order[i]) })
		racing.Store(false)
		if err := <-toggled; err != nil {
			t.Fatal(err)
		}

		// Both settings were in force during the race, or the test proved nothing.
		seenOff, seenOn := false, false
		admitted := map[int]bool{}
		for _, id := range inTurn {
			admitted[id] = true
		}
		for _, r := range results {
			if !r.sawRound {
				t.Errorf("student %d (%s) never reached the gate: %s", r.studentID, r.kind, r.code)
				continue
			}
			if r.seen == nil {
				seenOff = true
			} else {
				seenOn = true
			}
			passes := []string{"ok", "club_full"}
			if r.kind == "join" {
				passes = []string{"ok"}
			}
			if r.seen == nil || admitted[r.studentID] {
				if !slices.Contains(passes, r.code) {
					t.Errorf("student %d (%s, max_active %v): %s", r.studentID, r.kind, derefAny(r.seen), r.code)
				}
			} else if r.code != "queue_required" {
				t.Errorf("student %d (%s) out of turn under a queue: %s", r.studentID, r.kind, r.code)
			}
		}
		if !seenOff || !seenOn {
			t.Errorf("settings seen: off %v, on %v (%d toggles)", seenOff, seenOn, len(settings))
		}
		// Every ok, and nothing else, left its seat or entry behind.
		okFor := func(kind string) []int {
			var ids []int
			for _, r := range results {
				if r.kind == kind && r.code == "ok" {
					ids = append(ids, r.studentID)
				}
			}
			return ids
		}
		seatedInTarget := len(okFor("register")) + len(okFor("change"))
		wantSeats(t, seattest.StoredSeats(t, e.pool, target), seatedInTarget, seatedInTarget)
		for _, r := range results {
			seatOf := registrationOfStudent(t, r.studentID)
			switch {
			case r.kind == "register" && r.code == "ok":
				wantInts(t, fmt.Sprintf("register of %d", r.studentID), seatOf, []int{target})
			case r.kind == "register":
				wantInts(t, fmt.Sprintf("register of %d", r.studentID), seatOf, nil)
			case r.kind == "change" && r.code == "ok":
				wantInts(t, fmt.Sprintf("change of %d", r.studentID), seatOf, []int{target})
			case r.kind == "change":
				wantInts(t, fmt.Sprintf("change of %d", r.studentID), seatOf, []int{held})
			}
		}
		waiting := seattest.IntColumn(t, e.pool, "SELECT student_id FROM waitlist_entries WHERE club_id = $1", fullClub)
		joined := okFor("join")
		slices.Sort(waiting)
		slices.Sort(joined)
		wantInts(t, "waitlist", waiting, joined)
	})

	// changing club
	e.run(t, "changing: moves exactly as many students as there are free seats; the rest stay put", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		from := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{Capacity: seattest.Capacity(40)})
		to := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{Capacity: seattest.Capacity(10)})
		for _, studentID := range seattest.CreateStudents(t, e.pool, 5, seattest.StudentOptions{}) {
			seattest.SeatStudent(t, e.pool, studentID, to)
		}
		movers := e.studentsInTurn(t, roundID, 40)
		for _, studentID := range movers {
			seattest.SeatStudent(t, e.pool, studentID, from)
		}

		responses := all(len(movers), func(i int) seatAnswer {
			return e.send(t, http.MethodPut, registrationURL, movers[i], clubBody(to, seattest.NewKey(t)))
		})

		wantCounts(t, countCodes(t, responses), map[string]int{"ok": 5, "club_full": 35})
		for i, studentID := range movers {
			want := from
			if responses[i].status == http.StatusOK {
				want = to
			}
			wantInts(t, "held", registrationOfStudent(t, studentID), []int{want})
		}
		if s := seattest.StoredSeats(t, e.pool, to); s != full(10, 10, 10) {
			t.Errorf("to seats %+v", s)
		}
		wantSeats(t, seattest.StoredSeats(t, e.pool, from), 35, 35)
		if n := changeEventCount(t, to); n != 5 {
			t.Errorf("%d change events", n)
		}
	})

	e.run(t, "changing: never overfills a club when changes race registrations and cancellations for it", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		from := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{Capacity: seattest.Capacity(30)})
		to := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{Capacity: seattest.Capacity(10)})
		holders := seattest.CreateStudents(t, e.pool, 8, seattest.StudentOptions{})
		for _, studentID := range holders {
			seattest.SeatStudent(t, e.pool, studentID, to)
		}
		leaving := holders[:4]
		movers := e.studentsInTurn(t, roundID, 20)
		for _, studentID := range movers {
			seattest.SeatStudent(t, e.pool, studentID, from)
		}
		newcomers := e.studentsInTurn(t, roundID, 20)

		answers := all(len(leaving)+len(movers)+len(newcomers), func(i int) seatAnswer {
			switch {
			case i < len(leaving):
				return e.send(t, http.MethodPost, cancelURL, leaving[i], keyBody(seattest.NewKey(t)))
			case i < len(leaving)+len(movers):
				return e.send(t, http.MethodPut, registrationURL, movers[i-len(leaving)], clubBody(to, seattest.NewKey(t)))
			default:
				return e.send(t, http.MethodPost, registrationURL, newcomers[i-len(leaving)-len(movers)],
					clubBody(to, seattest.NewKey(t)))
			}
		})
		cancels := answers[:len(leaving)]
		changes := answers[len(leaving) : len(leaving)+len(movers)]
		registers := answers[len(leaving)+len(movers):]

		wantCounts(t, countCodes(t, cancels), map[string]int{"ok": 4})
		moved, seated := countCodes(t, changes)["ok"], countCodes(t, registers)["ok"]
		// 2 seats free at the start, 4 more freed by the cancels: at most 6 can be handed out.
		if moved+seated > 6 || moved+seated < 2 {
			t.Errorf("moved %d, seated %d", moved, seated)
		}
		for _, a := range append(slices.Clone(changes), registers...) {
			if c := a.code(t); c != "ok" && c != "club_full" {
				t.Errorf("answer %s", c)
			}
		}
		if s := seattest.StoredSeats(t, e.pool, to); s != full(4+moved+seated, 10, 4+moved+seated) {
			t.Errorf("to seats %+v", s)
		}
		wantSeats(t, seattest.StoredSeats(t, e.pool, from), 20-moved, 20-moved)
	})

	// The new seat is taken before the old one is given back, so neither seat is ever free when
	// the other student asks: a swap between two full clubs is refused both ways, whichever
	// request runs first (README Phase 2).
	e.run(t, "changing: refuses both students who try to swap between two full clubs", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		first := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{Capacity: seattest.Capacity(1)})
		second := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{Capacity: seattest.Capacity(1)})
		pair := e.studentsInTurn(t, roundID, 2)
		inFirst, inSecond := pair[0], pair[1]
		seattest.SeatStudent(t, e.pool, inFirst, first)
		seattest.SeatStudent(t, e.pool, inSecond, second)

		responses := all(2, func(i int) seatAnswer {
			if i == 0 {
				return e.send(t, http.MethodPut, registrationURL, inFirst, clubBody(second, seattest.NewKey(t)))
			}
			return e.send(t, http.MethodPut, registrationURL, inSecond, clubBody(first, seattest.NewKey(t)))
		})

		if a, b := responses[0].code(t), responses[1].code(t); a != "club_full" || b != "club_full" {
			t.Errorf("answers %s, %s", a, b)
		}
		wantInts(t, "first held", registrationOfStudent(t, inFirst), []int{first})
		wantInts(t, "second held", registrationOfStudent(t, inSecond), []int{second})
	})

	e.run(t, "changing: carries out a change once when it is sent many times at once with one key", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		from := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		to := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		studentID := e.studentsInTurn(t, roundID, 1)[0]
		seattest.SeatStudent(t, e.pool, studentID, from)
		key := seattest.NewKey(t)

		responses := all(20, func(int) seatAnswer {
			return e.send(t, http.MethodPut, registrationURL, studentID, clubBody(to, key))
		})

		wantCounts(t, countCodes(t, responses), map[string]int{"ok": 20})
		for _, r := range responses {
			if r.body != responses[0].body {
				t.Errorf("bodies differ: %s and %s", r.body, responses[0].body)
			}
		}
		if got := seattest.Types(seattest.EventsOf(t, e.pool, studentID)); !slices.Equal(got, []string{"register", "change"}) {
			t.Errorf("events %v", got)
		}
		wantSeats(t, seattest.StoredSeats(t, e.pool, from), 0, 0)
		wantSeats(t, seattest.StoredSeats(t, e.pool, to), 1, 1)
	})

	e.run(t, "changing: keeps one seat when a student asks for several clubs at once", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		from := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		targets := make([]int, 10)
		for i := range targets {
			targets[i] = seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		}
		studentID := e.studentsInTurn(t, roundID, 1)[0]
		seattest.SeatStudent(t, e.pool, studentID, from)

		responses := all(len(targets), func(i int) seatAnswer {
			return e.send(t, http.MethodPut, registrationURL, studentID, clubBody(targets[i], seattest.NewKey(t)))
		})

		// Each runs alone under the round lock and moves the seat on from wherever it is.
		wantCounts(t, countCodes(t, responses), map[string]int{"ok": 10})
		held := registrationOfStudent(t, studentID)
		if len(held) != 1 || !slices.Contains(targets, held[0]) {
			t.Fatalf("held %v", held)
		}
		if n := changeEventCount(t, held[0]); n != 1 {
			t.Errorf("%d change events into the club held", n)
		}
	})

	// The waitlist under load (README Phase 2 "Test ที่ต้องมี"). The invariant check after each
	// case includes "no free seat with a queue in an open round" and "the waitlist events replay
	// to the entries".
	registerOrWait := func(t *testing.T, studentID, clubID int) string {
		registered := e.send(t, http.MethodPost, registrationURL, studentID, clubBody(clubID, seattest.NewKey(t)))
		if c := registered.code(t); c != "club_full" {
			return c
		}
		joined := e.send(t, http.MethodPost, waitlistURL, studentID, clubBody(clubID, seattest.NewKey(t)))
		if c := joined.code(t); c != "ok" {
			return c
		}
		return "waitlisted"
	}
	countStrings := func(values []string) map[string]int {
		counts := map[string]int{}
		for _, v := range values {
			counts[v]++
		}
		return counts
	}
	promotedInto := func(t *testing.T, clubID int) []int {
		return seattest.IntColumn(t, e.pool, `SELECT student_id FROM registration_events
       WHERE event_type = 'waitlist_promote' AND club_id = $1 ORDER BY id`, clubID)
	}

	// README Phase 2 required test 1.
	e.run(t, "waitlist: seats exactly capacity out of 500 students and queues every other one", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Capacity: seattest.Capacity(30)})
		students := e.studentsInTurn(t, roundID, 500)

		started := time.Now()
		outcomes := all(len(students), func(i int) string { return registerOrWait(t, students[i], clubID) })
		elapsed := time.Since(started)

		wantCounts(t, countStrings(outcomes), map[string]int{"ok": 30, "waitlisted": 470})
		if s := seattest.StoredSeats(t, e.pool, clubID); s != full(30, 30, 30) {
			t.Errorf("seats %+v", s)
		}
		queueIDs := seattest.QueueOf(t, e.pool, clubID)
		var waitlisted []int
		for i, outcome := range outcomes {
			if outcome == "waitlisted" {
				waitlisted = append(waitlisted, students[i])
			}
		}
		slices.Sort(queueIDs)
		slices.Sort(waitlisted)
		if len(queueIDs) != 470 || len(slices.Compact(slices.Clone(queueIDs))) != 470 {
			t.Errorf("%d in the queue", len(queueIDs))
		}
		wantInts(t, "queue", queueIDs, waitlisted)
		t.Logf("500 students registering or joining the waitlist of 30 seats (970 requests): %d ms for all, "+
			"pool of %d, race detector on", elapsed.Milliseconds(), concurrencyPool.MaxConns)
	})

	// README Phase 2 required test 2.
	e.run(t, "waitlist: promotes exactly the first 10 of 50 waiters when 10 holders cancel at once", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Capacity: seattest.Capacity(30)})
		holders := seattest.CreateStudents(t, e.pool, 30, seattest.StudentOptions{})
		for _, studentID := range holders {
			seattest.SeatStudent(t, e.pool, studentID, clubID)
		}
		waiters := e.studentsInTurn(t, roundID, 50)
		for _, studentID := range waiters {
			if c := e.send(t, http.MethodPost, waitlistURL, studentID, clubBody(clubID, seattest.NewKey(t))).code(t); c != "ok" {
				t.Fatalf("join: %s", c)
			}
		}

		cancels := all(10, func(i int) seatAnswer {
			return e.send(t, http.MethodPost, cancelURL, holders[i], keyBody(seattest.NewKey(t)))
		})

		wantCounts(t, countCodes(t, cancels), map[string]int{"ok": 10})
		wantInts(t, "promoted", promotedInto(t, clubID), waiters[:10])
		wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), waiters[10:])
		positions := all(40, func(i int) int {
			w := e.send(t, http.MethodGet, roundURL, waiters[10+i], nil).view(t).Waitlist
			if w == nil {
				return 0
			}
			return w.Position
		})
		for i, p := range positions {
			if p != i+1 {
				t.Errorf("waiter %d at position %d", i, p)
			}
		}
		if s := seattest.StoredSeats(t, e.pool, clubID); s != full(30, 30, 30) {
			t.Errorf("seats %+v", s)
		}
	})

	e.run(t, "waitlist: carries out a join once when it is sent many times at once with one key", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{Capacity: seattest.Capacity(1)})
		seattest.SeatStudent(t, e.pool, seattest.CreateStudent(t, e.pool, 1), clubID)
		studentID := e.studentsInTurn(t, roundID, 1)[0]
		key := seattest.NewKey(t)

		responses := all(20, func(int) seatAnswer {
			return e.send(t, http.MethodPost, waitlistURL, studentID, clubBody(clubID, key))
		})

		wantCounts(t, countCodes(t, responses), map[string]int{"ok": 20})
		for _, r := range responses {
			if r.body != responses[0].body {
				t.Errorf("bodies differ: %s and %s", r.body, responses[0].body)
			}
		}
		if got := seattest.Types(seattest.EventsOf(t, e.pool, studentID)); !slices.Equal(got, []string{"waitlist_join"}) {
			t.Errorf("events %v", got)
		}
	})

	e.run(t, "waitlist: leaves once when one leave is sent many times at once", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{Capacity: seattest.Capacity(1)})
		seattest.SeatStudent(t, e.pool, seattest.CreateStudent(t, e.pool, 1), clubID)
		studentID := e.studentsInTurn(t, roundID, 1)[0]
		e.send(t, http.MethodPost, waitlistURL, studentID, clubBody(clubID, seattest.NewKey(t)))
		key := seattest.NewKey(t)

		responses := all(20, func(int) seatAnswer {
			return e.send(t, http.MethodPost, leaveURL, studentID, keyBody(key))
		})

		wantCounts(t, countCodes(t, responses), map[string]int{"ok": 20})
		if got := seattest.Types(seattest.EventsOf(t, e.pool, studentID)); !slices.Equal(got, []string{"waitlist_join", "waitlist_leave"}) {
			t.Errorf("events %v", got)
		}
		wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), nil)
	})

	e.run(t, "waitlist: hands every seat freed while joins and registers race cancels to someone", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{Capacity: seattest.Capacity(10)})
		holders := seattest.CreateStudents(t, e.pool, 10, seattest.StudentOptions{})
		for _, studentID := range holders {
			seattest.SeatStudent(t, e.pool, studentID, clubID)
		}
		newcomers := e.studentsInTurn(t, roundID, 40)

		outcomes := all(5+len(newcomers), func(i int) string {
			if i < 5 {
				return e.send(t, http.MethodPost, cancelURL, holders[i], keyBody(seattest.NewKey(t))).code(t)
			}
			return registerOrWait(t, newcomers[i-5], clubID)
		})

		wantCounts(t, countStrings(outcomes[:5]), map[string]int{"ok": 5})
		// waitlist_not_needed: register found the club full, then a cancel freed a seat nobody
		// was queued for before the join ran.
		for _, outcome := range outcomes[5:] {
			if !slices.Contains([]string{"ok", "waitlisted", "waitlist_not_needed"}, outcome) {
				t.Errorf("outcome %s", outcome)
			}
		}
		queueIDs := seattest.QueueOf(t, e.pool, clubID)
		registered := seattest.StoredSeats(t, e.pool, clubID).Registered
		// Five seats were freed, 35 newcomers got no seat directly: unless every freed seat went
		// to a register, the queue's head took it, and anyone still queued waits for a full club.
		if len(queueIDs) != 0 && registered != 10 {
			t.Errorf("%d queued beside %d registered", len(queueIDs), registered)
		}
		if registered < 5 {
			t.Errorf("%d registered", registered)
		}
	})

	// README waitlist rule 9: a club with capacity 0 takes no one, waitlist included, and the
	// admin's edit that opens it takes the same round lock as the joins racing it.
	e.run(t, "waitlist: queues nobody for a club while it takes no one, as an admin opens it mid-race", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{Capacity: seattest.Capacity(0)})
		students := e.studentsInTurn(t, roundID, 40)
		adminID := seattest.CreateUser(t, e.pool, "admin")
		const capacity = 5

		// Open the club once a few students have their answer, so both states are seen.
		var answered atomic.Int32
		started := make(chan struct{})
		outcomes := make(chan []string, 1)
		go func() {
			outcomes <- all(len(students), func(i int) string {
				outcome := registerOrWait(t, students[i], clubID)
				if answered.Add(1) == 5 {
					close(started)
				}
				return outcome
			})
		}()
		<-started
		if err := setCapacityAsAdmin(t.Context(), e.pool, clubID, capacity, adminID); err != nil {
			t.Fatal(err)
		}
		results := <-outcomes

		for _, outcome := range results {
			if !slices.Contains([]string{"ok", "waitlisted", "club_not_accepting", "waitlist_not_needed"}, outcome) {
				t.Errorf("outcome %s", outcome)
			}
		}
		if !slices.Contains(results, "club_not_accepting") {
			t.Error("no student saw the club closed")
		}
		okCount := countStrings(results)["ok"]
		if s := seattest.StoredSeats(t, e.pool, clubID); s != full(okCount, capacity, okCount) {
			t.Errorf("seats %+v", s)
		}
		// A student is queued only behind a full club, and only after it was opened.
		queueIDs := seattest.QueueOf(t, e.pool, clubID)
		var waitlisted []int
		for i, outcome := range results {
			if outcome == "waitlisted" {
				waitlisted = append(waitlisted, students[i])
			}
		}
		slices.Sort(waitlisted)
		sortedQueue := slices.Sorted(slices.Values(queueIDs))
		wantInts(t, "queue", sortedQueue, waitlisted)
		if len(queueIDs) != 0 && okCount != capacity {
			t.Errorf("%d queued beside %d seated", len(queueIDs), okCount)
		}
		if n := seattest.Count(t, e.pool, `SELECT count(*)::int FROM registration_events
       WHERE event_type = 'waitlist_join' AND club_id = $1`, clubID); n != len(queueIDs) {
			t.Errorf("%d joins for %d queued", n, len(queueIDs))
		}
	})
}
