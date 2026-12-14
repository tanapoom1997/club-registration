package seattest

import (
	"testing"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
)

// The invariant queries of apps/api/test/support/registration.ts, verbatim: each returns the rows
// that break one invariant, and all must be empty. The event checks assume every seat came from
// the service (SeatStudent or the API), as in the registration tests.

// seatEffects is how each event type moves seats, as a VALUES list every event check reads: what
// it does to the seat of club_id and to the seat of from_club_id (counted only when from_club_id
// is set). A change takes the new club's seat and gives back the old one; a waitlist_promote and
// an admin_assign take the new seat and give back the old one when the student held one; an
// admin_remove gives back the seat of its club; waitlist_join/leave move no seat (a join's
// from_club_id names a waitlist given up, not a seat). An event type missing from this list fails
// the check below, so a new writer cannot slip past the accounting.
const seatEffects = `
  seat_effect (event_type, club_delta, from_club_delta) AS (
    VALUES ('register', 1, 0), ('cancel', -1, 0), ('change', 1, -1),
           ('waitlist_join', 0, 0), ('waitlist_leave', 0, 0), ('waitlist_promote', 1, -1),
           ('admin_assign', 1, -1), ('admin_remove', -1, 0)
  )`

// waitlistEvents is the waitlist events of each student and round in the order they happened
// (id: one transaction's events share created_at), each with the one before it. An admin_assign
// into the club the student waits for ends that entry in its own transaction, with no waitlist
// event of its own: such an assign counts here as the end of the entry, like a leave or a
// promote. It is one exactly when the student had an entry for its club at that moment: the
// latest earlier event among the waitlist events and the admin_assigns into that same club is a
// join of that club.
const waitlistEvents = `
  entry_events AS (
    SELECT e.id, e.round_id, e.student_id, e.event_type, e.club_id, e.from_club_id
    FROM registration_events e
    WHERE e.event_type IN ('waitlist_join', 'waitlist_leave', 'waitlist_promote')
       OR (e.event_type = 'admin_assign' AND COALESCE((
             SELECT p.event_type = 'waitlist_join' AND p.club_id = e.club_id
             FROM registration_events p
             WHERE p.round_id = e.round_id AND p.student_id = e.student_id AND p.id < e.id
               AND (p.event_type IN ('waitlist_join', 'waitlist_leave', 'waitlist_promote')
                    OR (p.event_type = 'admin_assign' AND p.club_id = e.club_id))
             ORDER BY p.id DESC
             LIMIT 1
           ), false))
  ),
  waitlist_events AS (
    SELECT e.id, e.round_id, e.student_id, e.event_type, e.club_id, e.from_club_id,
           lag(e.event_type) OVER w AS previous_type,
           lag(e.club_id) OVER w AS previous_club_id,
           row_number() OVER (PARTITION BY e.round_id, e.student_id ORDER BY e.id DESC) AS recency
    FROM entry_events e
    WINDOW w AS (PARTITION BY e.round_id, e.student_id ORDER BY e.id)
  )`

// seatMoves is one row per seat an event took (+1) or gave back (-1), keyed by round, student
// and club.
const seatMoves = `
  ` + seatEffects + `,
  seat_moves AS (
    SELECT e.round_id, e.student_id, e.club_id, f.club_delta AS delta
    FROM registration_events e JOIN seat_effect f USING (event_type)
    WHERE f.club_delta <> 0
    UNION ALL
    SELECT e.round_id, e.student_id, e.from_club_id, f.from_club_delta
    FROM registration_events e JOIN seat_effect f USING (event_type)
    WHERE f.from_club_delta <> 0 AND e.from_club_id IS NOT NULL
  )`

