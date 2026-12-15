package httpapi

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/auth"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/roundlock"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seattest"
)

// The admin's rounds and clubs across the two apis on one database, as the seat and queue interop
// tests do for students (D3 in docs/go-migration.md): a round either one creates is the other's to
// edit and delete, an edit through either one promotes waiters who joined through the other, and
// the two take the same import and round locks (roundlock), so an edit through one waits for an
// edit or a lock held through the other. Skipped without Node 24, except in CI.

func TestAdminWritesAcrossTheNodeAndGoApis(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	pool, err := db.NewPool(t.Context(), pg.AppURL(), concurrencyPool)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	secret := pgtest.RandomHex(t, 32)
	nodeURL := "http://" + startNodeAPI(t, pg.AppURL(), secret)
	app := newAppWith(t, Options{DB: pool, JWTSecret: secret}, nil)
	goURL := "http://" + startServer(t, app.handler)
	sessions := auth.NewSessions(secret, time.Now)
	token := func(t *testing.T, userID int, role auth.Role) string {
		t.Helper()
		tok, err := sessions.Issue(auth.User{ID: userID, Role: role})
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	admin := token(t, seattest.CreateUser(t, pool, "admin"), auth.RoleAdmin)
	send := func(t *testing.T, base, method, path, body string) interopSeat {
		t.Helper()
		return interopSend(t, method, base+path, body, admin)
	}
	roundIn := func(t *testing.T, a interopSeat) adminRoundView {
		t.Helper()
		var v adminAnswerView
		if err := json.Unmarshal([]byte(a.body), &v); err != nil || v.Round == nil {
			t.Fatalf("%d %s", a.status, a.body)
		}
		return *v.Round
	}
	checkInvariants := func(t *testing.T) {
		t.Helper()
		if v := seattest.InvariantViolations(t, pool); len(v) > 0 {
			t.Errorf("registration invariants broken:\n%s", strings.Join(v, "\n"))
		}
	}
	newRoundBody := func(t *testing.T, grade int) string {
		t.Helper()
		return `{"term":"` + seattest.UniqueTerm(t) + `","grade":` + strconv.Itoa(grade) +
			`,"opensAt":"2030-06-01T08:00:00+07:00","closesAt":"2030-06-01T16:00:00+07:00","maxActive":150}`
	}
	// A waiter for a full club of an open round without a queue, joined through base.
	fullClubWithWaiter := func(t *testing.T, base string) (roundID, clubID, waiter int) {
		t.Helper()
		pg.TruncateAsOwner(t, "rounds")
		roundID = seattest.CreateOpenRound(t, pool, 1)
		seattest.SetMaxActive(t, pool, roundID, nil)
		clubID = seattest.CreateClub(t, pool, roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Capacity: seattest.Capacity(1)})
		students := seattest.CreateStudents(t, pool, 2, seattest.StudentOptions{})
		seattest.SeatStudent(t, pool, students[0], clubID)
		joined := interopSend(t, http.MethodPost, base+waitlistURL, clubKey(clubID, seattest.NewKey(t)),
			token(t, students[1], auth.RoleStudent))
		if joined.status != http.StatusOK {
			t.Fatalf("join %d %s", joined.status, joined.body)
		}
		return roundID, clubID, students[1]
	}

	for _, tc := range []struct{ name, creator, editor string }{
		{"a round created through Node is edited and deleted through Go", nodeURL, goURL},
		{"a round created through Go is edited and deleted through Node", goURL, nodeURL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			created := send(t, tc.creator, http.MethodPost, adminRoundsURL, newRoundBody(t, 2))
			r := roundIn(t, created)
			again := send(t, tc.editor, http.MethodPost, adminRoundsURL,
				`{"term":"`+r.Term+`","grade":2,"opensAt":"2030-06-01T08:00:00+07:00","closesAt":"2030-06-01T16:00:00+07:00","maxActive":150}`)
			edited := send(t, tc.editor, http.MethodPatch, adminRoundURL(r.ID), `{"maxActive":null}`)
			onCreator := send(t, tc.creator, http.MethodGet, adminRoundsURL+"?term="+r.Term, "")
			onEditor := send(t, tc.editor, http.MethodGet, adminRoundsURL+"?term="+r.Term, "")
			deleted := send(t, tc.editor, http.MethodDelete, adminRoundURL(r.ID), "")
			deletedAgain := send(t, tc.creator, http.MethodDelete, adminRoundURL(r.ID), "")

			if created.status != http.StatusCreated {
				t.Errorf("create %d %s", created.status, created.body)
			}
			if again.status != http.StatusConflict || !strings.Contains(again.body, "round_exists") {
				t.Errorf("same term and grade: %d %s", again.status, again.body)
			}
			if got := roundIn(t, edited); edited.status != http.StatusOK || got.MaxActive != nil || got.OpensAt != r.OpensAt {
				t.Errorf("edit %d %s", edited.status, edited.body)
			}
			if onCreator.status != http.StatusOK || onCreator.body != onEditor.body {
				t.Errorf("lists differ:\n%s\n%s", onCreator.body, onEditor.body)
			}
			if deleted.status != http.StatusNoContent || deletedAgain.status != http.StatusNotFound {
				t.Errorf("delete %d, again %d %s", deleted.status, deletedAgain.status, deletedAgain.body)
			}
		})
	}

	t.Run("the club list reads the same through both apis", func(t *testing.T) {
		roundID, clubID, _ := fullClubWithWaiter(t, goURL)
		mustExec(t, pool, `INSERT INTO club_advisors (club_id, full_name, phone, email, line_id)
       VALUES ($1, 'ครูสมมติ ที่ปรึกษา', '080-000-0003', NULL, 'fictional.line')`, clubID)

		onNode := send(t, nodeURL, http.MethodGet, adminRoundClubsURL(roundID), "")
		onGo := send(t, goURL, http.MethodGet, adminRoundClubsURL(roundID), "")

		if onNode.status != http.StatusOK || onGo.body != onNode.body {
			t.Errorf("Node %d %s\nGo   %d %s", onNode.status, onNode.body, onGo.status, onGo.body)
		}
		checkInvariants(t)
	})

	t.Run("a capacity raised through Node promotes a waiter who joined through Go", func(t *testing.T) {
		_, clubID, waiter := fullClubWithWaiter(t, goURL)

		raised := send(t, nodeURL, http.MethodPatch, adminClubURL(clubID), `{"capacity":2}`)

		if raised.status != http.StatusOK || !strings.Contains(raised.body, `"registered":2`) {
			t.Errorf("Node edit %d %s", raised.status, raised.body)
		}
		wantInts(t, "held", seattest.HeldClubs(t, pool, waiter), []int{clubID})
		checkInvariants(t)
	})

	t.Run("a capacity raised through Go promotes a waiter who joined through Node", func(t *testing.T) {
		_, clubID, waiter := fullClubWithWaiter(t, nodeURL)

		raised := send(t, goURL, http.MethodPatch, adminClubURL(clubID), `{"capacity":2}`)

		if raised.status != http.StatusOK || !strings.Contains(raised.body, `"registered":2`) {
			t.Errorf("Go edit %d %s", raised.status, raised.body)
		}
		wantInts(t, "held", seattest.HeldClubs(t, pool, waiter), []int{clubID})
		checkInvariants(t)
	})

	for _, tc := range []struct{ name, joiner, editor string }{
		{"a round reopened through Go promotes a waiter who joined through Node", nodeURL, goURL},
		{"a round reopened through Node promotes a waiter who joined through Go", goURL, nodeURL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			roundID, clubID, waiter := fullClubWithWaiter(t, tc.joiner)
			seattest.MoveWindow(t, pool, roundID, -2*3600, -60)
			mustExec(t, pool, "UPDATE clubs SET capacity = 2 WHERE id = $1", clubID)

			reopened := send(t, tc.editor, http.MethodPatch, adminRoundURL(roundID),
				`{"closesAt":"`+isoIn(time.Hour)+`"}`)

			if got := roundIn(t, reopened); reopened.status != http.StatusOK || got.Status != "open" || got.TotalRegistered != 2 {
				t.Errorf("reopen %d %s", reopened.status, reopened.body)
			}
			wantInts(t, "held", seattest.HeldClubs(t, pool, waiter), []int{clubID})
			checkInvariants(t)
		})
	}

	// Node's round edit takes the import lock first, then the round lock: each held through Go
	// makes it wait, and it goes on once Go commits.
	for _, tc := range []struct {
		name string
		hold func(t *testing.T, tx db.Querier, roundID int)
	}{
		{"a Node round edit waits for the import lock Go holds", func(t *testing.T, tx db.Querier, _ int) {
			if err := roundlock.Import(t.Context(), tx); err != nil {
				t.Fatal(err)
			}
		}},
		{"a Node round edit waits for the round lock Go holds", func(t *testing.T, tx db.Querier, roundID int) {
			if _, err := roundlock.Round(t.Context(), tx, roundID); err != nil {
				t.Fatal(err)
			}
		}},
		{"a Node club edit waits for the round lock Go holds", func(t *testing.T, tx db.Querier, roundID int) {
			if _, err := roundlock.Round(t.Context(), tx, roundID); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			roundID, clubID, waiter := fullClubWithWaiter(t, goURL)
			held := holdingTx(t, pool)
			tc.hold(t, held, roundID)
			path, body := adminClubURL(clubID), `{"capacity":2}`
			if strings.Contains(tc.name, "round edit") {
				path, body = adminRoundURL(roundID), `{"maxActive":5}`
			}

			pending := make(chan interopSeat, 1)
			go func() { pending <- send(t, nodeURL, http.MethodPatch, path, body) }()
			seattest.WaitForAdvisoryLockWaiter(t, pool)
			if err := held.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}

			if got := <-pending; got.status != http.StatusOK {
				t.Errorf("Node edit after the lock: %d %s", got.status, got.body)
			}
			if path == adminClubURL(clubID) {
				wantInts(t, "held", seattest.HeldClubs(t, pool, waiter), []int{clubID})
			}
			checkInvariants(t)
		})
	}

	// The other way round: Node holds the locks of its own edit while its UPDATE waits for a row
	// this test locks, and the same edit through Go waits for Node's lock, not the row.
	for _, tc := range []struct {
		name, lockedRow, path, body, lockSQL string
	}{
		{"a Go round edit waits for the import lock a Node round edit holds",
			"SELECT 1 FROM rounds WHERE id = $1 FOR UPDATE", "round", `{"maxActive":5}`, importLockSQL},
		{"a Go club edit waits for the round lock a Node club edit holds",
			"SELECT 1 FROM clubs WHERE id = $1 FOR UPDATE", "club", `{"capacity":2}`, roundOfClubLockSQL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			roundID, clubID, waiter := fullClubWithWaiter(t, goURL)
			path, rowID := adminRoundURL(roundID), roundID
			if tc.path == "club" {
				path, rowID = adminClubURL(clubID), clubID
			}
			rowLock := holdingTx(t, pool)
			rowLockPID := backendPID(t, rowLock)
			mustExec(t, rowLock, tc.lockedRow, rowID)

			onNode := make(chan interopSeat, 1)
			go func() { onNode <- send(t, nodeURL, http.MethodPatch, path, tc.body) }()
			nodeWaiter := seattest.WaitForLockWaiter(t, pool, func(w seattest.LockWaiter) bool {
				return w.PID != rowLockPID && w.WaitEvent != "advisory"
			})
			onGo := make(chan interopSeat, 1)
			go func() { onGo <- send(t, goURL, http.MethodPatch, path, tc.body) }()
			goWaiter := seattest.WaitForLockWaiter(t, pool, func(w seattest.LockWaiter) bool {
				return w.PID != rowLockPID && w.PID != nodeWaiter.PID
			})
			if goWaiter.WaitEvent != "advisory" || goWaiter.Query != tc.lockSQL {
				t.Errorf("Go waits %+v", goWaiter)
			}
			if err := rowLock.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}

			if got := <-onNode; got.status != http.StatusOK {
				t.Errorf("Node edit %d %s", got.status, got.body)
			}
			if got := <-onGo; got.status != http.StatusOK {
				t.Errorf("Go edit %d %s", got.status, got.body)
			}
			if tc.path == "club" {
				wantInts(t, "held", seattest.HeldClubs(t, pool, waiter), []int{clubID})
			}
			checkInvariants(t)
		})
	}
}
