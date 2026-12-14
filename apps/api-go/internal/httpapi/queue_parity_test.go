package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/auth"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
)

// The cases below were sent to the real Node api (NODE_ENV=production, connected as club_app,
// default queue settings) on 2026-12-14, against a throwaway Postgres seeded with
// queueParitySeed, and its answers recorded in testdata/node-queue-parity.json. Here the same
// requests go, in the same order, to the Go api on a database seeded the same way, and every
// answer must be the same byte for byte: status, body (key order included), the headers the
// routes set, and whether the connection closes. An admitted ticket's admittedUntil and
// secondsLeft depend on when the run happened, so both sides replace them (<time>, <seconds>)
// once they have matched toISOString()'s exact format and a whole number of seconds within the
// admission TTL; the rounds' windows are fixed dates and stay as they are. docs/go-migration.md
// ("ผล G4") says how to capture the file again.

const queueParityFile = "testdata/node-queue-parity.json"

// queueParitySeed is the capture's data, every value made up: users 1–19 and rounds 1–5, in this
// order, so the ids in the requests and answers are the same on both sides. The tickets are
// written relative to the DB clock when the seed runs: an admitted ticket left from when round 2
// had a queue, one in the closed round 4, and in round 5 (max_active 2) a ticket idle for an hour,
// one past its admission TTL though still polled, and a waiting one behind them.
var queueParitySeed = []string{
	`INSERT INTO users (login_id, full_name, role, password_hash, must_change_password)
   SELECT login_id, 'นักเรียนสมมติ ' || login_id, role, 'not-a-real-hash', login_id = 'qp-newbie'
   FROM unnest(ARRAY[
     'qp-admin', 'qp-newbie', 'qp-noprofile', 'qp-a1', 'qp-a2', 'qp-a3', 'qp-a4', 'qp-off',
     'qp-off-ticket', 'qp-upcoming', 'qp-closed-live', 'qp-closed', 'qp-none', 'qp-idle', 'qp-ttl',
     'qp-behind', 'qp-polls', 'qp-writes', 'qp-valid'
   ]) WITH ORDINALITY AS v(login_id, ord),
   LATERAL (SELECT CASE WHEN login_id = 'qp-admin' THEN 'admin' ELSE 'student' END AS role) r
   ORDER BY ord`,
	`INSERT INTO student_profiles (user_id, grade, classroom, seat_no)
   SELECT id, grade, '1', id FROM (VALUES
     (2, 1), (4, 1), (5, 1), (6, 1), (7, 1), (8, 2), (9, 2), (10, 3), (11, 4), (12, 4), (13, 5),
     (14, 6), (15, 6), (16, 6), (17, 1), (18, 1), (19, 1)
   ) AS v(id, grade)`,
	`INSERT INTO rounds (term, grade, opens_at, closes_at, max_active) VALUES
     ('qp-1', 1, '2000-01-01T00:00:00Z', '2099-01-01T00:00:00Z', 2),
     ('qp-1', 2, '2000-01-01T00:00:00Z', '2099-01-01T00:00:00Z', NULL),
     ('qp-1', 3, '2099-01-01T00:00:00Z', '2099-02-01T00:00:00.123Z', 150),
     ('qp-0', 4, '2000-01-01T00:00:00Z', '2000-02-01T00:00:00Z', 150),
     ('qp-1', 6, '2000-01-01T00:00:00Z', '2099-01-01T00:00:00Z', 2)`,
	`INSERT INTO queue_tickets (round_id, student_id, status, created_at, last_seen_at, admitted_at)
   VALUES (2, 9, 'admitted', clock_timestamp(), now(), now())`,
	`INSERT INTO queue_tickets (round_id, student_id, status, created_at, last_seen_at, admitted_at)
   VALUES (4, 11, 'admitted', clock_timestamp(), now(), now())`,
	`INSERT INTO queue_tickets (round_id, student_id, status, created_at, last_seen_at, admitted_at)
   VALUES (5, 14, 'admitted', clock_timestamp(), now() - interval '1 hour', now() - interval '1 hour')`,
	`INSERT INTO queue_tickets (round_id, student_id, status, created_at, last_seen_at, admitted_at)
   VALUES (5, 15, 'admitted', clock_timestamp(), now(), now() - interval '601 seconds')`,
	`INSERT INTO queue_tickets (round_id, student_id, status, created_at, last_seen_at)
   VALUES (5, 16, 'waiting', clock_timestamp(), now())`,
}

