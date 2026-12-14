package httpapi

import (
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seattest"
)

// Ported case by case from apps/api/test/queue-gate.test.ts: in an open round, the club list and
// a student's own register, change and waitlist join need a live admitted queue ticket;
// everything else does not. Tickets are made through the queue endpoints, as in Node (join, done,
// and another student's join for the expiry), with the clock moved in the rows (RewindTickets).
// Its case of an admin seating a student who holds no ticket waits for the admin endpoints (G6).

const gateClubName = "ชุมนุมสมมติ คิวเลือก"

type gatedRoute string

const (
	gateClubs    gatedRoute = "clubs"
	gateRegister gatedRoute = "register"
	gateChange   gatedRoute = "change"
	gateJoin     gatedRoute = "join"
)

var (
	gatedRoutes = []gatedRoute{gateClubs, gateRegister, gateChange, gateJoin}
	gatedWrites = []gatedRoute{gateRegister, gateChange, gateJoin}
)

func (e *seatEnv) gateFullClub(t *testing.T, roundID int) int {
	t.Helper()
	clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
		seattest.ClubOptions{Name: gateClubName, Capacity: seattest.Capacity(1)})
	seattest.SeatStudent(t, e.pool, seattest.CreateStudent(t, e.pool, 1), clubID)
	return clubID
}

// stage is one student in an open round of grade 1, set up so that each gated request would
// succeed if the gate let it through: a free club to register for, a held club to change from, a
// full club whose waitlist to join. send makes the request; a key may be given to send it again.
func (e *seatEnv) stage(t *testing.T, route gatedRoute) (roundID, studentID int, send func(key ...string) seatAnswer) {
	t.Helper()
	roundID = seattest.CreateOpenRound(t, e.pool, 1)
	studentID = seattest.CreateStudent(t, e.pool, 1)
	free := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{Name: gateClubName})
	if route == gateChange {
		seattest.SeatStudent(t, e.pool, studentID,
			seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{Name: gateClubName}))
	}
	full := free
	if route == gateJoin {
		full = e.gateFullClub(t, roundID)
	}
	send = func(key ...string) seatAnswer {
		k := keyOr(t, key)
		switch route {
		case gateClubs:
			return e.send(t, http.MethodGet, clubsURL, studentID, nil)
		case gateRegister:
			return e.send(t, http.MethodPost, registrationURL, studentID, clubBody(free, k))
		case gateChange:
			return e.send(t, http.MethodPut, registrationURL, studentID, clubBody(free, k))
		default:
			return e.send(t, http.MethodPost, waitlistURL, studentID, clubBody(full, k))
		}
	}
	return roundID, studentID, send
}

// footprint is everything a seat write could leave behind for the student or the round.
type footprint struct {
	Seats, Registered, Waiting []int
	Events                     int
}

func (e *seatEnv) footprint(t *testing.T, roundID, studentID int) footprint {
	t.Helper()
	return footprint{
		Seats: seattest.IntColumn(t, e.pool,
			"SELECT club_id FROM registrations WHERE student_id = $1 ORDER BY club_id", studentID),
		Registered: seattest.IntColumn(t, e.pool, "SELECT registered FROM clubs WHERE round_id = $1 ORDER BY id", roundID),
		Waiting:    seattest.IntColumn(t, e.pool, "SELECT club_id FROM waitlist_entries WHERE student_id = $1", studentID),
		Events:     seattest.Count(t, e.pool, "SELECT count(*)::int FROM registration_events WHERE round_id = $1", roundID),
	}
}

// admit lets the student into their turn through the join endpoint.
func (e *seatEnv) admit(t *testing.T, studentID int) {
	t.Helper()
	if got := ticketOf(t, e.queueJoin(t, studentID)); got != "admitted" {
		t.Fatalf("student %d joined: %s", studentID, got)
	}
}

// release gives the student's turn up through the done endpoint.
func (e *seatEnv) release(t *testing.T, studentID int) {
	t.Helper()
	if a := e.done(t, studentID); a.status != http.StatusOK {
		t.Fatalf("done of student %d: %d %s", studentID, a.status, a.body)
	}
}

