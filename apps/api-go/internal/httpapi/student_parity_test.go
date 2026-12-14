package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/auth"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
)

// The cases below were sent to the real Node api (NODE_ENV=production, connected as club_app)
// on 2026-12-14, against a throwaway Postgres seeded with studentParitySeed, and its answers
// recorded in testdata/node-student-parity.json. Here the same requests go, in the same order,
// to the Go api on a database seeded the same way, and every answer must be the same byte for
// byte: status, body (key order included), the headers the routes set, and whether the
// connection closes. The times a request writes (registeredAt, joinedAt, an admin change's at)
// differ between two runs, so both sides replace them with <time> once they have matched
// toISOString()'s exact format; the rounds' windows are fixed dates and stay as they are.
// docs/go-migration.md ("ผล G3") says how to capture the file again.

const studentParityFile = "testdata/node-student-parity.json"

// studentParitySeed is the capture's data, every value made up: users 1–19, rounds 1–4, clubs
// 1–8, in this order, so the ids in the requests and answers are the same on both sides.
var studentParitySeed = []string{
	`INSERT INTO users (login_id, full_name, role, password_hash, must_change_password)
   SELECT login_id, 'นักเรียนสมมติ ' || login_id, role, 'not-a-real-hash', login_id = 'parity-newbie'
   FROM unnest(ARRAY[
     'parity-admin', 'parity-s1', 'parity-s2', 'parity-s4', 'parity-holder', 'parity-assigned',
     'parity-moved', 'parity-removed', 'parity-wlremoved', 'parity-newbie', 'parity-noprofile',
     'parity-g2-admitted', 'parity-g2-none', 'parity-g2-waiting', 'parity-g3', 'parity-g4',
     'parity-g5', 'parity-limited', 'parity-valid'
   ]) WITH ORDINALITY AS v(login_id, ord),
   LATERAL (SELECT CASE WHEN login_id = 'parity-admin' THEN 'admin' ELSE 'student' END AS role) r
   ORDER BY ord`,
	`INSERT INTO student_profiles (user_id, grade, classroom, seat_no)
   SELECT id, grade, '1', id FROM (VALUES
     (2, 1), (3, 1), (4, 1), (5, 1), (6, 1), (7, 1), (8, 1), (9, 1), (10, 1),
     (12, 2), (13, 2), (14, 2), (15, 3), (16, 4), (17, 5), (18, 1), (19, 1)
   ) AS v(id, grade)`,
	`INSERT INTO rounds (term, grade, opens_at, closes_at, max_active) VALUES
     ('parity-1', 1, '2000-01-01T00:00:00Z', '2099-01-01T00:00:00Z', NULL),
     ('parity-1', 2, '2000-01-01T00:00:00Z', '2099-01-01T00:00:00Z', 150),
     ('parity-1', 3, '2099-01-01T00:00:00Z', '2099-02-01T00:00:00.123Z', 150),
     ('parity-0', 4, '2000-01-01T00:00:00Z', '2000-02-01T00:00:00Z', 150)`,
	`INSERT INTO clubs (round_id, club_code, name, capacity, description) VALUES
     (1, 'P001', 'ชุมนุมสมมติ หนึ่ง', 2, E'บรรทัดแรก\nบรรทัดสอง "อ้าง" <b>&</b>'),
     (1, 'P002', 'ชุมนุมสมมติ สอง', 1, ''),
     (1, 'P003', 'ชุมนุมสมมติ ปิด', 0, ''),
     (1, 'P004', 'ชุมนุมสมมติ สี่', 30, ''),
     (2, 'Q001', 'ชุมนุมสมมติ คิว', 5, ''),
     (3, 'U001', 'ชุมนุมสมมติ ยังไม่เปิด', 5, ''),
     (4, 'Z001', 'ชุมนุมสมมติ ปิดแล้ว', 5, ''),
     (4, 'Z002', 'ชุมนุมสมมติ ปิดแล้วสอง', 5, '')`,
	`INSERT INTO club_advisors (club_id, full_name, phone, email, line_id) VALUES
     (1, 'ครูสมมติ ที่ปรึกษา', '080-000-0002', 'fictional.advisor@example.com', 'fictional.line'),
     (1, 'ครูสมมติ คนที่สอง', NULL, NULL, NULL)`,
	// The holder of P002, an admin's seat (assigned), move (moved) and removal (removed), an
	// admin's removal from a waitlist, and a seat in the closed round, each with its events.
	`INSERT INTO registrations (round_id, student_id, club_id) VALUES
     (1, 5, 2), (1, 6, 4), (1, 7, 4), (4, 16, 7)`,
	`UPDATE clubs SET registered = CASE id WHEN 2 THEN 1 WHEN 4 THEN 2 WHEN 7 THEN 1 END
   WHERE id IN (2, 4, 7)`,
	`INSERT INTO registration_events
     (round_id, student_id, club_id, from_club_id, event_type, actor_id, idempotency_key) VALUES
     (1, 5, 2, NULL, 'register', 5, 'parity-key-holder-0001'),
     (1, 6, 4, NULL, 'admin_assign', 1, 'parity-key-admin-0001'),
     (1, 7, 1, NULL, 'register', 7, 'parity-key-moved-00001'),
     (1, 7, 4, 1, 'admin_assign', 1, 'parity-key-admin-0002'),
     (1, 8, 1, NULL, 'register', 8, 'parity-key-removed-001'),
     (1, 8, 1, NULL, 'admin_remove', 1, 'parity-key-admin-0003'),
     (1, 9, 2, NULL, 'waitlist_join', 9, 'parity-key-wlremoved-1'),
     (1, 9, 2, NULL, 'waitlist_leave', 1, 'parity-key-admin-0004'),
     (4, 16, 7, NULL, 'register', 16, 'parity-key-g4-00000001')`,
	`INSERT INTO queue_tickets (round_id, student_id, status, created_at, last_seen_at, admitted_at)
   VALUES (2, 12, 'admitted', clock_timestamp(), now(), now())`,
	`INSERT INTO queue_tickets (round_id, student_id, status, created_at, last_seen_at)
   VALUES (2, 14, 'waiting', clock_timestamp(), now())`,
}