func seedQueueParity(t *testing.T, pg *pgtest.Postgres) {
	t.Helper()
	for _, sql := range queueParitySeed {
		pg.ExecAsOwner(t, sql)
	}
}

// The seeded users the cases act as (qpAdmin is 1, the admin of studentParityRun.cookie).
const (
	qpAdmin = iota + 1
	qpNewbie
	qpNoProfile
	qpA1
	qpA2
	qpA3
	qpA4
	qpOff
	qpOffTicket
	qpUpcoming
	qpClosedLive
	qpClosed
	qpNone
	qpIdle
	qpTTL
	qpBehind
	qpPolls
	qpWrites
	qpValid
)

var (
	admittedUntilField = regexp.MustCompile(`"admittedUntil":"\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z"`)
	secondsLeftField   = regexp.MustCompile(`"secondsLeft":(\d+)([,}])`)
)

// scrubQueueTimes replaces an admitted ticket's times (see above); anything in another format or
// out of range is left for the comparison to catch.
func scrubQueueTimes(body string) string {
	body = admittedUntilField.ReplaceAllString(body, `"admittedUntil":"<time>"`)
	return secondsLeftField.ReplaceAllStringFunc(body, func(m string) string {
		parts := secondsLeftField.FindStringSubmatch(m)
		if n, err := strconv.Atoi(parts[1]); err != nil || n > 600 {
			return m
		}
		return `"secondsLeft":<seconds>` + parts[2]
	})
}

