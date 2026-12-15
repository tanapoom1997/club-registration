package httpapi

import (
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/auth"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/jstime"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seat"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seattest"
)

// Ported case by case from apps/api/test/admin-rounds.test.ts. Each case gets its own terms, as
// there; the rounds table is also emptied before each (seatEnv), which the cases do not rely on.

func wantRounds(t *testing.T, got, want []adminRoundView) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rounds\n got  %+v\n want %+v", got, want)
	}
}

func TestAdminRounds(t *testing.T) {
	e := newSeatEnv(t)
	e.noInvariants = true
	idle := int(config.DefaultQueue.IdleTimeout / time.Second)
	ttl := int(config.DefaultQueue.AdmissionTTL / time.Second)
	var adminID int
	run := func(name string, fn func(t *testing.T)) {
		e.run(t, name, func(t *testing.T) {
			adminID = seattest.CreateUser(t, e.pool, "admin")
			fn(t)
		})
	}
	post := func(t *testing.T, payload map[string]any) seatAnswer {
		t.Helper()
		return e.asAdmin(t, http.MethodPost, adminRoundsURL, adminID, payload)
	}
	patch := func(t *testing.T, id int, payload map[string]any) seatAnswer {
		t.Helper()
		return e.asAdmin(t, http.MethodPatch, adminRoundURL(id), adminID, payload)
	}
	remove := func(t *testing.T, id int) seatAnswer {
		t.Helper()
		return e.asAdmin(t, http.MethodDelete, adminRoundURL(id), adminID, nil)
	}
	batch := func(t *testing.T, payload map[string]any) seatAnswer {
		t.Helper()
		return e.asAdmin(t, http.MethodPost, adminBatchURL, adminID, payload)
	}
	create := func(t *testing.T, overrides map[string]any) adminRoundView {
		t.Helper()
		return e.createRound(t, adminID, overrides)
	}
	list := func(t *testing.T, term string) []adminRoundView {
		t.Helper()
		return e.listRoundsOf(t, adminID, term)
	}
	futureWindow := func() map[string]any {
		return map[string]any{"opensAt": isoIn(day), "closesAt": isoIn(2 * day)}
	}
	with := func(base map[string]any, more map[string]any) map[string]any {
		out := map[string]any{}
		for _, m := range []map[string]any{base, more} {
			for k, v := range m {
				out[k] = v
			}
		}
		return out
	}
	wantCode := func(t *testing.T, a seatAnswer, status int, code string) {
		t.Helper()
		if a.status != status || a.errorCode(t) != code {
			t.Errorf("got %d %s, want %d %s", a.status, a.body, status, code)
		}
	}

	// POST /api/admin/rounds
	run("creates a round and returns it with UTC times, zero totals and a status", func(t *testing.T) {
		term := seattest.UniqueTerm(t)

		response := post(t, map[string]any{"term": term, "grade": 3,
			"opensAt": "2030-06-01T08:00:00+07:00", "closesAt": "2030-06-01T16:00:00+07:00", "maxActive": 120})

		if response.status != http.StatusCreated {
			t.Fatalf("%d %s", response.status, response.body)
		}
		got := roundOf(t, response)
		want := adminRoundView{ID: got.ID, Term: term, Grade: 3, OpensAt: "2030-06-01T01:00:00.000Z",
			ClosesAt: "2030-06-01T09:00:00.000Z", MaxActive: ptr(120), Status: "upcoming",
			StudentCount: got.StudentCount, StudentsWithoutClub: got.StudentsWithoutClub}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got %+v", got)
		}
	})

	run("answers 409 round_exists for a second round with the same term and grade", func(t *testing.T) {
		existing := create(t, map[string]any{"grade": 2})

		response := post(t, with(futureWindow(), map[string]any{"term": existing.Term, "grade": 2, "maxActive": 150}))

		wantCode(t, response, http.StatusConflict, "round_exists")
		if strings.Contains(response.body, "rounds_term_grade_key") {
			t.Errorf("body names the constraint: %s", response.body)
		}
		if n := e.countRounds(t, existing.Term); n != 1 {
			t.Errorf("%d rounds", n)
		}
	})

	run("lets exactly one of several concurrent identical creates succeed", func(t *testing.T) {
		payload := with(futureWindow(), map[string]any{"term": seattest.UniqueTerm(t), "grade": 4, "maxActive": 150})

		responses := all(8, func(int) seatAnswer { return post(t, payload) })

		statuses := make([]int, len(responses))
		for i, r := range responses {
			statuses[i] = r.status
		}
		slices.Sort(statuses)
		if !slices.Equal(statuses, []int{201, 409, 409, 409, 409, 409, 409, 409}) {
			t.Errorf("statuses %v", statuses)
		}
		if n := e.countRounds(t, payload["term"].(string)); n != 1 {
			t.Errorf("%d rounds", n)
		}
		// A race, so it ends with the invariants, which no direct counter write of this file's
		// other cases has touched here.
		if v := seattest.InvariantViolations(t, e.pool); len(v) > 0 {
			t.Errorf("registration invariants broken:\n%s", strings.Join(v, "\n"))
		}
	})

	for _, tc := range []struct {
		label  string
		offset time.Duration
	}{{"equal to", 0}, {"before", -time.Hour}} {
		run("rejects closesAt "+tc.label+" opensAt with 400 validation_error", func(t *testing.T) {
			opensAt := time.Now().Add(day)
			term := seattest.UniqueTerm(t)

			response := post(t, map[string]any{"term": term, "grade": 1,
				"opensAt": jstime.Of(opensAt).String(), "closesAt": jstime.Of(opensAt.Add(tc.offset)).String(),
				"maxActive": 150})

			wantCode(t, response, http.StatusBadRequest, "validation_error")
			if n := e.countRounds(t, term); n != 0 {
				t.Errorf("%d rounds", n)
			}
		})
	}

	run("rejects a time without a timezone, which would be ambiguous", func(t *testing.T) {
		response := post(t, map[string]any{"term": seattest.UniqueTerm(t), "grade": 1,
			"opensAt": "2030-06-01T08:00:00", "closesAt": "2030-06-01T16:00:00", "maxActive": 150})

		wantCode(t, response, http.StatusBadRequest, "validation_error")
	})

	// The browser's date field takes the Christian year; 2569 is the Buddhist year typed by habit.
	run("rejects a Buddhist year with 400 validation_error and creates nothing", func(t *testing.T) {
		term := seattest.UniqueTerm(t)

		response := post(t, map[string]any{"term": term, "grade": 1,
			"opensAt": "2569-06-01T08:00:00+07:00", "closesAt": "2569-06-01T16:00:00+07:00", "maxActive": 150})

		wantCode(t, response, http.StatusBadRequest, "validation_error")
		if n := e.countRounds(t, term); n != 0 {
			t.Errorf("%d rounds", n)
		}
	})

	// GET /api/admin/rounds
	run("lists only the requested term, ordered by grade", func(t *testing.T) {
		term := seattest.UniqueTerm(t)
		create(t, map[string]any{"term": term, "grade": 2})
		create(t, map[string]any{"term": term, "grade": 1})
		create(t, map[string]any{"grade": 1})

		rounds := list(t, term)

		var got []string
		for _, r := range rounds {
			got = append(got, r.Term+"/"+strconv.Itoa(r.Grade))
		}
		if !slices.Equal(got, []string{term + "/1", term + "/2"}) {
			t.Errorf("listed %v", got)
		}
	})

	run("sums club count, capacity and registered from the round clubs", func(t *testing.T) {
		r := create(t, nil)
		e.insertClub(t, r.ID, 30, 12)
		e.insertClub(t, r.ID, 25, 25)

		listed := list(t, r.Term)[0]

		if listed.ClubCount != 2 || listed.TotalCapacity != 55 || listed.TotalRegistered != 37 {
			t.Errorf("listed %+v", listed)
		}
	})

	// What the admin home chases on registration day: who in the grade has no club yet. Counted
	// as a change from before, since other cases add students too.
	run("counts the students of the grade and those without a club in this round", func(t *testing.T) {
		r := create(t, map[string]any{"grade": 6, "opensAt": isoIn(-time.Hour), "closesAt": isoIn(time.Hour)})
		before := list(t, r.Term)[0]
		clubID := seattest.CreateClub(t, e.pool, r.ID, seattest.UniqueCode(t),
			seattest.ClubOptions{Capacity: seattest.Capacity(5)})
		seated := seattest.CreateStudents(t, e.pool, 3, seattest.StudentOptions{Grade: 6})
		// Another grade's students are not this round's.
		seattest.CreateStudents(t, e.pool, 2, seattest.StudentOptions{Grade: 5})
		seattest.SeatStudent(t, e.pool, seated[0], clubID)

		after := list(t, r.Term)[0]

		if after.StudentCount-before.StudentCount != 3 || after.StudentsWithoutClub-before.StudentsWithoutClub != 2 {
			t.Errorf("before %+v after %+v", before, after)
		}
	})

	run("derives upcoming, open and closed from the current time", func(t *testing.T) {
		term := seattest.UniqueTerm(t)
		create(t, map[string]any{"term": term, "grade": 1, "opensAt": isoIn(time.Hour), "closesAt": isoIn(2 * time.Hour)})
		create(t, map[string]any{"term": term, "grade": 2, "opensAt": isoIn(-time.Hour), "closesAt": isoIn(time.Hour)})
		create(t, map[string]any{"term": term, "grade": 3, "opensAt": isoIn(-2 * time.Hour), "closesAt": isoIn(-time.Hour)})

		var statuses []string
		for _, r := range list(t, term) {
			statuses = append(statuses, r.Status)
		}

		if !slices.Equal(statuses, []string{"upcoming", "open", "closed"}) {
			t.Errorf("statuses %v", statuses)
		}
	})

	run("lists every term when no term is given", func(t *testing.T) {
		first, second := create(t, nil), create(t, nil)

		response := e.asAdmin(t, http.MethodGet, adminRoundsURL, adminID, nil)

		var ids []int
		for _, r := range response.admin(t).Rounds {
			ids = append(ids, r.ID)
		}
		if !slices.Contains(ids, first.ID) || !slices.Contains(ids, second.ID) {
			t.Errorf("ids %v", ids)
		}
	})

	// PATCH /api/admin/rounds/:id
	run("updates the window and max active of a round", func(t *testing.T) {
		r := create(t, nil)
		opensAt, closesAt := isoIn(-time.Hour), isoIn(time.Hour)

		response := patch(t, r.ID, map[string]any{"opensAt": opensAt, "closesAt": closesAt, "maxActive": 80})

		if response.status != http.StatusOK {
			t.Fatalf("%d %s", response.status, response.body)
		}
		want := r
		want.OpensAt, want.ClosesAt, want.MaxActive, want.Status = opensAt, closesAt, ptr(80), "open"
		if got := roundOf(t, response); !reflect.DeepEqual(got, want) {
			t.Errorf("got %+v, want %+v", got, want)
		}
	})

	run("changes only the fields that were sent", func(t *testing.T) {
		r := create(t, nil)

		response := patch(t, r.ID, map[string]any{"maxActive": 99})

		want := r
		want.MaxActive = ptr(99)
		if got := roundOf(t, response); !reflect.DeepEqual(got, want) {
			t.Errorf("got %+v, want %+v", got, want)
		}
	})

	for _, tc := range []struct {
		field  string
		change map[string]any
	}{{"term", map[string]any{"term": "other-term"}}, {"grade", map[string]any{"grade": 5}}} {
		run("refuses to change "+tc.field+" and leaves the round untouched", func(t *testing.T) {
			r := create(t, nil)

			response := patch(t, r.ID, with(tc.change, map[string]any{"maxActive": 99}))

			wantCode(t, response, http.StatusBadRequest, "validation_error")
			wantRounds(t, list(t, r.Term), []adminRoundView{r})
		})
	}

	run("refuses a Buddhist year and leaves the round untouched", func(t *testing.T) {
		r := create(t, nil)

		response := patch(t, r.ID, map[string]any{"closesAt": "2569-06-01T16:00:00+07:00"})

		wantCode(t, response, http.StatusBadRequest, "validation_error")
		wantRounds(t, list(t, r.Term), []adminRoundView{r})
	})

	run("rejects closesAt before opensAt sent in the same request", func(t *testing.T) {
		r := create(t, nil)

		response := patch(t, r.ID, map[string]any{"opensAt": isoIn(2 * day), "closesAt": isoIn(day)})

		wantCode(t, response, http.StatusBadRequest, "validation_error")
	})

	run("lets the DB check reject a closesAt before the stored opensAt", func(t *testing.T) {
		r := create(t, nil)
		opensAt, err := time.Parse(time.RFC3339, r.OpensAt)
		if err != nil {
			t.Fatal(err)
		}

		response := patch(t, r.ID, map[string]any{"closesAt": jstime.Of(opensAt.Add(-time.Hour)).String()})

		wantCode(t, response, http.StatusBadRequest, "validation_error")
		if strings.Contains(response.body, "rounds_check") {
			t.Errorf("body names the constraint: %s", response.body)
		}
		wantRounds(t, list(t, r.Term), []adminRoundView{r})
	})

	run("rejects an empty change", func(t *testing.T) {
		r := create(t, nil)

		if response := patch(t, r.ID, map[string]any{}); response.status != http.StatusBadRequest {
			t.Errorf("%d %s", response.status, response.body)
		}
	})

	run("answers 404 for an unknown round", func(t *testing.T) {
		wantCode(t, patch(t, unknownID, map[string]any{"maxActive": 10}), http.StatusNotFound, "not_found")
	})

	// DELETE /api/admin/rounds/:id
	run("deletes a round without clubs", func(t *testing.T) {
		r := create(t, nil)

		response := remove(t, r.ID)

		if response.status != http.StatusNoContent || response.body != "" {
			t.Errorf("%d %q", response.status, response.body)
		}
		if n := e.countRounds(t, r.Term); n != 0 {
			t.Errorf("%d rounds", n)
		}
	})

	run("answers 409 round_not_empty for a round with clubs and keeps it", func(t *testing.T) {
		r := create(t, nil)
		e.insertClub(t, r.ID, 20, 0)

		response := remove(t, r.ID)

		wantCode(t, response, http.StatusConflict, "round_not_empty")
		if strings.Contains(response.body, "clubs_round_id_fkey") {
			t.Errorf("body names the constraint: %s", response.body)
		}
		if n := e.countRounds(t, r.Term); n != 1 {
			t.Errorf("%d rounds", n)
		}
	})

	// The foreign key from queue_tickets refuses it too (no pre-check), with the same code.
	run("answers 409 round_not_empty for a round whose only data is queue tickets", func(t *testing.T) {
		r := create(t, nil)
		e.insertTickets(t, r.ID, r.Grade, []ticketSpec{{status: "done"}})

		response := remove(t, r.ID)

		wantCode(t, response, http.StatusConflict, "round_not_empty")
		if strings.Contains(response.body, "queue_tickets_round_id_fkey") {
			t.Errorf("body names the constraint: %s", response.body)
		}
		if n := e.countRounds(t, r.Term); n != 1 {
			t.Errorf("%d rounds", n)
		}
	})

	run("answers 404 for an unknown round on delete", func(t *testing.T) {
		if response := remove(t, unknownID); response.status != http.StatusNotFound {
			t.Errorf("%d %s", response.status, response.body)
		}
	})

	// README Phase 3 decision 6 (Q4): maxActive null = the round has no queue.
	run("creates a round with maxActive null and stores NULL", func(t *testing.T) {
		response := post(t, with(futureWindow(), map[string]any{"term": seattest.UniqueTerm(t), "grade": 2, "maxActive": nil}))

		if response.status != http.StatusCreated {
			t.Fatalf("%d %s", response.status, response.body)
		}
		r := roundOf(t, response)
		if r.MaxActive != nil || e.storedMaxActive(t, r.ID) != nil {
			t.Errorf("round %+v", r)
		}
	})

	run("creates every grade of a batch without a queue", func(t *testing.T) {
		response := batch(t, with(futureWindow(), map[string]any{"term": seattest.UniqueTerm(t), "maxActive": nil}))

		if response.status != http.StatusCreated {
			t.Fatalf("%d %s", response.status, response.body)
		}
		rounds := response.admin(t).Rounds
		if len(rounds) != 6 || slices.ContainsFunc(rounds, func(r adminRoundView) bool { return r.MaxActive != nil }) {
			t.Errorf("rounds %+v", rounds)
		}
	})

	run("turns the queue off with maxActive null and keeps the window", func(t *testing.T) {
		r := create(t, map[string]any{"maxActive": 120})

		response := patch(t, r.ID, map[string]any{"maxActive": nil})

		want := r
		want.MaxActive = nil
		if got := roundOf(t, response); response.status != http.StatusOK || !reflect.DeepEqual(got, want) {
			t.Errorf("got %d %+v", response.status, got)
		}
		if e.storedMaxActive(t, r.ID) != nil {
			t.Error("max_active still set")
		}
	})

	run("turns the queue back on with a number", func(t *testing.T) {
		r := create(t, map[string]any{"maxActive": nil})

		response := patch(t, r.ID, map[string]any{"maxActive": 40})

		if got := roundOf(t, response).MaxActive; got == nil || *got != 40 {
			t.Errorf("maxActive %v", got)
		}
		if got := e.storedMaxActive(t, r.ID); got == nil || *got != 40 {
			t.Errorf("stored %v", got)
		}
	})

	for _, tc := range []struct {
		label     string
		maxActive *int
	}{{"no queue", nil}, {"a number", ptr(70)}} {
		run("keeps "+tc.label+" when a change leaves maxActive out", func(t *testing.T) {
			var maxActive any
			if tc.maxActive != nil {
				maxActive = *tc.maxActive
			}
			r := create(t, map[string]any{"maxActive": maxActive})
			closes, err := time.Parse(time.RFC3339, r.ClosesAt)
			if err != nil {
				t.Fatal(err)
			}
			closesAt := jstime.Of(closes.Add(time.Hour)).String()

			response := patch(t, r.ID, map[string]any{"closesAt": closesAt})

			want := r
			want.ClosesAt = closesAt
			if got := roundOf(t, response); !reflect.DeepEqual(got, want) {
				t.Errorf("got %+v, want %+v", got, want)
			}
			if got := e.storedMaxActive(t, r.ID); !reflect.DeepEqual(got, tc.maxActive) {
				t.Errorf("stored %v", got)
			}
		})
	}

	run("refuses maxActive 0 and keeps the setting", func(t *testing.T) {
		r := create(t, map[string]any{"maxActive": nil})

		if response := patch(t, r.ID, map[string]any{"maxActive": 0}); response.status != http.StatusBadRequest {
			t.Errorf("%d %s", response.status, response.body)
		}
		if e.storedMaxActive(t, r.ID) != nil {
			t.Error("max_active set")
		}
	})

	run("keeps the CHECK and the default of the column", func(t *testing.T) {
		term := seattest.UniqueTerm(t)

		defaulted := seattest.Count(t, e.pool, `INSERT INTO rounds (term, grade, opens_at, closes_at)
       VALUES ($1, 1, now() + interval '1 day', now() + interval '2 days')
       RETURNING max_active`, term)
		_, err := e.pool.Exec(t.Context(), `INSERT INTO rounds (term, grade, opens_at, closes_at, max_active)
       VALUES ($1, 2, now() + interval '1 day', now() + interval '2 days', 0)`, term)

		if defaulted != 150 {
			t.Errorf("default %d", defaulted)
		}
		if err == nil || !strings.Contains(err.Error(), "23514") {
			t.Errorf("zero: %v", err)
		}
	})

	// The admin's view of the queue (Q4): live tickets now by the DB clock, as the queue counts them.
	run("counts the live waiting and admitted tickets of each round", func(t *testing.T) {
		r := create(t, map[string]any{"maxActive": 5})
		other := create(t, map[string]any{"grade": 2, "maxActive": 5})
		e.insertTickets(t, r.ID, r.Grade, []ticketSpec{
			{status: "waiting"},
			{status: "waiting", seenSecondsAgo: idle - 10},
			{status: "admitted"},
			{status: "admitted", seenSecondsAgo: 5, admittedSecondsAgo: ttl - 10},
			{status: "admitted"},
		})
		e.insertTickets(t, other.ID, other.Grade, []ticketSpec{{status: "waiting"}})

		listed, listedOther := list(t, r.Term)[0], list(t, other.Term)[0]

		if listed.QueueWaiting != 2 || listed.QueueAdmitted != 3 {
			t.Errorf("listed %+v", listed)
		}
		if listedOther.QueueWaiting != 1 || listedOther.QueueAdmitted != 0 {
			t.Errorf("other %+v", listedOther)
		}
	})

	// Stale rows still say waiting or admitted until the next queue write marks them expired.
	run("leaves out tickets past the idle timeout or the TTL, and ended ones", func(t *testing.T) {
		r := create(t, nil)
		e.insertTickets(t, r.ID, r.Grade, []ticketSpec{
			{status: "waiting", seenSecondsAgo: idle + 1},
			{status: "admitted", seenSecondsAgo: idle + 1},
			{status: "admitted", admittedSecondsAgo: ttl + 1},
			{status: "expired"},
			{status: "done"},
			{status: "waiting"},
		})

		listed := list(t, r.Term)[0]

		if listed.QueueWaiting != 1 || listed.QueueAdmitted != 0 {
			t.Errorf("listed %+v", listed)
		}
	})

	run("starts a new round at zero and answers the counts on an edit too", func(t *testing.T) {
		r := create(t, nil)
		if r.QueueWaiting != 0 || r.QueueAdmitted != 0 {
			t.Errorf("new round %+v", r)
		}
		e.insertTickets(t, r.ID, r.Grade, []ticketSpec{{status: "admitted"}, {status: "admitted"}})

		response := patch(t, r.ID, map[string]any{"maxActive": 1})

		// Lowered under the admitted count: nobody is removed, so both still count.
		got := roundOf(t, response)
		if *got.MaxActive != 1 || got.QueueWaiting != 0 || got.QueueAdmitted != 2 {
			t.Errorf("got %+v", got)
		}
	})

	run("still counts the tickets left when the queue was turned off", func(t *testing.T) {
		r := create(t, map[string]any{"maxActive": 3})
		e.insertTickets(t, r.ID, r.Grade, []ticketSpec{{status: "admitted"}, {status: "waiting"}})

		got := roundOf(t, patch(t, r.ID, map[string]any{"maxActive": nil}))

		if got.MaxActive != nil || got.QueueWaiting != 1 || got.QueueAdmitted != 1 {
			t.Errorf("got %+v", got)
		}
	})

	run("uses the queue settings the app runs with", func(t *testing.T) {
		r := create(t, nil)
		e.insertTickets(t, r.ID, r.Grade, []ticketSpec{{status: "waiting", seenSecondsAgo: 30}})
		strict := newAppWith(t, Options{DB: e.pool, JWTSecret: e.secret,
			Queue: config.Queue{IdleTimeout: 20 * time.Second, AdmissionTTL: config.DefaultQueue.AdmissionTTL}}, nil)
		r2 := httpRequest(t, http.MethodGet, adminRoundsURL+"?term="+r.Term)
		r2.Header.Set("Cookie", auth.SessionCookie+"="+e.token(t, adminID, auth.RoleAdmin))

		response := strict.serve(r2)

		answer := seatAnswer{status: response.Code, body: response.Body.String()}
		if rounds := answer.admin(t).Rounds; len(rounds) != 1 || rounds[0].QueueWaiting != 0 {
			t.Errorf("rounds %+v", rounds)
		}
	})

	// POST /api/admin/rounds/batch
	run("creates grades 1 to 6 for the term with the same window", func(t *testing.T) {
		term := seattest.UniqueTerm(t)
		window := futureWindow()

		response := batch(t, with(window, map[string]any{"term": term, "maxActive": 100}))

		if response.status != http.StatusCreated {
			t.Fatalf("%d %s", response.status, response.body)
		}
		var grades []int
		for _, r := range response.admin(t).Rounds {
			grades = append(grades, r.Grade)
			if r.OpensAt != window["opensAt"] {
				t.Errorf("opensAt %s", r.OpensAt)
			}
		}
		if !slices.Equal(grades, []int{1, 2, 3, 4, 5, 6}) || e.countRounds(t, term) != 6 {
			t.Errorf("grades %v", grades)
		}
	})

	run("creates nothing and answers 409 round_exists when one grade already exists", func(t *testing.T) {
		existing := create(t, map[string]any{"grade": 4})

		response := batch(t, with(futureWindow(), map[string]any{"term": existing.Term, "maxActive": 100}))

		wantCode(t, response, http.StatusConflict, "round_exists")
		wantRounds(t, list(t, existing.Term), []adminRoundView{existing})
	})

	run("rejects a batch whose closesAt is not after opensAt", func(t *testing.T) {
		term := seattest.UniqueTerm(t)
		opensAt := isoIn(day)

		response := batch(t, map[string]any{"term": term, "opensAt": opensAt, "closesAt": opensAt, "maxActive": 100})

		if response.status != http.StatusBadRequest || e.countRounds(t, term) != 0 {
			t.Errorf("%d %s", response.status, response.body)
		}
	})

	// The audit log.
	run("records which admin created a round and its settings", func(t *testing.T) {
		r := create(t, map[string]any{"grade": 4, "maxActive": 90})

		e.wantAuditLine(t, "round.create", map[string]any{"msg": "admin change", "adminId": adminID,
			"roundId": r.ID, "term": r.Term, "grade": 4, "opensAt": r.OpensAt, "closesAt": r.ClosesAt,
			"maxActive": 90})
	})

	run("records which admin created a batch, every round id and the stored window", func(t *testing.T) {
		term := seattest.UniqueTerm(t)

		// Thai time, as an admin's browser may send it.
		response := batch(t, map[string]any{"term": term, "opensAt": "2099-12-01T08:00:00+07:00",
			"closesAt": "2099-12-01T16:00:00+07:00", "maxActive": 100})

		if response.status != http.StatusCreated {
			t.Fatalf("%d %s", response.status, response.body)
		}
		rounds := response.admin(t).Rounds
		ids := make([]int, len(rounds))
		for i, r := range rounds {
			ids[i] = r.ID
		}
		e.wantAuditLine(t, "round.create_batch", map[string]any{"adminId": adminID, "term": term,
			"roundIds": ids, "opensAt": "2099-12-01T01:00:00.000Z", "closesAt": "2099-12-01T09:00:00.000Z",
			"maxActive": 100})
		// The same form the create and update lines log.
		if rounds[0].OpensAt != "2099-12-01T01:00:00.000Z" {
			t.Errorf("opensAt %s", rounds[0].OpensAt)
		}
	})

	run("records which admin changed a round, the fields sent and the values after", func(t *testing.T) {
		r := create(t, nil)

		patch(t, r.ID, map[string]any{"maxActive": 77})

		e.wantAuditLine(t, "round.update", map[string]any{"adminId": adminID, "roundId": r.ID,
			"changed": []string{"maxActive"}, "opensAt": r.OpensAt, "closesAt": r.ClosesAt, "maxActive": 77})
	})

	run("records the fields sent sorted, whatever their order in the body", func(t *testing.T) {
		r := create(t, nil)

		e.raw(t, http.MethodPatch, adminRoundURL(r.ID), adminID, auth.RoleAdmin,
			`{"maxActive":5,"closesAt":"`+isoIn(3*day)+`","opensAt":"`+isoIn(day)+`"}`, "application/json")

		e.wantAuditLine(t, "round.update", map[string]any{"changed": []string{"closesAt", "maxActive", "opensAt"}})
	})

	run("records a round created without a queue as maxActive null", func(t *testing.T) {
		r := create(t, map[string]any{"maxActive": nil})

		line := e.wantAuditLine(t, "round.create", map[string]any{"adminId": adminID, "roundId": r.ID})
		if v, ok := line["maxActive"]; !ok || v != nil {
			t.Errorf("maxActive %v (present %v)", v, ok)
		}
	})

	run("records turning the queue off as a change of maxActive to null", func(t *testing.T) {
		r := create(t, nil)

		patch(t, r.ID, map[string]any{"maxActive": nil})

		line := e.wantAuditLine(t, "round.update", map[string]any{"adminId": adminID, "roundId": r.ID,
			"changed": []string{"maxActive"}})
		if v, ok := line["maxActive"]; !ok || v != nil {
			t.Errorf("maxActive %v (present %v)", v, ok)
		}
	})

	run("records which admin deleted a round", func(t *testing.T) {
		r := create(t, nil)

		remove(t, r.ID)

		e.wantAuditLine(t, "round.delete", map[string]any{"adminId": adminID, "roundId": r.ID})
	})

	run("records nothing for a change that was refused", func(t *testing.T) {
		r := create(t, nil)
		e.insertClub(t, r.ID, 20, 0)

		refusedDelete := remove(t, r.ID)
		refusedUpdate := patch(t, unknownID, map[string]any{"maxActive": 1})

		if refusedDelete.status != http.StatusConflict || refusedUpdate.status != http.StatusNotFound {
			t.Errorf("%d %d", refusedDelete.status, refusedUpdate.status)
		}
		if lines := append(e.auditLines(t, "round.delete"), e.auditLines(t, "round.update")...); len(lines) != 0 {
			t.Errorf("lines %v", lines)
		}
	})

	// Access control.
	routes := func(roundID int, term string) []struct {
		method, url string
		payload     map[string]any
	} {
		return []struct {
			method, url string
			payload     map[string]any
		}{
			{http.MethodGet, adminRoundsURL, nil},
			{http.MethodPost, adminRoundsURL, with(futureWindow(), map[string]any{"term": term, "grade": 6, "maxActive": 150})},
			{http.MethodPost, adminBatchURL, with(futureWindow(), map[string]any{"term": term, "maxActive": 150})},
			{http.MethodPatch, adminRoundURL(roundID), map[string]any{"maxActive": 1}},
			{http.MethodDelete, adminRoundURL(roundID), nil},
		}
	}

	run("forbids a student from every admin round route and changes nothing", func(t *testing.T) {
		r := create(t, nil)
		studentID := seattest.CreateUser(t, e.pool, "student")
		term := seattest.UniqueTerm(t)

		for _, route := range routes(r.ID, term) {
			response := e.asRole(t, route.method, route.url, studentID, auth.RoleStudent, route.payload)
			wantCode(t, response, http.StatusForbidden, "forbidden")
		}
		if n := e.countRounds(t, term); n != 0 {
			t.Errorf("%d rounds", n)
		}
		wantRounds(t, list(t, r.Term), []adminRoundView{r})
	})

	run("answers 403 before validating, so a student learns nothing about the schema", func(t *testing.T) {
		studentID := seattest.CreateUser(t, e.pool, "student")

		response := e.asRole(t, http.MethodPost, adminRoundsURL, studentID, auth.RoleStudent,
			map[string]any{"nonsense": true})

		if response.status != http.StatusForbidden {
			t.Errorf("%d %s", response.status, response.body)
		}
	})

	run("requires a session", func(t *testing.T) {
		for _, route := range routes(1, "t-none") {
			if response := e.asRole(t, route.method, route.url, 0, "", route.payload); response.status != http.StatusUnauthorized {
				t.Errorf("%s %s: %d", route.method, route.url, response.status)
			}
		}
	})
}

// roundStatusAt in Node: the window is half-open, open from opensAt up to, but not including,
// closesAt (seat.StatusAt, which the admin's rounds use too).
func TestRoundStatusAt(t *testing.T) {
	opensAt := time.Date(2030, 6, 1, 1, 0, 0, 0, time.UTC)
	closesAt := time.Date(2030, 6, 1, 9, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ now, want string }{
		{"2030-06-01T00:59:59.999Z", "upcoming"},
		{"2030-06-01T01:00:00.000Z", "open"},
		{"2030-06-01T08:59:59.999Z", "open"},
		{"2030-06-01T09:00:00.000Z", "closed"},
	} {
		t.Run("treats "+tc.now+" as "+tc.want, func(t *testing.T) {
			now, err := time.Parse(time.RFC3339, tc.now)
			if err != nil {
				t.Fatal(err)
			}
			if got := string(seat.StatusAt(opensAt, closesAt, now)); got != tc.want {
				t.Errorf("got %s", got)
			}
		})
	}
}
