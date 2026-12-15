// Package queue is the queue in front of a round (README Phase 3, apps/api/src/services/queue.ts):
// at most rounds.max_active students of the round are admitted at once, the rest wait in join
// order. The writes (Join, Heartbeat, Done) run inside the caller's transaction, as the seat
// engine's do, and take the round's queue lock (roundlock.Queue) before reading anything they
// decide by. Every time decision uses the DB clock.
//
// Every write first expires the round's stale tickets, then makes its own change, then (join and
// heartbeat) admits the next waiting tickets up to max_active. Under the queue lock no other queue
// write runs in between, so the admitted count the admission reads is exact and no admission can
// lift it above max_active. A queue write holds that one lock and no other, and writes only
// queue_tickets (CLAUDE.md rule 3; roundlock says why no deadlock can pass through it).
//
// Queue order is (created_at, id). created_at is clock_timestamp() taken by the INSERT, after the
// queue lock is held, so tickets are ordered the way their joins took the lock (the column
// default now() would be the transaction start, before the wait).
//
// These writes take no idempotency key and log no registration_events (CLAUDE.md rule 7): they
// move no seat, and each is idempotent by construction. A repeated join finds the live ticket and
// returns it (the partial unique index queue_tickets_live_ticket_idx makes a second live ticket
// impossible even for a statement that skipped the lock), a repeated heartbeat only moves
// last_seen_at, and a repeated done finds no live ticket and answers with the state as it is.
//
// The statements are the Node api's, so they use the same indexes (queue.ts records the EXPLAIN
// ANALYZE): the admission updates the picked ids through = ANY (ARRAY(...)) to reach them by
// primary key rather than by a hash join over the whole table.
//
// Package seat does not import this one, so this one may import seat for the round a student is
// shown (seat.SelectStudentRound), picked exactly as GET /api/student/round picks it.
package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/jstime"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/roundlock"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seat"
)

// Outcome is what a queue write did (QUEUE_OUTCOMES), for the log.
type Outcome string

// The outcomes.
const (
	Queued        Outcome = "queued"
	AlreadyQueued Outcome = "already_queued"
	Seen          Outcome = "seen"
	Released      Outcome = "released"
	NoLiveTicket  Outcome = "no_live_ticket"
)

// TicketStatus is a ticket's state as the student is told it (queueTicketSchema).
type TicketStatus string

// The statuses. A waiting or admitted ticket that is no longer live reads as expired, written
// so or not.
const (
	Waiting  TicketStatus = "waiting"
	Admitted TicketStatus = "admitted"
	Expired  TicketStatus = "expired"
	Done     TicketStatus = "done"
)

// Ticket is the student's latest ticket in the round (queueTicketSchema): Position for a waiting
// one (1 = next to be admitted), AdmittedUntil and SecondsLeft (by the DB clock, whole seconds
// rounded down) for an admitted one, neither for expired or done.
type Ticket struct {
	Status        TicketStatus
	Position      int
	AdmittedUntil jstime.Time
	SecondsLeft   int
}

// MarshalJSON writes the fields of the ticket's own status, in the schema's key order.
func (t Ticket) MarshalJSON() ([]byte, error) {
	switch t.Status {
	case Waiting:
		return json.Marshal(struct {
			Status   TicketStatus `json:"status"`
			Position int          `json:"position"`
		}{t.Status, t.Position})
	case Admitted:
		return json.Marshal(struct {
			Status        TicketStatus `json:"status"`
			AdmittedUntil jstime.Time  `json:"admittedUntil"`
			SecondsLeft   int          `json:"secondsLeft"`
		}{t.Status, t.AdmittedUntil, t.SecondsLeft})
	}
	return json.Marshal(struct {
		Status TicketStatus `json:"status"`
	}{t.Status})
}