func seedStudentParity(t *testing.T, pg *pgtest.Postgres) {
	t.Helper()
	for _, sql := range studentParitySeed {
		pg.ExecAsOwner(t, sql)
	}
}

// The seeded users the cases act as.
const (
	pAdmin       = 1
	pS1          = 2
	pS2          = 3
	pS4          = 4
	pHolder      = 5
	pAssigned    = 6
	pMoved       = 7
	pRemoved     = 8
	pWLRemoved   = 9
	pNewbie      = 10
	pNoProfile   = 11
	pG2Admitted  = 12
	pG2None      = 13
	pG2Waiting   = 14
	pG3          = 15
	pG4          = 16
	pG5          = 17
	pLimited     = 18
	pValid       = 19
	pUnknownClub = 2_000_000_000
)

var isoTimeField = regexp.MustCompile(`"(registeredAt|joinedAt|at)":"\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z"`)

// scrubTimes replaces the times a request wrote (see above); a time in any other format is left
// for the comparison to catch.
func scrubTimes(body string) string { return isoTimeField.ReplaceAllString(body, `"$1":"<time>"`) }

// studentParityRun sends the cases as the seeded users, with tokens signed by secret.
type studentParityRun struct {
	*parityRun
	sessions *auth.Sessions
}

func (p *studentParityRun) cookie(userID int) string {
	p.t.Helper()
	role := auth.RoleStudent
	if userID == pAdmin {
		role = auth.RoleAdmin
	}
	token, err := p.sessions.Issue(auth.User{ID: userID, Role: role})
	if err != nil {
		p.t.Fatal(err)
	}
	return "Cookie: session=" + token
}

func (p *studentParityRun) get(name, path string, userID int) {
	p.t.Helper()
	req := rawRequest{method: http.MethodGet, path: path}
	if userID != 0 {
		req.headers = []string{p.cookie(userID)}
	}
	p.step(name, req, "")
}

// send is a write with a raw body as JSON (body "" = no body and no content type).
func (p *studentParityRun) send(name, method, path string, userID int, body string, headers ...string) {
	p.t.Helper()
	req := rawRequest{method: method, path: path, headers: headers}
	if body != "" {
		req.body = []byte(body)
		if len(headers) == 0 {
			req.headers = []string{jsonType}
		}
	}
	if userID != 0 {
		req.headers = append(req.headers, p.cookie(userID))
	}
	p.step(name, req, "")
}

