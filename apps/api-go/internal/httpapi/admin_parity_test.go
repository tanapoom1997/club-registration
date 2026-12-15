package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/auth"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
)

// The cases below were sent to the real Node api (NODE_ENV=production, connected as club_app,
// default queue settings) on 2026-12-15, against a throwaway Postgres seeded with
// adminParitySeed, and its answers recorded in testdata/node-admin-parity.json. Here the same
// requests go, in the same order, to the Go api on a database seeded the same way, and every
// answer must be the same byte for byte: status, body (key order included), the headers the
// routes set, and whether the connection closes. No answer holds a time a request wrote (the
// rounds' windows come from the requests and the seed), so nothing is scrubbed; a round's status
// is computed at a clock fixed at the capture's date (adminParityCapturedAt), far from every
// window edge then. docs/go-migration.md ("ผล G5") says how to capture the file again.

const adminParityFile = "testdata/node-admin-parity.json"

// adminParityCapturedAt is when the capture ran, to the day.
var adminParityCapturedAt = time.Date(2026, 12, 15, 3, 0, 0, 0, time.UTC)

// adminParitySeed is the capture's data, every value made up: users 1–16, rounds 1–6 and clubs
// 1–5, in this order, so the ids in the requests and answers are the same on both sides.
//
//   - Round 1 (grade 1) is open: P001 with a free seat and two advisors, P002 full with two
//     waiters, P003 taking nobody, and three queue tickets (one admitted and one waiting, both
//     seen a day ahead so they stay live however long the run takes, and one long stale).
//   - Round 2 is upcoming and has no queue, round 4 is empty, round 5 has nothing but an ended
//     queue ticket.
//   - Round 3 is closed, and the holder of its one seat has moved up to grade 2 since.
//   - Round 6 is closed with free seats and two waiters, as an admin raising a capacity after
//     the close leaves it: reopening it promotes both.
var adminParitySeed = []string{
	`INSERT INTO users (login_id, full_name, role, password_hash, must_change_password)
   SELECT login_id, 'ผู้ใช้สมมติ ' || login_id, role, 'not-a-real-hash', login_id LIKE '%-new'
   FROM unnest(ARRAY[
     'ap-admin', 'ap-admin-new', 'ap-student', 'ap-student-new', 'ap-holder-a', 'ap-holder-b',
     'ap-waiter-1', 'ap-waiter-2', 'ap-moved', 'ap-holder-y', 'ap-waiter-y1', 'ap-waiter-y2',
     'ap-g4', 'ap-admitted', 'ap-waiting', 'ap-stale'
   ]) WITH ORDINALITY AS v(login_id, ord),
   LATERAL (SELECT CASE WHEN login_id LIKE 'ap-admin%' THEN 'admin' ELSE 'student' END AS role) r
   ORDER BY ord`,
	`INSERT INTO student_profiles (user_id, grade, classroom, seat_no)
   SELECT id, grade, '1', id FROM (VALUES
     (3, 1), (4, 1), (5, 1), (6, 1), (7, 1), (8, 1), (9, 2), (10, 1), (11, 1), (12, 1), (13, 4),
     (14, 1), (15, 1), (16, 1)
   ) AS v(id, grade)`,
	`INSERT INTO rounds (term, grade, opens_at, closes_at, max_active) VALUES
     ('ap-1', 1, '2000-01-01T00:00:00Z', '2099-01-01T00:00:00Z', 150),
     ('ap-1', 2, '2099-01-01T00:00:00Z', '2099-02-01T00:00:00.123Z', NULL),
     ('ap-0', 1, '2000-01-01T00:00:00Z', '2000-02-01T00:00:00Z', 150),
     ('ap-1', 3, '2000-01-01T00:00:00Z', '2099-01-01T00:00:00Z', 150),
     ('ap-1', 4, '2000-01-01T00:00:00Z', '2099-01-01T00:00:00Z', 150),
     ('ap-9', 1, '2000-03-01T00:00:00Z', '2000-04-01T00:00:00Z', 150)`,
	`INSERT INTO clubs (round_id, club_code, name, capacity, registered, description) VALUES
     (1, 'P001', 'ชุมนุมสมมติ หนึ่ง', 2, 1, E'บรรทัดแรก\nบรรทัดสอง "อ้าง" <b>&</b>'),
     (1, 'P002', 'ชุมนุมสมมติ สอง', 1, 1, ''),
     (1, 'P003', 'ชุมนุมสมมติ ปิด', 0, 0, ''),
     (3, 'Z001', 'ชุมนุมสมมติ ปิดแล้ว', 1, 1, ''),
     (6, 'Y001', 'ชุมนุมสมมติ เปิดใหม่', 3, 1, '')`,
	`INSERT INTO club_advisors (club_id, full_name, phone, email, line_id) VALUES
     (1, 'ครูสมมติ ที่ปรึกษา', '080-000-0002', 'fictional.advisor@example.com', 'fictional.line'),
     (1, 'ครูสมมติ คนที่สอง', NULL, NULL, NULL)`,
	`INSERT INTO registrations (round_id, student_id, club_id) VALUES
     (1, 5, 1), (1, 6, 2), (3, 9, 4), (6, 10, 5)`,
	`INSERT INTO waitlist_entries (round_id, student_id, club_id, created_at) VALUES
     (1, 7, 2, '2001-01-01T00:00:01Z'), (1, 8, 2, '2001-01-01T00:00:02Z'),
     (6, 11, 5, '2000-03-02T00:00:01Z'), (6, 12, 5, '2000-03-02T00:00:02Z')`,
	`INSERT INTO queue_tickets (round_id, student_id, status, created_at, last_seen_at, admitted_at)
   VALUES (1, 14, 'admitted', clock_timestamp(), now() + interval '1 day', now() + interval '1 day')`,
	`INSERT INTO queue_tickets (round_id, student_id, status, created_at, last_seen_at)
   VALUES (1, 15, 'waiting', clock_timestamp(), now() + interval '1 day')`,
	`INSERT INTO queue_tickets (round_id, student_id, status, created_at, last_seen_at)
   VALUES (1, 16, 'waiting', clock_timestamp(), now() - interval '1 hour')`,
	`INSERT INTO queue_tickets (round_id, student_id, status, created_at, last_seen_at)
   VALUES (5, 13, 'done', clock_timestamp(), now())`,
}

