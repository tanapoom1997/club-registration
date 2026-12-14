package httpapi

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/auth"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/jstime"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seattest"
)

// Ported case by case from apps/api/test/student.test.ts: the student read API. The Node file
// logs its students in through the route; here their sessions are signed directly, as the other
// seat tests do (the guard reads the users row either way). Every value is made up.

const (
	readStudentName = "นักเรียนสมมติ ทดสอบอ่าน"
	advisorName     = "ครูสมมติ ที่ปรึกษา"
	advisorPhone    = "080-000-0002"
	advisorEmail    = "fictional.advisor@example.com"
	advisorLine     = "fictional.advisor.line"
)

// roundInHours is a round of grade with its window edges in hours from now; negative = past.
func (e *seatEnv) roundInHours(t *testing.T, grade, opensInHours, closesInHours int) int {
	t.Helper()
	return seattest.CreateRoundAt(t, e.pool, grade, opensInHours*3_600, closesInHours*3_600)
}

func (e *seatEnv) openRoundH(t *testing.T, grade int) int { return e.roundInHours(t, grade, -1, 1) }

func (e *seatEnv) upcomingRoundH(t *testing.T, grade, opensInHours int) int {
	return e.roundInHours(t, grade, opensInHours, opensInHours+24)
}

func (e *seatEnv) closedRoundH(t *testing.T, grade, closedHoursAgo int) int {
	return e.roundInHours(t, grade, -closedHoursAgo-24, -closedHoursAgo)
}

// readStudent is a student of the grade named readStudentName.
func (e *seatEnv) readStudent(t *testing.T, grade int) int {
	t.Helper()
	id := seattest.CreateStudent(t, e.pool, grade)
	mustExec(t, e.pool, "UPDATE users SET full_name = $2 WHERE id = $1", id, readStudentName)
	return id
}

func (e *seatEnv) addAdvisor(t *testing.T, clubID int, fullName string, phone, email *string) {
	t.Helper()
	mustExec(t, e.pool, `INSERT INTO club_advisors (club_id, full_name, phone, email, line_id)
     VALUES ($1, $2, $3, $4, $5)`, clubID, fullName, phone, email, advisorLine)
}

// fillSeats fills seats with other (non-login) students, keeping clubs.registered equal to the
// rows.
func (e *seatEnv) fillSeats(t *testing.T, roundID, clubID, count int) {
	t.Helper()
	for _, id := range seattest.CreateStudents(t, e.pool, count, seattest.StudentOptions{}) {
		seattest.RegisterDirectly(t, e.pool, roundID, id, clubID)
	}
}

func (e *seatEnv) get(t *testing.T, url string, userID int, role auth.Role) seatAnswer {
	t.Helper()
	return e.raw(t, http.MethodGet, url, userID, role, "", "")
}

