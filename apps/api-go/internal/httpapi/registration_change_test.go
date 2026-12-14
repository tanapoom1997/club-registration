package httpapi

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/auth"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/jstime"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seat"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seattest"
)

// Ported case by case from apps/api/test/registration-change.test.ts: PUT
// /api/student/registration moves a seat to another club in one transaction (README Phase 2).
// Every value is made up.

const (
	fromClubName = "ชุมนุมสมมติ ต้นทาง"
	toClubName   = "ชุมนุมสมมติ ปลายทาง"
)

// changeSetup is an open round of grade 1 with two clubs, and a grade-1 student seated in the
// first.
func (e *seatEnv) changeSetup(t *testing.T, fromCapacity, toCapacity int) (roundID, fromClub, toClub, studentID int) {
	t.Helper()
	roundID = seattest.CreateOpenRound(t, e.pool, 1)
	fromClub = seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
		seattest.ClubOptions{Name: fromClubName, Capacity: seattest.Capacity(fromCapacity)})
	toClub = seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
		seattest.ClubOptions{Name: toClubName, Capacity: seattest.Capacity(toCapacity)})
	studentID = seattest.CreateStudent(t, e.pool, 1)
	seattest.SeatStudent(t, e.pool, studentID, fromClub)
	return roundID, fromClub, toClub, studentID
}

func changeEventsOf(t testing.TB, q db.Querier, studentID int) []seattest.Event {
	t.Helper()
	var changes []seattest.Event
	for _, e := range seattest.EventsOf(t, q, studentID) {
		if e.EventType == "change" {
			changes = append(changes, e)
		}
	}
	return changes
}

func registeredAtOf(t testing.TB, q db.Querier, studentID int) (id int, at time.Time) {
	t.Helper()
	if err := q.QueryRow(t.Context(), "SELECT id, created_at FROM registrations WHERE student_id = $1",
		studentID).Scan(&id, &at); err != nil {
		t.Fatal(err)
	}
	return id, at
}

func clubCodeOf(t testing.TB, q db.Querier, clubID int) string {
	t.Helper()
	return stringColumn(t, q, "SELECT club_code FROM clubs WHERE id = $1", clubID)[0]
}