// Response is the one answer of join, heartbeat, done and the read (studentQueueResponseSchema).
// Round nil = the grade has no round, and Ticket is then nil too; Ticket nil = the student never
// queued in this round.
type Response struct {
	Round  *seat.Round `json:"round"`
	Ticket *Ticket     `json:"ticket"`
}

// Result is a queue write's answer and what it did. RoundID is nil only for a done with no round.
// Expired and Admitted count what this request's own expiry and admission did to the round (for
// the log).
type Result struct {
	Outcome  Outcome
	RoundID  *int
	Expired  int
	Admitted int
	Response Response
}

// Seconds is the settings as the statements take them, whole seconds: the idle and ttl
// placeholders of LiveTicket.
func Seconds(s config.Queue) (idle, ttl int) {
	return int(s.IdleTimeout / time.Second), int(s.AdmissionTTL / time.Second)
}

var expireSQL = `UPDATE queue_tickets t SET status = 'expired'
     WHERE t.round_id = $1 AND t.status IN ('waiting', 'admitted')
       AND NOT (` + LiveTicket("t", "$2", "$3") + `)`

// expireStaleTickets marks the round's tickets that are no longer live as expired; it returns how
// many.
func expireStaleTickets(ctx context.Context, q db.Querier, roundID int, s config.Queue) (int, error) {
	idle, ttl := Seconds(s)
	tag, err := q.Exec(ctx, expireSQL, roundID, idle, ttl)
	if err != nil {
		return 0, fmt.Errorf("expire tickets of round %d: %w", roundID, err)
	}
	return int(tag.RowsAffected()), nil
}

// touchLiveTicket is the student's heartbeat. It runs after the expiry, so a ticket idle past the
// timeout has already ended and is not revived: whether it expired never depends on other
// students' traffic.
func touchLiveTicket(ctx context.Context, q db.Querier, roundID, studentID int) (bool, error) {
	tag, err := q.Exec(ctx, `UPDATE queue_tickets SET last_seen_at = statement_timestamp()
     WHERE round_id = $1 AND student_id = $2 AND status IN ('waiting', 'admitted')`,
		roundID, studentID)
	if err != nil {
		return false, fmt.Errorf("touch ticket in round %d: %w", roundID, err)
	}
	return tag.RowsAffected() == 1, nil
}

// insertTicket puts a new ticket at the back of the queue, only while the round is open by this
// statement's clock; false = the round is not open. No ON CONFLICT: the caller found no live
// ticket under the queue lock, so the live-ticket unique index can only fire on a bug, which must
// fail loudly (500 and a rollback), never be read as "not open".
func insertTicket(ctx context.Context, q db.Querier, roundID, studentID int) (bool, error) {
	tag, err := q.Exec(ctx,
		`INSERT INTO queue_tickets (round_id, student_id, status, created_at, last_seen_at)
     SELECT r.id, $2, 'waiting', clock_timestamp(), statement_timestamp()
     FROM rounds r
     WHERE r.id = $1
       AND statement_timestamp() >= r.opens_at
       AND statement_timestamp() < r.closes_at`, roundID, studentID)
	if err != nil {
		return false, fmt.Errorf("insert ticket in round %d: %w", roundID, err)
	}
	return tag.RowsAffected() == 1, nil
}