var registrationChecks = []check{
	{name: "clubs.registered equals the registrations of the club", sql: `
    SELECT c.id, c.registered, count(r.id)::int AS rows
    FROM clubs c LEFT JOIN registrations r ON r.club_id = c.id
    GROUP BY c.id
    HAVING c.registered <> count(r.id)`},
	{name: "registered stays within 0..capacity", sql: `
    SELECT id, registered, capacity FROM clubs
    WHERE registered < 0 OR registered > capacity`},
	{name: "a student holds at most one registration per round", sql: `
    SELECT round_id, student_id, count(*)::int AS rows
    FROM registrations GROUP BY round_id, student_id HAVING count(*) > 1`},
	// Until the round closes: a seat in a closed round is history, and an import of a later term
	// may move the student up a grade (docs/excel.md, item 3). It never may while the round is open
	// or upcoming.
	{name: "a registration's student is in the round's grade until the round closes", sql: `
    SELECT r.id, sp.grade AS student_grade, ro.grade AS round_grade
    FROM registrations r
    JOIN student_profiles sp ON sp.user_id = r.student_id
    JOIN rounds ro ON ro.id = r.round_id
    WHERE sp.grade <> ro.grade AND ro.closes_at > statement_timestamp()`},
	{name: "a registration's club belongs to its round", sql: `
    SELECT r.id FROM registrations r JOIN clubs c ON c.id = r.club_id
    WHERE c.round_id <> r.round_id`},
	{name: "every event type has a seat effect in this checker", sql: `
    WITH ` + seatEffects + `
    SELECT DISTINCT e.event_type FROM registration_events e
    WHERE e.event_type NOT IN (SELECT event_type FROM seat_effect)`},
	// A change always leaves a club; a promote and an admin assign leave one only when the student
	// held one, and a join names the waitlist it gave up, if any (checked against the log below). No
	// other event names a from-club, and none names the club it is about.
	{name: "from_club_id is set only where an event can leave a club, and never equals club_id", sql: `
    SELECT e.id, e.event_type, e.club_id, e.from_club_id
    FROM registration_events e
    WHERE (e.event_type = 'change' AND e.from_club_id IS NULL)
       OR (e.event_type NOT IN ('change', 'waitlist_promote', 'waitlist_join', 'admin_assign')
           AND e.from_club_id IS NOT NULL)
       OR e.from_club_id = e.club_id`},
	{name: "seats taken minus seats given back equals the seats each student holds", sql: `
    WITH ` + seatMoves + `,
    net AS (
      SELECT round_id, student_id, sum(delta) AS net
      FROM seat_moves GROUP BY round_id, student_id
    )
    SELECT COALESCE(n.round_id, r.round_id) AS round_id,
           COALESCE(n.student_id, r.student_id) AS student_id,
           n.net, r.id AS registration_id
    FROM net n
    FULL JOIN registrations r ON r.round_id = n.round_id AND r.student_id = n.student_id
    WHERE COALESCE(n.net, 0) <> CASE WHEN r.id IS NULL THEN 0 ELSE 1 END`},
	{name: "seats taken minus seats given back per club equals clubs.registered", sql: `
    WITH ` + seatMoves + `,
    net AS (SELECT club_id, sum(delta) AS net FROM seat_moves GROUP BY club_id)
    SELECT c.id, c.registered, n.net
    FROM clubs c LEFT JOIN net n ON n.club_id = c.id
    WHERE c.registered <> COALESCE(n.net, 0)`},
	// The latest event that moved one of the student's seats in the round must be one that gave
	// them the club they hold (a register, change, promote or admin assign into it), not a cancel,
	// an admin remove or another club.
	{name: "the student's latest seat event gave them the club they hold", sql: `
    WITH ` + seatEffects + `
    SELECT r.id, r.club_id, latest.event_type, latest.club_id AS event_club_id
    FROM registrations r
    LEFT JOIN LATERAL (
      SELECT e.event_type, e.club_id, f.club_delta FROM registration_events e
      JOIN seat_effect f USING (event_type)
      WHERE e.round_id = r.round_id AND e.student_id = r.student_id
        AND (f.club_delta <> 0 OR f.from_club_delta <> 0)
      ORDER BY e.id DESC LIMIT 1
    ) latest ON true
    WHERE latest.club_id IS DISTINCT FROM r.club_id OR latest.club_delta IS DISTINCT FROM 1`},
	// A promotion is no request of its own: it has no key, and its actor is whoever freed the seat:
	// the student who cancelled or changed, or the admin whose club edit or import commit raised a
	// capacity, whose round edit reopened the round or who moved or removed a student. admin_* are
	// an admin's keyed request for a student, so their actor is an admin account. A waitlist_leave
	// is either the student's own keyed request or an admin's keyed removal of the entry
	// (club-waitlist.ts), never a third account's. Everything else is a student's own keyed request.
	{name: "students act for themselves with a key, admins for students, and only a promotion has none", sql: `
    SELECT e.id, e.event_type, e.actor_id, e.student_id, e.idempotency_key, u.role AS actor_role
    FROM registration_events e
    JOIN users u ON u.id = e.actor_id
    WHERE CASE
      WHEN e.event_type = 'waitlist_promote' THEN e.idempotency_key IS NOT NULL
      WHEN e.event_type IN ('admin_assign', 'admin_remove')
        THEN u.role <> 'admin' OR e.idempotency_key IS NULL
      WHEN e.event_type = 'waitlist_leave'
        THEN (e.actor_id <> e.student_id AND u.role <> 'admin') OR e.idempotency_key IS NULL
      ELSE e.actor_id <> e.student_id OR e.idempotency_key IS NULL
    END`},
	{name: "nobody waits for the club they hold", sql: `
    SELECT w.id, w.student_id, w.club_id
    FROM waitlist_entries w
    JOIN registrations r
      ON r.round_id = w.round_id AND r.student_id = w.student_id AND r.club_id = w.club_id`},
	// The promote engine runs whenever a seat is freed (cancel, change, a club edit or an import
	// commit that raises a capacity) and whenever a round edit may reopen a closed round, and it
	// promotes until the round closes (upcoming included), so in a round that has not closed by the
	// DB clock a free seat and a queue for it never outlive a transaction. A round that opens by
	// the clock writes nothing, so this must already hold while it is upcoming. After closing,
	// nobody is promoted any more.
	{name: "no club of a round that has not closed has a free seat and a waitlist", sql: `
    SELECT c.id, c.registered, c.capacity
    FROM clubs c
    JOIN rounds ro ON ro.id = c.round_id
    WHERE statement_timestamp() < ro.closes_at
      AND c.registered < c.capacity
      AND EXISTS (
        SELECT 1 FROM waitlist_entries w WHERE w.club_id = c.id AND w.round_id = c.round_id
      )`},
	// Until the round closes, like a registration's grade above.
	{name: "a waitlist entry's student is in the round's grade until the round closes", sql: `
    SELECT w.id, sp.grade AS student_grade, ro.grade AS round_grade
    FROM waitlist_entries w
    JOIN student_profiles sp ON sp.user_id = w.student_id
    JOIN rounds ro ON ro.id = w.round_id
    WHERE sp.grade <> ro.grade AND ro.closes_at > statement_timestamp()`},
	// A join replaces the student's entry: its from_club_id is the club of the entry it gave up
	// (null when there was none). A leave (the student's own or an admin's removal, whoever the
	// actor), a promote and an entry-ending admin assign end the entry of the club they name.
	{name: "each waitlist event follows from the one before it", sql: `
    WITH ` + waitlistEvents + `
    SELECT id, event_type, club_id, from_club_id, previous_type, previous_club_id
    FROM waitlist_events
    WHERE (event_type = 'waitlist_join'
           AND from_club_id IS DISTINCT FROM
             CASE WHEN previous_type = 'waitlist_join' THEN previous_club_id END)
       OR (event_type <> 'waitlist_join'
           AND (previous_type IS DISTINCT FROM 'waitlist_join'
                OR previous_club_id IS DISTINCT FROM club_id))`},
	// Replaying the log gives the entries: the latest waitlist event of a student in a round is a
	// join (waiting for its club) or a leave/promote/entry-ending admin assign (not waiting), and
	// the table agrees. An admin's removal of an entry is a waitlist_leave like the student's own
	// (it deletes the entry of the club it names and writes nothing else), so it replays the same
	// way with no rule of its own; an admin removal that skipped its event, or deleted another
	// club's entry, would leave the log and the table apart here.
	{name: "the waitlist events replay to the entries that exist", sql: `
    WITH ` + waitlistEvents + `,
    expected AS (
      SELECT round_id, student_id, club_id FROM waitlist_events
      WHERE recency = 1 AND event_type = 'waitlist_join'
    )
    SELECT COALESCE(x.round_id, w.round_id) AS round_id,
           COALESCE(x.student_id, w.student_id) AS student_id,
           x.club_id AS expected_club_id, w.club_id AS entry_club_id
    FROM expected x
    FULL JOIN waitlist_entries w ON w.round_id = x.round_id AND w.student_id = x.student_id
    WHERE x.club_id IS DISTINCT FROM w.club_id`},
}

// InvariantViolations names each broken registration invariant with up to five offending rows.
func InvariantViolations(t testing.TB, q db.Querier) []string {
	t.Helper()
	return violations(t, q, registrationChecks)
}