func (p *studentParityRun) queueCases() {
	get := func(name string, userID int) { p.get(name, queueURL, userID) }
	post := func(name, url string, userID int) { p.send(name, http.MethodPost, url, userID, "{}") }
	join := func(name string, userID int) { post(name, joinURL, userID) }
	beat := func(name string, userID int) { post(name, heartbeatURL, userID) }
	done := func(name string, userID int) { post(name, doneURL, userID) }

	// The guard: before the query and the body.
	get("read no cookie", 0)
	get("read admin", qpAdmin)
	p.get("read admin with a query", queueURL+"?roundId=1", qpAdmin)
	get("read must-change", qpNewbie)
	get("read no profile", qpNoProfile)
	p.send("join no cookie, bad body", http.MethodPost, joinURL, 0, `{"x":1}`)
	p.send("join admin, bad body", http.MethodPost, joinURL, qpAdmin, `{"x":1}`)
	p.send("heartbeat must-change, bad body", http.MethodPost, heartbeatURL, qpNewbie, `{"x":1}`)
	done("done admin", qpAdmin)
	join("join no profile", qpNoProfile)
	beat("heartbeat no profile", qpNoProfile)
	done("done no profile", qpNoProfile)

	// Reads before anyone writes.
	get("read a1, no ticket", qpA1)
	p.step("HEAD read a1", rawRequest{method: http.MethodHead, path: queueURL, headers: []string{p.cookie(qpA1)}}, "")
	get("read without a round", qpNone)
	get("read upcoming", qpUpcoming)
	get("read closed with a live ticket", qpClosedLive)
	get("read closed without a ticket", qpClosed)
	get("read without a queue, ticket left", qpOffTicket)
	get("read without a queue, no ticket", qpOff)
	get("read idle ticket", qpIdle)
	get("read ticket past its TTL", qpTTL)
	get("read waiting behind stale tickets", qpBehind)
	for _, q := range []string{"?roundId=1", "?", "?&", "?=", "?a", "?studentId=4"} {
		p.get("read query "+q, queueURL+q, qpA1)
	}
	p.send("POST read path", http.MethodPost, queueURL, qpA1, "{}")
	p.get("GET join path", joinURL, qpA1)
	p.send("PUT join path", http.MethodPut, joinURL, qpA1, "{}")
	p.send("POST join path with a slash", http.MethodPost, joinURL+"/", qpA1, "{}")

	// Join.
	join("join a1 (room: admitted)", qpA1)
	join("join a1 again", qpA1)
	join("join a2 (room: admitted)", qpA2)
	join("join a3 (full: waiting 1)", qpA3)
	join("join a4 (full: waiting 2)", qpA4)
	join("join a3 again", qpA3)
	get("read a4 waiting", qpA4)
	get("read a1 admitted", qpA1)
	join("join upcoming", qpUpcoming)
	join("join closed", qpClosed)
	join("join closed with a live ticket", qpClosedLive)
	join("join without a round", qpNone)
	join("join without a queue", qpOff)
	join("join without a queue, ticket left", qpOffTicket)
	p.send("join path with a query", http.MethodPost, joinURL+"?studentId=5", qpA3, "{}")

	// Heartbeat.
	beat("heartbeat a3 waiting", qpA3)
	beat("heartbeat a1 admitted", qpA1)
	beat("heartbeat without a round", qpNone)
	beat("heartbeat without a queue", qpOff)
	beat("heartbeat without a queue, ticket left", qpOffTicket)
	beat("heartbeat upcoming, no ticket", qpUpcoming)
	beat("heartbeat closed with a live ticket", qpClosedLive)
	beat("heartbeat closed without a ticket", qpClosed)
	beat("heartbeat past its TTL", qpTTL)
	beat("heartbeat idle", qpIdle)
	get("read idle after the heartbeats", qpIdle)
	beat("heartbeat behind (stale ones expire: admitted)", qpBehind)
	get("read idle after the expiry", qpIdle)
	get("read past its TTL after the expiry", qpTTL)
	join("join idle again (back of the queue)", qpIdle)

	// Done.
	done("done a1 admitted", qpA1)
	done("done a1 again", qpA1)
	get("read a1 done", qpA1)
	get("read a3 before its heartbeat", qpA3)
	beat("heartbeat a3 (the freed slot)", qpA3)
	get("read a4 moved up", qpA4)
	done("done a4 waiting", qpA4)
	done("done without a round", qpNone)
	done("done upcoming, no ticket", qpUpcoming)
	done("done closed with a live ticket", qpClosedLive)
	done("done without a queue, ticket left", qpOffTicket)
	done("done without a queue, no ticket", qpOff)
	join("join a1 after done (waiting)", qpA1)
	beat("heartbeat a4 after done", qpA4)

	// Validation, one body at a time, by a student of the open round with a queue.
	for _, url := range []string{joinURL, heartbeatURL, doneURL} {
		for _, tc := range []struct{ name, body string }{
			{"studentId", `{"studentId":1}`},
			{"roundId", `{"roundId":1}`},
			{"position", `{"position":1}`},
			{"wrong-case key", `{"StudentId":1}`},
			{"__proto__", `{"__proto__":{"x":1}}`},
			{"array", `[]`},
			{"null", `null`},
			{"string", `"text"`},
			{"number", `1`},
			{"broken JSON", `{`},
			{"JSON after JSON", `{} {}`},
		} {
			p.send(url+" "+tc.name, http.MethodPost, url, qpValid, tc.body)
		}
		p.send(url+" no body", http.MethodPost, url, qpValid, "")
		p.send(url+" text/plain", http.MethodPost, url, qpValid, "{}", "Content-Type: text/plain")
		p.send(url+" form", http.MethodPost, url, qpValid, "a=1", "Content-Type: application/x-www-form-urlencoded")
	}
	p.send("join JSON with charset", http.MethodPost, joinURL, qpValid, "{}", "Content-Type: application/json; charset=utf-8")
	p.send("heartbeat JSON with a BOM", http.MethodPost, heartbeatURL, qpValid, "\uFEFF{}", jsonType)
	p.send("done whitespace around", http.MethodPost, doneURL, qpValid, " {} \n", jsonType)

	// The budgets: reads and heartbeats share 60 a minute, joins and dones 20, each counted after
	// the guard and validation, apart from each other.
	for i := 1; i <= 30; i++ {
		get(fmt.Sprintf("polls read %d", i), qpPolls)
		beat(fmt.Sprintf("polls heartbeat %d", i), qpPolls)
	}
	beat("polls heartbeat 61", qpPolls)
	get("polls read 62", qpPolls)
	p.step("polls HEAD 63", rawRequest{method: http.MethodHead, path: queueURL, headers: []string{p.cookie(qpPolls)}}, "")
	join("polls join (writes budget)", qpPolls)
	done("polls done (writes budget)", qpPolls)
	for i := 1; i <= 10; i++ {
		join(fmt.Sprintf("writes join %d", i), qpWrites)
		done(fmt.Sprintf("writes done %d", i), qpWrites)
	}
	join("writes join 21", qpWrites)
	done("writes done 22", qpWrites)
	p.send("writes invalid body", http.MethodPost, joinURL, qpWrites, `{"x":1}`)
	beat("writes heartbeat (polls budget)", qpWrites)
	get("writes read (polls budget)", qpWrites)
	join("another student keeps their budget", qpA2)
}