// admitWaitingTickets is one statement: the free slots (max_active of an open round minus the
// admitted tickets, never below 0, so a max_active an admin lowered under the admitted count
// admits nobody and kicks nobody out) and the next waiting tickets in queue order, admitted
// together. The expiry ran just before under the same lock, so every admitted ticket counted
// here is live. A closed or upcoming round has no slots: nobody is admitted to a round that
// cannot be written to. Neither has a round without a queue (max_active NULL, Q4: the COALESCE
// makes it 0), so a ticket left waiting when an admin turned the queue off stays where it is
// until it expires, and once the queue is on again the waiting tickets still live are admitted in
// their old order. SKIP LOCKED never skips anything while every writer of queue_tickets holds the
// queue lock; it is there so that a future statement locking a ticket row without the lock delays
// nobody's admission (the admission only ever takes the front of the queue, and the lock keeps
// that order).
func admitWaitingTickets(ctx context.Context, q db.Querier, roundID int) (int, error) {
	tag, err := q.Exec(ctx, `WITH room AS (
       SELECT GREATEST(
         COALESCE((
           SELECT r.max_active FROM rounds r
           WHERE r.id = $1
             AND statement_timestamp() >= r.opens_at
             AND statement_timestamp() < r.closes_at
         ), 0)
         - (SELECT count(*) FROM queue_tickets a WHERE a.round_id = $1 AND a.status = 'admitted'),
         0
       ) AS slots
     ),
     next AS (
       SELECT w.id FROM queue_tickets w
       WHERE w.round_id = $1 AND w.status = 'waiting'
       ORDER BY w.created_at, w.id
       LIMIT (SELECT slots FROM room)
       FOR UPDATE SKIP LOCKED
     )
     UPDATE queue_tickets SET status = 'admitted', admitted_at = statement_timestamp()
     WHERE id = ANY (ARRAY(SELECT id FROM next))`, roundID)
	if err != nil {
		return 0, fmt.Errorf("admit tickets of round %d: %w", roundID, err)
	}
	return int(tag.RowsAffected()), nil
}

func releaseLiveTicket(ctx context.Context, q db.Querier, roundID, studentID int) (bool, error) {
	tag, err := q.Exec(ctx, `UPDATE queue_tickets SET status = 'done'
     WHERE round_id = $1 AND student_id = $2 AND status IN ('waiting', 'admitted')`,
		roundID, studentID)
	if err != nil {
		return false, fmt.Errorf("release ticket in round %d: %w", roundID, err)
	}
	return tag.RowsAffected() == 1, nil
}

// findTicketSQL reads the student's latest ticket in the round (live tickets are always the
// latest: a new one is only made when none is live). position = the live waiting tickets ahead in
// queue order + 1, read with queue_tickets_admission_idx; stale tickets ahead are not counted,
// since the next write expires them. Nothing else of other students is read out. seconds_left is
// by the same clock LiveTicket judges by, so the page needs no clock of its own.
var findTicketSQL = `SELECT t.status,
            ` + LiveTicket("t", "$3", "$4") + ` AS live,
            t.admitted_at + $4::int * interval '1 second' AS admitted_until,
            GREATEST(0, floor(extract(epoch FROM
              t.admitted_at + $4::int * interval '1 second' - statement_timestamp()
            )))::int AS seconds_left,
            CASE WHEN t.status = 'waiting' THEN 1 + (
              SELECT count(*)::int FROM queue_tickets a
              WHERE a.round_id = t.round_id AND a.status = 'waiting'
                AND (a.created_at, a.id) < (t.created_at, t.id)
                AND ` + LiveTicket("a", "$3", "$4") + `
            ) END AS position
     FROM queue_tickets t
     WHERE t.round_id = $1 AND t.student_id = $2
     ORDER BY t.created_at DESC, t.id DESC
     LIMIT 1`

func findTicket(ctx context.Context, q db.Querier, roundID, studentID int, s config.Queue) (*Ticket, error) {
	idle, ttl := Seconds(s)
	var status TicketStatus
	var live bool
	var admittedUntil *time.Time
	var secondsLeft int
	var position *int
	err := q.QueryRow(ctx, findTicketSQL, roundID, studentID, idle, ttl).
		Scan(&status, &live, &admittedUntil, &secondsLeft, &position)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("read ticket in round %d: %w", roundID, err)
	}
	return toTicket(status, live, admittedUntil, secondsLeft, position), nil
}

