package httpapi

import (
	"context"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/auth"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seattest"
)

// Ported case by case from apps/api/test/admin-clubs.test.ts. Every value is made up.

var fictionalAdvisor = adminAdvisorView{
	FullName: "ครูสมมติ ใจดี",
	Phone:    ptr("080-000-0001"),
	Email:    ptr("fictional.teacher@example.com"),
	LineID:   ptr("fictional.line"),
}

// storedClub is a club's columns an edit may change, and its counter.
type storedClub struct {
	name, description    string
	capacity, registered int
}

func (e *seatEnv) storedClub(t testing.TB, clubID int) storedClub {
	t.Helper()
	var c storedClub
	if err := e.pool.QueryRow(t.Context(),
		"SELECT name, description, capacity, registered FROM clubs WHERE id = $1", clubID).
		Scan(&c.name, &c.description, &c.capacity, &c.registered); err != nil {
		t.Fatal(err)
	}
	return c
}

// setRegistered sets the counter directly: these cases only need the number the clubs CHECK
// compares capacity with, not real registrations.
func (e *seatEnv) setRegistered(t testing.TB, clubID, registered int) {
	t.Helper()
	mustExec(t, e.pool, "UPDATE clubs SET registered = $2 WHERE id = $1", clubID, registered)
}

func (e *seatEnv) addAdvisorView(t testing.TB, clubID int, a adminAdvisorView) {
	t.Helper()
	mustExec(t, e.pool, `INSERT INTO club_advisors (club_id, full_name, phone, email, line_id)
     VALUES ($1, $2, $3, $4, $5)`, clubID, a.FullName, a.Phone, a.Email, a.LineID)
}

// holdingTx begins a transaction on a connection of its own, for a writer in flight; the case
// commits it or it is rolled back at the end.
func holdingTx(t *testing.T, pool *db.Pool) pgx.Tx {
	t.Helper()
	conn, err := pool.Acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	tx, err := conn.Begin(t.Context())
	if err != nil {
		conn.Release()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = tx.Rollback(context.Background()) // after a commit this does nothing
		conn.Release()
	})
	return tx
}

