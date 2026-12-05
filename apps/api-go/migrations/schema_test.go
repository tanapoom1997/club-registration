package migrations_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
)

const loginIDFormat = "users_login_id_format"

// Fictional ids. The valid ones are stored exactly as loginIdSchema (packages/shared) would store
// them; the invalid ones are what it would refuse or change.
var (
	validLoginIDs   = []string{"a", "demo-admin", "demo1001", "first.last_2", "6512345", strings.Repeat("x", 64)}
	invalidLoginIDs = []string{"", "Mixed-Case", "UPPER", " padded", "has space", "café", "ไทยสมมติ",
		"semi;colon", "tab\tinside", strings.Repeat("x", 65)}
)

type fixture struct {
	t        *testing.T
	conn     *pgx.Conn
	sequence int
}

func (f *fixture) next() int {
	f.sequence++
	return f.sequence
}

func (f *fixture) id(sql string, args ...any) int {
	f.t.Helper()
	var id int
	if err := f.conn.QueryRow(f.t.Context(), sql, args...).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *fixture) round() int {
	return f.id(`INSERT INTO rounds (term, grade, opens_at, closes_at)
		VALUES ($1, 1, now(), now() + interval '1 day') RETURNING id`, fmt.Sprintf("term-%d", f.next()))
}

func (f *fixture) club(roundID, capacity int) int {
	return f.id(`INSERT INTO clubs (round_id, club_code, name, capacity)
		VALUES ($1, $2, 'Fictional Club', $3) RETURNING id`, roundID, fmt.Sprintf("C%d", f.next()), capacity)
}

func (f *fixture) student() int {
	userID := f.id(`INSERT INTO users (login_id, full_name, role, password_hash)
		VALUES ($1, 'Fictional Student', 'student', 'not-a-real-hash') RETURNING id`,
		fmt.Sprintf("student-%d", f.next()))
	f.exec(`INSERT INTO student_profiles (user_id, grade, classroom, seat_no) VALUES ($1, 1, '1', 1)`, userID)
	return userID
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.conn.Exec(f.t.Context(), sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) try(sql string, args ...any) error {
	_, err := f.conn.Exec(f.t.Context(), sql, args...)
	return err
}

func TestSchemaConstraints(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	conn, err := pgx.Connect(t.Context(), pg.OwnerURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	f := &fixture{t: t, conn: conn}

	t.Run("rejects registered above capacity", func(t *testing.T) {
		clubID := f.club(f.round(), 1)

		err := f.try("UPDATE clubs SET registered = 2 WHERE id = $1", clubID)

		if !db.IsPgError(err, db.CheckViolation, "") {
			t.Errorf("error = %v", err)
		}
	})

	t.Run("rejects a second registration for the same student in one round", func(t *testing.T) {
		roundID := f.round()
		first, second := f.club(roundID, 2), f.club(roundID, 2)
		studentID := f.student()
		const register = "INSERT INTO registrations (round_id, student_id, club_id) VALUES ($1, $2, $3)"
		f.exec(register, roundID, studentID, first)

		if err := f.try(register, roundID, studentID, second); !db.IsPgError(err, db.UniqueViolation, "") {
			t.Errorf("error = %v", err)
		}
	})

	t.Run("rejects a registration pointing at a club from another round", func(t *testing.T) {
		roundID, otherRoundID := f.round(), f.round()
		otherClub := f.club(otherRoundID, 2)

		err := f.try("INSERT INTO registrations (round_id, student_id, club_id) VALUES ($1, $2, $3)",
			roundID, f.student(), otherClub)

		if !db.IsPgError(err, db.ForeignKeyViolation, "") {
			t.Errorf("error = %v", err)
		}
	})

	t.Run("rejects reusing an idempotency key for the same actor", func(t *testing.T) {
		roundID, studentID := f.round(), f.student()
		const insertEvent = `INSERT INTO registration_events
			(round_id, student_id, event_type, actor_id, idempotency_key)
			VALUES ($1, $2, 'register', $2, 'same-key')`
		f.exec(insertEvent, roundID, studentID)

		if err := f.try(insertEvent, roundID, studentID); !db.IsPgError(err, db.UniqueViolation, "") {
			t.Errorf("error = %v", err)
		}
	})

	insertUser := func(loginID string) error {
		return f.try(`INSERT INTO users (login_id, full_name, role, password_hash)
			VALUES ($1, 'Fictional User', 'student', 'not-a-real-hash')`, loginID)
	}

	t.Run("rejects a login id that differs from an existing one only by case", func(t *testing.T) {
		if err := insertUser("case-probe"); err != nil {
			t.Fatal(err)
		}

		if err := insertUser("Case-Probe"); !db.IsPgError(err, db.CheckViolation, loginIDFormat) {
			t.Errorf("error = %v", err)
		}
	})

	for _, loginID := range invalidLoginIDs {
		t.Run(fmt.Sprintf("rejects login id %q", loginID), func(t *testing.T) {
			if err := insertUser(loginID); !db.IsPgError(err, db.CheckViolation, loginIDFormat) {
				t.Errorf("error = %v", err)
			}
		})
	}
	for _, loginID := range validLoginIDs {
		t.Run(fmt.Sprintf("accepts login id %q", loginID), func(t *testing.T) {
			if err := insertUser(loginID); err != nil {
				t.Errorf("error = %v", err)
			}
		})
	}

	t.Run("keeps registration_events append-only", func(t *testing.T) {
		roundID, studentID := f.round(), f.student()
		eventID := f.id(`INSERT INTO registration_events (round_id, student_id, event_type, actor_id)
			VALUES ($1, $2, 'cancel', $2) RETURNING id`, roundID, studentID)

		err := f.try("DELETE FROM registration_events WHERE id = $1", eventID)

		if err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Errorf("error = %v", err)
		}
	})
}
