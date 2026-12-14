package httpapi

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/auth"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/queue"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seattest"
)

// Ported case by case from apps/api/test/queue.test.ts: the queue in front of a round (README
// Phase 3 Q1), join, heartbeat, done and the read, through the whole handler. Time is the DB
// clock, so cases rewind ticket rows instead of waiting. Every case ends with the registration
// and the queue invariants.

const (
	queueURL     = "/api/student/queue"
	joinURL      = queueURL + "/join"
	heartbeatURL = queueURL + "/heartbeat"
	doneURL      = queueURL + "/done"
)

var queueWriteURLs = []string{joinURL, heartbeatURL, doneURL}

// isoTime is toISOString()'s exact format.
var isoTime = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z$`)

type ticketView struct {
	Status        string  `json:"status"`
	Position      *int    `json:"position"`
	AdmittedUntil *string `json:"admittedUntil"`
	SecondsLeft   *int    `json:"secondsLeft"`
}

type queueView struct {
	Round  *roundView  `json:"round"`
	Ticket *ticketView `json:"ticket"`
}

// queueOf is a 200 answer of the queue, checked against queueTicketSchema: the ticket has exactly
// the keys of its status, in that order.
func queueOf(t testing.TB, a seatAnswer) queueView {
	t.Helper()
	if a.status != http.StatusOK {
		t.Fatalf("want 200, got %d %s", a.status, a.body)
	}
	var v queueView
	if err := json.Unmarshal([]byte(a.body), &v); err != nil {
		t.Fatalf("%s: %v", a.body, err)
	}
	if v.Ticket != nil {
		var keys struct {
			Ticket json.RawMessage `json:"ticket"`
		}
		if err := json.Unmarshal([]byte(a.body), &keys); err != nil {
			t.Fatal(err)
		}
		if want := wantTicketShape(t, *v.Ticket); string(keys.Ticket) != want {
			t.Errorf("ticket %s, want the shape %s", keys.Ticket, want)
		}
	}
	return v
}

func wantTicketShape(t testing.TB, v ticketView) string {
	t.Helper()
	switch v.Status {
	case "waiting":
		if v.Position == nil || *v.Position < 1 {
			return "a positive position"
		}
		return fmt.Sprintf(`{"status":"waiting","position":%d}`, *v.Position)
	case "admitted":
		if v.AdmittedUntil == nil || !isoTime.MatchString(*v.AdmittedUntil) || v.SecondsLeft == nil ||
			*v.SecondsLeft < 0 {
			return "admittedUntil as toISOString() and a secondsLeft of 0 or more"
		}
		return fmt.Sprintf(`{"status":"admitted","admittedUntil":"%s","secondsLeft":%d}`,
			*v.AdmittedUntil, *v.SecondsLeft)
	case "expired", "done":
		return `{"status":"` + v.Status + `"}`
	}
	return "a known status"
}

// ticketOf is the answer's ticket in short: "waiting 2", "admitted", "expired", "done", or "null".
func ticketOf(t testing.TB, a seatAnswer) string {
	t.Helper()
	ticket := queueOf(t, a).Ticket
	switch {
	case ticket == nil:
		return "null"
	case ticket.Status == "waiting":
		return fmt.Sprintf("waiting %d", *ticket.Position)
	}
	return ticket.Status
}

func waitingAt(position int) string { return fmt.Sprintf("waiting %d", position) }

func (e *seatEnv) queuePost(t testing.TB, url string, studentID int) seatAnswer {
	t.Helper()
	return e.send(t, http.MethodPost, url, studentID, map[string]any{})
}

func (e *seatEnv) queueJoin(t testing.TB, studentID int) seatAnswer {
	t.Helper()
	return e.queuePost(t, joinURL, studentID)
}

func (e *seatEnv) heartbeat(t testing.TB, studentID int) seatAnswer {
	t.Helper()
	return e.queuePost(t, heartbeatURL, studentID)
}

func (e *seatEnv) done(t testing.TB, studentID int) seatAnswer {
	t.Helper()
	return e.queuePost(t, doneURL, studentID)
}

func (e *seatEnv) readQueue(t testing.TB, studentID int) seatAnswer {
	t.Helper()
	return e.send(t, http.MethodGet, queueURL, studentID, nil)
}

// queueOfStudents is an open round of grade 1 with maxActive and count students who joined in
// this order.
func (e *seatEnv) queueOfStudents(t *testing.T, count, maxActive int) (roundID int, students []int) {
	t.Helper()
	roundID = seattest.CreateOpenRound(t, e.pool, 1)
	seattest.SetMaxActive(t, e.pool, roundID, &maxActive)
	students = seattest.CreateStudents(t, e.pool, count, seattest.StudentOptions{})
	for _, id := range students {
		if a := e.queueJoin(t, id); a.status != http.StatusOK {
			t.Fatalf("join of student %d: %d %s", id, a.status, a.body)
		}
	}
	return roundID, students
}

type storedTicket struct {
	status     string
	lastSeenAt time.Time
	admittedAt *time.Time
}

// storedRow is the student's latest ticket as stored.
func (e *seatEnv) storedRow(t testing.TB, studentID int) storedTicket {
	t.Helper()
	var s storedTicket
	if err := e.pool.QueryRow(t.Context(), `SELECT status, last_seen_at, admitted_at FROM queue_tickets
     WHERE student_id = $1 ORDER BY created_at DESC, id DESC LIMIT 1`, studentID).
		Scan(&s.status, &s.lastSeenAt, &s.admittedAt); err != nil {
		t.Fatal(err)
	}
	return s
}

// ticketStatuses are the student's tickets' statuses in queue order.
func (e *seatEnv) ticketStatuses(t testing.TB, studentID int) []string {
	t.Helper()
	return stringColumn(t, e.pool, `SELECT status FROM queue_tickets WHERE student_id = $1
     ORDER BY created_at, id`, studentID)
}

func (e *seatEnv) statusCounts(t testing.TB, roundID int) map[string]int {
	t.Helper()
	counts := map[string]int{}
	for _, status := range stringColumn(t, e.pool,
		"SELECT status FROM queue_tickets WHERE round_id = $1", roundID) {
		counts[status]++
	}
	return counts
}

func (e *seatEnv) rewind(t testing.TB, studentIDs []int, lastSeenSeconds, admittedSeconds int) {
	t.Helper()
	seattest.RewindTickets(t, e.pg.OwnerURL(), studentIDs, lastSeenSeconds, admittedSeconds)
}

func wantStrings(t testing.TB, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s %q, want %q", what, got, want)
	}
}

func wantStatusCounts(t testing.TB, got, want map[string]int) {
	t.Helper()
	if !maps.Equal(got, want) {
		t.Errorf("tickets %v, want %v", got, want)
	}
}

func TestStudentQueue(t *testing.T) {
	e := newSeatEnv(t)
	e.queueChecks = true
	idle := int(config.DefaultQueue.IdleTimeout / time.Second)
	ttl := int(config.DefaultQueue.AdmissionTTL / time.Second)

	// POST /api/student/queue/join

	e.run(t, "join admits the student at once when the round has room, until the admission TTL", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		studentID := seattest.CreateStudent(t, e.pool, 1)

		v := queueOf(t, e.queueJoin(t, studentID))

		stored := e.storedRow(t, studentID)
		if stored.status != "admitted" || stored.admittedAt == nil {
			t.Fatalf("stored %+v", stored)
		}
		if v.Round == nil || v.Round.ID != roundID || v.Round.Status != "open" {
			t.Errorf("round %+v", v.Round)
		}
		wantUntil := stored.admittedAt.Add(time.Duration(ttl) * time.Second).UTC().Truncate(time.Millisecond).
			Format("2006-01-02T15:04:05.000Z")
		if v.Ticket == nil || v.Ticket.Status != "admitted" || *v.Ticket.AdmittedUntil != wantUntil {
			t.Errorf("ticket %+v, want admitted until %s", v.Ticket, wantUntil)
		}
	})

	e.run(t, "join queues the students beyond max_active in join order, positions counting from 1", func(t *testing.T) {
		_, students := e.queueOfStudents(t, 5, 2)

		got := make([]string, len(students))
		for i, id := range students {
			got[i] = ticketOf(t, e.readQueue(t, id))
		}

		wantStrings(t, "tickets", got, []string{"admitted", "admitted", waitingAt(1), waitingAt(2), waitingAt(3)})
	})

	e.run(t, "join answers a repeated join with the live ticket and writes no second one", func(t *testing.T) {
		_, students := e.queueOfStudents(t, 2, 1)

		a := e.queueJoin(t, students[1])

		if got := ticketOf(t, a); got != waitingAt(1) {
			t.Errorf("ticket %s", got)
		}
		wantStrings(t, "tickets", e.ticketStatuses(t, students[1]), []string{"waiting"})
	})

	e.run(t, "join answers a repeated join with the live ticket even after the round closed", func(t *testing.T) {
		roundID, students := e.queueOfStudents(t, 1, 1)
		seattest.MoveWindow(t, e.pool, roundID, -7_200, -60)

		a := e.queueJoin(t, students[0])

		if got := ticketOf(t, a); got != "admitted" {
			t.Errorf("ticket %s", got)
		}
		wantStrings(t, "tickets", e.ticketStatuses(t, students[0]), []string{"admitted"})
	})

	for _, tc := range []struct {
		state  string
		create func(t *testing.T) int
	}{
		{"upcoming", func(t *testing.T) int { return seattest.CreateUpcomingRound(t, e.pool, 1) }},
		{"closed", func(t *testing.T) int { return seattest.CreateClosedRound(t, e.pool, 1, 60) }},
	} {
		e.run(t, "join refuses to queue for an "+tc.state+" round", func(t *testing.T) {
			tc.create(t)
			studentID := seattest.CreateStudent(t, e.pool, 1)

			a := e.queueJoin(t, studentID)

			wantCode(t, a, http.StatusConflict, "round_not_open")
			wantStrings(t, "tickets", e.ticketStatuses(t, studentID), nil)
		})
	}

	e.run(t, "join refuses to queue when the grade has no round at all", func(t *testing.T) {
		seattest.CreateOpenRound(t, e.pool, 2)
		studentID := seattest.CreateStudent(t, e.pool, 1)

		wantCode(t, e.queueJoin(t, studentID), http.StatusConflict, "round_not_open")
	})

	e.run(t, "join queues for the round the student is shown, never another grade or round", func(t *testing.T) {
		seattest.CreateOpenRound(t, e.pool, 2)
		seattest.CreateUpcomingRound(t, e.pool, 1)
		open := seattest.CreateOpenRound(t, e.pool, 1)
		studentID := seattest.CreateStudent(t, e.pool, 1)

		e.queueJoin(t, studentID)

		wantInts(t, "rounds", seattest.IntColumn(t, e.pool,
			"SELECT round_id FROM queue_tickets WHERE student_id = $1", studentID), []int{open})
	})

	e.run(t, "join sends a student whose ticket expired to the back with a new ticket", func(t *testing.T) {
		_, students := e.queueOfStudents(t, 3, 1)
		second, third := students[1], students[2]
		e.rewind(t, []int{second}, idle+1, 0)

		a := e.queueJoin(t, second)

		if got := ticketOf(t, a); got != waitingAt(2) {
			t.Errorf("rejoined %s", got)
		}
		if got := ticketOf(t, e.readQueue(t, third)); got != waitingAt(1) {
			t.Errorf("third %s", got)
		}
		wantStrings(t, "tickets", e.ticketStatuses(t, second), []string{"expired", "waiting"})
	})

	e.run(t, "join gives a student who released their ticket a new one when they join again", func(t *testing.T) {
		_, students := e.queueOfStudents(t, 1, 1)
		e.done(t, students[0])

		a := e.queueJoin(t, students[0])

		if got := ticketOf(t, a); got != "admitted" {
			t.Errorf("ticket %s", got)
		}
		wantStrings(t, "tickets", e.ticketStatuses(t, students[0]), []string{"done", "admitted"})
	})

	// POST /api/student/queue/heartbeat

	e.run(t, "heartbeat keeps a ticket seen within the idle timeout and records the heartbeat", func(t *testing.T) {
		_, students := e.queueOfStudents(t, 2, 1)
		waiting := students[1]
		e.rewind(t, []int{waiting}, idle-10, 0)
		before := e.storedRow(t, waiting)

		a := e.heartbeat(t, waiting)

		if got := ticketOf(t, a); got != waitingAt(1) {
			t.Errorf("ticket %s", got)
		}
		if after := e.storedRow(t, waiting); !after.lastSeenAt.After(before.lastSeenAt) {
			t.Errorf("last seen %v, before %v", after.lastSeenAt, before.lastSeenAt)
		}
	})

	e.run(t, "heartbeat expires a ticket idle past the timeout and hands its slot to the next student", func(t *testing.T) {
		_, students := e.queueOfStudents(t, 2, 1)
		first, second := students[0], students[1]
		e.rewind(t, []int{first}, idle+1, 0)

		a := e.heartbeat(t, second)

		if got := ticketOf(t, a); got != "admitted" {
			t.Errorf("second %s", got)
		}
		if s := e.storedRow(t, first).status; s != "expired" {
			t.Errorf("first stored %s", s)
		}
		if got := ticketOf(t, e.readQueue(t, first)); got != "expired" {
			t.Errorf("first read %s", got)
		}
	})

	e.run(t, "heartbeat expires an admitted ticket at the admission TTL even while it keeps polling", func(t *testing.T) {
		_, students := e.queueOfStudents(t, 2, 1)
		first, second := students[0], students[1]
		e.rewind(t, []int{first}, 0, ttl+1)

		own := e.heartbeat(t, first)
		next := e.heartbeat(t, second)

		wantCode(t, own, http.StatusConflict, "not_in_queue")
		if got := ticketOf(t, next); got != "admitted" {
			t.Errorf("next %s", got)
		}
		if s := e.storedRow(t, first).status; s != "expired" {
			t.Errorf("first stored %s", s)
		}
	})

	e.run(t, "heartbeat refuses the late heartbeat of a stale ticket even when nobody else wrote since", func(t *testing.T) {
		roundID, students := e.queueOfStudents(t, 1, 1)
		e.rewind(t, students, idle+1, 0)

		a := e.heartbeat(t, students[0])

		wantCode(t, a, http.StatusConflict, "not_in_queue")
		if got := ticketOf(t, e.readQueue(t, students[0])); got != "expired" {
			t.Errorf("read %s", got)
		}
		has, err := queue.HasAdmittedTicket(t.Context(), e.pool, roundID, students[0], config.DefaultQueue)
		if err != nil || has {
			t.Errorf("admitted %v (%v)", has, err)
		}
	})

	e.run(t, "heartbeat answers 409 not_in_queue to a student who never joined or released their ticket", func(t *testing.T) {
		_, students := e.queueOfStudents(t, 1, 1)
		never := seattest.CreateStudent(t, e.pool, 1)
		e.done(t, students[0])

		for _, a := range []seatAnswer{e.heartbeat(t, never), e.heartbeat(t, students[0])} {
			wantCode(t, a, http.StatusConflict, "not_in_queue")
		}
		wantStrings(t, "tickets", e.ticketStatuses(t, never), nil)
	})

	e.run(t, "heartbeat answers 409 not_in_queue when the grade has no round", func(t *testing.T) {
		wantCode(t, e.heartbeat(t, seattest.CreateStudent(t, e.pool, 1)), http.StatusConflict, "not_in_queue")
	})

	e.run(t, "heartbeat admits nobody once the round has closed", func(t *testing.T) {
		roundID, students := e.queueOfStudents(t, 2, 1)
		seattest.MoveWindow(t, e.pool, roundID, -7_200, -60)
		e.done(t, students[0])

		if got := ticketOf(t, e.heartbeat(t, students[1])); got != waitingAt(1) {
			t.Errorf("ticket %s", got)
		}
	})

	e.run(t, "heartbeat keeps admitted students when an admin lowers max_active, and admits nobody until below", func(t *testing.T) {
		roundID, students := e.queueOfStudents(t, 5, 3)
		e.lowered = []int{roundID}
		a, b, c, d := students[0], students[1], students[2], students[3]
		seattest.SetMaxActive(t, e.pool, roundID, ptr(1))

		var statuses []string
		for _, id := range students {
			statuses = append(statuses, queueOf(t, e.heartbeat(t, id)).Ticket.Status)
		}
		wantStrings(t, "after lowering", statuses, []string{"admitted", "admitted", "admitted", "waiting", "waiting"})

		e.done(t, a)
		e.done(t, b)
		if got := ticketOf(t, e.heartbeat(t, d)); got != waitingAt(1) {
			t.Errorf("d with one admitted %s", got)
		}
		wantStatusCounts(t, e.statusCounts(t, roundID), map[string]int{"admitted": 1, "done": 2, "waiting": 2})

		e.done(t, c)
		if got := ticketOf(t, e.heartbeat(t, d)); got != "admitted" {
			t.Errorf("d with none admitted %s", got)
		}
		wantStatusCounts(t, e.statusCounts(t, roundID), map[string]int{"admitted": 1, "done": 3, "waiting": 1})
	})

	// POST /api/student/queue/done

	e.run(t, "done releases an admitted ticket; the next student is admitted on their next heartbeat", func(t *testing.T) {
		_, students := e.queueOfStudents(t, 2, 1)
		first, second := students[0], students[1]

		a := e.done(t, first)

		if got := ticketOf(t, a); got != "done" {
			t.Errorf("done %s", got)
		}
		if got := ticketOf(t, e.readQueue(t, second)); got != waitingAt(1) {
			t.Errorf("second before its heartbeat %s", got)
		}
		if got := ticketOf(t, e.heartbeat(t, second)); got != "admitted" {
			t.Errorf("second after its heartbeat %s", got)
		}
	})

	e.run(t, "done releases a waiting ticket, moving the students behind it up", func(t *testing.T) {
		_, students := e.queueOfStudents(t, 3, 1)

		e.done(t, students[1])

		if got := ticketOf(t, e.readQueue(t, students[2])); got != waitingAt(1) {
			t.Errorf("third %s", got)
		}
	})

	e.run(t, "done answers a repeated done with the state as it is, not an error", func(t *testing.T) {
		_, students := e.queueOfStudents(t, 1, 1)
		e.done(t, students[0])

		a := e.done(t, students[0])

		if got := ticketOf(t, a); got != "done" {
			t.Errorf("ticket %s", got)
		}
		wantStrings(t, "tickets", e.ticketStatuses(t, students[0]), []string{"done"})
	})

	e.run(t, "done answers a student with no ticket, or no round, with their state", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		never := seattest.CreateStudent(t, e.pool, 1)
		noRound := seattest.CreateStudent(t, e.pool, 2)

		if v := queueOf(t, e.done(t, never)); v.Round == nil || v.Round.ID != roundID || v.Ticket != nil {
			t.Errorf("never joined: %+v", v)
		}
		if a := e.done(t, noRound); a.status != http.StatusOK || a.body != `{"round":null,"ticket":null}` {
			t.Errorf("no round: %d %s", a.status, a.body)
		}
	})

	// GET /api/student/queue

	e.run(t, "read neither expires, admits nor records a heartbeat", func(t *testing.T) {
		_, students := e.queueOfStudents(t, 2, 1)
		first, second := students[0], students[1]
		e.rewind(t, []int{first}, idle+1, 0)
		before := []storedTicket{e.storedRow(t, first), e.storedRow(t, second)}
		never := seattest.CreateStudent(t, e.pool, 1)

		got := []string{
			ticketOf(t, e.readQueue(t, first)), ticketOf(t, e.readQueue(t, second)), ticketOf(t, e.readQueue(t, never)),
		}

		wantStrings(t, "tickets", got, []string{"expired", waitingAt(1), "null"})
		after := []storedTicket{e.storedRow(t, first), e.storedRow(t, second)}
		for i := range before {
			if before[i].status != after[i].status || !before[i].lastSeenAt.Equal(after[i].lastSeenAt) {
				t.Errorf("stored %+v, before %+v", after[i], before[i])
			}
		}
		wantStrings(t, "never's tickets", e.ticketStatuses(t, never), nil)
	})

	e.run(t, "read says how long an admitted turn has left by the DB clock, in whole seconds", func(t *testing.T) {
		_, students := e.queueOfStudents(t, 1, 1)
		e.rewind(t, students, 0, ttl-90)

		ticket := queueOf(t, e.readQueue(t, students[0])).Ticket

		// 90 s at the rewind, less the few seconds the test takes to read it back.
		if ticket == nil || ticket.Status != "admitted" || *ticket.SecondsLeft > 90 || *ticket.SecondsLeft <= 80 {
			t.Errorf("ticket %+v", ticket)
		}
	})

	e.run(t, "read shows the round exactly as GET /api/student/round does", func(t *testing.T) {
		seattest.CreateOpenRound(t, e.pool, 1)
		studentID := seattest.CreateStudent(t, e.pool, 1)

		queueBody := e.readQueue(t, studentID).body
		var round struct {
			Round json.RawMessage `json:"round"`
		}
		if err := json.Unmarshal([]byte(e.send(t, http.MethodGet, roundURL, studentID, nil).body), &round); err != nil {
			t.Fatal(err)
		}

		if want := `{"round":` + string(round.Round) + `,"ticket":null}`; queueBody != want {
			t.Errorf("queue %s\nwant  %s", queueBody, want)
		}
	})

	e.run(t, "read answers round null when the grade has no round", func(t *testing.T) {
		a := e.readQueue(t, seattest.CreateStudent(t, e.pool, 1))

		if a.status != http.StatusOK || a.body != `{"round":null,"ticket":null}` {
			t.Errorf("%d %s", a.status, a.body)
		}
	})

	e.run(t, "read rejects a query parameter with 400", func(t *testing.T) {
		a := e.send(t, http.MethodGet, queueURL+"?roundId=1", seattest.CreateStudent(t, e.pool, 1), nil)

		wantCode(t, a, http.StatusBadRequest, "validation_error")
	})

	// README Phase 3 decision 6 (Q4): max_active NULL = the round has no queue. The page then
	// shows the list without queueing; join and heartbeat say so with queue_off, and tickets left
	// from when the queue was on are not touched: they expire on their own.

	e.run(t, "without a queue a join answers 409 queue_off and writes no ticket", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		seattest.SetMaxActive(t, e.pool, roundID, nil)
		studentID := seattest.CreateStudent(t, e.pool, 1)

		a := e.queueJoin(t, studentID)

		wantCode(t, a, http.StatusConflict, "queue_off")
		wantStrings(t, "tickets", e.ticketStatuses(t, studentID), nil)
		if !hasLogEntry(e.logEntries(t), map[string]any{"msg": "student queue join refused",
			"studentId": studentID, "outcome": "queue_off"}) {
			t.Errorf("no refusal in the log:\n%s", e.app.logs)
		}
	})

	e.run(t, "without a queue a join answers queue_off even for a student whose ticket is still live", func(t *testing.T) {
		roundID, students := e.queueOfStudents(t, 1, 5)
		seattest.SetMaxActive(t, e.pool, roundID, nil)

		wantCode(t, e.queueJoin(t, students[0]), http.StatusConflict, "queue_off")
		wantStatusCounts(t, e.statusCounts(t, roundID), map[string]int{"admitted": 1})
	})

	e.run(t, "without a queue a heartbeat answers queue_off and leaves the ticket as it was", func(t *testing.T) {
		roundID, students := e.queueOfStudents(t, 1, 5)
		before := e.storedRow(t, students[0]).lastSeenAt
		seattest.SetMaxActive(t, e.pool, roundID, nil)

		wantCode(t, e.heartbeat(t, students[0]), http.StatusConflict, "queue_off")
		if after := e.storedRow(t, students[0]).lastSeenAt; !after.Equal(before) {
			t.Errorf("last seen %v, before %v", after, before)
		}
	})

	e.run(t, "without a queue a ticket left from when it was on is still read and released", func(t *testing.T) {
		roundID, students := e.queueOfStudents(t, 1, 5)
		seattest.SetMaxActive(t, e.pool, roundID, nil)
		studentID := students[0]

		shown := queueOf(t, e.readQueue(t, studentID))
		released := e.done(t, studentID)
		again := e.done(t, studentID)

		if shown.Round == nil || shown.Round.ID != roundID || shown.Round.HasQueue || shown.Ticket == nil ||
			shown.Ticket.Status != "admitted" {
			t.Errorf("shown %+v %+v", shown.Round, shown.Ticket)
		}
		wantStrings(t, "done twice", []string{ticketOf(t, released), ticketOf(t, again)}, []string{"done", "done"})
	})

	e.run(t, "every student read says whether the round has a queue, and nothing more", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		studentID := seattest.CreateStudent(t, e.pool, 1)
		seattest.SetMaxActive(t, e.pool, roundID, nil)

		answers := []seatAnswer{
			e.send(t, http.MethodGet, roundURL, studentID, nil),
			e.send(t, http.MethodGet, clubsURL, studentID, nil),
			e.readQueue(t, studentID),
		}
		seattest.SetMaxActive(t, e.pool, roundID, ptr(5))
		roundRead := e.send(t, http.MethodGet, roundURL, studentID, nil)

		for _, a := range answers {
			var body struct {
				Round map[string]any `json:"round"`
			}
			if err := json.Unmarshal([]byte(a.body), &body); err != nil || a.status != http.StatusOK {
				t.Fatalf("%d %s", a.status, a.body)
			}
			_, maxActive := body.Round["maxActive"]
			_, queueWaiting := body.Round["queueWaiting"]
			if body.Round["id"] != float64(roundID) || body.Round["hasQueue"] != false || maxActive || queueWaiting {
				t.Errorf("round %v", body.Round)
			}
		}
		if v := roundRead.view(t); v.Round == nil || !v.Round.HasQueue {
			t.Errorf("after the queue went on: %s", roundRead.body)
		}
	})

	e.run(t, "without a queue then with one again, the queue resumes in its order", func(t *testing.T) {
		roundID, students := e.queueOfStudents(t, 3, 1)
		first, second, third := students[0], students[1], students[2]
		seattest.SetMaxActive(t, e.pool, roundID, nil)
		e.done(t, first)
		wantCode(t, e.heartbeat(t, second), http.StatusConflict, "queue_off")
		wantCode(t, e.queueJoin(t, third), http.StatusConflict, "queue_off")

		seattest.SetMaxActive(t, e.pool, roundID, ptr(1))
		thirdBeat := e.heartbeat(t, third)

		// The third's heartbeat fills the slot the first freed, with the one ahead of it.
		if got := ticketOf(t, thirdBeat); got != waitingAt(1) {
			t.Errorf("third %s", got)
		}
		if got := ticketOf(t, e.readQueue(t, second)); got != "admitted" {
			t.Errorf("second %s", got)
		}
		wantStatusCounts(t, e.statusCounts(t, roundID), map[string]int{"admitted": 1, "done": 1, "waiting": 1})
	})

	e.run(t, "tickets idle while the queue was off expire, and a new join queues at the back", func(t *testing.T) {
		roundID, students := e.queueOfStudents(t, 2, 1)
		first, second := students[0], students[1]
		seattest.SetMaxActive(t, e.pool, roundID, nil)
		e.rewind(t, []int{second}, idle+1, 0)
		seattest.SetMaxActive(t, e.pool, roundID, ptr(1))
		newcomer := seattest.CreateStudent(t, e.pool, 1)

		joined := e.queueJoin(t, newcomer)

		if got := ticketOf(t, joined); got != waitingAt(1) {
			t.Errorf("newcomer %s", got)
		}
		wantCode(t, e.heartbeat(t, second), http.StatusConflict, "not_in_queue")
		if got := ticketOf(t, e.queueJoin(t, second)); got != waitingAt(2) {
			t.Errorf("second rejoined %s", got)
		}
		if got := ticketOf(t, e.readQueue(t, first)); got != "admitted" {
			t.Errorf("first %s", got)
		}
	})

	// hasAdmittedTicket

	e.run(t, "HasAdmittedTicket is true only for a live admitted ticket of that student in that round", func(t *testing.T) {
		roundID, students := e.queueOfStudents(t, 3, 2)
		admitted, stale, waiting := students[0], students[1], students[2]
		e.rewind(t, []int{stale}, idle+1, 0)
		otherRound := seattest.CreateOpenRound(t, e.pool, 2)
		has := func(studentID, round int) bool {
			t.Helper()
			ok, err := queue.HasAdmittedTicket(t.Context(), e.pool, round, studentID, config.DefaultQueue)
			if err != nil {
				t.Fatal(err)
			}
			return ok
		}

		got := []bool{has(admitted, roundID), has(stale, roundID), has(waiting, roundID), has(admitted, otherRound)}
		e.done(t, admitted)
		got = append(got, has(admitted, roundID))

		if !slices.Equal(got, []bool{true, false, false, false, false}) {
			t.Errorf("admitted, stale, waiting, other round, released: %v", got)
		}
	})

	// The ticket table: the DB keeps tickets forward-only, even for the api role (rule 1).

	e.run(t, "the ticket table never lets an ended ticket come back, even for the api role", func(t *testing.T) {
		_, students := e.queueOfStudents(t, 1, 1)
		e.done(t, students[0])

		_, err := e.pool.Exec(t.Context(), `UPDATE queue_tickets SET status = 'admitted' WHERE student_id = $1`,
			students[0])

		if err == nil || !strings.Contains(err.Error(), "cannot go from done to admitted") {
			t.Errorf("got %v", err)
		}
	})

	e.run(t, "the ticket table never lets an admission time move once admitted", func(t *testing.T) {
		_, students := e.queueOfStudents(t, 1, 1)

		_, err := e.pool.Exec(t.Context(), `UPDATE queue_tickets SET admitted_at = admitted_at + interval '1 hour'
       WHERE student_id = $1`, students[0])

		if err == nil || !strings.Contains(err.Error(), "keeps its admission time") {
			t.Errorf("got %v", err)
		}
	})

	e.run(t, "the ticket table never admits a ticket without its admission time", func(t *testing.T) {
		_, students := e.queueOfStudents(t, 2, 1)

		_, err := e.pool.Exec(t.Context(), `UPDATE queue_tickets SET status = 'admitted' WHERE student_id = $1`,
			students[1])

		if !db.IsPgError(err, db.CheckViolation, "") {
			t.Errorf("got %v", err)
		}
	})

	// Access control and input.

	for _, url := range queueWriteURLs {
		e.run(t, "forbids an admin from "+url, func(t *testing.T) {
			adminID := seattest.CreateUser(t, e.pool, "admin")

			a := e.raw(t, http.MethodPost, url, adminID, auth.RoleAdmin, "{}", "application/json")

			wantCode(t, a, http.StatusForbidden, "forbidden")
		})
	}

	e.run(t, "forbids an admin from reading the queue", func(t *testing.T) {
		a := e.raw(t, http.MethodGet, queueURL, seattest.CreateUser(t, e.pool, "admin"), auth.RoleAdmin, "", "")

		wantCode(t, a, http.StatusForbidden, "forbidden")
	})

	allQueueURLs := append(slices.Clone(queueWriteURLs), queueURL)
	sendAs := func(t *testing.T, url string, userID int) seatAnswer {
		t.Helper()
		if url == queueURL {
			return e.readQueue(t, userID)
		}
		return e.queuePost(t, url, userID)
	}
	for _, url := range allQueueURLs {
		e.run(t, "requires a session for "+url, func(t *testing.T) {
			method, body, contentType := http.MethodPost, "{}", "application/json"
			if url == queueURL {
				method, body, contentType = http.MethodGet, "", ""
			}

			wantCode(t, e.raw(t, method, url, 0, "", body, contentType), http.StatusUnauthorized, "unauthorized")
		})

		e.run(t, "keeps "+url+" closed until the first password change", func(t *testing.T) {
			seattest.CreateOpenRound(t, e.pool, 1)
			studentID := seattest.CreateStudents(t, e.pool, 1, seattest.StudentOptions{MustChangePassword: true})[0]

			wantCode(t, sendAs(t, url, studentID), http.StatusForbidden, "password_change_required")
		})

		e.run(t, "answers 403 student_profile_missing on "+url+" for a student without a profile", func(t *testing.T) {
			seattest.CreateOpenRound(t, e.pool, 1)

			wantCode(t, sendAs(t, url, seattest.CreateUser(t, e.pool, "student")), http.StatusForbidden,
				"student_profile_missing")
		})
	}

	for _, url := range queueWriteURLs {
		for _, body := range []string{`{"studentId":1}`, `{"roundId":1}`, `{"position":1}`} {
			e.run(t, "refuses "+url+" with the body "+body, func(t *testing.T) {
				seattest.CreateOpenRound(t, e.pool, 1)
				studentID := seattest.CreateStudent(t, e.pool, 1)

				a := e.raw(t, http.MethodPost, url, studentID, auth.RoleStudent, body, "application/json")

				wantCode(t, a, http.StatusBadRequest, "validation_error")
				wantStrings(t, "tickets", e.ticketStatuses(t, studentID), nil)
			})
		}

		e.run(t, "refuses "+url+" without a JSON body", func(t *testing.T) {
			seattest.CreateOpenRound(t, e.pool, 1)
			studentID := seattest.CreateStudent(t, e.pool, 1)

			got := []int{
				e.raw(t, http.MethodPost, url, studentID, auth.RoleStudent, "", "").status,
				e.raw(t, http.MethodPost, url, studentID, auth.RoleStudent, "{}", "text/plain").status,
				e.raw(t, http.MethodPost, url, studentID, auth.RoleStudent, "a=1", "application/x-www-form-urlencoded").status,
			}

			wantInts(t, "statuses", got, []int{http.StatusBadRequest, http.StatusBadRequest, http.StatusUnsupportedMediaType})
			wantStrings(t, "tickets", e.ticketStatuses(t, studentID), nil)
		})
	}

	// Rate limits.

	e.run(t, "limits heartbeats and reads together to 60 a minute, apart from the other budgets", func(t *testing.T) {
		roundID, students := e.queueOfStudents(t, 1, 1)
		studentID := students[0]
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		for i := range 30 {
			if a := e.heartbeat(t, studentID); a.status != http.StatusOK {
				t.Fatalf("heartbeat %d: %d %s", i+1, a.status, a.body)
			}
		}
		for i := range 30 {
			if a := e.readQueue(t, studentID); a.status != http.StatusOK {
				t.Fatalf("read %d: %d %s", i+1, a.status, a.body)
			}
		}

		limited := e.heartbeat(t, studentID)
		reading := e.readQueue(t, studentID)
		// Registered while the turn is still held: a register needs it (Q2), and done gives it up.
		registered := e.send(t, http.MethodPost, registrationURL, studentID, clubBody(clubID, seattest.NewKey(t)))
		released := e.done(t, studentID)

		wantCode(t, limited, http.StatusTooManyRequests, "rate_limited")
		wantCode(t, reading, http.StatusTooManyRequests, "rate_limited")
		if limited.header.Get("Retry-After") == "" {
			t.Error("no Retry-After")
		}
		if released.status != http.StatusOK || registered.status != http.StatusOK {
			t.Errorf("done %d %s, register %d %s", released.status, released.body, registered.status, registered.body)
		}
	})

	e.run(t, "limits joins and dones together to 20 a minute", func(t *testing.T) {
		seattest.CreateOpenRound(t, e.pool, 1)
		studentID := seattest.CreateStudent(t, e.pool, 1)
		for i := range 10 {
			if a, b := e.queueJoin(t, studentID), e.done(t, studentID); a.status != http.StatusOK || b.status != http.StatusOK {
				t.Fatalf("round %d: join %d, done %d", i+1, a.status, b.status)
			}
		}

		limited := e.queueJoin(t, studentID)

		wantCode(t, limited, http.StatusTooManyRequests, "rate_limited")
		wantCode(t, e.heartbeat(t, studentID), http.StatusConflict, "not_in_queue")
	})

	e.run(t, "logs ids, counts and outcomes, never a name", func(t *testing.T) {
		roundID, students := e.queueOfStudents(t, 2, 1)
		first, second := students[0], students[1]
		e.heartbeat(t, second)
		e.done(t, first)
		e.heartbeat(t, first)
		e.readQueue(t, second)

		entries := e.logEntries(t)
		for _, want := range []map[string]any{
			{"msg": "student queue join", "studentId": first, "roundId": roundID, "outcome": "queued",
				"ticket": "admitted", "expired": 0, "admitted": 1},
			{"msg": "student queue join", "studentId": second, "roundId": roundID, "outcome": "queued",
				"ticket": "waiting", "admitted": 0},
			{"msg": "student queue heartbeat", "studentId": second, "outcome": "seen", "ticket": "waiting"},
			{"msg": "student queue done", "studentId": first, "outcome": "released", "ticket": "done"},
			{"msg": "student queue heartbeat refused", "studentId": first, "outcome": "not_in_queue"},
		} {
			if !hasLogEntry(entries, want) {
				t.Errorf("no log line like %v in:\n%s", want, e.app.logs)
			}
		}
		if strings.Contains(e.app.logs.String(), seattest.StudentName) {
			t.Error("a student name in the log")
		}
	})

	e.run(t, "logs a done without a round with a null round and ticket", func(t *testing.T) {
		studentID := seattest.CreateStudent(t, e.pool, 1)

		e.done(t, studentID)

		if !hasLogEntry(e.logEntries(t), map[string]any{"msg": "student queue done", "studentId": studentID,
			"roundId": nil, "outcome": "no_live_ticket", "ticket": nil, "expired": 0, "admitted": 0}) {
			t.Errorf("log:\n%s", e.app.logs)
		}
	})
}