func seedAdminParity(t *testing.T, pg *pgtest.Postgres) {
	t.Helper()
	for _, sql := range adminParitySeed {
		pg.ExecAsOwner(t, sql)
	}
}

// The seeded users the cases act as.
const (
	apAdmin      = 1
	apAdminNew   = 2
	apStudent    = 3
	apStudentNew = 4
)

// pair is a named case of a loop; windowCase one with a window.
type (
	pair       struct{ name, value string }
	windowCase struct {
		name  string
		value [2]string
	}
)

// adminParityRun sends the cases as the seeded users, with tokens signed by secret.
type adminParityRun struct {
	*parityRun
	sessions *auth.Sessions
}

func (p *adminParityRun) cookie(userID int) string {
	p.t.Helper()
	role := auth.RoleStudent
	if userID == apAdmin || userID == apAdminNew {
		role = auth.RoleAdmin
	}
	token, err := p.sessions.Issue(auth.User{ID: userID, Role: role})
	if err != nil {
		p.t.Fatal(err)
	}
	return "Cookie: session=" + token
}

// call sends method to path as userID (0 = no session) with a raw body ("" = none) and its
// headers; a body without headers is sent as JSON.
func (p *adminParityRun) call(name, method, path string, userID int, body string, headers ...string) {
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

// jsonLiteral is s as a JSON string literal, with <, > and & as they are.
func jsonLiteral(s string) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s) // a string always encodes
	return strings.TrimSuffix(b.String(), "\n")
}