func TestStudentChangeOfClub(t *testing.T) {
	e := newSeatEnv(t)

	e.run(t, "moves the seat, logs one change event and answers with the new registration", func(t *testing.T) {
		roundID, fromClub, toClub, studentID := e.changeSetup(t, 30, 30)
		key := seattest.NewKey(t)

		response := e.change(t, studentID, toClub, key)

		_, at := registeredAtOf(t, e.pool, studentID)
		want := `{"registration":{"club":{"id":` + strconv.Itoa(toClub) + `,"clubCode":"` +
			clubCodeOf(t, e.pool, toClub) + `","name":"` + toClubName + `"},"registeredAt":"` +
			jstime.Of(at).String() + `","promotedFromWaitlist":false},"adminChange":null}`
		if response.status != http.StatusOK || response.body != want {
			t.Errorf("got %d %s\nwant %s", response.status, response.body, want)
		}
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), []int{toClub})
		wantSeats(t, seattest.StoredSeats(t, e.pool, fromClub), 0, 0)
		wantSeats(t, seattest.StoredSeats(t, e.pool, toClub), 1, 1)
		changes := changeEventsOf(t, e.pool, studentID)
		if len(changes) != 1 || changes[0].RoundID != roundID || *changes[0].ClubID != toClub ||
			*changes[0].FromClubID != fromClub || changes[0].ActorID != studentID || *changes[0].Key != key {
			t.Errorf("change events %+v", changes)
		}
	})

	e.run(t, "keeps the same registration row and dates it to when the new club was obtained", func(t *testing.T) {
		_, _, toClub, studentID := e.changeSetup(t, 30, 30)
		beforeID, beforeAt := registeredAtOf(t, e.pool, studentID)

		e.change(t, studentID, toClub)

		afterID, afterAt := registeredAtOf(t, e.pool, studentID)
		if afterID != beforeID || !afterAt.After(beforeAt) {
			t.Errorf("row %d at %v, before %d at %v", afterID, afterAt, beforeID, beforeAt)
		}
	})

	e.run(t, "answers 409 club_full and leaves the student in the old club", func(t *testing.T) {
		_, fromClub, toClub, studentID := e.changeSetup(t, 30, 1)
		seattest.SeatStudent(t, e.pool, seattest.CreateStudent(t, e.pool, 1), toClub)

		wantCode(t, e.change(t, studentID, toClub), http.StatusConflict, "club_full")
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), []int{fromClub})
		wantSeats(t, seattest.StoredSeats(t, e.pool, fromClub), 1, 1)
		if s := seattest.StoredSeats(t, e.pool, toClub); s.Registered != 1 || s.Capacity != 1 {
			t.Errorf("to seats %+v", s)
		}
		if n := len(changeEventsOf(t, e.pool, studentID)); n != 0 {
			t.Errorf("%d change events", n)
		}
	})

	e.run(t, "answers 409 club_full for a club with no seats at all", func(t *testing.T) {
		_, _, toClub, studentID := e.changeSetup(t, 30, 0)

		if got := e.change(t, studentID, toClub).code(t); got != "club_full" {
			t.Errorf("got %s", got)
		}
	})

	e.run(t, "answers 409 club_full for a club with free seats and a waitlist, so no one jumps it", func(t *testing.T) {
		roundID, fromClub, toClub, studentID := e.changeSetup(t, 30, 30)
		waiting := seattest.CreateStudent(t, e.pool, 1)
		seattest.AddWaitingDirectly(t, e.pool, roundID, toClub, waiting)

		if got := e.change(t, studentID, toClub).code(t); got != "club_full" {
			t.Errorf("got %s", got)
		}
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), []int{fromClub})
		if s := seattest.StoredSeats(t, e.pool, toClub); s.Registered != 0 {
			t.Errorf("to seats %+v", s)
		}
		if got := e.leave(t, waiting).status; got != http.StatusOK {
			t.Errorf("leave %d", got)
		}
	})

	e.run(t, "gives the old seat back to whoever asks next", func(t *testing.T) {
		_, fromClub, toClub, studentID := e.changeSetup(t, 1, 30)
		next := seattest.CreateStudent(t, e.pool, 1)
		if got := e.register(t, next, fromClub).code(t); got != "club_full" {
			t.Fatalf("before: %s", got)
		}

		e.change(t, studentID, toClub)

		if got := e.register(t, next, fromClub).status; got != http.StatusOK {
			t.Errorf("after: %d", got)
		}
		if s := seattest.StoredSeats(t, e.pool, fromClub); s.Registered != 1 || s.Capacity != 1 {
			t.Errorf("from seats %+v", s)
		}
	})

	e.run(t, "answers 409 not_registered to a student without a club", func(t *testing.T) {
		_, _, toClub, _ := e.changeSetup(t, 30, 30)
		studentID := seattest.CreateStudent(t, e.pool, 1)

		wantCode(t, e.change(t, studentID, toClub), http.StatusConflict, "not_registered")
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), nil)
		wantSeats(t, seattest.StoredSeats(t, e.pool, toClub), 0, 0)
		if n := len(seattest.EventsOf(t, e.pool, studentID)); n != 0 {
			t.Errorf("%d events", n)
		}
	})

	e.run(t, "reports not_registered before club_full", func(t *testing.T) {
		_, _, toClub, _ := e.changeSetup(t, 30, 0)

		if got := e.change(t, seattest.CreateStudent(t, e.pool, 1), toClub).code(t); got != "not_registered" {
			t.Errorf("got %s", got)
		}
	})

	e.run(t, "answers a change to the club already held with 200 and writes nothing", func(t *testing.T) {
		_, fromClub, _, studentID := e.changeSetup(t, 30, 30)
		_, registeredAt := registeredAtOf(t, e.pool, studentID)

		response := e.change(t, studentID, fromClub)

		reg := registrationOf(t, response)
		if response.status != http.StatusOK || reg.Club.ID != fromClub || reg.Club.Name != fromClubName ||
			reg.RegisteredAt != jstime.Of(registeredAt).String() {
			t.Errorf("got %d %s", response.status, response.body)
		}
		if n := len(seattest.EventsOf(t, e.pool, studentID)); n != 1 {
			t.Errorf("%d events", n)
		}
		if s := seattest.StoredSeats(t, e.pool, fromClub); s.Registered != 1 {
			t.Errorf("from seats %+v", s)
		}
	})

	e.run(t, "answers the club already held with 200 even after the round closed", func(t *testing.T) {
		roundID, fromClub, _, studentID := e.changeSetup(t, 30, 30)
		seattest.MoveWindow(t, e.pool, roundID, -7_200, -60)

		response := e.change(t, studentID, fromClub)

		if response.status != http.StatusOK || registrationOf(t, response).Club.ID != fromClub {
			t.Errorf("got %d %s", response.status, response.body)
		}
	})

	e.run(t, "answers 409 round_not_open after the round closed and keeps the old seat", func(t *testing.T) {
		roundID, fromClub, toClub, studentID := e.changeSetup(t, 30, 30)
		seattest.MoveWindow(t, e.pool, roundID, -7_200, -60)

		wantCode(t, e.change(t, studentID, toClub), http.StatusConflict, "round_not_open")
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), []int{fromClub})
		wantSeats(t, seattest.StoredSeats(t, e.pool, toClub), 0, 0)
	})

	e.run(t, "answers 409 round_not_open before the round opens, ahead of not_registered", func(t *testing.T) {
		roundID := seattest.CreateUpcomingRound(t, e.pool, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})

		wantCode(t, e.change(t, seattest.CreateStudent(t, e.pool, 1), clubID), http.StatusConflict,
			"round_not_open")
	})

	e.run(t, "answers 409 round_not_open to a closed round ahead of club_full", func(t *testing.T) {
		roundID, _, toClub, studentID := e.changeSetup(t, 30, 0)
		seattest.MoveWindow(t, e.pool, roundID, -7_200, -60)

		if got := e.change(t, studentID, toClub).code(t); got != "round_not_open" {
			t.Errorf("got %s", got)
		}
	})

	e.run(t, "answers 404 for a club of another grade, as if it did not exist", func(t *testing.T) {
		_, fromClub, _, studentID := e.changeSetup(t, 30, 30)
		otherGrade := seattest.CreateOpenRound(t, e.pool, 2)
		clubID := seattest.CreateClub(t, e.pool, otherGrade, seattest.UniqueCode(t), seattest.ClubOptions{})

		response := e.change(t, studentID, clubID)

		if response.status != http.StatusNotFound || response.body != `{"code":"not_found","message":"Club not found"}` {
			t.Errorf("got %d %s", response.status, response.body)
		}
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), []int{fromClub})
		wantSeats(t, seattest.StoredSeats(t, e.pool, clubID), 0, 0)
	})

	e.run(t, "answers 404 for an unknown club", func(t *testing.T) {
		_, _, _, studentID := e.changeSetup(t, 30, 30)

		response := e.change(t, studentID, unknownID)

		if response.status != http.StatusNotFound || response.body != `{"code":"not_found","message":"Club not found"}` {
			t.Errorf("got %d %s", response.status, response.body)
		}
	})

	e.run(t, "answers 404 for a club of an own-grade round other than the one shown", func(t *testing.T) {
		oldRound := seattest.CreateClosedRound(t, e.pool, 1, 7_200)
		oldClub := seattest.CreateClub(t, e.pool, oldRound, seattest.UniqueCode(t), seattest.ClubOptions{})
		_, fromClub, _, studentID := e.changeSetup(t, 30, 30)

		if got := e.change(t, studentID, oldClub).status; got != http.StatusNotFound {
			t.Errorf("got %d", got)
		}
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), []int{fromClub})
		wantSeats(t, seattest.StoredSeats(t, e.pool, oldClub), 0, 0)
	})

	e.run(t, "waits for a round lock held by another writer", func(t *testing.T) {
		roundID, fromClub, toClub, studentID := e.changeSetup(t, 30, 30)
		seattest.TakeTurn(t, e.pool, studentID, e.queue)
		holder, err := e.pool.Acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer holder.Release()
		tx, err := holder.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		mustExec(t, tx, "SELECT pg_advisory_xact_lock($1::bigint)", roundID)

		pending := make(chan seatAnswer, 1)
		go func() {
			pending <- e.send(t, http.MethodPut, registrationURL, studentID, clubBody(toClub, seattest.NewKey(t)))
		}()
		seattest.WaitForAdvisoryLockWaiter(t, e.pool)
		wantInts(t, "held while waiting", seattest.HeldClubs(t, e.pool, studentID), []int{fromClub})
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}

		if got := (<-pending).status; got != http.StatusOK {
			t.Errorf("change after the lock: %d", got)
		}
	})

	// idempotency
	e.run(t, "replays a change sent again with its key: 200, same body, no second event", func(t *testing.T) {
		_, _, toClub, studentID := e.changeSetup(t, 30, 30)
		key := seattest.NewKey(t)
		first := e.change(t, studentID, toClub, key)

		replay := e.change(t, studentID, toClub, key)

		if replay.status != http.StatusOK || replay.body != first.body {
			t.Errorf("replay %d %s, first %s", replay.status, replay.body, first.body)
		}
		if n := len(changeEventsOf(t, e.pool, studentID)); n != 1 {
			t.Errorf("%d change events", n)
		}
		if s := seattest.StoredSeats(t, e.pool, toClub); s.Registered != 1 {
			t.Errorf("to seats %+v", s)
		}
	})

	e.run(t, "answers a replayed change with the state now, after a later cancel", func(t *testing.T) {
		_, _, toClub, studentID := e.changeSetup(t, 30, 30)
		key := seattest.NewKey(t)
		e.change(t, studentID, toClub, key)
		e.cancel(t, studentID)

		replay := e.change(t, studentID, toClub, key)

		if replay.status != http.StatusOK || replay.view(t).Registration != nil {
			t.Errorf("got %d %s", replay.status, replay.body)
		}
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), nil)
	})

	e.run(t, "replays a change after the round closed instead of answering round_not_open", func(t *testing.T) {
		roundID, _, toClub, studentID := e.changeSetup(t, 30, 30)
		key := seattest.NewKey(t)
		e.change(t, studentID, toClub, key)
		seattest.MoveWindow(t, e.pool, roundID, -7_200, -60)

		replay := e.change(t, studentID, toClub, key)

		if replay.status != http.StatusOK || registrationOf(t, replay).Club.ID != toClub {
			t.Errorf("got %d %s", replay.status, replay.body)
		}
	})

	e.run(t, "answers 409 idempotency_key_reused for the key of a change sent for another club", func(t *testing.T) {
		roundID, _, toClub, studentID := e.changeSetup(t, 30, 30)
		third := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		key := seattest.NewKey(t)
		e.change(t, studentID, toClub, key)

		wantCode(t, e.change(t, studentID, third, key), http.StatusConflict, "idempotency_key_reused")
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), []int{toClub})
		wantSeats(t, seattest.StoredSeats(t, e.pool, third), 0, 0)
	})

	e.run(t, "answers 409 idempotency_key_reused for a change that reuses a register key", func(t *testing.T) {
		roundID, _, _, _ := e.changeSetup(t, 30, 30)
		studentID := seattest.CreateStudent(t, e.pool, 1)
		first := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		second := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		key := seattest.NewKey(t)
		e.register(t, studentID, first, key)

		if got := e.change(t, studentID, second, key).code(t); got != "idempotency_key_reused" {
			t.Errorf("got %s", got)
		}
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), []int{first})
	})

	e.run(t, "answers 409 idempotency_key_reused for a change to the same club as a register key", func(t *testing.T) {
		roundID, _, _, _ := e.changeSetup(t, 30, 30)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		studentID := seattest.CreateStudent(t, e.pool, 1)
		key := seattest.NewKey(t)
		e.register(t, studentID, clubID, key)

		// Another request type with the same club is still another request.
		if got := e.change(t, studentID, clubID, key).code(t); got != "idempotency_key_reused" {
			t.Errorf("got %s", got)
		}
	})

	for _, action := range []string{"register", "cancel"} {
		e.run(t, "answers 409 idempotency_key_reused to a "+action+" that reuses a change key", func(t *testing.T) {
			roundID, _, toClub, studentID := e.changeSetup(t, 30, 30)
			third := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
			key := seattest.NewKey(t)
			e.change(t, studentID, toClub, key)

			var response seatAnswer
			if action == "register" {
				response = e.register(t, studentID, third, key)
			} else {
				response = e.cancel(t, studentID, key)
			}

			if got := response.code(t); got != "idempotency_key_reused" {
				t.Errorf("got %s", got)
			}
			wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), []int{toClub})
		})
	}

	e.run(t, "records nothing for a refused change, so its key can be retried", func(t *testing.T) {
		_, _, toClub, studentID := e.changeSetup(t, 30, 1)
		holder := seattest.CreateStudent(t, e.pool, 1)
		seattest.SeatStudent(t, e.pool, holder, toClub)
		key := seattest.NewKey(t)
		if got := e.change(t, studentID, toClub, key).code(t); got != "club_full" {
			t.Fatalf("first: %s", got)
		}
		e.cancel(t, holder)

		if got := e.change(t, studentID, toClub, key).status; got != http.StatusOK {
			t.Errorf("retry %d", got)
		}
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), []int{toClub})
	})

	e.run(t, "composes in one transaction: register then change leaves one seat in the new club", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		first := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		second := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		studentID := seattest.CreateStudent(t, e.pool, 1)

		var results []seat.RegistrationResult
		err := db.WithTx(t.Context(), e.pool, func(tx pgx.Tx) error {
			registered, err := seatRegister(t, tx, studentID, first)
			if err != nil {
				return err
			}
			changed, err := seatChange(t, tx, studentID, second)
			results = []seat.RegistrationResult{registered, changed}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}

		if results[0].Outcome != seat.Registered || results[1].Outcome != seat.Changed ||
			results[1].RoundID != roundID || *results[1].ClubID != second || *results[1].FromClubID != first {
			t.Errorf("results %+v", results)
		}
		wantSeats(t, seattest.StoredSeats(t, e.pool, first), 0, 0)
		wantSeats(t, seattest.StoredSeats(t, e.pool, second), 1, 1)
	})

	t.Run("the invariant check reports a change event that moved no seat", func(t *testing.T) {
		e.pg.TruncateAsOwner(t, "rounds")
		roundID, fromClub, toClub, studentID := e.changeSetup(t, 30, 30)
		mustExec(t, e.pool, `INSERT INTO registration_events
         (round_id, student_id, club_id, from_club_id, event_type, actor_id, idempotency_key)
       VALUES ($1, $2, $3, $4, 'change', $2, $5)`, roundID, studentID, toClub, fromClub, seattest.NewKey(t))

		violations := strings.Join(seattest.InvariantViolations(t, e.pool), "\n")

		// The event log is append-only; the owner's truncate is the one way to undo the bogus event.
		e.pg.TruncateAsOwner(t, "rounds")
		for _, want := range []string{"per club equals clubs.registered",
			"latest seat event gave them the club they hold"} {
			if !strings.Contains(violations, want) {
				t.Errorf("no %q in %s", want, violations)
			}
		}
	})

	// access control and validation
	e.run(t, "requires a session", func(t *testing.T) {
		response := e.raw(t, http.MethodPut, registrationURL, 0, "",
			`{"clubId":1,"idempotencyKey":"`+seattest.NewKey(t)+`"}`, "application/json")

		wantCode(t, response, http.StatusUnauthorized, "unauthorized")
	})

	e.run(t, "forbids an admin", func(t *testing.T) {
		admin := seattest.CreateUser(t, e.pool, "admin")

		// Invalid on purpose: the role is checked before the body.
		response := e.raw(t, http.MethodPut, registrationURL, admin, auth.RoleAdmin, `{"unexpected":true}`,
			"application/json")

		wantCode(t, response, http.StatusForbidden, "forbidden")
	})

	e.run(t, "stays closed until the first password change", func(t *testing.T) {
		_, _, toClub, _ := e.changeSetup(t, 30, 30)
		pending := seattest.CreateStudents(t, e.pool, 1, seattest.StudentOptions{MustChangePassword: true})[0]

		wantCode(t, e.change(t, pending, toClub), http.StatusForbidden, "password_change_required")
	})

	e.run(t, "answers 403 student_profile_missing without a profile", func(t *testing.T) {
		_, _, toClub, _ := e.changeSetup(t, 30, 30)

		wantCode(t, e.change(t, seattest.CreateUser(t, e.pool, "student"), toClub), http.StatusForbidden,
			"student_profile_missing")
	})

	for _, tc := range []struct {
		label  string
		change func(map[string]any)
	}{
		{"a studentId", func(b map[string]any) { b["studentId"] = 1 }},
		{"a fromClubId", func(b map[string]any) { b["fromClubId"] = 1 }},
		{"a roundId", func(b map[string]any) { b["roundId"] = 1 }},
		{"no key", func(b map[string]any) { delete(b, "idempotencyKey") }},
		{"a short key", func(b map[string]any) { b["idempotencyKey"] = "short" }},
		{"no clubId", func(b map[string]any) { delete(b, "clubId") }},
		{"a clubId as text", func(b map[string]any) { b["clubId"] = "1" }},
		{"a zero clubId", func(b map[string]any) { b["clubId"] = 0 }},
	} {
		e.run(t, "rejects a body with "+tc.label+" with 400 and writes nothing", func(t *testing.T) {
			_, fromClub, toClub, studentID := e.changeSetup(t, 30, 30)
			body := clubBody(toClub, seattest.NewKey(t))
			tc.change(body)

			wantCode(t, e.sendInTurn(t, http.MethodPut, registrationURL, studentID, body),
				http.StatusBadRequest, "validation_error")
			wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), []int{fromClub})
		})
	}

	e.run(t, "acts for the session student, never for a studentId sent in the body", func(t *testing.T) {
		roundID, _, toClub, studentID := e.changeSetup(t, 30, 30)
		victim := seattest.CreateStudent(t, e.pool, 1)
		victimClub := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		seattest.SeatStudent(t, e.pool, victim, victimClub)
		body := clubBody(toClub, seattest.NewKey(t))
		body["studentId"] = victim

		if got := e.sendInTurn(t, http.MethodPut, registrationURL, studentID, body).status; got != http.StatusBadRequest {
			t.Errorf("got %d", got)
		}
		wantInts(t, "victim held", seattest.HeldClubs(t, e.pool, victim), []int{victimClub})
	})

	e.run(t, "accepts JSON only", func(t *testing.T) {
		_, fromClub, toClub, studentID := e.changeSetup(t, 30, 30)
		seattest.TakeTurnFor(t, e.pool, studentID, registrationURL, e.queue)

		response := e.raw(t, http.MethodPut, registrationURL, studentID, auth.RoleStudent,
			"clubId="+strconv.Itoa(toClub)+"&idempotencyKey="+seattest.NewKey(t), "application/x-www-form-urlencoded")

		if response.status != http.StatusUnsupportedMediaType {
			t.Errorf("got %d", response.status)
		}
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), []int{fromClub})
	})

	e.run(t, "shares the rate limit with register and cancel", func(t *testing.T) {
		_, fromClub, toClub, studentID := e.changeSetup(t, 30, 30)
		attempts := make([]seatAnswer, 30)
		var wg sync.WaitGroup
		for i := range attempts {
			wg.Go(func() { attempts[i] = e.register(t, studentID, unknownID) })
		}
		wg.Wait()
		if !slices.ContainsFunc(attempts, func(a seatAnswer) bool { return a.status == http.StatusNotFound }) ||
			slices.ContainsFunc(attempts, func(a seatAnswer) bool { return a.status != http.StatusNotFound }) {
			t.Fatalf("attempts %+v", attempts)
		}

		limited := e.change(t, studentID, toClub)

		wantCode(t, limited, http.StatusTooManyRequests, "rate_limited")
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), []int{fromClub})
	})

	e.run(t, "logs ids and outcomes, never a student or club name", func(t *testing.T) {
		roundID, fromClub, toClub, studentID := e.changeSetup(t, 30, 1)
		late := seattest.CreateStudent(t, e.pool, 1)
		lateClub := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Name: fromClubName})
		seattest.SeatStudent(t, e.pool, late, lateClub)

		e.change(t, studentID, toClub)
		e.change(t, late, toClub)

		entries := e.logEntries(t)
		for _, want := range []map[string]any{
			{"msg": "student change", "studentId": studentID, "roundId": roundID, "clubId": toClub,
				"fromClubId": fromClub, "outcome": "changed"},
			{"msg": "student change refused", "studentId": late, "clubId": toClub, "outcome": "club_full"},
		} {
			if !hasLogEntry(entries, want) {
				t.Errorf("no log line %v in\n%s", want, e.app.logs)
			}
		}
		log := e.app.logs.String()
		for _, secret := range []string{seattest.StudentName, fromClubName, toClubName} {
			if strings.Contains(log, secret) {
				t.Errorf("the log has %q", secret)
			}
		}
	})
}
