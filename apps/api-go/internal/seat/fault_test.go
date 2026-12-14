package seat_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/queue"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/roundlock"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seat"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seattest"
)

// Go: every statement of the seat engine can fail (a dropped connection, a statement timeout, a
// cancelled request), and a failure must reach the caller as an error, never as an answer, so
// the route's transaction rolls back. Each case below runs one operation on real Postgres once
// to count its statements, then again once per statement with that statement failing, and
// requires the injected failure back every time and the data untouched (each attempt runs in a
// transaction that the error rolls back). The statements that do run are real ones: only the
// failure is injected, Postgres is not mocked.

var errInjected = errors.New("injected statement failure")

// failingQuerier runs statements on q, except the failAt-th (1-based; 0 = none), which fails.
type failingQuerier struct {
	q      db.Querier
	failAt int
	n      int
}

func (f *failingQuerier) fails() bool {
	f.n++
	return f.n == f.failAt
}

func (f *failingQuerier) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if f.fails() {
		return pgconn.CommandTag{}, errInjected
	}
	return f.q.Exec(ctx, sql, args...)
}

func (f *failingQuerier) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if f.fails() {
		return nil, errInjected
	}
	return f.q.Query(ctx, sql, args...)
}

func (f *failingQuerier) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if f.fails() {
		return failedRow{}
	}
	return f.q.QueryRow(ctx, sql, args...)
}

type failedRow struct{}

func (failedRow) Scan(...any) error { return errInjected }

var errRolledBack = errors.New("rolled back on purpose")

// failEveryStatement checks op as described above. op gets the querier to run on.
func failEveryStatement(t *testing.T, pool *db.Pool, op func(ctx context.Context, q db.Querier) error) {
	t.Helper()
	ctx := t.Context()
	before := snapshot(t, pool)
	counter := &failingQuerier{}
	err := db.WithTx(ctx, pool, func(tx pgx.Tx) error {
		counter.q = tx
		if err := op(ctx, counter); err != nil {
			return err
		}
		return errRolledBack
	})
	if !errors.Is(err, errRolledBack) {
		t.Fatalf("the operation fails without an injected failure: %v", err)
	}
	if counter.n == 0 {
		t.Fatal("the operation ran no statement")
	}
	for failAt := 1; failAt <= counter.n; failAt++ {
		err := db.WithTx(ctx, pool, func(tx pgx.Tx) error {
			return op(ctx, &failingQuerier{q: tx, failAt: failAt})
		})
		if !errors.Is(err, errInjected) {
			t.Errorf("statement %d of %d failing: got %v", failAt, counter.n, err)
		}
	}
	if after := snapshot(t, pool); after != before {
		t.Errorf("data changed:\n%s\n%s", before, after)
	}
}