func clubKey(clubID any, key string) string {
	return fmt.Sprintf(`{"clubId":%v,"idempotencyKey":"%s"}`, clubID, key)
}

func onlyKey(key string) string { return `{"idempotencyKey":"` + key + `"}` }

// k is a valid idempotency key, unique per label.
func k(label string) string { return "parity-" + label + strings.Repeat("0", max(0, 16-7-len(label))) }

func (p *studentParityRun) cases() {
	reg := func(name string, userID int, body string) {
		p.send(name, http.MethodPost, registrationURL, userID, body)
	}
	chg := func(name string, userID int, body string) {
		p.send(name, http.MethodPut, registrationURL, userID, body)
	}
	cancel := func(name string, userID int, body string) { p.send(name, http.MethodPost, cancelURL, userID, body) }
	join := func(name string, userID int, body string) { p.send(name, http.MethodPost, waitlistURL, userID, body) }
	leave := func(name string, userID int, body string) { p.send(name, http.MethodPost, leaveURL, userID, body) }

	// The guard: before the query and the body.
	p.get("round no cookie", roundURL, 0)
	p.get("round admin", roundURL, pAdmin)
	p.get("round must-change", roundURL, pNewbie)
	p.get("round no profile", roundURL, pNoProfile)
	p.get("clubs no profile", clubsURL, pNoProfile)
	p.get("clubs admin with a query", clubsURL+"?grade=1", pAdmin)
	reg("register no cookie, bad body", 0, `{"unexpected":true}`)
	reg("register admin, bad body", pAdmin, `{"unexpected":true}`)
	reg("register must-change, bad body", pNewbie, `{"unexpected":true}`)
	cancel("cancel no cookie", 0, onlyKey(k("nocookie")))

	// Reads.
	p.get("round s1", roundURL, pS1)
	p.get("clubs s1", clubsURL, pS1)
	p.step("HEAD round s1", rawRequest{method: http.MethodHead, path: roundURL, headers: []string{p.cookie(pS1)}}, "")
	p.step("HEAD clubs s1", rawRequest{method: http.MethodHead, path: clubsURL, headers: []string{p.cookie(pS1)}}, "")
	p.get("round grade 5 without a round", roundURL, pG5)
	p.get("clubs grade 5 without a round", clubsURL, pG5)
	p.get("round upcoming", roundURL, pG3)
	p.get("clubs upcoming", clubsURL, pG3)
	p.get("round closed with a seat", roundURL, pG4)
	p.get("clubs closed", clubsURL, pG4)
	p.get("round with a queue", roundURL, pG2None)
	p.get("clubs with a queue, admitted", clubsURL, pG2Admitted)
	p.get("clubs with a queue, no ticket", clubsURL, pG2None)
	p.get("clubs with a queue, waiting", clubsURL, pG2Waiting)
	p.get("round admin assigned", roundURL, pAssigned)
	p.get("round admin moved", roundURL, pMoved)
	p.get("round admin removed", roundURL, pRemoved)
	p.get("round admin removed from the waitlist", roundURL, pWLRemoved)
	p.get("clubs admin moved", clubsURL, pMoved)
	for _, q := range []string{"?grade=1", "?studentId=2", "?", "?&", "?&&", "?=", "?=1", "?a", "?a=", "?%20=1"} {
		p.get("round query "+q, roundURL+q, pS1)
	}
	p.get("clubs query ?roundId=1", clubsURL+"?roundId=1", pS1)
	p.send("POST round", http.MethodPost, roundURL, pS1, "{}")
	p.get("GET registration", registrationURL, pS1)
	p.send("PUT cancel", http.MethodPut, cancelURL, pS1, onlyKey(k("putcancel")))
	p.send("DELETE registration", http.MethodDelete, registrationURL, pS1, "")

	// Register.
	reg("register s1 P001", pS1, clubKey(1, k("s1-a")))
	reg("register s1 P001 replayed", pS1, clubKey(1, k("s1-a")))
	reg("register s1 P001 new key (already held)", pS1, clubKey(1, k("s1-b")))
	reg("register s1 P004 reusing the key", pS1, clubKey(4, k("s1-a")))
	reg("register s1 P004 (already registered)", pS1, clubKey(4, k("s1-c")))
	reg("register s1 unknown club", pS1, clubKey(pUnknownClub, k("s1-d")))
	reg("register s1 another grade's club", pS1, clubKey(5, k("s1-e")))
	reg("register s1 the closed round's club", pS1, clubKey(7, k("s1-f")))
	reg("register upcoming round", pG3, clubKey(6, k("g3-a")))
	reg("register closed round, club held", pG4, clubKey(7, k("g4-a")))
	reg("register closed round, other club", pG4, clubKey(8, k("g4-b")))
	reg("register no profile", pNoProfile, clubKey(1, k("np-a")))
	reg("register full club", pS2, clubKey(2, k("s2-a")))
	reg("register capacity 0", pS2, clubKey(3, k("s2-b")))

	// Waitlist.
	join("join a club with a free seat", pS2, clubKey(4, k("s2-c")))
	join("join capacity 0", pS2, clubKey(3, k("s2-d")))
	join("join the full club", pS2, clubKey(2, k("s2-e")))
	join("join the full club replayed", pS2, clubKey(2, k("s2-e")))
	join("join the full club new key (already waiting)", pS2, clubKey(2, k("s2-f")))
	join("join reusing a key for another club", pS2, clubKey(1, k("s2-e")))
	join("join the club held", pHolder, clubKey(2, k("holder-a")))
	join("join unknown club", pS2, clubKey(pUnknownClub, k("s2-g")))
	join("join upcoming round", pG3, clubKey(6, k("g3-b")))
	join("join no profile", pNoProfile, clubKey(2, k("np-b")))
	p.get("round s2 waiting", roundURL, pS2)
	p.get("clubs s2 waiting", clubsURL, pS2)
	leave("leave with no entry", pS4, onlyKey(k("s4-a")))
	leave("leave no round", pG5, onlyKey(k("g5-a")))
	leave("leave upcoming", pG3, onlyKey(k("g3-c")))
	leave("leave no profile", pNoProfile, onlyKey(k("np-c")))

	// Change and cancel.
	chg("change without a seat", pS4, clubKey(1, k("s4-b")))
	reg("register s4 P004", pS4, clubKey(4, k("s4-q")))
	p.send("register path with a query (already held)", http.MethodPost, registrationURL+"?studentId=2", pS4,
		clubKey(4, k("s4-r")))
	chg("change unknown club", pS4, clubKey(pUnknownClub, k("s4-c")))
	chg("change upcoming round", pG3, clubKey(6, k("g3-d")))
	chg("change closed round", pG4, clubKey(8, k("g4-c")))
	chg("change closed round, club held", pG4, clubKey(7, k("g4-d")))
	chg("change P004 to P001", pS4, clubKey(1, k("s4-d")))
	chg("change P004 to P001 replayed", pS4, clubKey(1, k("s4-d")))
	chg("change to the club held", pS4, clubKey(1, k("s4-e")))
	chg("change to the full club", pS4, clubKey(2, k("s4-f")))
	chg("change reusing a register key", pS1, clubKey(4, k("s1-a")))
	chg("change no profile", pNoProfile, clubKey(1, k("np-d")))
	cancel("cancel s4", pS4, onlyKey(k("s4-g")))
	cancel("cancel s4 again", pS4, onlyKey(k("s4-h")))
	cancel("cancel s4 replayed", pS4, onlyKey(k("s4-g")))
	cancel("cancel reusing a join key", pS2, onlyKey(k("s2-e")))
	cancel("cancel upcoming", pG3, onlyKey(k("g3-e")))
	cancel("cancel closed", pG4, onlyKey(k("g4-e")))
	cancel("cancel no round", pG5, onlyKey(k("g5-b")))
	cancel("cancel no profile", pNoProfile, onlyKey(k("np-e")))
	cancel("cancel the holder (promotes s2)", pHolder, onlyKey(k("holder-b")))
	p.get("round s2 promoted", roundURL, pS2)
	leave("leave after the promotion", pS2, onlyKey(k("s2-h")))
	join("join replayed after the promotion", pS2, clubKey(2, k("s2-e")))
	chg("change s2 out of the promoted seat", pS2, clubKey(4, k("s2-i")))
	p.get("round s2 changed", roundURL, pS2)

	// What an admin did, in a write's answer.
	reg("register the club an admin assigned", pAssigned, clubKey(4, k("as-a")))
	chg("change the moved student to the club held", pMoved, clubKey(4, k("mv-a")))
	reg("register replayed after an admin removal", pRemoved, clubKey(1, "parity-key-removed-001"))
	join("join replayed after an admin's waitlist removal", pWLRemoved, clubKey(2, "parity-key-wlremoved-1"))
	cancel("cancel without a seat after an admin removal", pRemoved, onlyKey(k("rm-a")))
	leave("leave after an admin's waitlist removal", pWLRemoved, onlyKey(k("wl-a")))
	cancel("cancel the assigned seat", pAssigned, onlyKey(k("as-b")))
	p.get("round after the student's own cancel", roundURL, pAssigned)

	// The queue gate.
	reg("register with a queue, admitted", pG2Admitted, clubKey(5, k("g2a-a")))
	reg("register with a queue, no ticket", pG2None, clubKey(5, k("g2n-a")))
	reg("register with a queue, waiting", pG2Waiting, clubKey(5, k("g2w-a")))
	chg("change with a queue, no ticket", pG2None, clubKey(5, k("g2n-b")))
	join("join with a queue, no ticket", pG2None, clubKey(5, k("g2n-c")))
	cancel("cancel with a queue, no ticket", pG2None, onlyKey(k("g2n-d")))
	leave("leave with a queue, no ticket", pG2None, onlyKey(k("g2n-e")))
	reg("register with a queue, no ticket, unknown club", pG2None, clubKey(pUnknownClub, k("g2n-f")))
	reg("register with a queue, replay without a ticket", pG2Admitted, clubKey(5, k("g2a-a")))

	// Validation (the student in P001 or nothing yet, each body on its own).
	for _, tc := range []struct{ name, body string }{
		{"extra studentId", `{"clubId":1,"idempotencyKey":"` + k("v-1") + `","studentId":2}`},
		{"extra roundId", `{"clubId":1,"idempotencyKey":"` + k("v-2") + `","roundId":1}`},
		{"wrong-case ClubId", `{"ClubId":1,"idempotencyKey":"` + k("v-3") + `"}`},
		{"wrong-case IdempotencyKey", `{"clubId":1,"IdempotencyKey":"` + k("v-4") + `"}`},
		{"clubId 1.5", clubKey("1.5", k("v-5"))},
		{"clubId as text", clubKey(`"1"`, k("v-6"))},
		{"clubId 0", clubKey(0, k("v-7"))},
		{"clubId -1", clubKey(-1, k("v-8"))},
		{"clubId -0", clubKey("-0", k("v-9"))},
		{"clubId 2147483648", clubKey("2147483648", k("v-10"))},
		{"clubId 1e400", clubKey("1e400", k("v-11"))},
		{"clubId null", clubKey("null", k("v-12"))},
		{"clubId true", clubKey("true", k("v-13"))},
		{"clubId array", clubKey("[1]", k("v-14"))},
		{"no clubId", onlyKey(k("v-15"))},
		{"no key", `{"clubId":1}`},
		{"key null", `{"clubId":1,"idempotencyKey":null}`},
		{"key as number", `{"clubId":1,"idempotencyKey":1234567890123456789}`},
		{"key 15", clubKey(1, strings.Repeat("a", 15))},
		{"key 129", clubKey(1, strings.Repeat("a", 129))},
		{"key with a space", clubKey(1, "not a valid key at all")},
		{"key with a dot", clubKey(1, "parity.key.with.dots")},
		{"key with Thai", clubKey(1, "คีย์ที่ไม่ใช่ASCIIเลยนะ")},
		{"key with escapes", `{"clubId":1,"idempotencyKey":"parity\u002dv\u002d16xxxxx"}`},
		{"empty object", `{}`},
		{"array", `[]`},
		{"null", `null`},
		{"string", `"text"`},
		{"broken JSON", `{"clubId":`},
		{"JSON after JSON", `{} {}`},
	} {
		reg("register "+tc.name, pValid, tc.body)
	}
	reg("register clubId 2147483647", pValid, clubKey(2147483647, k("v-20")))
	reg("register clubId 1.0", pValid, clubKey("1.0", k("v-21")))
	reg("register clubId 1e0 (already held)", pValid, clubKey("1e0", k("v-22")))
	reg("register clubId 1.0000000000000001 (already held)", pValid, clubKey("1.0000000000000001", k("v-23")))
	reg("register key 16 (already held)", pValid, clubKey(1, strings.Repeat("b", 16)))
	reg("register key 128 (already held)", pValid, clubKey(1, strings.Repeat("c", 128)))
	reg("register no body", pValid, "")
	p.send("register text/plain", http.MethodPost, registrationURL, pValid, clubKey(1, k("v-24")), "Content-Type: text/plain")
	p.send("register form", http.MethodPost, registrationURL, pValid, "clubId=1&idempotencyKey="+k("v-25"),
		"Content-Type: application/x-www-form-urlencoded")
	p.send("register JSON with charset", http.MethodPost, registrationURL, pValid, clubKey(1, k("v-26")),
		"Content-Type: application/json; charset=utf-8")
	p.send("register JSON with a BOM", http.MethodPost, registrationURL, pValid, "\uFEFF"+clubKey(1, k("v-27")), jsonType)
	cancel("cancel extra clubId", pValid, `{"idempotencyKey":"`+k("v-28")+`","clubId":1}`)
	cancel("cancel no key", pValid, `{}`)
	leave("leave extra clubId", pValid, `{"idempotencyKey":"`+k("v-29")+`","clubId":1}`)
	join("join wrong-case key", pValid, `{"clubid":2,"idempotencyKey":"`+k("v-30")+`"}`)
	chg("change 1.0", pValid, clubKey("4.0", k("v-31")))

	// The write budget: 30 a minute across the five writes, counted after validation.
	for i := 1; i <= 30; i++ {
		cancel(fmt.Sprintf("limited cancel %d", i), pLimited, onlyKey(k(fmt.Sprintf("lim-%d", i))))
	}
	reg("limited register 31", pLimited, clubKey(4, k("lim-31")))
	cancel("limited cancel 32", pLimited, onlyKey(k("lim-32")))
	reg("limited invalid body", pLimited, `{}`)
	p.get("limited read", roundURL, pLimited)
	cancel("another student keeps their budget", pS4, onlyKey(k("s4-z")))
}