func (p *adminParityRun) cases() {
	const (
		rounds  = "/api/admin/rounds"
		batch   = "/api/admin/rounds/batch"
		get     = http.MethodGet
		head    = http.MethodHead
		post    = http.MethodPost
		patch   = http.MethodPatch
		del     = http.MethodDelete
		put     = http.MethodPut
		window  = `"opensAt":"2030-06-01T08:00:00+07:00","closesAt":"2030-06-01T16:00:00+07:00"`
		emoji   = "\U0001F600"
		emojiQ  = "%F0%9F%98%80"
		unknown = "2000000000"
	)
	roundPath := func(id string) string { return rounds + "/" + id }
	clubsPath := func(id string) string { return rounds + "/" + id + "/clubs" }
	clubPath := func(id string) string { return "/api/admin/clubs/" + id }
	admin := func(name, method, path, body string, headers ...string) {
		p.call(name, method, path, apAdmin, body, headers...)
	}
	create := func(name, body string, headers ...string) { admin(name, post, rounds, body, headers...) }
	createWith := func(name, fields string) { create(name, "{"+fields+"}") }
	roundBody := func(term string, grade any, opensAt, closesAt string, maxActive any) string {
		return fmt.Sprintf(`{"term":%s,"grade":%v,"opensAt":%q,"closesAt":%q,"maxActive":%v}`,
			jsonLiteral(term), grade, opensAt, closesAt, maxActive)
	}
	withWindow := func(opensAt, closesAt string) string {
		return roundBody("ap-window", 1, opensAt, closesAt, 150)
	}

	// The guard: after the body is parsed, before the params, query and body are validated.
	p.call("list no cookie", get, rounds, 0, "")
	p.call("HEAD list no cookie", head, rounds, 0, "")
	p.call("list student", get, rounds, apStudent, "")
	p.call("list must-change student", get, rounds, apStudentNew, "")
	p.call("list must-change admin", get, rounds, apAdminNew, "")
	p.call("list student with a bad query", get, rounds+"?term=", apStudent, "")
	p.call("create no cookie, bad body", post, rounds, 0, `{"nonsense":true}`)
	p.call("create student, bad body", post, rounds, apStudent, `{"nonsense":true}`)
	p.call("create no cookie, broken JSON", post, rounds, 0, `{`)
	p.call("create student, form body", post, rounds, apStudent, "a=1",
		"Content-Type: application/x-www-form-urlencoded")
	p.call("batch student", post, batch, apStudent, `{}`)
	p.call("patch student, bad id and body", patch, roundPath("abc"), apStudent, `{"x":1}`)
	p.call("patch must-change admin", patch, roundPath("1"), apAdminNew, `{"maxActive":1}`)
	p.call("delete no cookie, bad id", del, roundPath("abc"), 0, "")
	p.call("delete student", del, roundPath("4"), apStudent, "")
	p.call("clubs student, bad id", get, clubsPath("abc"), apStudent, "")
	p.call("clubs no cookie", get, clubsPath("1"), 0, "")
	p.call("HEAD clubs student", head, clubsPath("1"), apStudent, "")
	p.call("club patch student, bad id and body", patch, clubPath("abc"), apStudent, `{"nonsense":true}`)
	p.call("club patch must-change admin", patch, clubPath("1"), apAdminNew, `{"capacity":1}`)
	p.call("club patch no cookie", patch, clubPath("1"), 0, `{"capacity":1}`)

	// The list and its query, a plain object: unknown parameters are dropped.
	admin("list all", get, rounds, "")
	admin("HEAD list all", head, rounds, "")
	for _, q := range []string{
		"?term=ap-1", "?term=ap-0", "?term=nothing", "?term=", "?term", "?term=ap-1&term=ap-0",
		"?term=%20ap-1%20", "?term=+ap-1+", "?Term=ap-1", "?foo=1", "?term=ap-1&foo", "?term=%zz",
		"?term=%E0%A4", "?term=ap%2D1", "?te%72m=ap-1", "?&", "?=", "?term=ap-1=x", "?term=%",
		"?term=" + strings.Repeat("a", 32), "?term=" + strings.Repeat("a", 33),
		"?term=" + strings.Repeat(emojiQ, 32), "?term=" + strings.Repeat(emojiQ, 33),
		"?term=%00", "?term=a%0Ab", "?term=a%C2%85b", "?term=%E2%80%A8ap-1%E2%80%A9",
		"?term=%EF%BB%BFap-1", "?term=%C2%A0ap-1", "?term=a%09b",
	} {
		admin("list query "+q, get, rounds+q, "")
	}

	// Create.
	create("create, Thai time", roundBody("ap-new", 3, "2030-06-01T08:00:00+07:00", "2030-06-01T16:00:00+07:00", 120))
	create("create again: round_exists", roundBody("ap-new", 3, "2030-06-01T08:00:00+07:00", "2030-06-01T16:00:00+07:00", 120))
	create("create without a queue", roundBody("ap-new", 4, "2030-06-01T08:00:00+07:00", "2030-06-01T16:00:00+07:00", "null"))
	create("create with microseconds", roundBody("ap-new", 5, "2030-06-01T01:00:00.1234567Z", "2030-06-01T09:00:00.9999999Z", 1))
	create("create padded term", roundBody("  ap-pad  ", 1, "2030-06-01T01:00:00Z", "2030-06-01T09:00:00Z", 10000))
	create("create term of 32 emoji", roundBody(strings.Repeat(emoji, 32), 1, "2030-06-01T01:00:00Z", "2030-06-01T09:00:00Z", 1))
	create("create term with no-break spaces around", roundBody(" ap-nbsp　", 1, "2030-06-01T01:00:00Z", "2030-06-01T09:00:00Z", 1))
	create("create grade 1.0, maxActive 1e0", roundBody("ap-num", "1.0", "2030-06-01T01:00:00Z", "2030-06-01T09:00:00Z", "1e0"))
	create("create grade 6.000000000000001", roundBody("ap-num", "6.000000000000001", "2030-06-01T01:00:00Z", "2030-06-01T09:00:00Z", 1))
	create("create at the earliest instant", roundBody("ap-min", 1, "1999-12-31T17:00:00Z", "1999-12-31T17:00:00.001Z", 1))
	create("create at the latest instant", roundBody("ap-max", 1, "2099-12-31T23:59:59.998+07:00", "2099-12-31T16:59:59.9999999Z", 1))
	create("create with offsets -00:00 and +23:59", roundBody("ap-off", 1, "2030-06-01T00:00:00-00:00", "2030-06-02T00:00:00+23:59", 1))
	create("create on 29 February 2032", roundBody("ap-leap", 1, "2032-02-29T00:00:00Z", "2032-03-01T00:00:00Z", 1))
	create("create with charset", roundBody("ap-charset", 1, "2030-06-01T00:00:00Z", "2030-06-02T00:00:00Z", 1),
		"Content-Type: application/json; charset=utf-8")
	create("create with a BOM", "\uFEFF"+roundBody("ap-bom", 1, "2030-06-01T00:00:00Z", "2030-06-02T00:00:00Z", 1))

	// Refused by the window and its bounds.
	for _, c := range []windowCase{
		{"closesAt equal to opensAt", [2]string{"2030-06-01T08:00:00Z", "2030-06-01T08:00:00Z"}},
		{"closesAt before opensAt", [2]string{"2030-06-01T08:00:00Z", "2030-06-01T07:00:00Z"}},
		{"equal at the millisecond", [2]string{"2030-06-01T08:00:00.0001Z", "2030-06-01T08:00:00.0009Z"}},
		{"no timezone", [2]string{"2030-06-01T08:00:00", "2030-06-01T16:00:00"}},
		{"a lower-case t", [2]string{"2030-06-01t08:00:00Z", "2030-06-01T16:00:00Z"}},
		{"a lower-case z", [2]string{"2030-06-01T08:00:00z", "2030-06-01T16:00:00Z"}},
		{"a Buddhist year", [2]string{"2569-06-01T08:00:00+07:00", "2569-06-01T16:00:00+07:00"}},
		{"just before 2000 in Thailand", [2]string{"1999-12-31T16:59:59.999Z", "2030-06-01T16:00:00Z"}},
		{"2100 in Thailand", [2]string{"2030-06-01T08:00:00Z", "2099-12-31T17:00:00Z"}},
		{"2100 by the offset", [2]string{"2030-06-01T08:00:00Z", "2100-01-01T00:00:00+07:00"}},
		{"an offset of 24 hours", [2]string{"2030-06-01T08:00:00+24:00", "2030-06-01T16:00:00Z"}},
		{"an offset without a colon", [2]string{"2030-06-01T08:00:00+0700", "2030-06-01T16:00:00Z"}},
		{"an offset of hours only", [2]string{"2030-06-01T08:00:00+07", "2030-06-01T16:00:00Z"}},
		{"29 February 2030", [2]string{"2030-02-29T08:00:00Z", "2030-03-01T16:00:00Z"}},
		{"31 April", [2]string{"2030-04-31T08:00:00Z", "2030-05-01T16:00:00Z"}},
		{"hour 24", [2]string{"2030-06-01T24:00:00Z", "2030-06-02T16:00:00Z"}},
		{"a leap second", [2]string{"2030-06-30T23:59:60Z", "2030-07-01T16:00:00Z"}},
		{"no seconds", [2]string{"2030-06-01T08:00Z", "2030-06-01T16:00Z"}},
		{"a point without digits", [2]string{"2030-06-01T08:00:00.Z", "2030-06-01T16:00:00Z"}},
		{"a comma for the fraction", [2]string{"2030-06-01T08:00:00,5Z", "2030-06-01T16:00:00Z"}},
		{"a space for T", [2]string{"2030-06-01 08:00:00Z", "2030-06-01 16:00:00Z"}},
		{"one-digit month", [2]string{"2030-6-01T08:00:00Z", "2030-6-01T16:00:00Z"}},
		{"a date only", [2]string{"2030-06-01", "2030-06-02"}},
		{"padded with spaces", [2]string{" 2030-06-01T08:00:00Z", "2030-06-01T16:00:00Z "}},
		{"a five-digit year", [2]string{"+02030-06-01T08:00:00Z", "2030-06-01T16:00:00Z"}},
		{"a fraction past the latest instant", [2]string{"2030-06-01T08:00:00Z", "2099-12-31T17:00:00.0000001Z"}},
		{"the earliest instant less a fraction", [2]string{"1999-12-31T16:59:59.9999999Z", "2030-06-01T16:00:00Z"}},
	} {
		create("create refused: "+c.name, withWindow(c.value[0], c.value[1]))
	}
	createWith("create refused: opensAt a number", `"term":"ap-x","grade":1,"opensAt":1906189200000,"closesAt":"2030-06-01T16:00:00Z","maxActive":1`)
	createWith("create refused: opensAt null", `"term":"ap-x","grade":1,"opensAt":null,"closesAt":"2030-06-01T16:00:00Z","maxActive":1`)
	for _, g := range []string{"0", "7", "1.5", `"1"`, "null", "true", "-1", "1e400", "[1]", "-0"} {
		create("create refused: grade "+g, roundBody("ap-x", g, "2030-06-01T08:00:00Z", "2030-06-01T16:00:00Z", 1))
	}
	for _, m := range []string{"0", "10001", "1.5", `"5"`, "-0", "true", "-1", "1e400", "1e-400"} {
		create("create refused: maxActive "+m, roundBody("ap-x", 1, "2030-06-01T08:00:00Z", "2030-06-01T16:00:00Z", m))
	}
	createWith("create refused: no maxActive", `"term":"ap-x","grade":1,`+window)
	createWith("create refused: no grade", `"term":"ap-x",`+window+`,"maxActive":1`)
	createWith("create refused: no term", `"grade":1,`+window+`,"maxActive":1`)
	for _, c := range []pair{
		{"empty", `""`},
		{"blank", `"   "`},
		{"33 characters", jsonLiteral(strings.Repeat("a", 33))},
		{"33 emoji", jsonLiteral(strings.Repeat(emoji, 33))},
		{"a bell", `"a\u0007b"`},
		{"a next line", `"a\u0085b"`},
		{"a tab inside", `"a\tb"`},
		{"a number", "5"},
		{"null", "null"},
		{"an array", `["ap-x"]`},
	} {
		createWith("create refused: term "+c.name, `"term":`+c.value+`,"grade":1,`+window+`,"maxActive":1`)
	}
	createWith("create refused: an extra field", `"term":"ap-x","grade":1,`+window+`,"maxActive":1,"status":"open"`)
	createWith("create refused: a key in the wrong case", `"Term":"ap-x","grade":1,`+window+`,"maxActive":1`)
	create("create refused: __proto__", `{"__proto__":{"x":1},"term":"ap-x","grade":1,`+window+`,"maxActive":1}`)
	create("create refused: constructor.prototype", `{"constructor":{"prototype":{}},"term":"ap-x"}`)
	create("create refused: constructor", `{"constructor":1,"term":"ap-x","grade":1,`+window+`,"maxActive":1}`)
	for _, c := range []pair{
		{"an array", `[]`},
		{"null", `null`},
		{"a string", `"text"`},
		{"a number", `1`},
		{"broken JSON", `{`},
		{"JSON after JSON", `{} {}`},
		{"an empty object", `{}`},
	} {
		create("create refused: "+c.name, c.value)
	}
	p.call("create refused: no body", post, rounds, apAdmin, "")
	create("create refused: text/plain", roundBody("ap-x", 1, "2030-06-01T08:00:00Z", "2030-06-01T16:00:00Z", 1),
		"Content-Type: text/plain")
	create("create refused: a form", "term=ap-x", "Content-Type: application/x-www-form-urlencoded")
	admin("PUT rounds", put, rounds, `{}`)
	admin("POST rounds with a slash", post, rounds+"/", roundBody("ap-x", 1, "2030-06-01T08:00:00Z", "2030-06-01T16:00:00Z", 1))
	admin("POST round path", post, roundPath("1"), `{}`)
	admin("GET round path", get, roundPath("1"), "")
	admin("list after the creates", get, rounds, "")

	// The batch: every grade, the same window.
	batchBody := func(term string, maxActive any) string {
		return fmt.Sprintf(`{"term":%s,"opensAt":"2030-07-01T08:00:00+07:00","closesAt":"2030-07-01T16:00:00.5+07:00","maxActive":%v}`,
			jsonLiteral(term), maxActive)
	}
	admin("batch", post, batch, batchBody("ap-2", 100))
	admin("batch again: round_exists", post, batch, batchBody("ap-2", 100))
	admin("batch of a term with some grades: round_exists", post, batch, batchBody("ap-1", 100))
	admin("batch without a queue, padded term", post, batch, batchBody(" ap-3 ", "null"))
	admin("batch refused: closesAt equal to opensAt", post, batch,
		`{"term":"ap-4","opensAt":"2030-07-01T08:00:00Z","closesAt":"2030-07-01T08:00:00Z","maxActive":1}`)
	admin("batch refused: a grade", post, batch,
		`{"term":"ap-4","grade":1,"opensAt":"2030-07-01T08:00:00Z","closesAt":"2030-07-01T09:00:00Z","maxActive":1}`)
	admin("batch refused: no maxActive", post, batch,
		`{"term":"ap-4","opensAt":"2030-07-01T08:00:00Z","closesAt":"2030-07-01T09:00:00Z"}`)
	admin("batch refused: empty term", post, batch, batchBody("", 1))
	admin("batch refused: a Buddhist year", post, batch,
		`{"term":"ap-4","opensAt":"2569-07-01T08:00:00Z","closesAt":"2569-07-01T09:00:00Z","maxActive":1}`)
	admin("batch refused: broken JSON", post, batch, `{`)
	p.call("batch refused: no body", post, batch, apAdmin, "")
	admin("GET batch", get, batch, "")
	admin("PUT batch", put, batch, `{}`)
	admin("PATCH batch", patch, batch, `{"maxActive":1}`)
	admin("DELETE batch", del, batch, "")

	// The round edit (round 7 is the first create's).
	edit := func(name, id, body string, headers ...string) { admin(name, patch, roundPath(id), body, headers...) }
	edit("patch maxActive", "7", `{"maxActive":99}`)
	edit("patch maxActive null", "7", `{"maxActive":null}`)
	edit("patch maxActive 1.0", "7", `{"maxActive":1.0}`)
	edit("patch closesAt", "7", `{"closesAt":"2030-06-01T18:00:00+07:00"}`)
	edit("patch the whole window", "7", `{"opensAt":"2030-06-02T08:00:00+07:00","closesAt":"2030-06-02T16:00:00+07:00","maxActive":5}`)
	edit("patch opensAt with microseconds", "7", `{"opensAt":"2030-06-02T01:00:00.0000005Z"}`)
	edit("patch refused: closesAt before the stored opensAt", "7", `{"closesAt":"2030-06-01T00:00:00Z"}`)
	edit("patch refused: opensAt after the stored closesAt", "7", `{"opensAt":"2031-01-01T00:00:00Z"}`)
	edit("patch refused: closesAt at the stored opensAt, within the millisecond", "7", `{"closesAt":"2030-06-02T01:00:00.0000004Z"}`)
	edit("patch refused: both, closesAt first", "7", `{"opensAt":"2030-06-02T08:00:00Z","closesAt":"2030-06-02T07:00:00Z"}`)
	edit("patch refused: a term", "7", `{"term":"ap-other","maxActive":99}`)
	edit("patch refused: a grade", "7", `{"grade":5,"maxActive":99}`)
	edit("patch refused: nothing", "7", `{}`)
	edit("patch refused: a Buddhist year", "7", `{"closesAt":"2569-06-01T16:00:00+07:00"}`)
	edit("patch refused: maxActive 0", "7", `{"maxActive":0}`)
	edit("patch refused: maxActive as text", "7", `{"maxActive":"5"}`)
	edit("patch refused: opensAt null", "7", `{"opensAt":null}`)
	edit("patch refused: closesAt null", "7", `{"closesAt":null,"maxActive":1}`)
	edit("patch refused: a key in the wrong case", "7", `{"MaxActive":1}`)
	edit("patch refused: an array", "7", `[]`)
	edit("patch refused: broken JSON", "7", `{"maxActive":`)
	p.call("patch refused: no body", patch, roundPath("7"), apAdmin, "")
	edit("patch refused: text/plain", "7", `{"maxActive":1}`, "Content-Type: text/plain")
	edit("patch unknown round", unknown, `{"maxActive":10}`)
	edit("patch the largest id", "2147483647", `{"maxActive":10}`)
	for _, id := range []string{"abc", "0", "-1", "1.5", "2147483648", "-0", "Infinity", "1e400",
		"%20", "0x", "1_0", "NaN", "99999999999"} {
		edit("patch id "+id, id, `{"maxActive":150}`)
	}
	for _, id := range []string{"01", "1.0", "1e0", "%201", "1%20", "0x1", "0b1", "0o1", "+1",
		"%2B1", "1.", ".1e1", "%091%0A"} {
		edit("patch id "+id, id, `{"maxActive":150}`)
	}
	admin("patch empty id", patch, rounds+"/", `{"maxActive":150}`)
	admin("patch a slash after the id", patch, roundPath("1")+"/", `{"maxActive":150}`)
	admin("patch id ..", patch, roundPath(".."), `{"maxActive":150}`)
	admin("delete empty id", del, rounds+"/", "")
	admin("club patch empty id", patch, "/api/admin/clubs/", `{"capacity":1}`)
	admin("list with a double slash", get, "/api/admin//rounds", "")
	edit("patch reopens a closed round and promotes", "6", `{"closesAt":"2099-06-01T00:00:00Z"}`)
	edit("patch refused: reopening with a moved student", "3", `{"closesAt":"2099-06-01T00:00:00Z"}`)
	edit("patch a closed round that stays closed", "3", `{"maxActive":5}`)
	edit("patch round 2 back on a queue", "2", `{"maxActive":30}`)

	// The delete: 204 with no body, 404 once gone, 409 while anything is attached.
	remove := func(name, id string, body string, headers ...string) {
		admin(name, del, roundPath(id), body, headers...)
	}
	remove("delete an empty round", "4", "")
	remove("delete it again", "4", "")
	remove("delete refused: clubs attached", "1", "")
	remove("delete refused: only a queue ticket", "5", "")
	remove("delete unknown", unknown, "")
	remove("delete id abc", "abc", "")
	remove("delete id 0", "0", "")
	remove("delete with a JSON body", "13", `{"anything":1}`)
	remove("delete with a text body", "14", "text", "Content-Type: text/plain")
	remove("delete with broken JSON", "15", `{`)
	remove("delete with a form body", "15", "a=1", "Content-Type: application/x-www-form-urlencoded")
	remove("delete with a query", "15?force=1", "")
	admin("list after the deletes", get, rounds, "")

	// A round's clubs.
	admin("clubs of round 1", get, clubsPath("1"), "")
	admin("HEAD clubs of round 1", head, clubsPath("1"), "")
	admin("clubs of round 1 by 01", get, clubsPath("01"), "")
	admin("clubs with a query", get, clubsPath("1")+"?roundId=2", "")
	admin("clubs of round 2", get, clubsPath("2"), "")
	admin("clubs of round 3", get, clubsPath("3"), "")
	admin("clubs of round 6", get, clubsPath("6"), "")
	admin("clubs unknown", get, clubsPath(unknown), "")
	for _, id := range []string{"abc", "0", "-1", "99999999999", "1.5", "%20"} {
		admin("clubs id "+id, get, clubsPath(id), "")
	}
	admin("clubs with a slash", get, clubsPath("1")+"/", "")
	admin("clubs empty round id", get, rounds+"//clubs", "")
	admin("clubs round id .", get, rounds+"/./clubs", "")
	admin("clubs round id ..", get, rounds+"/../clubs", "")
	admin("clubs of an unclean path", get, "/api/admin//rounds/1/clubs", "")
	admin("POST clubs", post, clubsPath("1"), `{}`)

	// The club edit.
	club := func(name, id, body string, headers ...string) { admin(name, patch, clubPath(id), body, headers...) }
	club("club patch every field", "1", `{"name":"  ชุมนุมใหม่สมมติ  ","description":"รายละเอียดใหม่","capacity":40}`)
	club("club patch capacity", "1", `{"capacity":2}`)
	club("club patch refused: capacity below registered", "1", `{"capacity":0}`)
	club("club patch refused: below registered with a name", "1", `{"name":"ชื่อใหม่","capacity":0}`)
	club("club patch capacity -0", "3", `{"capacity":-0}`)
	club("club patch capacity 1e-400", "3", `{"capacity":1e-400}`)
	club("club patch capacity 10000", "3", `{"capacity":10000}`)
	club("club patch capacity 1.0", "3", `{"capacity":1.0}`)
	for _, c := range []string{"10001", "10.5", `"10"`, "null", "-1", "1e400", "true"} {
		club("club patch refused: capacity "+c, "3", `{"capacity":`+c+`}`)
	}
	club("club patch raises a full club and promotes", "2", `{"capacity":2}`)
	club("club patch the same capacity again", "2", `{"capacity":2}`)
	club("club patch a name only", "2", `{"name":"ชุมนุมสมมติ สองใหม่"}`)
	for _, c := range []pair{
		{"200 Thai letters", jsonLiteral(strings.Repeat("ก", 200))},
		{"200 emoji", jsonLiteral(strings.Repeat(emoji, 200))},
		{"no-break spaces", `" ชื่อสมมติ "`},
		{"a BOM", `"\ufeffชื่อสมมติ"`},
		{"line separators", `" ชื่อสมมติ "`},
		{"a lone surrogate", `"ชื่อ\ud800สมมติ"`},
		{"markup", `"<b>ชื่อ</b> & \"อ้าง\""`},
		{"padded with new lines", `"\n ชื่อสมมติ \r\n"`},
	} {
		club("club patch name: "+c.name, "3", `{"name":`+c.value+`}`)
	}
	for _, c := range []pair{
		{"blank", `"   "`},
		{"empty", `""`},
		{"201 Thai letters", jsonLiteral(strings.Repeat("ก", 201))},
		{"201 emoji", jsonLiteral(strings.Repeat(emoji, 201))},
		{"a bell", `"ชุมนุม\u0007"`},
		{"a tab inside", `"a\tb"`},
		{"a new line inside", `"a\nb"`},
		{"a next line", `"a\u0085"`},
		{"null", "null"},
		{"a number", "5"},
		{"NUL", `"a\u0000b"`},
	} {
		club("club patch refused: name "+c.name, "3", `{"name":`+c.value+`}`)
	}
	for _, c := range []pair{
		{"empty", `""`},
		{"blank", `"   "`},
		{"line breaks and tabs", `"บรรทัด\nสอง\tแท็บ\r\nสาม\r"`},
		{"2000 Thai letters", jsonLiteral(strings.Repeat("ก", 2000))},
		{"2000 emoji", jsonLiteral(strings.Repeat(emoji, 2000))},
	} {
		club("club patch description: "+c.name, "3", `{"description":`+c.value+`}`)
	}
	for _, c := range []pair{
		{"2001 Thai letters", jsonLiteral(strings.Repeat("ก", 2001))},
		{"NUL", `"a\u0000b"`},
		{"a bell", `"a\u0007b"`},
		{"a vertical tab", `"a\u000bb"`},
		{"a next line", `"a\u0085b"`},
		{"null", "null"},
		{"a number", "1"},
	} {
		club("club patch refused: description "+c.name, "3", `{"description":`+c.value+`}`)
	}
	for _, c := range []pair{
		{"nothing", `{}`},
		{"a club code", `{"clubCode":"X1"}`},
		{"registered", `{"registered":0}`},
		{"a round id", `{"roundId":1,"capacity":1}`},
		{"a key in the wrong case", `{"Capacity":1}`},
		{"__proto__", `{"__proto__":{"capacity":1}}`},
		{"an array", `[]`},
		{"null", `null`},
		{"broken JSON", `{"capacity":`},
	} {
		club("club patch refused: "+c.name, "3", c.value)
	}
	p.call("club patch refused: no body", patch, clubPath("3"), apAdmin, "")
	club("club patch refused: text/plain", "3", `{"capacity":1}`, "Content-Type: text/plain")
	club("club patch unknown", unknown, `{"capacity":10}`)
	for _, id := range []string{"abc", "0", "-1", "1.5", "2147483648"} {
		club("club patch id "+id, id, `{"capacity":10}`)
	}
	club("club patch id 1.0", "1.0", `{"capacity":3}`)
	club("club patch id %201", "%201", `{"capacity":3}`)
	admin("GET club", get, clubPath("1"), "")
	admin("PUT club", put, clubPath("1"), `{"capacity":3}`)
	admin("clubs of round 1 after the edits", get, clubsPath("1"), "")
	admin("list at the end", get, rounds, "")
}