// toTicket is the one place a ticket row becomes the API shape. A waiting or admitted ticket that
// is not live any more is expired, written so or not.
func toTicket(status TicketStatus, live bool, admittedUntil *time.Time, secondsLeft int, position *int) *Ticket {
	switch {
	case live && status == Admitted && admittedUntil != nil:
		return &Ticket{Status: Admitted, AdmittedUntil: jstime.Of(*admittedUntil), SecondsLeft: secondsLeft}
	case live && status == Waiting && position != nil:
		return &Ticket{Status: Waiting, Position: *position}
	case status == Done:
		return &Ticket{Status: Done}
	}
	return &Ticket{Status: Expired}
}

// selectRound is the round the student is shown, picked exactly like GET /api/student/round
// picks it, by the DB clock of this transaction, before any lock: its id is the lock key. 403
// student_profile_missing for an account without a profile, as on every student endpoint.
func selectRound(ctx context.Context, q db.Querier, studentID int) (*seat.Round, error) {
	grade, err := seat.FindStudentGrade(ctx, q, studentID)
	if err != nil {
		return nil, err
	}
	now, err := db.Now(ctx, q)
	if err != nil {
		return nil, err
	}
	return seat.SelectStudentRound(ctx, q, grade, now)
}

func answer(ctx context.Context, q db.Querier, round *seat.Round, studentID int, s config.Queue) (Response, error) {
	ticket, err := findTicket(ctx, q, round.ID, studentID, s)
	if err != nil {
		return Response{}, err
	}
	return Response{Round: round, Ticket: ticket}, nil
}

// assertHasQueue: a round without a queue (max_active NULL, README Phase 3 decision 6) answers a
// join and a heartbeat with 409 queue_off, and the page reads the round again and shows the list.
// Decided from the round as it was selected, before the queue lock: the round edit takes no queue
// lock (roundlock), so no lock here could order the two anyway, and none is needed. A join that
// saw the queue on just before an admin turned it off adds one waiting ticket, which the
// admission gives no slot (max_active NULL = 0 slots, in its own statement) and which simply
// expires; the student's next heartbeat answers queue_off. A read and a done still work: they
// only read, or end a ticket that may be left from when the queue was on.
func assertHasQueue(round *seat.Round) error {
	if !round.HasQueue {
		return apperr.New(apperr.QueueOff)
	}
	return nil
}

// lockAndExpire takes the round's queue lock, then expires its stale tickets.
func lockAndExpire(ctx context.Context, q db.Querier, roundID int, s config.Queue) (int, error) {
	if err := roundlock.Queue(ctx, q, roundID); err != nil {
		return 0, err
	}
	return expireStaleTickets(ctx, q, roundID, s)
}

// admitAndAnswer admits the next waiting tickets and reads the student's own.
func admitAndAnswer(ctx context.Context, q db.Querier, round *seat.Round, studentID int, s config.Queue, res Result) (Result, error) {
	admitted, err := admitWaitingTickets(ctx, q, round.ID)
	if err != nil {
		return Result{}, err
	}
	res.Admitted = admitted
	if res.Response, err = answer(ctx, q, round, studentID, s); err != nil {
		return Result{}, err
	}
	return res, nil
}

// Join queues the student in the round they are shown. Order: 403 student_profile_missing → 409
// round_not_open (the grade has no round) → 409 queue_off (the round has no queue) → lock →
// expiry → a live ticket already: answered with it, its heartbeat taken (even outside the window,
// like a repeated register: nothing new is written) → 409 round_not_open (upcoming or closed) →
// a new ticket at the back → admission, so a short queue admits at once.
func Join(ctx context.Context, q db.Querier, studentID int, s config.Queue) (Result, error) {
	round, err := selectRound(ctx, q, studentID)
	if err != nil {
		return Result{}, err
	}
	if round == nil {
		return Result{}, apperr.New(apperr.RoundNotOpen)
	}
	if err := assertHasQueue(round); err != nil {
		return Result{}, err
	}
	expired, err := lockAndExpire(ctx, q, round.ID, s)
	if err != nil {
		return Result{}, err
	}
	res := Result{Outcome: AlreadyQueued, RoundID: &round.ID, Expired: expired}
	touched, err := touchLiveTicket(ctx, q, round.ID, studentID)
	if err != nil {
		return Result{}, err
	}
	if !touched {
		inserted, err := insertTicket(ctx, q, round.ID, studentID)
		if err != nil {
			return Result{}, err
		}
		if !inserted {
			return Result{}, apperr.New(apperr.RoundNotOpen)
		}
		res.Outcome = Queued
	}
	return admitAndAnswer(ctx, q, round, studentID, s, res)
}

