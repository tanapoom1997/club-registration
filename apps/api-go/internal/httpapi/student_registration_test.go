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

// Ported case by case from apps/api/test/student-registration.test.ts. Every value is made up.

const registerClubName = "ชุมนุมสมมติ ลงทะเบียน"

// openSetup is an open round of grade 1 with one club, and a grade-1 student.
func (e *seatEnv) openSetup(t *testing.T, capacity int) (roundID, clubID, studentID int) {
	t.Helper()
	roundID = seattest.CreateOpenRound(t, e.pool, 1)
	clubID = seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{Name: registerClubName,
		Capacity: seattest.Capacity(capacity)})
	return roundID, clubID, seattest.CreateStudent(t, e.pool, 1)
}

func ptr[T any](v T) *T { return &v }

func wantCode(t *testing.T, a seatAnswer, status int, code string) {
	t.Helper()
	if a.status != status || a.code(t) != code {
		t.Errorf("got %d %s, want %d %s", a.status, a.body, status, code)
	}
}

func wantInts(t *testing.T, what string, got, want []int) {
	t.Helper()
	if !slices.Equal(got, want) && (len(got) != 0 || len(want) != 0) {
		t.Errorf("%s: %v, want %v", what, got, want)
	}
}

func wantSeats(t *testing.T, got seattest.Seats, registered, rows int) {
	t.Helper()
	if got.Registered != registered || got.Rows != rows {
		t.Errorf("seats %+v, want registered %d rows %d", got, registered, rows)
	}
}