type studentParityFixture struct {
	Comment string              `json:"_comment"`
	Cases   []parityExpectation `json:"cases"`
}

// runStudentParity sends every case to the api at addr, which serves a database seeded with
// studentParitySeed and signs sessions with secret, and returns the answers, times scrubbed.
func runStudentParity(t *testing.T, addr, secret string) []parityExpectation {
	t.Helper()
	run := &studentParityRun{
		parityRun: &parityRun{t: t, addr: addr, secret: secret, tokens: map[string]string{}},
		sessions:  auth.NewSessions(secret, time.Now),
	}
	run.cases()
	for i := range run.got {
		run.got[i].Body = scrubTimes(run.got[i].Body)
		// Node names HTTP/1.1's default; closes is what tells a connection's fate.
		run.got[i].Headers = slices.DeleteFunc(run.got[i].Headers, func(h string) bool {
			return h == "connection: keep-alive"
		})
	}
	return run.got
}

func TestStudentRoutesAnswerAsNode(t *testing.T) {
	raw, err := os.ReadFile(studentParityFile)
	if err != nil {
		t.Fatal(err)
	}
	var fixture studentParityFixture
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	pg := pgtest.StartMigrated(t)
	seedStudentParity(t, pg)
	secret := pgtest.RandomHex(t, 32)
	// A clock that stands still for the rate limit, as the capture's writes of one student all
	// fell in one second: Retry-After is the whole window, 60. Sessions are signed on the real
	// clock and verified on this one, which their two hours cover.
	at := time.Now()
	app := newAppWith(t, Options{DB: newPool(t, pg.AppURL()), JWTSecret: secret,
		Now: func() time.Time { return at }}, nil)

	got := runStudentParity(t, startServer(t, app.handler), secret)

	if len(fixture.Cases) != len(got) {
		t.Errorf("%d cases recorded, %d sent", len(fixture.Cases), len(got))
	}
	compareParity(t, fixture.Cases, got)
}