// runQueueParity sends every queue case to the api at addr, which serves a database seeded with
// queueParitySeed and signs sessions with secret, and returns the answers, times scrubbed.
func runQueueParity(t *testing.T, addr, secret string) []parityExpectation {
	t.Helper()
	run := &studentParityRun{
		parityRun: &parityRun{t: t, addr: addr, secret: secret, tokens: map[string]string{}},
		sessions:  auth.NewSessions(secret, time.Now),
	}
	run.queueCases()
	for i := range run.got {
		run.got[i].Body = scrubQueueTimes(run.got[i].Body)
		// Node names HTTP/1.1's default; closes is what tells a connection's fate.
		run.got[i].Headers = slices.DeleteFunc(run.got[i].Headers, func(h string) bool {
			return h == "connection: keep-alive"
		})
	}
	return run.got
}

func TestQueueRoutesAnswerAsNode(t *testing.T) {
	raw, err := os.ReadFile(queueParityFile)
	if err != nil {
		t.Fatal(err)
	}
	var fixture studentParityFixture
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	pg := pgtest.StartMigrated(t)
	seedQueueParity(t, pg)
	secret := pgtest.RandomHex(t, 32)
	// A clock that stands still for the rate limit, as the capture's requests of one student all
	// fell in one second: Retry-After is the whole window, 60.
	at := time.Now()
	app := newAppWith(t, Options{DB: newPool(t, pg.AppURL()), JWTSecret: secret,
		Now: func() time.Time { return at }}, nil)

	got := runQueueParity(t, startServer(t, app.handler), secret)

	if len(fixture.Cases) != len(got) {
		t.Errorf("%d cases recorded, %d sent", len(fixture.Cases), len(got))
	}
	compareParity(t, fixture.Cases, got)
}

func TestScrubQueueTimes(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`{"status":"admitted","admittedUntil":"2026-12-14T03:00:00.123Z","secondsLeft":599}`,
			`{"status":"admitted","admittedUntil":"<time>","secondsLeft":<seconds>}`},
		{`{"secondsLeft":0}`, `{"secondsLeft":<seconds>}`},
		{`{"secondsLeft":601}`, `{"secondsLeft":601}`},
		{`{"admittedUntil":"2026-12-14T03:00:00Z"}`, `{"admittedUntil":"2026-12-14T03:00:00Z"}`},
	} {
		if got := scrubQueueTimes(tc.in); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.in, got, tc.want)
		}
	}
}