// runAdminParity sends every admin case to the api at addr, which serves a database seeded with
// adminParitySeed and signs sessions with secret, and returns the answers.
func runAdminParity(t *testing.T, addr, secret string) []parityExpectation {
	t.Helper()
	run := &adminParityRun{
		parityRun: &parityRun{t: t, addr: addr, secret: secret, tokens: map[string]string{}},
		sessions:  auth.NewSessions(secret, time.Now),
	}
	run.cases()
	for i := range run.got {
		// Node names HTTP/1.1's default; closes is what tells a connection's fate.
		run.got[i].Headers = slices.DeleteFunc(run.got[i].Headers, func(h string) bool {
			return h == "connection: keep-alive"
		})
	}
	return run.got
}

func TestAdminRoundAndClubRoutesAnswerAsNode(t *testing.T) {
	raw, err := os.ReadFile(adminParityFile)
	if err != nil {
		t.Fatal(err)
	}
	var fixture studentParityFixture
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	pg := pgtest.StartMigrated(t)
	seedAdminParity(t, pg)
	secret := pgtest.RandomHex(t, 32)
	// The app clock stands still at the capture's date, so a round's status is the one Node gave
	// then: windows in 2030–2032 stay upcoming however late this runs. Sessions are signed on the
	// real clock and verified on this one; they carry no not-before, and expire after it.
	app := newAppWith(t, Options{DB: newPool(t, pg.AppURL()), JWTSecret: secret,
		Now: func() time.Time { return adminParityCapturedAt }}, nil)

	got := runAdminParity(t, startServer(t, app.handler), secret)

	if len(fixture.Cases) != len(got) {
		t.Errorf("%d cases recorded, %d sent", len(fixture.Cases), len(got))
	}
	compareParity(t, fixture.Cases, got)
}