// Heartbeat keeps the student's live ticket alive. Order: 403 student_profile_missing → 409
// not_in_queue (no round) → 409 queue_off (the round has no queue, live ticket or not: it is left
// to expire) → lock → expiry → 409 not_in_queue (no live ticket: never joined, released, or
// expired, this request's expiry included; the rollback undoes that expiry too, which the next
// write redoes) → heartbeat → admission. No window check: outside the window the admission finds
// no slots, and the ticket simply runs out.
func Heartbeat(ctx context.Context, q db.Querier, studentID int, s config.Queue) (Result, error) {
	round, err := selectRound(ctx, q, studentID)
	if err != nil {
		return Result{}, err
	}
	if round == nil {
		return Result{}, apperr.New(apperr.NotInQueue)
	}
	if err := assertHasQueue(round); err != nil {
		return Result{}, err
	}
	expired, err := lockAndExpire(ctx, q, round.ID, s)
	if err != nil {
		return Result{}, err
	}
	touched, err := touchLiveTicket(ctx, q, round.ID, studentID)
	if err != nil {
		return Result{}, err
	}
	if !touched {
		return Result{}, apperr.New(apperr.NotInQueue)
	}
	return admitAndAnswer(ctx, q, round, studentID, s,
		Result{Outcome: Seen, RoundID: &round.ID, Expired: expired})
}

// Release ends the student's live ticket (waiting or admitted) in any state of the round: the
// queue's done. No live ticket is not an error: the answer is the state as it is, so a retry of a
// done that went through gets the same answer. It admits nobody; the next join or heartbeat fills
// the freed slot.
func Release(ctx context.Context, q db.Querier, studentID int, s config.Queue) (Result, error) {
	round, err := selectRound(ctx, q, studentID)
	if err != nil {
		return Result{}, err
	}
	if round == nil {
		return Result{Outcome: NoLiveTicket}, nil
	}
	expired, err := lockAndExpire(ctx, q, round.ID, s)
	if err != nil {
		return Result{}, err
	}
	released, err := releaseLiveTicket(ctx, q, round.ID, studentID)
	if err != nil {
		return Result{}, err
	}
	res := Result{Outcome: NoLiveTicket, RoundID: &round.ID, Expired: expired}
	if released {
		res.Outcome = Released
	}
	if res.Response, err = answer(ctx, q, round, studentID, s); err != nil {
		return Result{}, err
	}
	return res, nil
}

// Read is GET /api/student/queue: reads only, in one read-only snapshot. It neither expires nor
// admits and is no heartbeat (only a heartbeat keeps a ticket alive); a ticket past its time reads
// as expired.
func Read(ctx context.Context, pool *db.Pool, studentID int, s config.Queue) (Response, error) {
	var resp Response
	err := db.WithReadOnlySnapshot(ctx, pool, func(tx pgx.Tx) error {
		var err error
		resp, err = read(ctx, tx, studentID, s)
		return err
	})
	return resp, err
}

func read(ctx context.Context, q db.Querier, studentID int, s config.Queue) (Response, error) {
	round, err := selectRound(ctx, q, studentID)
	if err != nil || round == nil {
		return Response{}, err
	}
	return answer(ctx, q, round, studentID, s)
}
