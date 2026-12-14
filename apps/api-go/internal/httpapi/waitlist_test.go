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
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/roundlock"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seat"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seattest"
)

// Ported case by case from apps/api/test/waitlist.test.ts: joining and leaving through the API,
// and the promote engine run by a cancel or a change (README Phase 2). Every value is made up.

const (
	waitlistClubName = "ชุมนุมสมมติ รอคิว"
	otherClubName    = "ชุมนุมสมมติ อีกชุมนุม"
)

// fullClub is a club (in roundID, or a new open round of grade) whose seats are all taken by
// other students.
func (e *seatEnv) fullClub(t *testing.T, capacity, roundID, grade int) (round, clubID int, holders []int) {
	t.Helper()
	if grade == 0 {
		grade = 1
	}
	if roundID == 0 {
		roundID = seattest.CreateOpenRound(t, e.pool, grade)
	}
	clubID = seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
		seattest.ClubOptions{Name: waitlistClubName, Capacity: seattest.Capacity(capacity)})
	holders = seattest.CreateStudents(t, e.pool, capacity, seattest.StudentOptions{Grade: grade})
	for _, holder := range holders {
		seattest.SeatStudent(t, e.pool, holder, clubID)
	}
	return roundID, clubID, holders
}

func (e *seatEnv) joinAll(t *testing.T, studentIDs []int, clubID int) {
	t.Helper()
	for _, studentID := range studentIDs {
		if got := e.join(t, studentID, clubID).status; got != http.StatusOK {
			t.Fatalf("join of %d: %d", studentID, got)
		}
	}
}