func TestQueueGateOnTheStudentRoutes(t *testing.T) {
	e := newSeatEnv(t)
	e.queueChecks = true
	idle := int(config.DefaultQueue.IdleTimeout.Seconds())
	ttl := int(config.DefaultQueue.AdmissionTTL.Seconds())

	// The ticket states that do not let a student choose. Each runs after stage(), in its round.
	ticketsWithoutTurn := []struct {
		name    string
		prepare func(t *testing.T, roundID, studentID int)
	}{
		{"no ticket at all", func(*testing.T, int, int) {}},
		{"a waiting ticket", func(t *testing.T, roundID, studentID int) {
			seattest.SetMaxActive(t, e.pool, roundID, ptr(1))
			e.admit(t, seattest.CreateStudent(t, e.pool, 1))
			if got := ticketOf(t, e.queueJoin(t, studentID)); got != waitingAt(1) {
				t.Fatalf("joined: %s", got)
			}
		}},
		{"an admitted ticket left idle past the timeout", func(t *testing.T, _, studentID int) {
			e.admit(t, studentID)
			seattest.RewindTickets(t, e.pg.OwnerURL(), []int{studentID}, idle+1, 0)
		}},
		{"an admitted ticket past its admission TTL, though still polled", func(t *testing.T, _, studentID int) {
			e.admit(t, studentID)
			seattest.RewindTickets(t, e.pg.OwnerURL(), []int{studentID}, 0, ttl+1)
		}},
		{"a ticket marked expired by a later queue write", func(t *testing.T, _, studentID int) {
			e.admit(t, studentID)
			seattest.RewindTickets(t, e.pg.OwnerURL(), []int{studentID}, idle+1, 0)
			// Another student's join runs the round's expiry, so the row itself says expired.
			e.admit(t, seattest.CreateStudent(t, e.pool, 1))
		}},
		{"a released (done) ticket", func(t *testing.T, _, studentID int) {
			e.admit(t, studentID)
			e.release(t, studentID)
		}},
	}

	// README Phase 3 decision 6 (Q4): a round without a queue (max_active NULL) gates nothing.
	for _, route := range gatedRoutes {
		e.run(t, string(route)+" in an open round without a queue goes through without any ticket", func(t *testing.T) {
			roundID, studentID, send := e.stage(t, route)
			seattest.SetMaxActive(t, e.pool, roundID, nil)
			before := e.footprint(t, roundID, studentID)

			response := send()

			if got := response.code(t); got != "ok" {
				t.Fatalf("got %s", got)
			}
			after := e.footprint(t, roundID, studentID)
			if route == gateClubs {
				if r := response.view(t).Round; r == nil || r.ID != roundID || r.HasQueue {
					t.Errorf("round %+v", r)
				}
				if !reflect.DeepEqual(after, before) {
					t.Errorf("footprint %+v, before %+v", after, before)
				}
			} else if after.Events != before.Events+1 {
				t.Errorf("events %d, before %d", after.Events, before.Events)
			}
		})

		e.run(t, string(route)+" in an open round without a queue asks for a turn again once the queue is back on", func(t *testing.T) {
			roundID, studentID, send := e.stage(t, route)
			seattest.SetMaxActive(t, e.pool, roundID, nil)
			seattest.SetMaxActive(t, e.pool, roundID, ptr(5))
			before := e.footprint(t, roundID, studentID)

			wantCode(t, send(), http.StatusForbidden, "queue_required")
			if after := e.footprint(t, roundID, studentID); !reflect.DeepEqual(after, before) {
				t.Errorf("footprint %+v, before %+v", after, before)
			}
		})
	}

	for _, route := range gatedWrites {
		e.run(t, string(route)+" in a closed round without a queue still answers round_not_open", func(t *testing.T) {
			roundID, studentID, send := e.stage(t, route)
			seattest.SetMaxActive(t, e.pool, roundID, nil)
			seattest.MoveWindow(t, e.pool, roundID, -7_200, -3_600)
			before := e.footprint(t, roundID, studentID)

			if got := send().code(t); got != "round_not_open" {
				t.Errorf("got %s", got)
			}
			if after := e.footprint(t, roundID, studentID); !reflect.DeepEqual(after, before) {
				t.Errorf("footprint %+v, before %+v", after, before)
			}
		})
	}

	for _, route := range gatedRoutes {
		for _, tc := range ticketsWithoutTurn {
			e.run(t, string(route)+" in an open round answers 403 queue_required with "+tc.name+", and changes nothing", func(t *testing.T) {
				roundID, studentID, send := e.stage(t, route)
				tc.prepare(t, roundID, studentID)
				before := e.footprint(t, roundID, studentID)

				wantCode(t, send(), http.StatusForbidden, "queue_required")
				if after := e.footprint(t, roundID, studentID); !reflect.DeepEqual(after, before) {
					t.Errorf("footprint %+v, before %+v", after, before)
				}
			})
		}

		e.run(t, string(route)+" in an open round goes through with a live admitted ticket", func(t *testing.T) {
			roundID, studentID, send := e.stage(t, route)
			e.admit(t, studentID)
			before := e.footprint(t, roundID, studentID)

			if got := send(); got.status != http.StatusOK {
				t.Errorf("got %d %s", got.status, got.body)
			}
			if after := e.footprint(t, roundID, studentID); route != gateClubs && reflect.DeepEqual(after, before) {
				t.Errorf("footprint unchanged: %+v", after)
			}
		})
	}

	for _, route := range gatedWrites {
		for _, w := range []struct {
			status           string
			opensIn, closeIn int
		}{{"closed", -7_200, -3_600}, {"upcoming", 3_600, 7_200}} {
			e.run(t, string(route)+" answers 409 round_not_open in a "+w.status+" round, ticket or not", func(t *testing.T) {
				roundID, _, send := e.stage(t, route)
				seattest.MoveWindow(t, e.pool, roundID, w.opensIn, w.closeIn)

				if got := send().code(t); got != "round_not_open" {
					t.Errorf("got %s", got)
				}
			})
		}

		e.run(t, string(route)+" replays a key that went through after the ticket ended, and writes nothing more", func(t *testing.T) {
			roundID, studentID, send := e.stage(t, route)
			e.admit(t, studentID)
			key := seattest.NewKey(t)
			first := send(key)
			if first.status != http.StatusOK {
				t.Fatalf("first %d %s", first.status, first.body)
			}
			e.release(t, studentID)
			after := e.footprint(t, roundID, studentID)

			replayed := send(key)

			if replayed.status != http.StatusOK || replayed.body != first.body {
				t.Errorf("replayed %d %s, first %s", replayed.status, replayed.body, first.body)
			}
			if now := e.footprint(t, roundID, studentID); !reflect.DeepEqual(now, after) {
				t.Errorf("footprint %+v, after the first %+v", now, after)
			}
		})

		e.run(t, string(route)+" keeps no trace of a queue_required refusal, so its key works once the turn comes", func(t *testing.T) {
			roundID, studentID, send := e.stage(t, route)
			key := seattest.NewKey(t)
			if got := send(key).code(t); got != "queue_required" {
				t.Fatalf("first: %s", got)
			}
			e.admit(t, studentID)

			if got := send(key).status; got != http.StatusOK {
				t.Errorf("retried %d", got)
			}
			if n := seattest.Count(t, e.pool, `SELECT count(*)::int FROM registration_events
         WHERE actor_id = $1 AND idempotency_key = $2 AND round_id = $3`, studentID, key, roundID); n != 1 {
				t.Errorf("%d events", n)
			}
		})
	}

	// answers before the gate
	e.run(t, "answers 404 for a club of another grade, not queue_required", func(t *testing.T) {
		seattest.CreateOpenRound(t, e.pool, 1)
		other := seattest.CreateClub(t, e.pool, seattest.CreateOpenRound(t, e.pool, 2), seattest.UniqueCode(t),
			seattest.ClubOptions{})
		studentID := seattest.CreateStudent(t, e.pool, 1)

		if got := e.send(t, http.MethodPost, registrationURL, studentID, clubBody(other, seattest.NewKey(t))).code(t); got != "not_found" {
			t.Errorf("got %s", got)
		}
	})

	e.run(t, "answers a register for the club already held with 200, writing nothing", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		studentID := seattest.CreateStudent(t, e.pool, 1)
		seattest.SeatStudent(t, e.pool, studentID, clubID)

		response := e.send(t, http.MethodPost, registrationURL, studentID, clubBody(clubID, seattest.NewKey(t)))

		if response.status != http.StatusOK || registrationOf(t, response).Club.ID != clubID {
			t.Errorf("got %d %s", response.status, response.body)
		}
		if n := len(seattest.EventsOf(t, e.pool, studentID)); n != 1 {
			t.Errorf("%d events", n)
		}
	})

	e.run(t, "answers queue_required ahead of already_registered and club_full", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		studentID := seattest.CreateStudent(t, e.pool, 1)
		seattest.SeatStudent(t, e.pool, studentID,
			seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{}))
		full := e.gateFullClub(t, roundID)

		codes := []string{
			e.send(t, http.MethodPost, registrationURL, studentID, clubBody(full, seattest.NewKey(t))).code(t),
			e.send(t, http.MethodPut, registrationURL, studentID, clubBody(full, seattest.NewKey(t))).code(t),
		}

		if codes[0] != "queue_required" || codes[1] != "queue_required" {
			t.Errorf("codes %v", codes)
		}
	})

	// routes without a gate
	e.run(t, "lets a student with no ticket cancel and leave the waitlist", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		studentID := seattest.CreateStudent(t, e.pool, 1)
		seattest.SeatStudent(t, e.pool, studentID,
			seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{}))
		full := e.gateFullClub(t, roundID)
		e.admit(t, studentID)
		if got := e.send(t, http.MethodPost, waitlistURL, studentID, clubBody(full, seattest.NewKey(t))).status; got != http.StatusOK {
			t.Fatalf("join %d", got)
		}
		e.release(t, studentID)

		left := e.send(t, http.MethodPost, leaveURL, studentID, keyBody(seattest.NewKey(t)))
		cancelled := e.send(t, http.MethodPost, cancelURL, studentID, keyBody(seattest.NewKey(t)))

		if left.status != http.StatusOK || cancelled.status != http.StatusOK {
			t.Errorf("leave %d, cancel %d", left.status, cancelled.status)
		}
		if f := e.footprint(t, roundID, studentID); len(f.Seats) != 0 || len(f.Waiting) != 0 {
			t.Errorf("footprint %+v", f)
		}
	})

	e.run(t, "answers GET /api/student/round in an open round with no ticket", func(t *testing.T) {
		seattest.CreateOpenRound(t, e.pool, 1)
		studentID := seattest.CreateStudent(t, e.pool, 1)

		response := e.send(t, http.MethodGet, roundURL, studentID, nil)

		if r := response.view(t).Round; response.status != http.StatusOK || r == nil || r.Status != "open" {
			t.Errorf("got %d %s", response.status, response.body)
		}
	})

	for _, tc := range []struct {
		status string
		create func(t *testing.T) int
	}{
		{"upcoming", func(t *testing.T) int { return seattest.CreateUpcomingRound(t, e.pool, 1) }},
		{"closed", func(t *testing.T) int { return seattest.CreateClosedRound(t, e.pool, 1, 3_600) }},
	} {
		e.run(t, "lists the clubs of an "+tc.status+" round with no ticket", func(t *testing.T) {
			roundID := tc.create(t)
			clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
			studentID := seattest.CreateStudent(t, e.pool, 1)

			response := e.send(t, http.MethodGet, clubsURL, studentID, nil)

			v := response.view(t)
			if response.status != http.StatusOK || v.Round == nil || v.Round.Status != tc.status ||
				len(v.Clubs) != 1 || v.Clubs[0].ID != clubID {
				t.Errorf("got %d %s", response.status, response.body)
			}
		})
	}

	e.run(t, "lists nothing, with no error, for a grade with no round", func(t *testing.T) {
		response := e.send(t, http.MethodGet, clubsURL, seattest.CreateStudent(t, e.pool, 6), nil)

		if v := response.view(t); response.status != http.StatusOK || v.Round != nil || len(v.Clubs) != 0 {
			t.Errorf("got %d %s", response.status, response.body)
		}
	})

	e.run(t, "promotes a waiter whose ticket has ended when a seat is freed", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		holder := seattest.CreateStudent(t, e.pool, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Capacity: seattest.Capacity(1)})
		seattest.SeatStudent(t, e.pool, holder, clubID)
		waiter := seattest.CreateStudent(t, e.pool, 1)
		e.admit(t, waiter)
		if got := e.send(t, http.MethodPost, waitlistURL, waiter, clubBody(clubID, seattest.NewKey(t))).status; got != http.StatusOK {
			t.Fatalf("join %d", got)
		}
		e.release(t, waiter)

		cancelled := e.send(t, http.MethodPost, cancelURL, holder, keyBody(seattest.NewKey(t)))

		if cancelled.status != http.StatusOK {
			t.Errorf("cancel %d", cancelled.status)
		}
		if f := e.footprint(t, roundID, waiter); !reflect.DeepEqual(f.Seats, []int{clubID}) || len(f.Waiting) != 0 {
			t.Errorf("footprint %+v", f)
		}
	})

	e.run(t, "logs the refusal with ids and the code, never a name", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{Name: gateClubName})
		studentID := seattest.CreateStudent(t, e.pool, 1)

		e.send(t, http.MethodPost, registrationURL, studentID, clubBody(clubID, seattest.NewKey(t)))
		e.send(t, http.MethodGet, clubsURL, studentID, nil)

		var refusals []map[string]any
		for _, entry := range e.logEntries(t) {
			if entry["outcome"] == "queue_required" {
				refusals = append(refusals, entry)
			}
		}
		if len(refusals) != 2 ||
			!hasLogEntry(refusals[:1], map[string]any{"studentId": studentID, "clubId": clubID, "msg": "student register refused"}) ||
			!hasLogEntry(refusals[1:], map[string]any{"studentId": studentID, "msg": "student clubs refused"}) {
			t.Errorf("refusals %v", refusals)
		}
		log := e.app.logs.String()
		for _, secret := range []string{seattest.StudentName, gateClubName} {
			if strings.Contains(log, secret) {
				t.Errorf("the log has %q", secret)
			}
		}
	})

}
