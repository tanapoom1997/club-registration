package httpapi

import (
	"context"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/roundlock"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seattest"
)

// Ported case by case from apps/api/test/admin-promote.test.ts: the promote engine run by an
// admin's writes, a club edit that raises capacity and a round edit that reopens a closed round.
// Each promotes under the round lock it already holds, with the admin as the actor of every
// promotion, in a round that is open or upcoming (a closed one promotes nobody). Every case ends
// with the registration invariants. Every value is made up.
//
// The import commit is G7's. The Node cases whose assertion is the import's own promotion wait
// for it (the five under "POST /api/admin/import/commit" and the upcoming round's "when an import
// commit raises the capacity"); the two that use a running import only as a holder of locks run
// here against simulatedImport, the import's lock order in a transaction of the test's own.

const promoteClubName = "ชุมนุมสมมติ เพิ่มที่นั่ง"

// The statements a backend waits in, as pg_stat_activity shows them (roundlock).
const (
	roundLockSQL       = "SELECT pg_advisory_xact_lock($1::bigint)"
	importLockSQL      = "SELECT pg_advisory_xact_lock($1::int, $2::int)"
	roundOfClubLockSQL = "SELECT round_id, pg_advisory_xact_lock(round_id::bigint) FROM clubs WHERE id = $1"
)

// promoteEvent is a waitlist_promote row as the cases compare it.
type promoteEvent struct {
	studentID, clubID int
	fromClubID        *int
	actorID           int
	idempotencyKey    *string
}