// snapshot is every row the seat engine writes, as text.
func snapshot(t *testing.T, pool *db.Pool) string {
	t.Helper()
	var s string
	if err := pool.QueryRow(t.Context(), `SELECT concat_ws('|',
     (SELECT string_agg(c::text, ',' ORDER BY id) FROM clubs c),
     (SELECT string_agg(r::text, ',' ORDER BY id) FROM registrations r),
     (SELECT string_agg(w::text, ',' ORDER BY id) FROM waitlist_entries w),
     (SELECT count(*) FROM registration_events))`).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestEveryStatementFailureIsReturned(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	pool, err := db.NewPool(t.Context(), pg.AppURL(), config.DefaultPool)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	request := func(studentID, clubID int, key string) seat.Request {
		return seat.Request{StudentID: studentID, ClubID: clubID, IdempotencyKey: key}
	}
	// stage is an open round of grade 1 with a queue, clubs A (capacity 1) and B, a student
	// holding A and in their turn, and a waiter for A who holds B: what a cancel, a change and a
	// promotion cascade go through.
	type staged struct{ roundID, clubA, clubB, holder, waiter int }
	stage := func(t *testing.T) staged {
		t.Helper()
		pg.TruncateAsOwner(t, "rounds")
		s := staged{roundID: seattest.CreateOpenRound(t, pool, 1)}
		s.clubA = seattest.CreateClub(t, pool, s.roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Capacity: seattest.Capacity(1)})
		s.clubB = seattest.CreateClub(t, pool, s.roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
		students := seattest.CreateStudents(t, pool, 2, seattest.StudentOptions{})
		s.holder, s.waiter = students[0], students[1]
		seattest.SeatStudent(t, pool, s.holder, s.clubA)
		seattest.SeatStudent(t, pool, s.waiter, s.clubB)
		seattest.AdmitDirectly(t, pool, s.roundID, students)
		err := db.WithTx(t.Context(), pool, func(tx pgx.Tx) error {
			_, err := seat.JoinWaitlist(t.Context(), tx, request(s.waiter, s.clubA, seattest.NewKey(t)), seattest.Ungated)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	gate := func(studentID int) seat.AdmissionGate {
		return queue.RequireAdmittedTicket(studentID, config.DefaultQueue)
	}

	t.Run("register", func(t *testing.T) {
		s := stage(t)
		fresh := seattest.CreateStudent(t, pool, 1)
		seattest.AdmitDirectly(t, pool, s.roundID, []int{fresh})
		failEveryStatement(t, pool, func(ctx context.Context, q db.Querier) error {
			res, err := seat.Register(ctx, q, request(fresh, s.clubB, "fault-register-0001"), gate(fresh))
			if err == nil && res.Outcome != seat.Registered {
				return errors.New("not registered")
			}
			return err
		})
	})

	t.Run("register a club already held, and a replayed key", func(t *testing.T) {
		s := stage(t)
		key := seattest.NewKey(t)
		seattest.SeatStudent(t, pool, seattest.CreateStudent(t, pool, 1), s.clubB)
		failEveryStatement(t, pool, func(ctx context.Context, q db.Querier) error {
			_, err := seat.Register(ctx, q, request(s.holder, s.clubA, key), gate(s.holder))
			return err
		})
		events := seattest.EventsOf(t, pool, s.holder)
		failEveryStatement(t, pool, func(ctx context.Context, q db.Querier) error {
			_, err := seat.Register(ctx, q, request(s.holder, s.clubA, *events[0].Key), gate(s.holder))
			return err
		})
	})

	t.Run("cancel with a promotion that moves the waiter", func(t *testing.T) {
		s := stage(t)
		failEveryStatement(t, pool, func(ctx context.Context, q db.Querier) error {
			res, err := seat.Cancel(ctx, q, s.holder, "fault-cancel-000001")
			if err == nil && len(res.Promotions) != 1 {
				return errors.New("no promotion")
			}
			return err
		})
	})

	t.Run("change with a promotion, and a change to the club held", func(t *testing.T) {
		s := stage(t)
		failEveryStatement(t, pool, func(ctx context.Context, q db.Querier) error {
			res, err := seat.Change(ctx, q, request(s.holder, s.clubB, "fault-change-000001"), gate(s.holder))
			if err == nil && len(res.Promotions) != 1 {
				return errors.New("no promotion")
			}
			return err
		})
		failEveryStatement(t, pool, func(ctx context.Context, q db.Querier) error {
			_, err := seat.Change(ctx, q, request(s.holder, s.clubA, "fault-change-000002"), gate(s.holder))
			return err
		})
	})

	t.Run("replayed cancel and change keys", func(t *testing.T) {
		s := stage(t)
		for _, write := range []func(ctx context.Context, tx pgx.Tx) error{
			func(ctx context.Context, tx pgx.Tx) error {
				_, err := seat.Change(ctx, tx, request(s.holder, s.clubB, "fault-replay-change1"), seattest.Ungated)
				return err
			},
			func(ctx context.Context, tx pgx.Tx) error {
				_, err := seat.Cancel(ctx, tx, s.holder, "fault-replay-cancel1")
				return err
			},
		} {
			if err := db.WithTx(t.Context(), pool, func(tx pgx.Tx) error { return write(t.Context(), tx) }); err != nil {
				t.Fatal(err)
			}
		}
		failEveryStatement(t, pool, func(ctx context.Context, q db.Querier) error {
			_, err := seat.Change(ctx, q, request(s.holder, s.clubB, "fault-replay-change1"), seattest.Ungated)
			return err
		})
		failEveryStatement(t, pool, func(ctx context.Context, q db.Querier) error {
			_, err := seat.Cancel(ctx, q, s.holder, "fault-replay-cancel1")
			return err
		})
	})

	t.Run("join another club's waitlist, giving up the entry, and join it again", func(t *testing.T) {
		s := stage(t)
		clubC := seattest.CreateClub(t, pool, s.roundID, seattest.UniqueCode(t),
			seattest.ClubOptions{Capacity: seattest.Capacity(1)})
		seattest.SeatStudent(t, pool, seattest.CreateStudent(t, pool, 1), clubC)
		failEveryStatement(t, pool, func(ctx context.Context, q db.Querier) error {
			_, err := seat.JoinWaitlist(ctx, q, request(s.waiter, clubC, "fault-join-00000001"), gate(s.waiter))
			return err
		})
		failEveryStatement(t, pool, func(ctx context.Context, q db.Querier) error {
			_, err := seat.JoinWaitlist(ctx, q, request(s.waiter, s.clubA, "fault-join-00000002"), gate(s.waiter))
			return err
		})
		key := *seattest.EventsOfType(t, pool, "waitlist_join")[0].Key
		failEveryStatement(t, pool, func(ctx context.Context, q db.Querier) error {
			_, err := seat.JoinWaitlist(ctx, q, request(s.waiter, s.clubA, key), gate(s.waiter))
			return err
		})
	})

	t.Run("leave the waitlist, and a replayed leave", func(t *testing.T) {
		s := stage(t)
		failEveryStatement(t, pool, func(ctx context.Context, q db.Querier) error {
			_, err := seat.LeaveWaitlist(ctx, q, s.waiter, "fault-leave-0000001")
			return err
		})
		if err := db.WithTx(t.Context(), pool, func(tx pgx.Tx) error {
			_, err := seat.LeaveWaitlist(t.Context(), tx, s.waiter, "fault-leave-0000002")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		failEveryStatement(t, pool, func(ctx context.Context, q db.Querier) error {
			_, err := seat.LeaveWaitlist(ctx, q, s.waiter, "fault-leave-0000002")
			return err
		})
	})

	t.Run("the reads", func(t *testing.T) {
		s := stage(t)
		mustExec(t, pool, `INSERT INTO club_advisors (club_id, full_name) VALUES ($1, 'ครูสมมติ')`, s.clubA)
		mustExec(t, pool, `INSERT INTO registration_events
       (round_id, student_id, club_id, from_club_id, event_type, actor_id, idempotency_key)
       VALUES ($1, $2, $3, NULL, 'admin_remove', $4, 'fault-admin-000001')`,
			s.roundID, s.waiter, s.clubA, seattest.CreateUser(t, pool, "admin"))
		now := time.Now()
		failEveryStatement(t, pool, func(ctx context.Context, q db.Querier) error {
			resp, err := seat.ReadSelection(ctx, q, s.waiter, now)
			if err == nil && (resp.Registration == nil || resp.Waitlist == nil || resp.AdminChange == nil) {
				return errors.New("a part of the answer is missing")
			}
			return err
		})
		failEveryStatement(t, pool, func(ctx context.Context, q db.Querier) error {
			clubs, err := seat.ListClubs(ctx, q, s.roundID)
			if err == nil && len(clubs) != 2 {
				return errors.New("clubs missing")
			}
			return err
		})
	})

	t.Run("the reads fail when the database does", func(t *testing.T) {
		broken, err := db.NewPool(t.Context(), pgtest.UnreachableURL, config.DefaultPool)
		if err != nil {
			t.Fatal(err)
		}
		defer broken.Close()
		if _, err := seat.ReadStudentRound(t.Context(), broken, 1); err == nil {
			t.Error("ReadStudentRound: no error")
		}
		if _, err := seat.ListStudentClubs(t.Context(), broken, 1, seattest.Ungated); err == nil {
			t.Error("ListStudentClubs: no error")
		}
	})

	// The engine's own guard against a broken invariant: no writer leaves a student on the
	// waitlist of the club they hold, so meeting one is an error, not a promotion.
	t.Run("promote refuses an entry for the club the student holds", func(t *testing.T) {
		s := stage(t)
		mustExec(t, pool, "UPDATE clubs SET capacity = 2 WHERE id = $1", s.clubA)
		pg.ExecAsOwner(t, "DELETE FROM waitlist_entries")
		mustExec(t, pool, `INSERT INTO waitlist_entries (round_id, student_id, club_id) VALUES ($1, $2, $3)`,
			s.roundID, s.holder, s.clubA)

		err := db.WithTx(t.Context(), pool, func(tx pgx.Tx) error {
			held, err := roundlock.Round(t.Context(), tx, s.roundID)
			if err != nil {
				return err
			}
			_, err = seat.Promote(t.Context(), tx, held, s.holder)
			return err
		})

		if err == nil || !strings.Contains(err.Error(), "club the student holds") {
			t.Errorf("got %v", err)
		}
		pg.TruncateAsOwner(t, "rounds")
	})
}

func mustExec(t *testing.T, q db.Querier, sql string, args ...any) {
	t.Helper()
	if _, err := q.Exec(t.Context(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}