func TestAdminClubs(t *testing.T) {
	e := newSeatEnv(t)
	e.noInvariants = true
	var adminID int
	run := func(name string, fn func(t *testing.T)) {
		e.run(t, name, func(t *testing.T) {
			adminID = seattest.CreateUser(t, e.pool, "admin")
			fn(t)
		})
	}
	getClubs := func(t *testing.T, path string) seatAnswer {
		t.Helper()
		return e.asAdmin(t, http.MethodGet, path, adminID, nil)
	}
	patchClub := func(t *testing.T, path string, payload map[string]any) seatAnswer {
		t.Helper()
		return e.asAdmin(t, http.MethodPatch, path, adminID, payload)
	}
	// A round opening tomorrow, as the Node fixture's createRound makes it.
	createRound := func(t *testing.T, grade int) int {
		t.Helper()
		return seattest.CreateRoundAt(t, e.pool, grade, 86_400, 2*86_400)
	}
	newClub := func(t *testing.T, opts seattest.ClubOptions) (roundID, clubID int) {
		t.Helper()
		roundID = createRound(t, 1)
		return roundID, seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), opts)
	}
	wantCode := func(t *testing.T, a seatAnswer, status int, code string) {
		t.Helper()
		if a.status != status || a.errorCode(t) != code {
			t.Errorf("got %d %s, want %d %s", a.status, a.body, status, code)
		}
	}
	wantStored := func(t *testing.T, got, want storedClub) {
		t.Helper()
		if got != want {
			t.Errorf("stored %+v, want %+v", got, want)
		}
	}

	// GET /api/admin/rounds/:roundId/clubs
	run("lists the round clubs by code with capacity, registered, remaining and advisors", func(t *testing.T) {
		roundID := createRound(t, 1)
		second := seattest.CreateClub(t, e.pool, roundID, "B200", seattest.ClubOptions{
			Name: "ชุมนุมดนตรีสมมติ", Capacity: seattest.Capacity(20), Description: "บรรทัดแรก\nบรรทัดสอง"})
		first := seattest.CreateClub(t, e.pool, roundID, "A100", seattest.ClubOptions{Name: "ชุมนุมหมากรุกสมมติ"})
		e.setRegistered(t, second, 15)
		e.addAdvisorView(t, second, fictionalAdvisor)
		e.addAdvisorView(t, second, adminAdvisorView{FullName: "ครูสมมติ คนที่สอง", LineID: fictionalAdvisor.LineID})

		response := getClubs(t, adminRoundClubsURL(roundID))

		if response.status != http.StatusOK {
			t.Fatalf("%d %s", response.status, response.body)
		}
		v := response.admin(t)
		if v.Round == nil || v.Round.ID != roundID || v.Round.ClubCount != 2 || v.Round.TotalCapacity != 50 ||
			v.Round.TotalRegistered != 15 {
			t.Errorf("round %+v", v.Round)
		}
		advisors := v.Clubs[1].Advisors
		if len(advisors) != 2 || advisors[0].ID == 0 || advisors[1].ID <= advisors[0].ID {
			t.Fatalf("advisors %+v", advisors)
		}
		firstAdvisor, secondAdvisor := fictionalAdvisor, adminAdvisorView{ID: advisors[1].ID,
			FullName: "ครูสมมติ คนที่สอง", LineID: fictionalAdvisor.LineID}
		firstAdvisor.ID = advisors[0].ID
		want := []adminClubView{
			{ID: first, RoundID: roundID, ClubCode: "A100", Name: "ชุมนุมหมากรุกสมมติ", Capacity: 30,
				Remaining: 30, Advisors: []adminAdvisorView{}},
			{ID: second, RoundID: roundID, ClubCode: "B200", Name: "ชุมนุมดนตรีสมมติ",
				Description: "บรรทัดแรก\nบรรทัดสอง", Capacity: 20, Registered: 15, Remaining: 5,
				Advisors: []adminAdvisorView{firstAdvisor, secondAdvisor}},
		}
		if !reflect.DeepEqual(v.Clubs, want) {
			t.Errorf("clubs\n got  %+v\n want %+v", v.Clubs, want)
		}
	})

	run("counts each club waitlist, without saying who is on it", func(t *testing.T) {
		roundID := createRound(t, 1)
		full := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{Capacity: seattest.Capacity(1)})
		other := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		e.setRegistered(t, full, 1)
		for _, studentID := range seattest.CreateStudents(t, e.pool, 2, seattest.StudentOptions{}) {
			seattest.AddWaitingDirectly(t, e.pool, roundID, full, studentID)
		}

		clubs := getClubs(t, adminRoundClubsURL(roundID)).admin(t).Clubs

		counts := map[int]int{}
		for _, c := range clubs {
			counts[c.ID] = c.WaitlistCount
		}
		if counts[full] != 2 || counts[other] != 0 {
			t.Errorf("counts %v", counts)
		}
	})

	run("leaves out clubs of other rounds", func(t *testing.T) {
		roundID, clubID := newClub(t, seattest.ClubOptions{})
		newClub(t, seattest.ClubOptions{})

		var ids []int
		for _, c := range getClubs(t, adminRoundClubsURL(roundID)).admin(t).Clubs {
			ids = append(ids, c.ID)
		}

		if !slices.Equal(ids, []int{clubID}) {
			t.Errorf("ids %v", ids)
		}
	})

	run("answers an empty list for a round without clubs", func(t *testing.T) {
		roundID := createRound(t, 3)

		response := getClubs(t, adminRoundClubsURL(roundID))

		if response.status != http.StatusOK || !strings.HasSuffix(response.body, `"clubs":[]}`) {
			t.Errorf("%d %s", response.status, response.body)
		}
	})

	run("reports the round status so the page knows whether to keep polling", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 2)

		if r := getClubs(t, adminRoundClubsURL(roundID)).admin(t).Round; r == nil || r.Status != "open" {
			t.Errorf("round %+v", r)
		}
	})

	run("answers 404 for an unknown round", func(t *testing.T) {
		wantCode(t, getClubs(t, adminRoundClubsURL(unknownID)), http.StatusNotFound, "not_found")
	})

	for _, roundID := range []string{"abc", "0", "-1", "99999999999"} {
		run("answers 400 validation_error for round id "+roundID, func(t *testing.T) {
			wantCode(t, getClubs(t, adminRoundsURL+"/"+roundID+"/clubs"), http.StatusBadRequest, "validation_error")
		})
	}

	// PATCH /api/admin/clubs/:id
	run("updates name, description and capacity and returns the club with its advisors", func(t *testing.T) {
		roundID, clubID := newClub(t, seattest.ClubOptions{Capacity: seattest.Capacity(30)})
		e.setRegistered(t, clubID, 4)
		e.addAdvisorView(t, clubID, fictionalAdvisor)

		response := patchClub(t, adminClubURL(clubID), map[string]any{
			"name": "  ชุมนุมใหม่สมมติ  ", "description": "รายละเอียดใหม่", "capacity": 40})

		if response.status != http.StatusOK {
			t.Fatalf("%d %s", response.status, response.body)
		}
		got := clubOf(t, response)
		if got.ID != clubID || got.RoundID != roundID || got.Name != "ชุมนุมใหม่สมมติ" ||
			got.Description != "รายละเอียดใหม่" || got.Capacity != 40 || got.Registered != 4 || got.Remaining != 36 {
			t.Errorf("club %+v", got)
		}
		advisor := fictionalAdvisor
		if len(got.Advisors) == 1 {
			advisor.ID = got.Advisors[0].ID
		}
		if !reflect.DeepEqual(got.Advisors, []adminAdvisorView{advisor}) {
			t.Errorf("advisors %+v", got.Advisors)
		}
		wantStored(t, e.storedClub(t, clubID), storedClub{"ชุมนุมใหม่สมมติ", "รายละเอียดใหม่", 40, 4})
	})

	run("changes only the fields that were sent", func(t *testing.T) {
		_, clubID := newClub(t, seattest.ClubOptions{Name: "ชื่อเดิม", Description: "เดิม", Capacity: seattest.Capacity(25)})

		response := patchClub(t, adminClubURL(clubID), map[string]any{"capacity": 26})

		if response.status != http.StatusOK {
			t.Errorf("%d %s", response.status, response.body)
		}
		wantStored(t, e.storedClub(t, clubID), storedClub{"ชื่อเดิม", "เดิม", 26, 0})
	})

	run("clears the description with an empty string", func(t *testing.T) {
		_, clubID := newClub(t, seattest.ClubOptions{Description: "เดิม"})

		if got := clubOf(t, patchClub(t, adminClubURL(clubID), map[string]any{"description": ""})); got.Description != "" {
			t.Errorf("description %q", got.Description)
		}
	})

	run("lets capacity drop to exactly the number registered", func(t *testing.T) {
		_, clubID := newClub(t, seattest.ClubOptions{Capacity: seattest.Capacity(30)})
		e.setRegistered(t, clubID, 12)

		response := patchClub(t, adminClubURL(clubID), map[string]any{"capacity": 12})

		if got := clubOf(t, response); response.status != http.StatusOK || got.Capacity != 12 ||
			got.Registered != 12 || got.Remaining != 0 {
			t.Errorf("%d %+v", response.status, got)
		}
	})

	run("answers 409 capacity_below_registered and keeps the club as it was", func(t *testing.T) {
		_, clubID := newClub(t, seattest.ClubOptions{Name: "ชื่อเดิม", Capacity: seattest.Capacity(30)})
		e.setRegistered(t, clubID, 12)

		response := patchClub(t, adminClubURL(clubID), map[string]any{"name": "ชื่อใหม่", "capacity": 11})

		wantCode(t, response, http.StatusConflict, "capacity_below_registered")
		if strings.Contains(response.body, "clubs_check") {
			t.Errorf("body names the constraint: %s", response.body)
		}
		wantStored(t, e.storedClub(t, clubID), storedClub{"ชื่อเดิม", "", 30, 12})
	})

	run("refuses the lower capacity when a registration commits while the update waits", func(t *testing.T) {
		_, clubID := newClub(t, seattest.ClubOptions{Capacity: seattest.Capacity(10)})
		e.setRegistered(t, clubID, 5)
		// A registration in flight: it holds the club row lock with registered = 6 uncommitted, so
		// capacity 5 still looks fine to anything reading committed data.
		registration := holdingTx(t, e.pool)
		mustExec(t, registration, "UPDATE clubs SET registered = registered + 1 WHERE id = $1 AND registered < capacity", clubID)

		pending := make(chan seatAnswer, 1)
		go func() { pending <- patchClub(t, adminClubURL(clubID), map[string]any{"capacity": 5}) }()
		seattest.WaitForLockWaiter(t, e.pool, func(w seattest.LockWaiter) bool {
			return strings.Contains(w.Query, "UPDATE clubs")
		})
		if err := registration.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}

		wantCode(t, <-pending, http.StatusConflict, "capacity_below_registered")
		wantStored(t, e.storedClub(t, clubID), storedClub{"ชุมนุมสมมติ", "", 10, 6})
	})

	run("waits for the round advisory lock held by a registration in flight", func(t *testing.T) {
		roundID, clubID := newClub(t, seattest.ClubOptions{Capacity: seattest.Capacity(10)})
		e.setRegistered(t, clubID, 5)
		// A registration that holds the round lock (CLAUDE.md rule 3) but has not yet touched the
		// club row: only the advisory lock can make the edit wait for it.
		registration := holdingTx(t, e.pool)
		mustExec(t, registration, "SELECT pg_advisory_xact_lock($1::bigint)", roundID)

		pending := make(chan seatAnswer, 1)
		go func() { pending <- patchClub(t, adminClubURL(clubID), map[string]any{"capacity": 5}) }()
		seattest.WaitForAdvisoryLockWaiter(t, e.pool)
		if got := e.storedClub(t, clubID).capacity; got != 10 {
			t.Errorf("capacity %d while waiting", got)
		}
		mustExec(t, registration, "UPDATE clubs SET registered = registered + 1 WHERE id = $1 AND registered < capacity", clubID)
		if err := registration.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}

		wantCode(t, <-pending, http.StatusConflict, "capacity_below_registered")
		wantStored(t, e.storedClub(t, clubID), storedClub{"ชุมนุมสมมติ", "", 10, 6})
	})

	run("raises capacity while the round is open", func(t *testing.T) {
		roundID := seattest.CreateOpenRound(t, e.pool, 2)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{Capacity: seattest.Capacity(10)})
		e.setRegistered(t, clubID, 10)

		response := patchClub(t, adminClubURL(clubID), map[string]any{"capacity": 15})

		if got := clubOf(t, response); response.status != http.StatusOK || got.Capacity != 15 ||
			got.Registered != 10 || got.Remaining != 5 {
			t.Errorf("%d %+v", response.status, got)
		}
	})

	for _, tc := range []struct {
		label   string
		payload map[string]any
	}{
		{"an empty body", map[string]any{}},
		{"club code", map[string]any{"clubCode": "X1"}},
		{"registered", map[string]any{"registered": 0}},
		{"round id", map[string]any{"roundId": 1}},
		{"a negative capacity", map[string]any{"capacity": -1}},
		{"a fractional capacity", map[string]any{"capacity": 10.5}},
		{"a capacity as text", map[string]any{"capacity": "10"}},
		{"a capacity above the limit", map[string]any{"capacity": capacityMax + 1}},
		{"a blank name", map[string]any{"name": "   "}},
		{"a name that is too long", map[string]any{"name": strings.Repeat("ก", 201)}},
		{"a name with a control character", map[string]any{"name": "ชุมนุม\u0007"}},
		{"a description that is too long", map[string]any{"description": strings.Repeat("ก", 2_001)}},
	} {
		run("answers 400 validation_error for "+tc.label+" and changes nothing", func(t *testing.T) {
			_, clubID := newClub(t, seattest.ClubOptions{Name: "ชื่อเดิม", Capacity: seattest.Capacity(30)})

			response := patchClub(t, adminClubURL(clubID), tc.payload)

			wantCode(t, response, http.StatusBadRequest, "validation_error")
			wantStored(t, e.storedClub(t, clubID), storedClub{"ชื่อเดิม", "", 30, 0})
		})
	}

	run("answers 404 for an unknown club", func(t *testing.T) {
		wantCode(t, patchClub(t, adminClubURL(unknownID), map[string]any{"capacity": 10}), http.StatusNotFound, "not_found")
	})

	run("answers 400 for a club id that is not a positive integer", func(t *testing.T) {
		if a := patchClub(t, "/api/admin/clubs/abc", map[string]any{"capacity": 10}); a.status != http.StatusBadRequest {
			t.Errorf("%d %s", a.status, a.body)
		}
	})

	// Access control.
	run("forbids a student from listing and editing clubs and changes nothing", func(t *testing.T) {
		roundID, clubID := newClub(t, seattest.ClubOptions{Name: "ชื่อเดิม", Capacity: seattest.Capacity(30)})
		studentID := seattest.CreateUser(t, e.pool, "student")

		responses := []seatAnswer{
			e.asRole(t, http.MethodGet, adminRoundClubsURL(roundID), studentID, auth.RoleStudent, nil),
			e.asRole(t, http.MethodPatch, adminClubURL(clubID), studentID, auth.RoleStudent, map[string]any{"capacity": 1}),
		}

		for _, a := range responses {
			wantCode(t, a, http.StatusForbidden, "forbidden")
		}
		wantStored(t, e.storedClub(t, clubID), storedClub{"ชื่อเดิม", "", 30, 0})
	})

	run("answers 403 before validating, so a student learns nothing about the schema", func(t *testing.T) {
		studentID := seattest.CreateUser(t, e.pool, "student")

		a := e.asRole(t, http.MethodPatch, "/api/admin/clubs/abc", studentID, auth.RoleStudent, map[string]any{"nonsense": true})

		if a.status != http.StatusForbidden {
			t.Errorf("%d %s", a.status, a.body)
		}
	})

	for _, route := range []struct{ method, url string }{
		{http.MethodGet, "/api/admin/rounds/1/clubs"},
		{http.MethodPatch, "/api/admin/clubs/1"},
	} {
		run("requires a session for "+route.method+" "+route.url, func(t *testing.T) {
			if a := e.asRole(t, route.method, route.url, 0, "", map[string]any{"capacity": 1}); a.status != http.StatusUnauthorized {
				t.Errorf("%d %s", a.status, a.body)
			}
		})
	}

	// The audit log.
	run("records which admin changed a club, the fields sent and the capacity after", func(t *testing.T) {
		roundID, clubID := newClub(t, seattest.ClubOptions{})

		response := patchClub(t, adminClubURL(clubID), map[string]any{"capacity": 40, "description": "ข้อความสมมติ"})

		if response.status != http.StatusOK {
			t.Fatalf("%d %s", response.status, response.body)
		}
		e.wantAuditLine(t, "club.update", map[string]any{"msg": "admin change", "adminId": adminID,
			"clubId": clubID, "roundId": roundID, "changed": []string{"capacity", "description"}, "capacity": 40})
	})

	run("records nothing when the change is refused", func(t *testing.T) {
		_, clubID := newClub(t, seattest.ClubOptions{})
		e.setRegistered(t, clubID, 5)

		response := patchClub(t, adminClubURL(clubID), map[string]any{"capacity": 2})

		if response.status != http.StatusConflict || len(e.auditLines(t, "club.update")) != 0 {
			t.Errorf("%d, lines %v", response.status, e.auditLines(t, "club.update"))
		}
	})

	run("never writes advisor contacts or club text to the log", func(t *testing.T) {
		roundID, clubID := newClub(t, seattest.ClubOptions{Description: "รายละเอียดลับสมมติ"})
		e.setRegistered(t, clubID, 3)
		e.addAdvisorView(t, clubID, fictionalAdvisor)

		getClubs(t, adminRoundClubsURL(roundID))
		patchClub(t, adminClubURL(clubID), map[string]any{"capacity": 1, "description": "รายละเอียดใหม่สมมติ"})
		patchClub(t, adminClubURL(clubID), map[string]any{"name": "ชื่อสมมติ", "registered": 0})

		log := e.app.logs.String()
		if log == "" {
			t.Fatal("nothing logged")
		}
		for _, value := range []string{"ครูสมมติ", "080-000-0001", "fictional.teacher@example.com",
			"fictional.line", "รายละเอียด", "ชื่อสมมติ"} {
			if strings.Contains(log, value) {
				t.Errorf("the log holds %q", value)
			}
		}
	})
}