func promoteEvents(t *testing.T, q db.Querier) []promoteEvent {
	t.Helper()
	rows, err := q.Query(t.Context(), `SELECT student_id, club_id, from_club_id, actor_id, idempotency_key
     FROM registration_events WHERE event_type = 'waitlist_promote' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	events, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (promoteEvent, error) {
		var p promoteEvent
		err := row.Scan(&p.studentID, &p.clubID, &p.fromClubID, &p.actorID, &p.idempotencyKey)
		return p, err
	})
	if err != nil {
		t.Fatal(err)
	}
	return events
}

// simulatedImport takes the import commit's locks in its order (roundlock: the import lock, then
// FOR SHARE on every rounds row and the round locks of term) in tx, as the commit's first
// statements do.
func simulatedImport(ctx context.Context, tx db.Querier, term string) error {
	if err := roundlock.Import(ctx, tx); err != nil {
		return err
	}
	_, err := roundlock.RoundsForImport(ctx, tx, term)
	return err
}

func backendPID(t *testing.T, q db.Querier) int {
	t.Helper()
	return seattest.Count(t, q, "SELECT pg_backend_pid()")
}

func TestPromotionByAdminWrites(t *testing.T) {
	e := newSeatEnvWith(t, concurrencyPool, concurrencyQueue)
	var adminID int
	run := func(name string, fn func(t *testing.T)) {
		e.run(t, name, func(t *testing.T) {
			adminID = seattest.CreateUser(t, e.pool, "admin")
			fn(t)
		})
	}
	promoted := func(studentID, clubID int, fromClubID *int) promoteEvent {
		return promoteEvent{studentID: studentID, clubID: clubID, fromClubID: fromClubID, actorID: adminID}
	}
	promotedAll := func(students []int, clubID int) []promoteEvent {
		var events []promoteEvent
		for _, s := range students {
			events = append(events, promoted(s, clubID, nil))
		}
		return events
	}
	wantEvents := func(t *testing.T, want []promoteEvent) {
		t.Helper()
		if got := promoteEvents(t, e.pool); (len(got) > 0 || len(want) > 0) && !reflect.DeepEqual(got, want) {
			t.Errorf("promotions\n got  %+v\n want %+v", got, want)
		}
	}
	wantQueue := func(t *testing.T, clubID int, want []int) {
		t.Helper()
		wantInts(t, "queue", seattest.QueueOf(t, e.pool, clubID), want)
	}
	wantSeats := func(t *testing.T, clubID int, want seattest.Seats) {
		t.Helper()
		if got := seattest.StoredSeats(t, e.pool, clubID); got != want {
			t.Errorf("seats %+v, want %+v", got, want)
		}
	}
	patchClub := func(t *testing.T, clubID int, payload map[string]any) seatAnswer {
		t.Helper()
		return e.asAdmin(t, http.MethodPatch, adminClubURL(clubID), adminID, payload)
	}
	patchRound := func(t *testing.T, roundID int, payload map[string]any) seatAnswer {
		t.Helper()
		return e.asAdmin(t, http.MethodPatch, adminRoundURL(roundID), adminID, payload)
	}
	type fullClub struct {
		roundID, clubID int
		holders, queue  []int
	}
	// A club in an open round whose seats are all taken, and students waiting for it in join order.
	fullClubWithWaiters := func(t *testing.T, capacity, waiters, grade, roundID int) fullClub {
		t.Helper()
		if roundID == 0 {
			roundID = seattest.CreateOpenRound(t, e.pool, grade)
		}
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Name: promoteClubName, Capacity: seattest.Capacity(capacity)})
		c := fullClub{roundID: roundID, clubID: clubID}
		if capacity > 0 {
			c.holders = seattest.CreateStudents(t, e.pool, capacity, seattest.StudentOptions{Grade: grade})
		}
		for _, holder := range c.holders {
			seattest.SeatStudent(t, e.pool, holder, clubID)
		}
		if waiters > 0 {
			c.queue = seattest.CreateStudents(t, e.pool, waiters, seattest.StudentOptions{Grade: grade})
			e.joinAll(t, c.queue, clubID)
		}
		return c
	}
	logged := func(t *testing.T) string {
		t.Helper()
		return e.app.logs.String()
	}
	wantNoNames := func(t *testing.T) {
		t.Helper()
		for _, name := range []string{promoteClubName, seattest.StudentName} {
			if strings.Contains(logged(t), name) {
				t.Errorf("the log holds %q", name)
			}
		}
	}
	wantNoPromotedIDs := func(t *testing.T, line map[string]any) {
		t.Helper()
		if _, ok := line["promotedStudentIds"]; ok {
			t.Errorf("line %v has promotedStudentIds", line)
		}
	}

	// PATCH /api/admin/clubs/:id
	for _, tc := range []struct {
		label                   string
		added, waiters, promote int
	}{
		{"fewer new seats than waiters", 2, 3, 2},
		{"more new seats than waiters", 3, 2, 2},
	} {
		run("promotes min(new seats, waiters) in queue order with "+tc.label, func(t *testing.T) {
			c := fullClubWithWaiters(t, 2, tc.waiters, 1, 0)

			response := patchClub(t, c.clubID, map[string]any{"capacity": 2 + tc.added})

			if response.status != http.StatusOK {
				t.Fatalf("%d %s", response.status, response.body)
			}
			wantEvents(t, promotedAll(c.queue[:tc.promote], c.clubID))
			wantQueue(t, c.clubID, c.queue[tc.promote:])
			for _, studentID := range c.queue[:tc.promote] {
				wantInts(t, "held", seattest.HeldClubs(t, e.pool, studentID), []int{c.clubID})
			}
		})
	}

	run("answers with the club as it is after the promotions", func(t *testing.T) {
		c := fullClubWithWaiters(t, 2, 3, 1, 0)

		got := clubOf(t, patchClub(t, c.clubID, map[string]any{"capacity": 4}))

		if got.Capacity != 4 || got.Registered != 4 || got.Remaining != 0 {
			t.Errorf("club %+v", got)
		}
		wantSeats(t, c.clubID, seattest.Seats{Registered: 4, Capacity: 4, Rows: 4})
	})

	run("moves a waiter who holds another club and promotes on in that club", func(t *testing.T) {
		x := fullClubWithWaiters(t, 1, 0, 1, 0)
		y := fullClubWithWaiters(t, 1, 1, 1, x.roundID)
		fromY, waitingForY := y.holders[0], y.queue[0]
		if got := e.join(t, fromY, x.clubID).code(t); got != "ok" {
			t.Fatalf("join %s", got)
		}

		response := patchClub(t, x.clubID, map[string]any{"capacity": 2})

		wantEvents(t, []promoteEvent{promoted(fromY, x.clubID, &y.clubID), promoted(waitingForY, y.clubID, nil)})
		wantInts(t, "held by the mover", seattest.HeldClubs(t, e.pool, fromY), []int{x.clubID})
		wantInts(t, "held by the waiter", seattest.HeldClubs(t, e.pool, waitingForY), []int{y.clubID})
		wantSeats(t, y.clubID, seattest.Seats{Registered: 1, Capacity: 1, Rows: 1})
		if got := clubOf(t, response); got.Capacity != 2 || got.Registered != 2 || got.Remaining != 0 {
			t.Errorf("club %+v", got)
		}
	})

	run("promotes nobody after the round closed", func(t *testing.T) {
		c := fullClubWithWaiters(t, 1, 2, 1, 0)
		seattest.MoveWindow(t, e.pool, c.roundID, -2*3600, -60)

		got := clubOf(t, patchClub(t, c.clubID, map[string]any{"capacity": 3}))

		if got.Capacity != 3 || got.Registered != 1 || got.Remaining != 2 {
			t.Errorf("club %+v", got)
		}
		wantQueue(t, c.clubID, c.queue)
		wantEvents(t, nil)
	})

	run("promotes nobody when another club of the round lowers its capacity", func(t *testing.T) {
		c := fullClubWithWaiters(t, 1, 2, 1, 0)
		roomy := seattest.CreateClub(t, e.pool, c.roundID, seattest.UniqueCode(t), seattest.ClubOptions{Capacity: seattest.Capacity(5)})
		seattest.SeatStudent(t, e.pool, seattest.CreateStudent(t, e.pool, 1), roomy)

		got := clubOf(t, patchClub(t, roomy, map[string]any{"capacity": 3}))

		if got.Capacity != 3 || got.Registered != 1 {
			t.Errorf("club %+v", got)
		}
		wantQueue(t, c.clubID, c.queue)
		wantEvents(t, nil)
	})

	run("does not run the engine for an edit without a capacity", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{Capacity: seattest.Capacity(2)})
		waiting := seattest.CreateStudent(t, e.pool, 1)
		// A free seat with a queue in an open round, which no writer leaves behind: put in directly.
		seattest.AddWaitingDirectly(t, e.pool, roundID, clubID, waiting)

		response := patchClub(t, clubID, map[string]any{"name": "ชื่อใหม่สมมติ", "description": "ใหม่"})

		if response.status != http.StatusOK {
			t.Errorf("%d %s", response.status, response.body)
		}
		wantQueue(t, clubID, []int{waiting})
		wantEvents(t, nil)
		if got := e.leave(t, waiting).code(t); got != "ok" {
			t.Errorf("leave %s", got)
		}
	})

	run("logs the promotions as a count and student ids, never a name", func(t *testing.T) {
		c := fullClubWithWaiters(t, 1, 2, 1, 0)

		patchClub(t, c.clubID, map[string]any{"capacity": 3})

		e.wantAuditLine(t, "club.update", map[string]any{"adminId": adminID, "clubId": c.clubID,
			"promoted": 2, "promotedStudentIds": c.queue})
		wantNoNames(t)
	})

	run("logs a capacity edit that promoted nobody with a count of 0 and no ids", func(t *testing.T) {
		c := fullClubWithWaiters(t, 1, 0, 1, 0)

		patchClub(t, c.clubID, map[string]any{"capacity": 3})

		wantNoPromotedIDs(t, e.wantAuditLine(t, "club.update", map[string]any{"promoted": 0}))
	})

	run("keeps every invariant while it races cancels and joins in the round", func(t *testing.T) {
		c := fullClubWithWaiters(t, 10, 20, 1, 0)
		newcomers := seattest.CreateStudents(t, e.pool, 10, seattest.StudentOptions{})

		var patched seatAnswer
		var cancels, outcomes []string
		all(3, func(i int) struct{} {
			switch i {
			case 0:
				patched = patchClub(t, c.clubID, map[string]any{"capacity": 15})
			case 1:
				cancels = all(5, func(j int) string { return e.cancel(t, c.holders[j]).code(t) })
			default:
				outcomes = all(len(newcomers), func(j int) string {
					registered := e.register(t, newcomers[j], c.clubID).code(t)
					if registered == "club_full" {
						return e.join(t, newcomers[j], c.clubID).code(t)
					}
					return registered
				})
			}
			return struct{}{}
		})

		if patched.status != http.StatusOK {
			t.Errorf("patch %d %s", patched.status, patched.body)
		}
		wantStrings(t, "cancels", cancels, slices.Repeat([]string{"ok"}, 5))
		// The queue is never empty, so nobody gets a seat directly and every newcomer queues.
		wantStrings(t, "newcomers", outcomes, slices.Repeat([]string{"ok"}, 10))
		// Five seats from the cancels and five from the capacity go to the first ten waiters, in
		// the order they joined, whichever writer freed each seat.
		wantInts(t, "promoted", seattest.IntColumn(t, e.pool, `SELECT student_id FROM registration_events
       WHERE event_type = 'waitlist_promote' AND club_id = $1 ORDER BY id`, c.clubID), c.queue[:10])
		wantSeats(t, c.clubID, seattest.Seats{Registered: 15, Capacity: 15, Rows: 15})
		if n := len(seattest.QueueOf(t, e.pool, c.clubID)); n != 20 {
			t.Errorf("%d waiting", n)
		}
	})

	// PATCH /api/admin/rounds/:id
	//
	// The gap a round edit has to close: after the round closed, an admin raised a capacity (the
	// engine promotes nobody in a closed round), so the club has free seats and a queue.
	closedClubWithSeatsAndWaiters := func(t *testing.T, capacity, added, waiters int) fullClub {
		t.Helper()
		c := fullClubWithWaiters(t, capacity, waiters, 1, 0)
		seattest.MoveWindow(t, e.pool, c.roundID, -2*3600, -60)
		got := clubOf(t, patchClub(t, c.clubID, map[string]any{"capacity": capacity + added}))
		if got.Registered != capacity || got.Remaining != added {
			t.Fatalf("club %+v", got)
		}
		wantEvents(t, nil)
		return c
	}
	reopen := func() map[string]any { return map[string]any{"closesAt": isoIn(time.Hour)} }

	run("promotes the waiters in queue order when it reopens a closed round", func(t *testing.T) {
		c := closedClubWithSeatsAndWaiters(t, 1, 2, 3)

		response := patchRound(t, c.roundID, reopen())

		if response.status != http.StatusOK {
			t.Fatalf("%d %s", response.status, response.body)
		}
		wantEvents(t, promotedAll(c.queue[:2], c.clubID))
		wantQueue(t, c.clubID, c.queue[2:])
		wantSeats(t, c.clubID, seattest.Seats{Registered: 3, Capacity: 3, Rows: 3})
	})

	run("answers with the round totals as they are after the promotions", func(t *testing.T) {
		c := closedClubWithSeatsAndWaiters(t, 1, 2, 3)

		got := roundOf(t, patchRound(t, c.roundID, reopen()))

		if got.Status != "open" || got.TotalCapacity != 3 || got.TotalRegistered != 3 {
			t.Errorf("round %+v", got)
		}
	})

	run("promotes nobody when the edit leaves it closed", func(t *testing.T) {
		c := closedClubWithSeatsAndWaiters(t, 1, 2, 3)

		response := patchRound(t, c.roundID, map[string]any{"maxActive": 5})

		if response.status != http.StatusOK {
			t.Errorf("%d %s", response.status, response.body)
		}
		wantQueue(t, c.clubID, c.queue)
		wantEvents(t, nil)
		wantNoPromotedIDs(t, e.wantAuditLine(t, "round.update", map[string]any{"promoted": 0}))
	})

	// An upcoming round opens by the clock with no write to run the engine, so the edit that
	// makes it upcoming has to promote already (README open item 18).
	run("promotes the waiters in queue order when it reopens a closed round as upcoming", func(t *testing.T) {
		c := closedClubWithSeatsAndWaiters(t, 1, 2, 3)

		got := roundOf(t, patchRound(t, c.roundID, map[string]any{"opensAt": isoIn(time.Hour), "closesAt": isoIn(2 * time.Hour)}))

		if got.Status != "upcoming" || got.TotalRegistered != 3 {
			t.Errorf("round %+v", got)
		}
		wantEvents(t, promotedAll(c.queue[:2], c.clubID))
		wantQueue(t, c.clubID, c.queue[2:])
		e.wantAuditLine(t, "round.update", map[string]any{"promoted": 2, "promotedStudentIds": c.queue[:2]})
	})

	run("logs the round edit's promotions as a count and student ids, never a name", func(t *testing.T) {
		c := closedClubWithSeatsAndWaiters(t, 1, 2, 3)

		patchRound(t, c.roundID, reopen())

		e.wantAuditLine(t, "round.update", map[string]any{"adminId": adminID, "roundId": c.roundID,
			"changed": []string{"closesAt"}, "promoted": 2, "promotedStudentIds": c.queue[:2]})
		wantNoNames(t)
	})

	// A later term's import may move a student who holds a seat or an entry in a closed round of
	// an earlier term up a grade. Reopening that round would bring back a seat or a queue place for
	// someone outside its grade.
	moveUp := func(t *testing.T, studentID int) {
		t.Helper()
		mustExec(t, e.pool, "UPDATE student_profiles SET grade = grade + 1 WHERE user_id = $1", studentID)
	}
	closesAtOf := func(t *testing.T, roundID int) time.Time {
		t.Helper()
		var closesAt time.Time
		if err := e.pool.QueryRow(t.Context(), "SELECT closes_at FROM rounds WHERE id = $1", roundID).
			Scan(&closesAt); err != nil {
			t.Fatal(err)
		}
		return closesAt
	}
	for _, tc := range []struct {
		label string
		pick  func(fullClub) int
	}{
		{"a waiter", func(c fullClub) int { return c.queue[0] }},
		{"a seat holder", func(c fullClub) int { return c.holders[0] }},
	} {
		run("refuses to reopen a closed round when "+tc.label+" moved, changing nothing", func(t *testing.T) {
			c := closedClubWithSeatsAndWaiters(t, 1, 2, 3)
			moveUp(t, tc.pick(c))
			closesAt := closesAtOf(t, c.roundID)

			response := patchRound(t, c.roundID, reopen())

			if response.status != http.StatusConflict || response.errorCode(t) != "round_students_moved" {
				t.Errorf("%d %s", response.status, response.body)
			}
			if got := closesAtOf(t, c.roundID); !got.Equal(closesAt) {
				t.Errorf("closes_at %v, was %v", got, closesAt)
			}
			wantQueue(t, c.clubID, c.queue)
			wantEvents(t, nil)
			if lines := e.auditLines(t, "round.update"); len(lines) != 0 {
				t.Errorf("lines %v", lines)
			}
		})
	}

	run("still allows an edit that leaves the round closed when a student moved", func(t *testing.T) {
		c := closedClubWithSeatsAndWaiters(t, 1, 2, 3)
		moveUp(t, c.queue[0])

		response := patchRound(t, c.roundID, map[string]any{"maxActive": 5})

		if got := roundOf(t, response); response.status != http.StatusOK || got.Status != "closed" ||
			got.MaxActive == nil || *got.MaxActive != 5 {
			t.Errorf("%d %+v", response.status, got)
		}
	})

	run("promotes nobody and changes nothing when the window is refused", func(t *testing.T) {
		c := closedClubWithSeatsAndWaiters(t, 1, 2, 3)

		// A closesAt before the stored opensAt: only the DB CHECK can tell.
		response := patchRound(t, c.roundID, map[string]any{"closesAt": isoIn(-3 * time.Hour)})

		if response.errorCode(t) != "validation_error" {
			t.Errorf("%d %s", response.status, response.body)
		}
		wantQueue(t, c.clubID, c.queue)
		wantEvents(t, nil)
	})

	run("waits for an import commit that is running, then promotes", func(t *testing.T) {
		c := closedClubWithSeatsAndWaiters(t, 1, 2, 2)
		// The import's locks of another term, held as a running commit holds them: the closed
		// round is not among its round locks, but the import lock keeps the edit out.
		importing := holdingTx(t, e.pool)
		importPID := backendPID(t, importing)
		if err := simulatedImport(t.Context(), importing, seattest.UniqueTerm(t)); err != nil {
			t.Fatal(err)
		}

		editing := make(chan seatAnswer, 1)
		go func() { editing <- patchRound(t, c.roundID, reopen()) }()
		waiter := seattest.WaitForLockWaiter(t, e.pool, func(w seattest.LockWaiter) bool { return w.PID != importPID })
		// On the import lock, before its round lock or the rounds row.
		if waiter.WaitEvent != "advisory" || waiter.Query != importLockSQL {
			t.Errorf("waiter %+v", waiter)
		}
		wantEvents(t, nil)
		if err := importing.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}

		if edited := <-editing; edited.status != http.StatusOK {
			t.Errorf("edit %d %s", edited.status, edited.body)
		}
		wantEvents(t, promotedAll(c.queue, c.clubID))
	})

	run("makes an import commit wait behind an edit that waits for a round lock, without deadlock", func(t *testing.T) {
		c := closedClubWithSeatsAndWaiters(t, 1, 2, 2)
		var roundTerm string
		if err := e.pool.QueryRow(t.Context(), "SELECT term FROM rounds WHERE id = $1", c.roundID).Scan(&roundTerm); err != nil {
			t.Fatal(err)
		}
		// A student's write in that round, at its first step: it holds the round lock only.
		registrar := holdingTx(t, e.pool)
		registrarPID := backendPID(t, registrar)
		if _, err := roundlock.Round(t.Context(), registrar, c.roundID); err != nil {
			t.Fatal(err)
		}

		editing := make(chan seatAnswer, 1)
		go func() { editing <- patchRound(t, c.roundID, reopen()) }()
		editWaiter := seattest.WaitForLockWaiter(t, e.pool, func(w seattest.LockWaiter) bool { return w.PID != registrarPID })
		if editWaiter.WaitEvent != "advisory" || editWaiter.Query != roundLockSQL {
			t.Errorf("edit waiter %+v", editWaiter)
		}

		// An import of the round's own term locks every round of the term, this closed one too.
		imported := make(chan error, 1)
		go func() {
			imported <- db.WithTx(context.Background(), e.pool, func(tx pgx.Tx) error {
				return simulatedImport(context.Background(), tx, roundTerm)
			})
		}()
		importWaiter := seattest.WaitForLockWaiter(t, e.pool, func(w seattest.LockWaiter) bool {
			return w.PID != registrarPID && w.PID != editWaiter.PID
		})
		// Behind the edit's import lock, holding nothing. Were it to get past it, it would take FOR
		// SHARE on the rounds row and queue for the round lock behind the edit, whose UPDATE would
		// then wait for that row: a deadlock Postgres breaks with 40P01.
		if importWaiter.WaitEvent != "advisory" || importWaiter.Query != importLockSQL {
			t.Errorf("import waiter %+v", importWaiter)
		}
		if err := registrar.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}

		if edited := <-editing; edited.status != http.StatusOK {
			t.Errorf("edit %d %s", edited.status, edited.body)
		}
		if err := <-imported; err != nil {
			t.Errorf("import: %v", err)
		}
		wantEvents(t, promotedAll(c.queue, c.clubID))
	})

	run("keeps every invariant while it reopens the round under student registrations", func(t *testing.T) {
		c := closedClubWithSeatsAndWaiters(t, 2, 5, 8)
		roomy := seattest.CreateClub(t, e.pool, c.roundID, seattest.UniqueCode(t), seattest.ClubOptions{Capacity: seattest.Capacity(20)})
		forRoomy := seattest.CreateStudents(t, e.pool, 10, seattest.StudentOptions{})
		forFull := seattest.CreateStudents(t, e.pool, 5, seattest.StudentOptions{})
		// Let in before the round closed and still on the page, so the queue gate (Q2) is no part
		// of this race: what decides each outcome is still the edit's commit.
		seattest.AdmitDirectly(t, e.pool, c.roundID, slices.Concat(forRoomy, forFull))

		var patched seatAnswer
		var roomyOutcomes, fullOutcomes []string
		all(3, func(i int) struct{} {
			switch i {
			case 0:
				patched = patchRound(t, c.roundID, reopen())
			case 1:
				roomyOutcomes = all(len(forRoomy), func(j int) string { return e.register(t, forRoomy[j], roomy).code(t) })
			default:
				fullOutcomes = all(len(forFull), func(j int) string {
					registered := e.register(t, forFull[j], c.clubID).code(t)
					if registered == "club_full" {
						return e.join(t, forFull[j], c.clubID).code(t)
					}
					return registered
				})
			}
			return struct{}{}
		})

		if patched.status != http.StatusOK {
			t.Errorf("patch %d %s", patched.status, patched.body)
		}
		// Before the edit commits the round is closed; after it, the full club still has a queue.
		for _, outcome := range slices.Concat(roomyOutcomes, fullOutcomes) {
			if outcome != "ok" && outcome != "round_not_open" {
				t.Errorf("outcome %s", outcome)
			}
		}
		wantInts(t, "promoted", seattest.IntColumn(t, e.pool, `SELECT student_id FROM registration_events
       WHERE event_type = 'waitlist_promote' AND club_id = $1 ORDER BY id`, c.clubID), c.queue[:5])
		wantSeats(t, c.clubID, seattest.Seats{Registered: 7, Capacity: 7, Rows: 7})
		seated := 0
		for _, outcome := range roomyOutcomes {
			if outcome == "ok" {
				seated++
			}
		}
		wantSeats(t, roomy, seattest.Seats{Registered: seated, Capacity: 20, Rows: seated})
	})

	// README open item 18: waiters exist in an upcoming round only if an admin moved an opened
	// round back to upcoming. A capacity raised then must promote at once, because the round opens
	// by the clock later and no write runs the engine at that moment.
	run("in a round moved back to upcoming, promotes in queue order when a club edit raises the capacity", func(t *testing.T) {
		c := fullClubWithWaiters(t, 1, 3, 1, 0)
		if got := roundOf(t, patchRound(t, c.roundID, map[string]any{"opensAt": isoIn(time.Hour),
			"closesAt": isoIn(2 * time.Hour)})); got.Status != "upcoming" {
			t.Fatalf("round %+v", got)
		}
		wantEvents(t, nil)

		got := clubOf(t, patchClub(t, c.clubID, map[string]any{"capacity": 3}))

		if got.Registered != 3 || got.Remaining != 0 {
			t.Errorf("club %+v", got)
		}
		wantEvents(t, promotedAll(c.queue[:2], c.clubID))
		wantQueue(t, c.clubID, c.queue[2:])
		wantInts(t, "held", seattest.HeldClubs(t, e.pool, c.queue[0]), []int{c.clubID})
		wantSeats(t, c.clubID, seattest.Seats{Registered: 3, Capacity: 3, Rows: 3})
	})
}