// promoteUnderLock runs the promote engine the way every writer does: in a transaction that
// holds the round's lock (Node's tests call it without the lock, which Go's types refuse).
func promoteUnderLock(t *testing.T, pool *db.Pool, roundID, actorID int) []seat.Promotion {
	t.Helper()
	var promotions []seat.Promotion
	err := db.WithTx(t.Context(), pool, func(tx pgx.Tx) error {
		held, err := roundlock.Round(t.Context(), tx, roundID)
		if err != nil {
			return err
		}
		promotions, err = seat.Promote(t.Context(), tx, held, actorID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return promotions
}

func wantEvent(t *testing.T, got seattest.Event, eventType string, studentID, clubID int, fromClubID *int,
	actorID int, key *string,
) {
	t.Helper()
	if got.EventType != eventType || got.StudentID != studentID || got.ClubID == nil || *got.ClubID != clubID ||
		!equalPtr(got.FromClubID, fromClubID) || got.ActorID != actorID || !equalPtr(got.Key, key) {
		t.Errorf("event %+v (from %v, key %v), want %s student %d club %d from %v actor %d key %v",
			got, derefAny(got.FromClubID), derefAny(got.Key), eventType, studentID, clubID, derefAny(fromClubID),
			actorID, derefAny(key))
	}
}

func equalPtr[T comparable](a, b *T) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}

func derefAny[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

func TestStudentWaitlist(t *testing.T) {
	e := newSeatEnv(t)

	// POST /api/student/waitlist
	e.run(t, "puts the student on the queue of a full club, logs one event and answers with the place", func(t *testing.T) {
		roundID, clubID, _ := e.fullClub(t, 1, 0, 0)
		studentID := seattest.CreateStudent(t, e.pool, 1)
		key := seattest.NewKey(t)

		response := e.join(t, studentID, clubID, key)

		var createdAt time.Time
		var entryRound int
		if err := e.pool.QueryRow(t.Context(),
			"SELECT created_at, round_id FROM waitlist_entries WHERE student_id = $1", studentID).
			Scan(&createdAt, &entryRound); err != nil {
			t.Fatal(err)
		}
		want := `{"waitlist":{"club":{"id":` + strconv.Itoa(clubID) + `,"clubCode":"` +
			clubCodeOf(t, e.pool, clubID) + `","name":"` + waitlistClubName + `"},"position":1,"joinedAt":"` +
			jstime.Of(createdAt).String() + `"},"adminChange":null}`
		if response.status != http.StatusOK || response.body != want {
			t.Errorf("got %d %s\nwant %s", response.status, response.body, want)
		}
		joins := seattest.EventsOfType(t, e.pool, "waitlist_join")
		if len(joins) != 1 {
			t.Fatalf("joins %+v", joins)
		}
		wantEvent(t, joins[0], "waitlist_join", studentID, clubID, nil, studentID, &key)
		if s := seattest.StoredSeats(t, e.pool, clubID); s.Registered != 1 || s.Capacity != 1 {
			t.Errorf("seats %+v", s)
		}
		if entryRound != roundID {
			t.Errorf("entry in round %d", entryRound)
		}
	})

	e.run(t, "queues students in the order they joined", func(t *testing.T) {
		_, clubID, _ := e.fullClub(t, 1, 0, 0)
		students := seattest.CreateStudents(t, e.pool, 3, seattest.StudentOptions{})

		var positions []int
		for _, studentID := range students {
			positions = append(positions, waitlistOf(t, e.join(t, studentID, clubID)).Position)
		}

		wantInts(t, "positions", positions, []int{1, 2, 3})
		wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), students)
	})

	e.run(t, "lets a student who holds another club join, and keeps their seat meanwhile", func(t *testing.T) {
		roundID, clubID, _ := e.fullClub(t, 1, 0, 0)
		otherClub := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		studentID := seattest.CreateStudent(t, e.pool, 1)
		seattest.SeatStudent(t, e.pool, studentID, otherClub)

		if got := e.join(t, studentID, clubID).status; got != http.StatusOK {
			t.Errorf("join %d", got)
		}
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), []int{otherClub})
		wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), []int{studentID})
	})

	e.run(t, "answers a join of the club already waited for with 200 and writes nothing", func(t *testing.T) {
		_, clubID, _ := e.fullClub(t, 1, 0, 0)
		students := seattest.CreateStudents(t, e.pool, 2, seattest.StudentOptions{})
		e.join(t, students[0], clubID)
		firstAnswer := e.join(t, students[1], clubID)

		again := e.join(t, students[1], clubID)

		if again.status != http.StatusOK || again.body != firstAnswer.body {
			t.Errorf("again %d %s, first %s", again.status, again.body, firstAnswer.body)
		}
		if n := len(seattest.EventsOfType(t, e.pool, "waitlist_join")); n != 2 {
			t.Errorf("%d joins", n)
		}
	})

	e.run(t, "answers the club already waited for with 200 even after the round closed", func(t *testing.T) {
		roundID, clubID, _ := e.fullClub(t, 1, 0, 0)
		studentID := seattest.CreateStudent(t, e.pool, 1)
		e.join(t, studentID, clubID)
		seattest.MoveWindow(t, e.pool, roundID, -7_200, -60)

		response := e.join(t, studentID, clubID)

		w := waitlistOf(t, response)
		if response.status != http.StatusOK || w == nil || w.Club.ID != clubID || w.Position != 1 {
			t.Errorf("got %d %s", response.status, response.body)
		}
	})

	e.run(t, "moves a student to the back of another queue, giving up the old place, in one event", func(t *testing.T) {
		roundID, clubID, _ := e.fullClub(t, 1, 0, 0)
		_, otherClub, _ := e.fullClub(t, 1, roundID, 0)
		students := seattest.CreateStudents(t, e.pool, 3, seattest.StudentOptions{})
		mover, behind, ahead := students[0], students[1], students[2]
		e.join(t, mover, clubID)
		e.join(t, behind, clubID)
		e.join(t, ahead, otherClub)
		key := seattest.NewKey(t)

		response := e.join(t, mover, otherClub, key)

		if w := waitlistOf(t, response); w == nil || w.Club.ID != otherClub || w.Position != 2 {
			t.Errorf("got %s", response.body)
		}
		wantInts(t, "old queue", seattest.QueueOf(t, e.pool, clubID), []int{behind})
		wantInts(t, "new queue", seattest.QueueOf(t, e.pool, otherClub), []int{ahead, mover})
		var moves []seattest.Event
		for _, ev := range seattest.EventsOfType(t, e.pool, "waitlist_join") {
			if ev.StudentID == mover {
				moves = append(moves, ev)
			}
		}
		if len(moves) != 2 || *moves[0].ClubID != clubID || moves[0].FromClubID != nil ||
			*moves[1].ClubID != otherClub || !equalPtr(moves[1].FromClubID, &clubID) || *moves[1].Key != key {
			t.Errorf("moves %+v", moves)
		}
	})

	e.run(t, "sends a student who comes back to a queue they gave up to its back", func(t *testing.T) {
		roundID, clubID, _ := e.fullClub(t, 1, 0, 0)
		_, otherClub, _ := e.fullClub(t, 1, roundID, 0)
		students := seattest.CreateStudents(t, e.pool, 2, seattest.StudentOptions{})
		studentID, other := students[0], students[1]
		e.join(t, studentID, clubID)
		e.join(t, other, clubID)
		e.join(t, studentID, otherClub)

		back := e.join(t, studentID, clubID)

		if w := waitlistOf(t, back); w == nil || w.Position != 2 {
			t.Errorf("got %s", back.body)
		}
		wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), []int{other, studentID})
	})

	e.run(t, "answers 409 round_not_open after the round closed", func(t *testing.T) {
		roundID, clubID, _ := e.fullClub(t, 1, 0, 0)
		seattest.MoveWindow(t, e.pool, roundID, -7_200, -60)
		studentID := seattest.CreateStudent(t, e.pool, 1)

		wantCode(t, e.join(t, studentID, clubID), http.StatusConflict, "round_not_open")
		wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), nil)
	})

	e.run(t, "answers 409 round_not_open before the round opens, ahead of waitlist_not_needed", func(t *testing.T) {
		roundID := seattest.CreateUpcomingRound(t, e.pool, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})

		if got := e.join(t, seattest.CreateStudent(t, e.pool, 1), clubID).code(t); got != "round_not_open" {
			t.Errorf("got %s", got)
		}
	})

	e.run(t, "answers 409 round_not_open to a closed round ahead of already_in_club", func(t *testing.T) {
		roundID, clubID, holders := e.fullClub(t, 1, 0, 0)
		seattest.MoveWindow(t, e.pool, roundID, -7_200, -60)

		if got := e.join(t, holders[0], clubID).code(t); got != "round_not_open" {
			t.Errorf("got %s", got)
		}
	})

	e.run(t, "keeps the old entry when moving to another queue fails because the round closed", func(t *testing.T) {
		roundID, clubID, _ := e.fullClub(t, 1, 0, 0)
		_, otherClub, _ := e.fullClub(t, 1, roundID, 0)
		studentID := seattest.CreateStudent(t, e.pool, 1)
		e.join(t, studentID, clubID)
		seattest.MoveWindow(t, e.pool, roundID, -7_200, -60)

		if got := e.join(t, studentID, otherClub).code(t); got != "round_not_open" {
			t.Errorf("got %s", got)
		}
		wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), []int{studentID})
	})

	e.run(t, "answers 409 already_in_club to a student who holds the club, ahead of waitlist_not_needed", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		studentID := seattest.CreateStudent(t, e.pool, 1)
		seattest.SeatStudent(t, e.pool, studentID, clubID)

		wantCode(t, e.join(t, studentID, clubID), http.StatusConflict, "already_in_club")
		wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), nil)
	})

	e.run(t, "answers 409 waitlist_not_needed for a club with a free seat", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		studentID := seattest.CreateStudent(t, e.pool, 1)

		wantCode(t, e.join(t, studentID, clubID), http.StatusConflict, "waitlist_not_needed")
		wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), nil)
		if n := len(seattest.EventsOfType(t, e.pool, "waitlist_join")); n != 0 {
			t.Errorf("%d joins", n)
		}
	})

	// README waitlist rule 9: capacity 0 means the club takes no one, not that it is full.
	e.run(t, "answers 409 club_not_accepting for a club with capacity 0 and writes nothing", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Capacity: seattest.Capacity(0)})
		studentID := seattest.CreateStudent(t, e.pool, 1)

		wantCode(t, e.join(t, studentID, clubID), http.StatusConflict, "club_not_accepting")
		wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), nil)
		if n := len(seattest.EventsOfType(t, e.pool, "waitlist_join")); n != 0 {
			t.Errorf("%d joins", n)
		}
	})

	e.run(t, "keeps the old entry of a student refused by a club with capacity 0", func(t *testing.T) {
		roundID, full, _ := e.fullClub(t, 1, 0, 0)
		closed := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Capacity: seattest.Capacity(0)})
		studentID := seattest.CreateStudent(t, e.pool, 1)
		if got := e.join(t, studentID, full).status; got != http.StatusOK {
			t.Fatalf("join %d", got)
		}

		if got := e.join(t, studentID, closed).code(t); got != "club_not_accepting" {
			t.Errorf("got %s", got)
		}

		wantInts(t, "queue", seattest.QueueOf(t, e.pool, full), []int{studentID})
	})

	e.run(t, "answers 409 round_not_open before the round opens, ahead of club_not_accepting", func(t *testing.T) {
		roundID := seattest.CreateUpcomingRound(t, e.pool, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Capacity: seattest.Capacity(0)})

		if got := e.join(t, seattest.CreateStudent(t, e.pool, 1), clubID).code(t); got != "round_not_open" {
			t.Errorf("got %s", got)
		}
	})

	e.run(t, "lets a student join a club with a free seat that others already wait for", func(t *testing.T) {
		roundID, clubID, _ := e.fullClub(t, 2, 0, 0)
		students := seattest.CreateStudents(t, e.pool, 2, seattest.StudentOptions{})
		waiting, studentID := students[0], students[1]
		// A free seat with a queue: what an admin raising the capacity leaves until it promotes.
		mustExec(t, e.pool, "UPDATE clubs SET capacity = 3 WHERE id = $1", clubID)
		seattest.AddWaitingDirectly(t, e.pool, roundID, clubID, waiting)

		response := e.join(t, studentID, clubID)

		if w := waitlistOf(t, response); w == nil || w.Position != 2 {
			t.Errorf("got %s", response.body)
		}
		if got := e.leave(t, waiting).status; got != http.StatusOK {
			t.Errorf("leave %d", got)
		}
		if got := e.leave(t, studentID).status; got != http.StatusOK {
			t.Errorf("leave %d", got)
		}
	})

	e.run(t, "answers 404 for an unknown club", func(t *testing.T) {
		response := e.join(t, seattest.CreateStudent(t, e.pool, 1), unknownID)

		if response.status != http.StatusNotFound || response.body != `{"code":"not_found","message":"Club not found"}` {
			t.Errorf("got %d %s", response.status, response.body)
		}
	})

	e.run(t, "answers 404 for a club of another grade, as if it did not exist", func(t *testing.T) {
		_, clubID, _ := e.fullClub(t, 1, 0, 2)

		response := e.join(t, seattest.CreateStudent(t, e.pool, 1), clubID)

		if response.status != http.StatusNotFound || response.body != `{"code":"not_found","message":"Club not found"}` {
			t.Errorf("got %d %s", response.status, response.body)
		}
	})

	e.run(t, "answers 404 for a club of an own-grade round other than the one shown", func(t *testing.T) {
		oldRound := seattest.CreateClosedRound(t, e.pool, 1, 7_200)
		oldClub := seattest.CreateClub(t, e.pool, oldRound, seattest.UniqueCode(t),
			seattest.ClubOptions{Capacity: seattest.Capacity(0)})
		seattest.CreateOpenRound(t, e.pool, 1)

		if got := e.join(t, seattest.CreateStudent(t, e.pool, 1), oldClub).status; got != http.StatusNotFound {
			t.Errorf("got %d", got)
		}
		wantInts(t, "queue", seattest.QueueOf(t, e.pool, oldClub), nil)
	})

	// clock_timestamp() after the lock, not now(): a transaction that began earlier but took the
	// lock later queues behind the one that took it first.
	e.run(t, "queues by the moment the round lock was taken, not when the transaction began", func(t *testing.T) {
		_, clubID, _ := e.fullClub(t, 1, 0, 0)
		students := seattest.CreateStudents(t, e.pool, 2, seattest.StudentOptions{})
		early, late := students[0], students[1]
		conn, err := e.pool.Acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		tx, err := conn.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		mustExec(t, tx, "SELECT now()")
		if got := e.join(t, late, clubID).status; got != http.StatusOK {
			t.Fatalf("late join %d", got)
		}

		result, err := seat.JoinWaitlist(t.Context(), tx, seat.Request{StudentID: early, ClubID: clubID,
			IdempotencyKey: seattest.NewKey(t)}, seattest.Ungated)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}

		if result.Waitlist == nil || result.Waitlist.Position != 2 {
			t.Errorf("result %+v", result.Waitlist)
		}
		wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), []int{late, early})
	})

	// POST /api/student/waitlist/leave
	e.run(t, "removes the entry, logs one event and moves everyone behind up", func(t *testing.T) {
		_, clubID, _ := e.fullClub(t, 1, 0, 0)
		students := seattest.CreateStudents(t, e.pool, 2, seattest.StudentOptions{})
		studentID, behind := students[0], students[1]
		e.joinAll(t, students, clubID)
		key := seattest.NewKey(t)

		response := e.leave(t, studentID, key)

		if response.status != http.StatusOK || response.body != `{"waitlist":null,"adminChange":null}` {
			t.Errorf("got %d %s", response.status, response.body)
		}
		wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), []int{behind})
		if w := e.readRound(t, behind).Waitlist; w == nil || w.Position != 1 {
			t.Errorf("behind %+v", w)
		}
		leaves := seattest.EventsOfType(t, e.pool, "waitlist_leave")
		if len(leaves) != 1 {
			t.Fatalf("leaves %+v", leaves)
		}
		wantEvent(t, leaves[0], "waitlist_leave", studentID, clubID, nil, studentID, &key)
	})

	e.run(t, "answers 409 not_waitlisted to a student with no entry", func(t *testing.T) {
		e.fullClub(t, 1, 0, 0)

		wantCode(t, e.leave(t, seattest.CreateStudent(t, e.pool, 1)), http.StatusConflict, "not_waitlisted")
		if n := len(seattest.EventsOfType(t, e.pool, "waitlist_leave")); n != 0 {
			t.Errorf("%d leaves", n)
		}
	})

	e.run(t, "answers 409 round_not_open after the round closed and keeps the entry", func(t *testing.T) {
		roundID, clubID, _ := e.fullClub(t, 1, 0, 0)
		studentID := seattest.CreateStudent(t, e.pool, 1)
		e.join(t, studentID, clubID)
		seattest.MoveWindow(t, e.pool, roundID, -7_200, -60)

		if got := e.leave(t, studentID).code(t); got != "round_not_open" {
			t.Errorf("got %s", got)
		}
		wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), []int{studentID})
	})

	e.run(t, "answers 409 round_not_open when the grade has no round at all", func(t *testing.T) {
		if got := e.leave(t, seattest.CreateStudent(t, e.pool, 6)).code(t); got != "round_not_open" {
			t.Errorf("got %s", got)
		}
	})

	e.run(t, "answers 403 student_profile_missing without a profile (leave)", func(t *testing.T) {
		wantCode(t, e.leave(t, seattest.CreateUser(t, e.pool, "student")), http.StatusForbidden,
			"student_profile_missing")
	})

	// idempotency
	e.run(t, "replays a join sent again with its key: 200, same body, no second event", func(t *testing.T) {
		_, clubID, _ := e.fullClub(t, 1, 0, 0)
		studentID := seattest.CreateStudent(t, e.pool, 1)
		key := seattest.NewKey(t)
		first := e.join(t, studentID, clubID, key)

		replay := e.join(t, studentID, clubID, key)

		if replay.status != http.StatusOK || replay.body != first.body {
			t.Errorf("replay %d %s, first %s", replay.status, replay.body, first.body)
		}
		if n := len(seattest.EventsOfType(t, e.pool, "waitlist_join")); n != 1 {
			t.Errorf("%d joins", n)
		}
	})

	e.run(t, "answers a replayed join with the entry now, after the student left", func(t *testing.T) {
		_, clubID, _ := e.fullClub(t, 1, 0, 0)
		studentID := seattest.CreateStudent(t, e.pool, 1)
		key := seattest.NewKey(t)
		e.join(t, studentID, clubID, key)
		e.leave(t, studentID)

		replay := e.join(t, studentID, clubID, key)

		if replay.status != http.StatusOK || waitlistOf(t, replay) != nil {
			t.Errorf("got %d %s", replay.status, replay.body)
		}
		wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), nil)
	})

	e.run(t, "replays a leave sent again with its key, even after the round closed", func(t *testing.T) {
		roundID, clubID, _ := e.fullClub(t, 1, 0, 0)
		studentID := seattest.CreateStudent(t, e.pool, 1)
		e.join(t, studentID, clubID)
		key := seattest.NewKey(t)
		e.leave(t, studentID, key)
		seattest.MoveWindow(t, e.pool, roundID, -7_200, -60)

		replay := e.leave(t, studentID, key)

		if replay.status != http.StatusOK || replay.body != `{"waitlist":null,"adminChange":null}` {
			t.Errorf("got %d %s", replay.status, replay.body)
		}
		if n := len(seattest.EventsOfType(t, e.pool, "waitlist_leave")); n != 1 {
			t.Errorf("%d leaves", n)
		}
	})

	e.run(t, "answers 409 idempotency_key_reused for the key of a join sent for another club", func(t *testing.T) {
		roundID, clubID, _ := e.fullClub(t, 1, 0, 0)
		_, otherClub, _ := e.fullClub(t, 1, roundID, 0)
		studentID := seattest.CreateStudent(t, e.pool, 1)
		key := seattest.NewKey(t)
		e.join(t, studentID, clubID, key)

		wantCode(t, e.join(t, studentID, otherClub, key), http.StatusConflict, "idempotency_key_reused")
		wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), []int{studentID})
	})

	for _, action := range []string{"register", "change", "cancel", "leave"} {
		e.run(t, "answers 409 idempotency_key_reused to a "+action+" that reuses a join key", func(t *testing.T) {
			roundID, clubID, _ := e.fullClub(t, 1, 0, 0)
			freeClub := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
			studentID := seattest.CreateStudent(t, e.pool, 1)
			key := seattest.NewKey(t)
			e.join(t, studentID, clubID, key)

			var response seatAnswer
			switch action {
			case "register":
				response = e.register(t, studentID, freeClub, key)
			case "change":
				response = e.change(t, studentID, freeClub, key)
			case "cancel":
				response = e.cancel(t, studentID, key)
			default:
				response = e.leave(t, studentID, key)
			}

			if got := response.code(t); got != "idempotency_key_reused" {
				t.Errorf("got %s", got)
			}
			wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), []int{studentID})
		})
	}

	for _, action := range []string{"register", "leave"} {
		e.run(t, "answers 409 idempotency_key_reused to a join that reuses a "+action+" key", func(t *testing.T) {
			roundID, clubID, _ := e.fullClub(t, 1, 0, 0)
			studentID := seattest.CreateStudent(t, e.pool, 1)
			key := seattest.NewKey(t)
			if action == "register" {
				e.register(t, studentID, seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
					seattest.ClubOptions{}), key)
			} else {
				e.join(t, studentID, clubID)
				e.leave(t, studentID, key)
			}

			if got := e.join(t, studentID, clubID, key).code(t); got != "idempotency_key_reused" {
				t.Errorf("got %s", got)
			}
			wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), nil)
		})
	}

	e.run(t, "records nothing for a refused join, so its key can be retried", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Name: waitlistClubName, Capacity: seattest.Capacity(1)})
		studentID := seattest.CreateStudent(t, e.pool, 1)
		key := seattest.NewKey(t)
		if got := e.join(t, studentID, clubID, key).code(t); got != "waitlist_not_needed" {
			t.Fatalf("first: %s", got)
		}
		seattest.SeatStudent(t, e.pool, seattest.CreateStudent(t, e.pool, 1), clubID)

		if got := e.join(t, studentID, clubID, key).status; got != http.StatusOK {
			t.Errorf("retry %d", got)
		}
		wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), []int{studentID})
	})

	// promotion
	e.run(t, "gives a freed seat to the oldest waiter, logged as the canceller with no key", func(t *testing.T) {
		roundID, clubID, holders := e.fullClub(t, 1, 0, 0)
		students := seattest.CreateStudents(t, e.pool, 2, seattest.StudentOptions{})
		first, second := students[0], students[1]
		e.joinAll(t, students, clubID)
		canceller := holders[0]

		response := e.cancel(t, canceller)

		if response.view(t).Registration != nil {
			t.Errorf("got %s", response.body)
		}
		wantInts(t, "first held", seattest.HeldClubs(t, e.pool, first), []int{clubID})
		wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), []int{second})
		if s := seattest.StoredSeats(t, e.pool, clubID); s != (seattest.Seats{Registered: 1, Capacity: 1, Rows: 1}) {
			t.Errorf("seats %+v", s)
		}
		promotes := seattest.EventsOfType(t, e.pool, "waitlist_promote")
		if len(promotes) != 1 || promotes[0].RoundID != roundID {
			t.Fatalf("promotes %+v", promotes)
		}
		wantEvent(t, promotes[0], "waitlist_promote", first, clubID, nil, canceller, nil)
	})

	e.run(t, "moves a waiter who holds another club atomically and frees that seat", func(t *testing.T) {
		roundID, clubID, holders := e.fullClub(t, 1, 0, 0)
		otherClub := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Capacity: seattest.Capacity(5)})
		studentID := seattest.CreateStudent(t, e.pool, 1)
		seattest.SeatStudent(t, e.pool, studentID, otherClub)
		e.join(t, studentID, clubID)

		e.cancel(t, holders[0])

		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), []int{clubID})
		wantSeats(t, seattest.StoredSeats(t, e.pool, otherClub), 0, 0)
		promotes := seattest.EventsOfType(t, e.pool, "waitlist_promote")
		if len(promotes) != 1 || promotes[0].StudentID != studentID || *promotes[0].ClubID != clubID ||
			!equalPtr(promotes[0].FromClubID, &otherClub) {
			t.Errorf("promotes %+v", promotes)
		}
	})

	// README Phase 2 required test 3.
	e.run(t, "cascades: B frees, its oldest waiter moves over from C, and C goes to its own waiter", func(t *testing.T) {
		roundID, clubB, holders := e.fullClub(t, 1, 0, 0)
		_, clubC, cHolders := e.fullClub(t, 1, roundID, 0)
		fromC := cHolders[0]
		waitingForC := seattest.CreateStudent(t, e.pool, 1)
		e.join(t, fromC, clubB)
		e.join(t, waitingForC, clubC)
		canceller := holders[0]

		e.cancel(t, canceller)

		promotes := seattest.EventsOfType(t, e.pool, "waitlist_promote")
		if len(promotes) != 2 {
			t.Fatalf("promotes %+v", promotes)
		}
		wantEvent(t, promotes[0], "waitlist_promote", fromC, clubB, &clubC, canceller, nil)
		wantEvent(t, promotes[1], "waitlist_promote", waitingForC, clubC, nil, canceller, nil)
		wantInts(t, "fromC held", seattest.HeldClubs(t, e.pool, fromC), []int{clubB})
		wantInts(t, "waitingForC held", seattest.HeldClubs(t, e.pool, waitingForC), []int{clubC})
		for _, clubID := range []int{clubB, clubC} {
			if s := seattest.StoredSeats(t, e.pool, clubID); s != (seattest.Seats{Registered: 1, Capacity: 1, Rows: 1}) {
				t.Errorf("club %d seats %+v", clubID, s)
			}
			wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), nil)
		}
	})

	e.run(t, "promotes the waiters of the club a student changed out of", func(t *testing.T) {
		roundID, clubID, holders := e.fullClub(t, 1, 0, 0)
		freeClub := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		waiting := seattest.CreateStudent(t, e.pool, 1)
		e.join(t, waiting, clubID)
		mover := holders[0]

		response := e.change(t, mover, freeClub)

		if reg := registrationOf(t, response); reg.Club.ID != freeClub || reg.PromotedFromWaitlist {
			t.Errorf("got %s", response.body)
		}
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, waiting), []int{clubID})
		promotes := seattest.EventsOfType(t, e.pool, "waitlist_promote")
		if len(promotes) != 1 || promotes[0].StudentID != waiting || promotes[0].ActorID != mover ||
			promotes[0].Key != nil {
			t.Errorf("promotes %+v", promotes)
		}
	})

	e.run(t, "answers a cancel with the club its own cascade gave the canceller", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		clubY := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Capacity: seattest.Capacity(1)})
		clubW := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Name: otherClubName, Capacity: seattest.Capacity(1)})
		students := seattest.CreateStudents(t, e.pool, 2, seattest.StudentOptions{})
		actor, partner := students[0], students[1]
		seattest.SeatStudent(t, e.pool, actor, clubY)
		seattest.SeatStudent(t, e.pool, partner, clubW)
		e.join(t, actor, clubW)
		e.join(t, partner, clubY)

		response := e.cancel(t, actor)

		reg := registrationOf(t, response)
		if response.status != http.StatusOK || reg.Club.ID != clubW || reg.Club.Name != otherClubName ||
			!reg.PromotedFromWaitlist {
			t.Errorf("got %d %s", response.status, response.body)
		}
		wantInts(t, "partner held", seattest.HeldClubs(t, e.pool, partner), []int{clubY})
		wantInts(t, "actor held", seattest.HeldClubs(t, e.pool, actor), []int{clubW})
	})

	e.run(t, "answers a change with the club its own cascade gave the student", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		one := seattest.ClubOptions{Capacity: seattest.Capacity(1)}
		clubY := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), one)
		clubW := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), one)
		clubZ := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), one)
		students := seattest.CreateStudents(t, e.pool, 2, seattest.StudentOptions{})
		actor, partner := students[0], students[1]
		seattest.SeatStudent(t, e.pool, actor, clubY)
		seattest.SeatStudent(t, e.pool, partner, clubW)
		e.join(t, actor, clubW)
		e.join(t, partner, clubY)

		response := e.change(t, actor, clubZ)

		if reg := registrationOf(t, response); reg.Club.ID != clubW || !reg.PromotedFromWaitlist {
			t.Errorf("got %s", response.body)
		}
		wantSeats(t, seattest.StoredSeats(t, e.pool, clubZ), 0, 0)
		promotes := seattest.EventsOfType(t, e.pool, "waitlist_promote")
		if len(promotes) != 2 ||
			promotes[0].StudentID != partner || *promotes[0].ClubID != clubY || !equalPtr(promotes[0].FromClubID, &clubW) ||
			promotes[1].StudentID != actor || *promotes[1].ClubID != clubW || !equalPtr(promotes[1].FromClubID, &clubZ) {
			t.Errorf("promotes %+v", promotes)
		}
	})

	e.run(t, "ends a cycle of two holders each waiting for the other's club", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		clubX := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Capacity: seattest.Capacity(2)})
		clubY := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Capacity: seattest.Capacity(1)})
		students := seattest.CreateStudents(t, e.pool, 3, seattest.StudentOptions{})
		inX, inY, canceller := students[0], students[1], students[2]
		seattest.SeatStudent(t, e.pool, inX, clubX)
		seattest.SeatStudent(t, e.pool, canceller, clubX)
		seattest.SeatStudent(t, e.pool, inY, clubY)
		e.join(t, inX, clubY)
		e.join(t, inY, clubX)

		e.cancel(t, canceller)

		wantInts(t, "inY held", seattest.HeldClubs(t, e.pool, inY), []int{clubX})
		wantInts(t, "inX held", seattest.HeldClubs(t, e.pool, inX), []int{clubY})
		if s := seattest.StoredSeats(t, e.pool, clubX); s != (seattest.Seats{Registered: 1, Capacity: 2, Rows: 1}) {
			t.Errorf("X seats %+v", s)
		}
		if s := seattest.StoredSeats(t, e.pool, clubY); s != (seattest.Seats{Registered: 1, Capacity: 1, Rows: 1}) {
			t.Errorf("Y seats %+v", s)
		}
		if n := len(seattest.EventsOfType(t, e.pool, "waitlist_promote")); n != 2 {
			t.Errorf("%d promotes", n)
		}
	})

	e.run(t, "moves the rest of the queue up when the head is promoted", func(t *testing.T) {
		_, clubID, holders := e.fullClub(t, 1, 0, 0)
		waiters := seattest.CreateStudents(t, e.pool, 3, seattest.StudentOptions{})
		e.joinAll(t, waiters, clubID)

		e.cancel(t, holders[0])

		var positions []int
		for _, studentID := range waiters {
			if w := e.readRound(t, studentID).Waitlist; w != nil {
				positions = append(positions, w.Position)
			} else {
				positions = append(positions, 0)
			}
		}
		wantInts(t, "positions", positions, []int{0, 1, 2})
	})

	e.run(t, "promotes nobody once the round has closed", func(t *testing.T) {
		roundID, clubID, holders := e.fullClub(t, 1, 0, 0)
		waiting := seattest.CreateStudent(t, e.pool, 1)
		e.join(t, waiting, clubID)
		seattest.MoveWindow(t, e.pool, roundID, -7_200, -60)
		mustExec(t, e.pool, "UPDATE clubs SET capacity = 2 WHERE id = $1", clubID)

		promotions := promoteUnderLock(t, e.pool, roundID, holders[0])

		if len(promotions) != 0 {
			t.Errorf("promotions %+v", promotions)
		}
		wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), []int{waiting})
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, waiting), nil)
	})

	e.run(t, "promotes into a club that has room by the same engine while the round is open", func(t *testing.T) {
		roundID, clubID, holders := e.fullClub(t, 1, 0, 0)
		waiting := seattest.CreateStudent(t, e.pool, 1)
		e.join(t, waiting, clubID)
		mustExec(t, e.pool, "UPDATE clubs SET capacity = 2 WHERE id = $1", clubID)

		promotions := promoteUnderLock(t, e.pool, roundID, holders[0])

		if len(promotions) != 1 || promotions[0] != (seat.Promotion{StudentID: waiting, ClubID: clubID}) {
			t.Errorf("promotions %+v", promotions)
		}
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, waiting), []int{clubID})
	})

	e.run(t, "promotes across clubs in the order the waiters joined", func(t *testing.T) {
		roundID, clubX, holders := e.fullClub(t, 1, 0, 0)
		_, clubY, _ := e.fullClub(t, 1, roundID, 0)
		students := seattest.CreateStudents(t, e.pool, 2, seattest.StudentOptions{})
		first, second := students[0], students[1]
		e.join(t, first, clubY)
		e.join(t, second, clubX)
		mustExec(t, e.pool, "UPDATE clubs SET capacity = 2 WHERE id = ANY($1)", []int{clubX, clubY})

		promotions := promoteUnderLock(t, e.pool, roundID, holders[0])

		if !slices.Equal(promotions, []seat.Promotion{{StudentID: first, ClubID: clubY},
			{StudentID: second, ClubID: clubX}}) {
			t.Errorf("promotions %+v", promotions)
		}
	})

	e.run(t, "does not promote on a refused cancel", func(t *testing.T) {
		_, clubID, _ := e.fullClub(t, 1, 0, 0)
		waiting := seattest.CreateStudent(t, e.pool, 1)
		e.join(t, waiting, clubID)

		if got := e.cancel(t, seattest.CreateStudent(t, e.pool, 1)).code(t); got != "not_registered" {
			t.Errorf("got %s", got)
		}
		wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), []int{waiting})
	})

	// no jumping the queue
	e.run(t, "answers 409 club_full to a register for a club with a free seat and a waitlist", func(t *testing.T) {
		roundID, clubID, _ := e.fullClub(t, 1, 0, 0)
		mustExec(t, e.pool, "UPDATE clubs SET capacity = 2 WHERE id = $1", clubID)
		waiting := seattest.CreateStudent(t, e.pool, 1)
		seattest.AddWaitingDirectly(t, e.pool, roundID, clubID, waiting)
		studentID := seattest.CreateStudent(t, e.pool, 1)

		if got := e.register(t, studentID, clubID).code(t); got != "club_full" {
			t.Errorf("got %s", got)
		}
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), nil)
		if s := seattest.StoredSeats(t, e.pool, clubID); s.Registered != 1 || s.Capacity != 2 {
			t.Errorf("seats %+v", s)
		}
		if got := e.leave(t, waiting).status; got != http.StatusOK {
			t.Errorf("leave %d", got)
		}
	})

	e.run(t, "answers 409 club_full to a change into a club with a free seat and a waitlist", func(t *testing.T) {
		roundID, clubID, _ := e.fullClub(t, 1, 0, 0)
		mustExec(t, e.pool, "UPDATE clubs SET capacity = 2 WHERE id = $1", clubID)
		fromClub := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		students := seattest.CreateStudents(t, e.pool, 2, seattest.StudentOptions{})
		waiting, studentID := students[0], students[1]
		seattest.AddWaitingDirectly(t, e.pool, roundID, clubID, waiting)
		seattest.SeatStudent(t, e.pool, studentID, fromClub)

		if got := e.change(t, studentID, clubID).code(t); got != "club_full" {
			t.Errorf("got %s", got)
		}
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), []int{fromClub})
		if got := e.leave(t, waiting).status; got != http.StatusOK {
			t.Errorf("leave %d", got)
		}
	})

	// reads
	e.run(t, "shows the student's entry with its place in GET /api/student/round and /clubs", func(t *testing.T) {
		_, clubID, _ := e.fullClub(t, 1, 0, 0)
		students := seattest.CreateStudents(t, e.pool, 2, seattest.StudentOptions{})
		e.join(t, students[0], clubID)
		joined := waitlistOf(t, e.join(t, students[1], clubID))

		round := e.readRound(t, students[1])
		clubs := e.readClubs(t, students[1])

		if round.Waitlist == nil || *round.Waitlist != *joined || round.Waitlist.Club.ID != clubID ||
			round.Waitlist.Club.Name != waitlistClubName || round.Waitlist.Position != 2 {
			t.Errorf("round waitlist %+v, joined %+v", round.Waitlist, joined)
		}
		if clubs.Waitlist == nil || *clubs.Waitlist != *joined {
			t.Errorf("clubs waitlist %+v", clubs.Waitlist)
		}
	})

	e.run(t, "counts the queue of every club, without saying who is on it", func(t *testing.T) {
		roundID, clubID, _ := e.fullClub(t, 1, 0, 0)
		freeClub := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		e.joinAll(t, seattest.CreateStudents(t, e.pool, 3, seattest.StudentOptions{}), clubID)

		clubs := e.readClubs(t, seattest.CreateStudent(t, e.pool, 1))

		if clubs.Waitlist != nil {
			t.Errorf("waitlist %+v", clubs.Waitlist)
		}
		counts := map[int]int{}
		for _, c := range clubs.Clubs {
			counts[c.ID] = c.WaitlistCount
		}
		if counts[clubID] != 3 || counts[freeClub] != 0 {
			t.Errorf("counts %v", counts)
		}
	})

	e.run(t, "marks a seat obtained by promotion until the student moves it themselves", func(t *testing.T) {
		roundID, clubID, holders := e.fullClub(t, 1, 0, 0)
		freeClub := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		studentID := seattest.CreateStudent(t, e.pool, 1)
		e.join(t, studentID, clubID)
		e.cancel(t, holders[0])

		promoted := e.readRound(t, studentID)
		changed := registrationOf(t, e.change(t, studentID, freeClub))

		if promoted.Registration == nil || promoted.Registration.Club.ID != clubID ||
			!promoted.Registration.PromotedFromWaitlist || promoted.Waitlist != nil {
			t.Errorf("promoted %+v %+v", promoted.Registration, promoted.Waitlist)
		}
		if changed.Club.ID != freeClub || changed.PromotedFromWaitlist {
			t.Errorf("changed %+v", changed)
		}
		if reg := e.readRound(t, studentID).Registration; reg == nil || reg.PromotedFromWaitlist {
			t.Errorf("after change %+v", reg)
		}
	})

	e.run(t, "keeps the promotion mark through a later waitlist join", func(t *testing.T) {
		roundID, clubID, holders := e.fullClub(t, 1, 0, 0)
		_, otherFull, _ := e.fullClub(t, 1, roundID, 0)
		studentID := seattest.CreateStudent(t, e.pool, 1)
		e.join(t, studentID, clubID)
		e.cancel(t, holders[0])

		e.join(t, studentID, otherFull)

		if reg := e.readRound(t, studentID).Registration; reg == nil || !reg.PromotedFromWaitlist {
			t.Errorf("registration %+v", reg)
		}
	})

	// access control and validation
	for _, url := range []string{waitlistURL, leaveURL} {
		e.run(t, url+" requires a session", func(t *testing.T) {
			response := e.raw(t, http.MethodPost, url, 0, "",
				`{"clubId":1,"idempotencyKey":"`+seattest.NewKey(t)+`"}`, "application/json")

			wantCode(t, response, http.StatusUnauthorized, "unauthorized")
		})

		e.run(t, url+" forbids an admin", func(t *testing.T) {
			admin := seattest.CreateUser(t, e.pool, "admin")

			response := e.raw(t, http.MethodPost, url, admin, auth.RoleAdmin, `{"unexpected":true}`,
				"application/json")

			wantCode(t, response, http.StatusForbidden, "forbidden")
		})
	}

	e.run(t, "stays closed until the first password change", func(t *testing.T) {
		_, clubID, _ := e.fullClub(t, 1, 0, 0)
		pending := seattest.CreateStudents(t, e.pool, 1, seattest.StudentOptions{MustChangePassword: true})[0]

		wantCode(t, e.join(t, pending, clubID), http.StatusForbidden, "password_change_required")
	})

	e.run(t, "answers 403 student_profile_missing to a join without a profile", func(t *testing.T) {
		_, clubID, _ := e.fullClub(t, 1, 0, 0)

		wantCode(t, e.join(t, seattest.CreateUser(t, e.pool, "student"), clubID), http.StatusForbidden,
			"student_profile_missing")
	})

	for _, tc := range []struct {
		label  string
		change func(map[string]any)
	}{
		{"a studentId", func(b map[string]any) { b["studentId"] = 1 }},
		{"a roundId", func(b map[string]any) { b["roundId"] = 1 }},
		{"no key", func(b map[string]any) { delete(b, "idempotencyKey") }},
		{"no clubId", func(b map[string]any) { delete(b, "clubId") }},
		{"a clubId as text", func(b map[string]any) { b["clubId"] = "1" }},
	} {
		e.run(t, "rejects a join with "+tc.label+" with 400 and writes nothing", func(t *testing.T) {
			_, clubID, _ := e.fullClub(t, 1, 0, 0)
			studentID := seattest.CreateStudent(t, e.pool, 1)
			body := clubBody(clubID, seattest.NewKey(t))
			tc.change(body)

			wantCode(t, e.sendInTurn(t, http.MethodPost, waitlistURL, studentID, body), http.StatusBadRequest,
				"validation_error")
			wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), nil)
		})
	}

	for _, tc := range []struct {
		label  string
		change func(map[string]any)
	}{
		{"a clubId", func(b map[string]any) { b["clubId"] = 1 }},
		{"a studentId", func(b map[string]any) { b["studentId"] = 1 }},
		{"no key", func(b map[string]any) { delete(b, "idempotencyKey") }},
	} {
		e.run(t, "rejects a leave with "+tc.label+" with 400", func(t *testing.T) {
			_, clubID, _ := e.fullClub(t, 1, 0, 0)
			studentID := seattest.CreateStudent(t, e.pool, 1)
			e.join(t, studentID, clubID)
			body := keyBody(seattest.NewKey(t))
			tc.change(body)

			if got := e.sendInTurn(t, http.MethodPost, leaveURL, studentID, body).status; got != http.StatusBadRequest {
				t.Errorf("got %d", got)
			}
			wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), []int{studentID})
		})
	}

	for _, url := range []string{waitlistURL, leaveURL} {
		e.run(t, url+" accepts JSON only", func(t *testing.T) {
			_, clubID, _ := e.fullClub(t, 1, 0, 0)
			studentID := seattest.CreateStudent(t, e.pool, 1)
			seattest.TakeTurnFor(t, e.pool, studentID, url, e.queue)

			response := e.raw(t, http.MethodPost, url, studentID, auth.RoleStudent,
				"clubId="+strconv.Itoa(clubID)+"&idempotencyKey="+seattest.NewKey(t),
				"application/x-www-form-urlencoded")

			if response.status != http.StatusUnsupportedMediaType {
				t.Errorf("got %d", response.status)
			}
			wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), nil)
		})
	}

	e.run(t, "shares the rate limit with register, change and cancel", func(t *testing.T) {
		_, clubID, _ := e.fullClub(t, 1, 0, 0)
		studentID := seattest.CreateStudent(t, e.pool, 1)
		attempts := make([]seatAnswer, 30)
		var wg sync.WaitGroup
		for i := range attempts {
			wg.Go(func() { attempts[i] = e.register(t, studentID, unknownID) })
		}
		wg.Wait()
		for _, a := range attempts {
			if a.status != http.StatusNotFound {
				t.Fatalf("attempt %d %s", a.status, a.body)
			}
		}

		limited := e.join(t, studentID, clubID)
		limitedLeave := e.leave(t, studentID)

		wantCode(t, limited, http.StatusTooManyRequests, "rate_limited")
		if limitedLeave.status != http.StatusTooManyRequests {
			t.Errorf("leave %d", limitedLeave.status)
		}
		wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), nil)
	})

	e.run(t, "logs ids and outcomes, never a student or club name", func(t *testing.T) {
		roundID, clubID, holders := e.fullClub(t, 1, 0, 0)
		_, otherClub, _ := e.fullClub(t, 1, roundID, 0)
		students := seattest.CreateStudents(t, e.pool, 2, seattest.StudentOptions{})
		studentID, refused := students[0], students[1]
		e.join(t, studentID, clubID)
		e.join(t, studentID, otherClub)
		e.join(t, studentID, otherClub)
		e.leave(t, refused)
		e.join(t, refused, clubID)
		e.cancel(t, holders[0])
		e.leave(t, studentID)

		entries := e.logEntries(t)
		for _, want := range []map[string]any{
			{"msg": "student waitlist join", "studentId": studentID, "roundId": roundID, "clubId": otherClub,
				"fromClubId": clubID, "outcome": "waitlisted"},
			{"msg": "student waitlist join", "outcome": "already_waiting"},
			{"msg": "student waitlist leave refused", "studentId": refused, "outcome": "not_waitlisted"},
			{"msg": "student cancel", "studentId": holders[0], "outcome": "cancelled", "promoted": 1,
				"promotions": []map[string]any{{"studentId": refused, "clubId": clubID, "fromClubId": nil}}},
			{"msg": "student waitlist leave", "studentId": studentID, "clubId": otherClub,
				"outcome": "left_waitlist"},
		} {
			if !hasLogEntry(entries, want) {
				t.Errorf("no log line %v in\n%s", want, e.app.logs)
			}
		}
		log := e.app.logs.String()
		for _, secret := range []string{seattest.StudentName, waitlistClubName} {
			if strings.Contains(log, secret) {
				t.Errorf("the log has %q", secret)
			}
		}
	})
}