func TestStudentReadAPI(t *testing.T) {
	e := newSeatEnv(t)
	// The read tests write seats with SQL alone (no events), as the Node file does, so they run
	// without the invariant check: each case truncates and builds the app itself.
	run := func(name string, fn func(t *testing.T)) {
		t.Run(name, func(t *testing.T) {
			e.pg.TruncateAsOwner(t, "rounds")
			e.app = newAppWith(t, Options{DB: e.pool, JWTSecret: e.secret, Queue: e.queue}, nil)
			fn(t)
		})
	}

	// GET /api/student/round
	run("returns the open round of the student grade without admin-only fields", func(t *testing.T) {
		studentID := e.readStudent(t, 2)
		roundID := e.openRoundH(t, 2)

		response := e.get(t, roundURL, studentID, auth.RoleStudent)

		var term string
		var opensAt, closesAt time.Time
		if err := e.pool.QueryRow(t.Context(), "SELECT term, opens_at, closes_at FROM rounds WHERE id = $1",
			roundID).Scan(&term, &opensAt, &closesAt); err != nil {
			t.Fatal(err)
		}
		// Whether the round queues at all; never max_active itself or the queue counts.
		want := `{"round":{"id":` + strconv.Itoa(roundID) + `,"term":"` + term + `","grade":2,"opensAt":"` +
			jstime.Of(opensAt).String() + `","closesAt":"` + jstime.Of(closesAt).String() +
			`","status":"open","hasQueue":true},"registration":null,"waitlist":null,"adminChange":null}`
		if response.status != http.StatusOK || response.body != want {
			t.Errorf("got %d %s\nwant %s", response.status, response.body, want)
		}
	})

	run("prefers the open round over upcoming and closed ones", func(t *testing.T) {
		studentID := e.readStudent(t, 1)
		e.closedRoundH(t, 1, 24)
		e.upcomingRoundH(t, 1, 24)
		open := e.openRoundH(t, 1)

		round := e.get(t, roundURL, studentID, auth.RoleStudent).view(t).Round

		if round == nil || round.ID != open || round.Status != "open" {
			t.Errorf("round %+v", round)
		}
	})

	run("prefers an upcoming round over a closed one", func(t *testing.T) {
		studentID := e.readStudent(t, 1)
		e.closedRoundH(t, 1, 1)
		upcoming := e.upcomingRoundH(t, 1, 48)

		round := e.get(t, roundURL, studentID, auth.RoleStudent).view(t).Round

		if round == nil || round.ID != upcoming || round.Status != "upcoming" {
			t.Errorf("round %+v", round)
		}
	})

	run("picks the upcoming round that opens soonest", func(t *testing.T) {
		studentID := e.readStudent(t, 1)
		e.upcomingRoundH(t, 1, 72)
		soonest := e.upcomingRoundH(t, 1, 2)
		e.upcomingRoundH(t, 1, 24)

		if round := e.get(t, roundURL, studentID, auth.RoleStudent).view(t).Round; round == nil || round.ID != soonest {
			t.Errorf("round %+v", round)
		}
	})

	run("picks the round that closed most recently when none is open or upcoming", func(t *testing.T) {
		studentID := e.readStudent(t, 1)
		e.closedRoundH(t, 1, 72)
		latest := e.closedRoundH(t, 1, 2)
		e.closedRoundH(t, 1, 24)

		round := e.get(t, roundURL, studentID, auth.RoleStudent).view(t).Round

		if round == nil || round.ID != latest || round.Status != "closed" {
			t.Errorf("round %+v", round)
		}
	})

	run("ignores other grades' rounds", func(t *testing.T) {
		studentID := e.readStudent(t, 3)
		e.openRoundH(t, 4)
		e.upcomingRoundH(t, 2, 24)
		own := e.closedRoundH(t, 3, 24)

		round := e.get(t, roundURL, studentID, auth.RoleStudent).view(t).Round

		if round == nil || round.ID != own || round.Grade != 3 {
			t.Errorf("round %+v", round)
		}
	})

	run("answers round null, not an error, when the grade has no round", func(t *testing.T) {
		studentID := e.readStudent(t, 5)
		e.openRoundH(t, 4)

		response := e.get(t, roundURL, studentID, auth.RoleStudent)

		if response.status != http.StatusOK ||
			response.body != `{"round":null,"registration":null,"waitlist":null,"adminChange":null}` {
			t.Errorf("got %d %s", response.status, response.body)
		}
	})

	run("includes the student's registration in the selected round", func(t *testing.T) {
		studentID := e.readStudent(t, 1)
		roundID := e.openRoundH(t, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, "A100", seattest.ClubOptions{Name: "ชุมนุมหมากรุกสมมติ"})
		seattest.RegisterDirectly(t, e.pool, roundID, studentID, clubID)
		_, createdAt := registeredAtOf(t, e.pool, studentID)

		registration := e.get(t, roundURL, studentID, auth.RoleStudent).view(t).Registration

		want := registrationView{Club: clubRefView{ID: clubID, ClubCode: "A100", Name: "ชุมนุมหมากรุกสมมติ"},
			RegisteredAt: jstime.Of(createdAt).String()}
		if registration == nil || *registration != want {
			t.Errorf("registration %+v, want %+v", registration, want)
		}
	})

	run("leaves out a registration of another round of the same grade", func(t *testing.T) {
		studentID := e.readStudent(t, 1)
		oldRound := e.closedRoundH(t, 1, 24)
		oldClub := seattest.CreateClub(t, e.pool, oldRound, seattest.UniqueCode(t), seattest.ClubOptions{})
		seattest.RegisterDirectly(t, e.pool, oldRound, studentID, oldClub)
		current := e.openRoundH(t, 1)

		v := e.get(t, roundURL, studentID, auth.RoleStudent).view(t)

		if v.Round == nil || v.Round.ID != current || v.Registration != nil {
			t.Errorf("view %+v", v)
		}
	})

	run("never shows another student's registration", func(t *testing.T) {
		studentID := e.readStudent(t, 1)
		roundID := e.openRoundH(t, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		e.fillSeats(t, roundID, clubID, 1)

		if reg := e.get(t, roundURL, studentID, auth.RoleStudent).view(t).Registration; reg != nil {
			t.Errorf("registration %+v", reg)
		}
	})

	// GET /api/student/clubs
	run("lists the round clubs by code with remaining seats and advisor names", func(t *testing.T) {
		studentID := e.readStudent(t, 1)
		roundID := e.openRoundH(t, 1)
		seattest.TakeTurn(t, e.pool, studentID, e.queue)
		second := seattest.CreateClub(t, e.pool, roundID, "B200", seattest.ClubOptions{Name: "ชุมนุมดนตรีสมมติ",
			Capacity: seattest.Capacity(5), Description: "บรรทัดแรก\nบรรทัดสอง"})
		first := seattest.CreateClub(t, e.pool, roundID, "A100", seattest.ClubOptions{Name: "ชุมนุมหมากรุกสมมติ"})
		e.fillSeats(t, roundID, second, 3)
		e.addAdvisor(t, second, advisorName, ptr(advisorPhone), ptr(advisorEmail))
		e.addAdvisor(t, second, "ครูสมมติ คนที่สอง", nil, nil)

		response := e.get(t, clubsURL, studentID, auth.RoleStudent)

		want := `"clubs":[{"id":` + strconv.Itoa(first) + `,"clubCode":"A100","name":"ชุมนุมหมากรุกสมมติ",` +
			`"description":"","capacity":30,"registered":0,"remaining":30,"advisorNames":[],"waitlistCount":0},` +
			`{"id":` + strconv.Itoa(second) + `,"clubCode":"B200","name":"ชุมนุมดนตรีสมมติ",` +
			`"description":"บรรทัดแรก\nบรรทัดสอง","capacity":5,"registered":3,"remaining":2,` +
			`"advisorNames":["` + advisorName + `","ครูสมมติ คนที่สอง"],"waitlistCount":0}]}`
		if response.status != http.StatusOK || !strings.HasSuffix(response.body, want) {
			t.Errorf("got %d %s\nwant ...%s", response.status, response.body, want)
		}
	})

	run("lists only the clubs of the selected round", func(t *testing.T) {
		studentID := e.readStudent(t, 1)
		current := e.openRoundH(t, 1)
		seattest.TakeTurn(t, e.pool, studentID, e.queue)
		clubID := seattest.CreateClub(t, e.pool, current, seattest.UniqueCode(t), seattest.ClubOptions{})
		seattest.CreateClub(t, e.pool, e.closedRoundH(t, 1, 24), seattest.UniqueCode(t), seattest.ClubOptions{})
		seattest.CreateClub(t, e.pool, e.openRoundH(t, 2), seattest.UniqueCode(t), seattest.ClubOptions{})

		clubs := e.get(t, clubsURL, studentID, auth.RoleStudent).view(t).Clubs

		if len(clubs) != 1 || clubs[0].ID != clubID {
			t.Errorf("clubs %+v", clubs)
		}
	})

	run("carries the same round and registration as GET /api/student/round", func(t *testing.T) {
		studentID := e.readStudent(t, 1)
		roundID := e.openRoundH(t, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		seattest.RegisterDirectly(t, e.pool, roundID, studentID, clubID)
		seattest.TakeTurn(t, e.pool, studentID, e.queue)

		clubsResponse := e.get(t, clubsURL, studentID, auth.RoleStudent)
		roundResponse := e.get(t, roundURL, studentID, auth.RoleStudent)

		withoutClubs, _, _ := strings.Cut(clubsResponse.body, `,"clubs":`)
		if withoutClubs+"}" != roundResponse.body {
			t.Errorf("clubs %s\nround %s", clubsResponse.body, roundResponse.body)
		}
		v := clubsResponse.view(t)
		if v.Registration == nil || v.Registration.Club.ID != clubID || len(v.Clubs) != 1 ||
			v.Clubs[0].ID != clubID || v.Clubs[0].Registered != 1 || v.Clubs[0].Remaining != 29 {
			t.Errorf("view %+v", v)
		}
	})

	run("answers an empty list with round null when the grade has no round", func(t *testing.T) {
		studentID := e.readStudent(t, 6)

		response := e.get(t, clubsURL, studentID, auth.RoleStudent)

		if response.status != http.StatusOK ||
			response.body != `{"round":null,"registration":null,"waitlist":null,"adminChange":null,"clubs":[]}` {
			t.Errorf("got %d %s", response.status, response.body)
		}
	})

	run("never sends advisors' phone, email or LINE ID", func(t *testing.T) {
		studentID := e.readStudent(t, 1)
		roundID := e.openRoundH(t, 1)
		seattest.TakeTurn(t, e.pool, studentID, e.queue)
		e.addAdvisor(t, seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{}),
			advisorName, ptr(advisorPhone), ptr(advisorEmail))

		response := e.get(t, clubsURL, studentID, auth.RoleStudent)

		if response.status != http.StatusOK || !strings.Contains(response.body, advisorName) {
			t.Errorf("got %d %s", response.status, response.body)
		}
		for _, value := range []string{advisorPhone, advisorEmail, advisorLine, "phone", "email", "lineId"} {
			if strings.Contains(response.body, value) {
				t.Errorf("the answer has %q", value)
			}
		}
	})

	// access control
	for _, url := range []string{roundURL, clubsURL} {
		run("forbids an admin from "+url, func(t *testing.T) {
			wantCode(t, e.get(t, url, seattest.CreateUser(t, e.pool, "admin"), auth.RoleAdmin),
				http.StatusForbidden, "forbidden")
		})

		run("requires a session for "+url, func(t *testing.T) {
			wantCode(t, e.get(t, url, 0, ""), http.StatusUnauthorized, "unauthorized")
		})

		run("keeps "+url+" closed until the first password change", func(t *testing.T) {
			student := seattest.CreateStudents(t, e.pool, 1, seattest.StudentOptions{MustChangePassword: true})[0]
			e.openRoundH(t, 1)

			wantCode(t, e.get(t, url, student, auth.RoleStudent), http.StatusForbidden, "password_change_required")
		})

		run("answers 403 student_profile_missing on "+url+" for a student without a profile", func(t *testing.T) {
			e.openRoundH(t, 1)

			wantCode(t, e.get(t, url, seattest.CreateUser(t, e.pool, "student"), auth.RoleStudent),
				http.StatusForbidden, "student_profile_missing")
		})

		for _, q := range []string{"studentId=1", "grade=2", "roundId=1"} {
			run("rejects the query parameter in "+url+"?"+q+" with 400", func(t *testing.T) {
				studentID := e.readStudent(t, 1)

				wantCode(t, e.get(t, url+"?"+q, studentID, auth.RoleStudent), http.StatusBadRequest,
					"validation_error")
			})
		}
	}

	run("checks the role before the query, so an admin gets 403, not 400", func(t *testing.T) {
		if got := e.get(t, clubsURL+"?grade=1", seattest.CreateUser(t, e.pool, "admin"), auth.RoleAdmin).status; got != http.StatusForbidden {
			t.Errorf("got %d", got)
		}
	})

	run("never writes student, club or advisor names or contacts to the log", func(t *testing.T) {
		studentID := e.readStudent(t, 1)
		roundID := e.openRoundH(t, 1)
		clubID := seattest.CreateClub(t, e.pool, roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Name: "ชุมนุมลับสมมติ", Description: "รายละเอียดลับสมมติ"})
		e.addAdvisor(t, clubID, advisorName, ptr(advisorPhone), ptr(advisorEmail))
		seattest.RegisterDirectly(t, e.pool, roundID, studentID, clubID)
		seattest.TakeTurn(t, e.pool, studentID, e.queue)

		e.get(t, roundURL, studentID, auth.RoleStudent)
		e.get(t, clubsURL, studentID, auth.RoleStudent)
		e.get(t, clubsURL+"?grade=1", studentID, auth.RoleStudent)

		log := e.app.logs.String()
		if log == "" {
			t.Error("nothing was logged")
		}
		for _, value := range []string{readStudentName, "ชุมนุมลับสมมติ", "รายละเอียดลับสมมติ", advisorName,
			advisorPhone, advisorEmail, advisorLine} {
			if strings.Contains(log, value) {
				t.Errorf("the log has %q", value)
			}
		}
	})

	// Go: the reads answer what Fastify's query parser finds, so an empty query or "&" alone is no
	// parameter, and HEAD answers as GET does without a body.
	run("takes an empty query as none and answers HEAD like GET", func(t *testing.T) {
		studentID := e.readStudent(t, 5)

		for _, url := range []string{roundURL + "?", roundURL + "?&", roundURL + "?&&"} {
			if got := e.get(t, url, studentID, auth.RoleStudent).status; got != http.StatusOK {
				t.Errorf("%s: %d", url, got)
			}
		}
		for _, url := range []string{roundURL + "?=", roundURL + "?a", clubsURL + "?&a=1"} {
			if got := e.get(t, url, studentID, auth.RoleStudent).status; got != http.StatusBadRequest {
				t.Errorf("%s: %d", url, got)
			}
		}
		head := e.raw(t, http.MethodHead, roundURL, studentID, auth.RoleStudent, "", "")
		get := e.get(t, roundURL, studentID, auth.RoleStudent)
		if head.status != http.StatusOK || head.header.Get("Content-Length") != strconv.Itoa(len(get.body)) ||
			!slices.Equal(head.header.Values("Content-Type"), get.header.Values("Content-Type")) {
			t.Errorf("HEAD %d %v", head.status, head.header)
		}
	})
}