func TestStudentRegisterAndCancel(t *testing.T) {
	e := newSeatEnv(t)

	// POST /api/student/registration
	e.run(t, "takes a seat, logs the event and answers with the registration", func(t *testing.T) {
		roundID, clubID, studentID := e.openSetup(t, 30)
		key := seattest.NewKey(t)

		response := e.register(t, studentID, clubID, key)

		var code string
		var createdAt time.Time
		if err := e.pool.QueryRow(t.Context(),
			`SELECT r.created_at, c.club_code FROM registrations r JOIN clubs c ON c.id = r.club_id
       WHERE r.student_id = $1`, studentID).Scan(&createdAt, &code); err != nil {
			t.Fatal(err)
		}
		want := `{"registration":{"club":{"id":` + strconv.Itoa(clubID) + `,"clubCode":"` + code +
			`","name":"` + registerClubName + `"},"registeredAt":"` + jstime.Of(createdAt).String() +
			`","promotedFromWaitlist":false},"adminChange":null}`
		if response.status != http.StatusOK || response.body != want {
			t.Errorf("got %d %s\nwant %s", response.status, response.body, want)
		}
		wantSeats(t, seattest.StoredSeats(t, e.pool, clubID), 1, 1)
		events := seattest.EventsOf(t, e.pool, studentID)
		if len(events) != 1 || events[0].EventType != "register" || events[0].RoundID != roundID ||
			*events[0].ClubID != clubID || events[0].ActorID != studentID || *events[0].Key != key {
			t.Errorf("events %+v", events)
		}
	})

	e.run(t, "answers 409 club_full and leaves no registration behind", func(t *testing.T) {
		_, clubID, studentID := e.openSetup(t, 1)
		seattest.SeatStudent(t, e.pool, seattest.CreateStudent(t, e.pool, 1), clubID)

		response := e.register(t, studentID, clubID)

		wantCode(t, response, http.StatusConflict, "club_full")
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), nil)
		if n := len(seattest.EventsOf(t, e.pool, studentID)); n != 0 {
			t.Errorf("%d events", n)
		}
		if s := seattest.StoredSeats(t, e.pool, clubID); s.Registered != 1 || s.Capacity != 1 {
			t.Errorf("seats %+v", s)
		}
	})

	e.run(t, "answers 409 club_full for a club with no seats at all", func(t *testing.T) {
		_, clubID, studentID := e.openSetup(t, 0)

		wantCode(t, e.register(t, studentID, clubID), http.StatusConflict, "club_full")
	})

	e.run(t, "answers 404 for a club of another grade, as if it did not exist", func(t *testing.T) {
		otherRound := seattest.CreateOpenRound(t, e.pool, 2)
		clubID := seattest.CreateClub(t, e.pool, otherRound, seattest.UniqueCode(t), seattest.ClubOptions{})
		seattest.CreateOpenRound(t, e.pool, 1)
		studentID := seattest.CreateStudent(t, e.pool, 1)

		response := e.register(t, studentID, clubID)

		if response.status != http.StatusNotFound ||
			response.body != `{"code":"not_found","message":"Club not found"}` {
			t.Errorf("got %d %s", response.status, response.body)
		}
		wantSeats(t, seattest.StoredSeats(t, e.pool, clubID), 0, 0)
	})

	e.run(t, "answers 404 for an unknown club", func(t *testing.T) {
		seattest.CreateOpenRound(t, e.pool, 1)

		response := e.register(t, seattest.CreateStudent(t, e.pool, 1), unknownID)

		if response.status != http.StatusNotFound ||
			response.body != `{"code":"not_found","message":"Club not found"}` {
			t.Errorf("got %d %s", response.status, response.body)
		}
	})

	e.run(t, "answers 404 for a club of an own-grade round other than the one shown", func(t *testing.T) {
		oldRound := seattest.CreateClosedRound(t, e.pool, 1, 3_600)
		oldClub := seattest.CreateClub(t, e.pool, oldRound, seattest.UniqueCode(t), seattest.ClubOptions{})
		seattest.CreateOpenRound(t, e.pool, 1)

		response := e.register(t, seattest.CreateStudent(t, e.pool, 1), oldClub)

		if response.status != http.StatusNotFound {
			t.Errorf("got %d %s", response.status, response.body)
		}
		wantSeats(t, seattest.StoredSeats(t, e.pool, oldClub), 0, 0)
	})

	e.run(t, "only seats a student in the open round that closes first when two overlap", func(t *testing.T) {
		later := seattest.CreateRoundAt(t, e.pool, 1, -60, 7_200)
		sooner := seattest.CreateRoundAt(t, e.pool, 1, -60, 3_600)
		laterClub := seattest.CreateClub(t, e.pool, later, seattest.UniqueCode(t), seattest.ClubOptions{})
		soonerClub := seattest.CreateClub(t, e.pool, sooner, seattest.UniqueCode(t), seattest.ClubOptions{})
		studentID := seattest.CreateStudent(t, e.pool, 1)

		if got := e.register(t, studentID, laterClub).status; got != http.StatusNotFound {
			t.Errorf("later round: %d", got)
		}
		if got := e.register(t, studentID, soonerClub).status; got != http.StatusOK {
			t.Errorf("sooner round: %d", got)
		}
	})

	e.run(t, "answers 409 round_not_open before the round opens", func(t *testing.T) {
		roundID := seattest.CreateUpcomingRound(t, e.pool, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		studentID := seattest.CreateStudent(t, e.pool, 1)

		wantCode(t, e.register(t, studentID, clubID), http.StatusConflict, "round_not_open")
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), nil)
	})

	e.run(t, "answers 409 round_not_open after the round closes", func(t *testing.T) {
		roundID := seattest.CreateClosedRound(t, e.pool, 1, 3_600)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		studentID := seattest.CreateStudent(t, e.pool, 1)

		wantCode(t, e.register(t, studentID, clubID), http.StatusConflict, "round_not_open")
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), nil)
	})

	e.run(t, "decides the window by the DB clock at the moment of writing", func(t *testing.T) {
		// Opens 1 s from now by the DB clock: refused now, accepted once the DB clock gets there.
		roundID := seattest.CreateRoundAt(t, e.pool, 1, 1, 3_600)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		studentID := seattest.CreateStudent(t, e.pool, 1)

		if got := e.register(t, studentID, clubID).code(t); got != "round_not_open" {
			t.Errorf("before: %s", got)
		}
		if _, err := e.pool.Exec(t.Context(), "SELECT pg_sleep(1.2)"); err != nil {
			t.Fatal(err)
		}
		if got := e.register(t, studentID, clubID).status; got != http.StatusOK {
			t.Errorf("after: %d", got)
		}
	})

	e.run(t, "answers a retry for the club already held with 200 and writes nothing", func(t *testing.T) {
		_, clubID, studentID := e.openSetup(t, 30)
		first := e.register(t, studentID, clubID)

		retry := e.register(t, studentID, clubID)

		if retry.status != http.StatusOK || retry.body != first.body {
			t.Errorf("retry %d %s, first %s", retry.status, retry.body, first.body)
		}
		if n := len(seattest.EventsOf(t, e.pool, studentID)); n != 1 {
			t.Errorf("%d events", n)
		}
		wantSeats(t, seattest.StoredSeats(t, e.pool, clubID), 1, 1)
	})

	e.run(t, "answers the club already held with 200 even after the round closed", func(t *testing.T) {
		roundID, clubID, studentID := e.openSetup(t, 30)
		seattest.SeatStudent(t, e.pool, studentID, clubID)
		seattest.MoveWindow(t, e.pool, roundID, -7_200, -60)

		response := e.register(t, studentID, clubID)

		if response.status != http.StatusOK || registrationOf(t, response).Club.ID != clubID {
			t.Errorf("got %d %s", response.status, response.body)
		}
	})

	e.run(t, "answers 409 already_registered for a second club and keeps the first", func(t *testing.T) {
		roundID, clubID, studentID := e.openSetup(t, 30)
		other := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		seattest.SeatStudent(t, e.pool, studentID, clubID)

		wantCode(t, e.register(t, studentID, other), http.StatusConflict, "already_registered")
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), []int{clubID})
		wantSeats(t, seattest.StoredSeats(t, e.pool, other), 0, 0)
	})

	e.run(t, "reports already_registered before club_full", func(t *testing.T) {
		roundID, clubID, studentID := e.openSetup(t, 30)
		full := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{Capacity: seattest.Capacity(0)})
		seattest.SeatStudent(t, e.pool, studentID, clubID)

		if got := e.register(t, studentID, full).code(t); got != "already_registered" {
			t.Errorf("got %s", got)
		}
	})

	e.run(t, "lets a student register again after cancelling", func(t *testing.T) {
		roundID, clubID, studentID := e.openSetup(t, 30)
		other := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		seattest.SeatStudent(t, e.pool, studentID, clubID)
		if got := e.cancel(t, studentID).status; got != http.StatusOK {
			t.Fatalf("cancel %d", got)
		}

		if got := e.register(t, studentID, other).status; got != http.StatusOK {
			t.Errorf("register %d", got)
		}
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), []int{other})
	})

	e.run(t, "waits for a round lock held by another writer", func(t *testing.T) {
		roundID, clubID, studentID := e.openSetup(t, 30)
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
		if _, err := tx.Exec(t.Context(), "SELECT pg_advisory_xact_lock($1::bigint)", roundID); err != nil {
			t.Fatal(err)
		}

		pending := make(chan seatAnswer, 1)
		go func() {
			pending <- e.send(t, http.MethodPost, registrationURL, studentID, clubBody(clubID, seattest.NewKey(t)))
		}()
		seattest.WaitForAdvisoryLockWaiter(t, e.pool)
		wantInts(t, "held while waiting", seattest.HeldClubs(t, e.pool, studentID), nil)
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}

		if got := (<-pending).status; got != http.StatusOK {
			t.Errorf("register after the lock: %d", got)
		}
	})

	// idempotency
	e.run(t, "replays a register sent again with its key: 200, same body, no second event", func(t *testing.T) {
		_, clubID, studentID := e.openSetup(t, 30)
		key := seattest.NewKey(t)
		first := e.register(t, studentID, clubID, key)

		replay := e.register(t, studentID, clubID, key)

		if replay.status != http.StatusOK || replay.body != first.body {
			t.Errorf("replay %d %s, first %s", replay.status, replay.body, first.body)
		}
		if n := len(seattest.EventsOf(t, e.pool, studentID)); n != 1 {
			t.Errorf("%d events", n)
		}
	})

	e.run(t, "answers a replayed register with the state now, after a later cancel", func(t *testing.T) {
		_, clubID, studentID := e.openSetup(t, 30)
		key := seattest.NewKey(t)
		e.register(t, studentID, clubID, key)
		e.cancel(t, studentID)

		replay := e.register(t, studentID, clubID, key)

		// The request was carried out once, earlier; the body is the registration as it is now.
		if replay.status != http.StatusOK || replay.view(t).Registration != nil {
			t.Errorf("got %d %s", replay.status, replay.body)
		}
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), nil)
		if n := len(seattest.EventsOf(t, e.pool, studentID)); n != 2 {
			t.Errorf("%d events", n)
		}
	})

	e.run(t, "replays a register after the round closed instead of answering round_not_open", func(t *testing.T) {
		roundID, clubID, studentID := e.openSetup(t, 30)
		key := seattest.NewKey(t)
		e.register(t, studentID, clubID, key)
		seattest.MoveWindow(t, e.pool, roundID, -7_200, -60)

		replay := e.register(t, studentID, clubID, key)

		if replay.status != http.StatusOK || registrationOf(t, replay).Club.ID != clubID {
			t.Errorf("got %d %s", replay.status, replay.body)
		}
	})

	e.run(t, "answers 409 idempotency_key_reused for the key of a register sent for another club", func(t *testing.T) {
		roundID, clubID, studentID := e.openSetup(t, 30)
		other := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		key := seattest.NewKey(t)
		e.register(t, studentID, clubID, key)

		wantCode(t, e.register(t, studentID, other, key), http.StatusConflict, "idempotency_key_reused")
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), []int{clubID})
	})

	e.run(t, "answers 409 idempotency_key_reused for a cancel that reuses a register key", func(t *testing.T) {
		_, clubID, studentID := e.openSetup(t, 30)
		key := seattest.NewKey(t)
		e.register(t, studentID, clubID, key)

		if got := e.cancel(t, studentID, key).code(t); got != "idempotency_key_reused" {
			t.Errorf("got %s", got)
		}
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), []int{clubID})
	})

	e.run(t, "records nothing for a refused request, so its key can be retried", func(t *testing.T) {
		_, clubID, studentID := e.openSetup(t, 1)
		holder := seattest.CreateStudent(t, e.pool, 1)
		seattest.SeatStudent(t, e.pool, holder, clubID)
		key := seattest.NewKey(t)
		if got := e.register(t, studentID, clubID, key).code(t); got != "club_full" {
			t.Fatalf("first: %s", got)
		}
		e.cancel(t, holder)

		if got := e.register(t, studentID, clubID, key).status; got != http.StatusOK {
			t.Errorf("retry %d", got)
		}
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), []int{clubID})
	})

	e.run(t, "keeps keys per student: two students may send the same key", func(t *testing.T) {
		_, clubID, studentID := e.openSetup(t, 30)
		other := seattest.CreateStudent(t, e.pool, 1)
		key := seattest.NewKey(t)

		if got := e.register(t, studentID, clubID, key).status; got != http.StatusOK {
			t.Errorf("first %d", got)
		}
		if got := e.register(t, other, clubID, key).status; got != http.StatusOK {
			t.Errorf("second %d", got)
		}
		if s := seattest.StoredSeats(t, e.pool, clubID); s.Registered != 2 {
			t.Errorf("seats %+v", s)
		}
	})

	e.run(t, "replays a cancel sent again with its key, with the state now", func(t *testing.T) {
		roundID, clubID, studentID := e.openSetup(t, 30)
		other := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		seattest.SeatStudent(t, e.pool, studentID, clubID)
		key := seattest.NewKey(t)
		e.cancel(t, studentID, key)
		seattest.SeatStudent(t, e.pool, studentID, other)

		replay := e.cancel(t, studentID, key)

		if replay.status != http.StatusOK || registrationOf(t, replay).Club.ID != other {
			t.Errorf("got %d %s", replay.status, replay.body)
		}
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), []int{other})
	})

	// POST /api/student/registration/cancel
	e.run(t, "frees the seat, logs the event and answers registration null", func(t *testing.T) {
		roundID, clubID, studentID := e.openSetup(t, 30)
		seattest.SeatStudent(t, e.pool, studentID, clubID)
		key := seattest.NewKey(t)

		response := e.cancel(t, studentID, key)

		if response.status != http.StatusOK || response.body != `{"registration":null,"adminChange":null}` {
			t.Errorf("got %d %s", response.status, response.body)
		}
		wantSeats(t, seattest.StoredSeats(t, e.pool, clubID), 0, 0)
		events := seattest.EventsOf(t, e.pool, studentID)
		if len(events) != 2 || events[1].EventType != "cancel" || events[1].RoundID != roundID ||
			*events[1].ClubID != clubID || events[1].ActorID != studentID || *events[1].Key != key {
			t.Errorf("events %+v", events)
		}
	})

	e.run(t, "answers 409 not_registered without a registration", func(t *testing.T) {
		_, _, studentID := e.openSetup(t, 30)

		wantCode(t, e.cancel(t, studentID), http.StatusConflict, "not_registered")
	})

	e.run(t, "answers 409 round_not_open after the round closed and keeps the seat", func(t *testing.T) {
		roundID, clubID, studentID := e.openSetup(t, 30)
		seattest.SeatStudent(t, e.pool, studentID, clubID)
		seattest.MoveWindow(t, e.pool, roundID, -7_200, -60)

		wantCode(t, e.cancel(t, studentID), http.StatusConflict, "round_not_open")
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), []int{clubID})
	})

	e.run(t, "answers 409 round_not_open before the round opens (cancel)", func(t *testing.T) {
		seattest.CreateUpcomingRound(t, e.pool, 1)

		if got := e.cancel(t, seattest.CreateStudent(t, e.pool, 1)).code(t); got != "round_not_open" {
			t.Errorf("got %s", got)
		}
	})

	e.run(t, "answers 409 round_not_open when the grade has no round", func(t *testing.T) {
		seattest.CreateOpenRound(t, e.pool, 2)

		if got := e.cancel(t, seattest.CreateStudent(t, e.pool, 1)).code(t); got != "round_not_open" {
			t.Errorf("got %s", got)
		}
	})

	e.run(t, "cancels only in the round shown, not a seat held in an older round", func(t *testing.T) {
		roundID, clubID, studentID := e.openSetup(t, 30)
		seattest.SeatStudent(t, e.pool, studentID, clubID)
		seattest.MoveWindow(t, e.pool, roundID, -7_200, -3_600)
		seattest.CreateOpenRound(t, e.pool, 1)

		if got := e.cancel(t, studentID).code(t); got != "not_registered" {
			t.Errorf("got %s", got)
		}
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), []int{clubID})
	})

	e.run(t, "composes in one transaction: register then cancel leaves the seat free", func(t *testing.T) {
		_, clubID, studentID := e.openSetup(t, 30)

		var outcomes []string
		err := db.WithTx(t.Context(), e.pool, func(tx pgx.Tx) error {
			registered, err := seatRegister(t, tx, studentID, clubID)
			if err != nil {
				return err
			}
			cancelled, err := seatCancel(t, tx, studentID)
			outcomes = []string{string(registered.Outcome), string(cancelled.Outcome)}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}

		if !slices.Equal(outcomes, []string{"registered", "cancelled"}) {
			t.Errorf("outcomes %v", outcomes)
		}
		wantSeats(t, seattest.StoredSeats(t, e.pool, clubID), 0, 0)
	})

	e.run(t, "maps the idempotency constraint by a name the schema really has", func(t *testing.T) {
		names := stringColumn(t, e.pool, `SELECT conname FROM pg_constraint
       WHERE conrelid = 'registration_events'::regclass AND contype = 'u'`)

		if !slices.Contains(names, seat.EventKeyUnique) {
			t.Errorf("unique constraints %v", names)
		}
	})

	e.run(t, "the invariant check reports a counter that drifted from the registrations", func(t *testing.T) {
		_, clubID, studentID := e.openSetup(t, 30)
		seattest.SeatStudent(t, e.pool, studentID, clubID)
		mustExec(t, e.pool, "UPDATE clubs SET registered = 0 WHERE id = $1", clubID)

		violations := seattest.InvariantViolations(t, e.pool)

		mustExec(t, e.pool, "UPDATE clubs SET registered = 1 WHERE id = $1", clubID)
		if !strings.Contains(strings.Join(violations, "\n"), "clubs.registered equals the registrations") {
			t.Errorf("violations %v", violations)
		}
	})

	// access control and validation
	for _, url := range []string{registrationURL, cancelURL} {
		e.run(t, "requires a session for "+url, func(t *testing.T) {
			response := e.raw(t, http.MethodPost, url, 0, "", `{"clubId":1,"idempotencyKey":"`+seattest.NewKey(t)+`"}`,
				"application/json")

			wantCode(t, response, http.StatusUnauthorized, "unauthorized")
		})

		e.run(t, "forbids an admin from "+url, func(t *testing.T) {
			admin := seattest.CreateUser(t, e.pool, "admin")

			// Invalid on purpose: the role is checked before the body.
			response := e.raw(t, http.MethodPost, url, admin, auth.RoleAdmin, `{"unexpected":true}`,
				"application/json")

			wantCode(t, response, http.StatusForbidden, "forbidden")
		})

		e.run(t, "keeps "+url+" closed until the first password change", func(t *testing.T) {
			_, clubID, _ := e.openSetup(t, 30)
			pending := seattest.CreateStudents(t, e.pool, 1, seattest.StudentOptions{MustChangePassword: true})[0]

			response := e.sendInTurn(t, http.MethodPost, url, pending, clubBody(clubID, seattest.NewKey(t)))

			wantCode(t, response, http.StatusForbidden, "password_change_required")
			wantInts(t, "held", seattest.HeldClubs(t, e.pool, pending), nil)
		})
	}

	for _, tc := range []struct{ label, url string }{{"register", registrationURL}, {"cancel", cancelURL}} {
		e.run(t, "answers 403 student_profile_missing to "+tc.label+" without a profile", func(t *testing.T) {
			_, clubID, _ := e.openSetup(t, 30)
			user := seattest.CreateUser(t, e.pool, "student")
			payload := keyBody(seattest.NewKey(t))
			if tc.url == registrationURL {
				payload = clubBody(clubID, seattest.NewKey(t))
			}

			wantCode(t, e.sendInTurn(t, http.MethodPost, tc.url, user, payload), http.StatusForbidden,
				"student_profile_missing")
		})
	}

	for _, tc := range []struct {
		label  string
		change func(map[string]any)
	}{
		{"a studentId", func(b map[string]any) { b["studentId"] = 1 }},
		{"a roundId", func(b map[string]any) { b["roundId"] = 1 }},
		{"an unknown field", func(b map[string]any) { b["extra"] = "x" }},
		{"no key", func(b map[string]any) { delete(b, "idempotencyKey") }},
		{"a short key", func(b map[string]any) { b["idempotencyKey"] = "short" }},
		{"a key with spaces", func(b map[string]any) { b["idempotencyKey"] = "not a valid key at all" }},
		{"no clubId", func(b map[string]any) { delete(b, "clubId") }},
		{"a clubId as text", func(b map[string]any) { b["clubId"] = "1" }},
		{"a zero clubId", func(b map[string]any) { b["clubId"] = 0 }},
		{"a fractional clubId", func(b map[string]any) { b["clubId"] = 1.5 }},
		{"a clubId above the integer range", func(b map[string]any) { b["clubId"] = 2_147_483_648 }},
	} {
		e.run(t, "rejects a register body with "+tc.label+" with 400 and writes nothing", func(t *testing.T) {
			_, clubID, studentID := e.openSetup(t, 30)
			body := clubBody(clubID, seattest.NewKey(t))
			tc.change(body)

			wantCode(t, e.sendInTurn(t, http.MethodPost, registrationURL, studentID, body),
				http.StatusBadRequest, "validation_error")
			wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), nil)
		})
	}

	for _, tc := range []struct {
		label  string
		change func(map[string]any)
	}{
		{"a studentId", func(b map[string]any) { b["studentId"] = 1 }},
		{"a clubId", func(b map[string]any) { b["clubId"] = 1 }},
		{"no key", func(b map[string]any) { delete(b, "idempotencyKey") }},
	} {
		e.run(t, "rejects a cancel body with "+tc.label+" with 400 and writes nothing", func(t *testing.T) {
			_, clubID, studentID := e.openSetup(t, 30)
			seattest.SeatStudent(t, e.pool, studentID, clubID)
			body := keyBody(seattest.NewKey(t))
			tc.change(body)

			if got := e.sendInTurn(t, http.MethodPost, cancelURL, studentID, body).status; got != http.StatusBadRequest {
				t.Errorf("got %d", got)
			}
			wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), []int{clubID})
		})
	}

	e.run(t, "acts for the session student, never for a studentId sent in the body", func(t *testing.T) {
		_, clubID, studentID := e.openSetup(t, 30)
		victim := seattest.CreateStudent(t, e.pool, 1)
		body := clubBody(clubID, seattest.NewKey(t))
		body["studentId"] = victim

		if got := e.sendInTurn(t, http.MethodPost, registrationURL, studentID, body).status; got != http.StatusBadRequest {
			t.Errorf("got %d", got)
		}
		wantInts(t, "victim held", seattest.HeldClubs(t, e.pool, victim), nil)
	})

	e.run(t, "accepts JSON only", func(t *testing.T) {
		_, clubID, studentID := e.openSetup(t, 30)
		seattest.TakeTurnFor(t, e.pool, studentID, registrationURL, e.queue)

		response := e.raw(t, http.MethodPost, registrationURL, studentID, auth.RoleStudent,
			"clubId="+strconv.Itoa(clubID)+"&idempotencyKey="+seattest.NewKey(t), "application/x-www-form-urlencoded")

		if response.status != http.StatusUnsupportedMediaType {
			t.Errorf("got %d", response.status)
		}
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), nil)
	})

	e.run(t, "rate-limits each student across register and cancel", func(t *testing.T) {
		_, _, studentID := e.openSetup(t, 30)
		other := seattest.CreateStudent(t, e.pool, 1)
		attempts := make([]seatAnswer, 30)
		var wg sync.WaitGroup
		for i := range attempts {
			wg.Go(func() { attempts[i] = e.cancel(t, studentID) })
		}
		wg.Wait()
		for _, a := range attempts {
			if a.status != http.StatusConflict {
				t.Fatalf("attempt %d %s", a.status, a.body)
			}
		}

		limited := e.register(t, studentID, unknownID)

		wantCode(t, limited, http.StatusTooManyRequests, "rate_limited")
		if limited.header.Get("Retry-After") == "" {
			t.Error("no Retry-After")
		}
		// Another student keeps their own budget.
		if got := e.cancel(t, other).status; got != http.StatusConflict {
			t.Errorf("other student %d", got)
		}
	})

	e.run(t, "logs ids and outcomes, never a student or club name", func(t *testing.T) {
		roundID, clubID, studentID := e.openSetup(t, 1)
		late := seattest.CreateStudent(t, e.pool, 1)

		e.register(t, studentID, clubID)
		e.register(t, late, clubID)
		e.cancel(t, studentID)

		entries := e.logEntries(t)
		for _, want := range []map[string]any{
			{"msg": "student register", "studentId": studentID, "roundId": roundID, "clubId": clubID,
				"outcome": "registered"},
			{"msg": "student register refused", "studentId": late, "clubId": clubID, "outcome": "club_full"},
			{"msg": "student cancel", "studentId": studentID, "outcome": "cancelled"},
		} {
			if !hasLogEntry(entries, want) {
				t.Errorf("no log line %v in\n%s", want, e.app.logs)
			}
		}
		log := e.app.logs.String()
		for _, secret := range []string{seattest.StudentName, registerClubName} {
			if strings.Contains(log, secret) {
				t.Errorf("the log has %q", secret)
			}
		}
	})
}
