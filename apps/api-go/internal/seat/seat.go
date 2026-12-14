// Package seat is the seat engine (README "จุดวิกฤต: การจองที่นั่ง" and Phase 2): a student
// registering for a club, cancelling it, changing it for another, joining and leaving a club's
// waitlist, the promote engine that hands a freed seat to the head of a waitlist, and what a
// student reads of their own grade's round. apps/api/src/services/registrations.ts, seats.ts,
// waitlist.ts, waitlist-promote.ts and student-round.ts are the spec.
//
// Each write is one step of business logic that runs inside the caller's transaction (it takes
// the transaction and never commits), so a route wraps it in db.WithTx and the steps compose
// with Promote in one transaction. Statements run one after the other, in this order:
//
//  1. Take the round's advisory lock (roundlock) before reading anything that decides the
//     outcome. Writers in a round are serialized, so each sees what the previous one committed.
//  2. Idempotency (CLAUDE.md rule 7): a registration_events row with this student as actor and
//     this key means the request was already carried out. The same request (same type, same
//     club) is answered 200 with the student's state as it is now; anything else that reuses the
//     key is 409 idempotency_key_reused. Only committed requests leave an event, so a request
//     that failed (e.g. club_full) leaves no trace and may be retried with its key.
//     UNIQUE(actor_id, idempotency_key) is the final word: under the round lock two requests
//     with one key can only both get past the lookup when they are in different rounds, which
//     means different requests, so a unique violation there is always 409.
//  3. The rules, as conditions of the writing statement itself rather than app checks before it:
//     the club's round must be the student's own grade's selected round, and the DB clock must
//     be inside [opens_at, closes_at). UNIQUE(round_id, student_id) keeps one club per round, and
//     `UPDATE ... WHERE registered < capacity` together with the clubs CHECK keeps seats within
//     capacity (CLAUDE.md rule 1). A failed step returns an error, and the caller's rollback
//     undoes everything before it.
//  4. A cancel or change that gave a seat back promotes the waitlist (Promote) in the same
//     transaction, after its own event, and answers with the student's registration as it is
//     after the promotions: a cascade can promote the student who made the request.
//
// The queue gate (README Phase 3, Q2): register, change and the waitlist join take a seat or a
// place in line, so in an open round the student's own request needs a live admitted queue
// ticket. The caller passes the check in (AdmissionGate) rather than this package asking the
// queue itself, because only the student routes are gated: an admin's assign, an import and a
// promotion seat students who hold no ticket. The gate runs right where round_not_open would be
// returned, once the writing statement has said the round is open by its own clock, so:
//
//   - a replayed key is answered before it (a write that went through keeps its answer after the
//     ticket ended), and so are the answers that write nothing (already_held, already_waiting)
//     and 404;
//   - outside the window the answer stays round_not_open, ticket or not;
//   - no boundary slips through: "open" is the verdict of the very statement that took the seat,
//     so a request at opens_at cannot be judged closed by the gate and open by the write. A
//     refusal is an error, and the rollback undoes that statement's insert or seat;
//   - a refusal leaves no event, like club_full, so the same key works once the student is back
//     in their turn.
//
// The gate is a plain read with no queue lock (queue.RequireAdmittedTicket), so a seat write
// keeps holding its round lock only (roundlock). A round without a queue (max_active NULL) lets
// every student through; the gate reads max_active in its own statement, after the round lock,
// so an admin turning the queue on or off (under that same lock) is ordered before or after the
// request as a whole, never in the middle of it.
//
// Clock: writes decide the window with the DB clock, statement_timestamp() of the writing
// statement, which runs after the lock is held. A request that waited for the lock across
// closes_at is therefore refused, and every app process (Go or Node, or a skewed app host) agrees
// on one clock. The reads pick the round and its status by the DB clock too, so the club list's
// queue gate and the queue's join agree on "open"; they differ from a write only by the moments
// between the two, and the write is the one that counts.
package seat

import (
	"context"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/jstime"
)

// Outcome is what a student's write did (REGISTRATION_OUTCOMES), for the log.
type Outcome string

// The outcomes.
const (
	// A seat was taken and an event written.
	Registered Outcome = "registered"
	// The student already held this very club (a retry with a new key): nothing written.
	AlreadyHeld Outcome = "already_held"
	// The key was used by this same request before: nothing written, current state returned.
	Replayed  Outcome = "replayed"
	Cancelled Outcome = "cancelled"
	// The seat moved from one club to another and an event was written.
	Changed Outcome = "changed"
	// Waitlist: an entry was written, the student already waited for this very club (a retry
	// with a new key: nothing written), or the entry was left.
	Waitlisted     Outcome = "waitlisted"
	AlreadyWaiting Outcome = "already_waiting"
	LeftWaitlist   Outcome = "left_waitlist"
)

// wroteOwnEvent: the outcomes that wrote the student's own event in this transaction. After one,
// the latest event of the student in the round is that event or a waitlist_promote its freed
// seat caused (nothing else writes under the round lock before the commit), so the answer's
// adminChange is null without a query: the hot path keeps its statement count. Every other
// outcome (a replayed key, a club already held or waited for) wrote nothing, so the latest event
// may still be an admin's and is read.
func (o Outcome) wroteOwnEvent() bool {
	switch o {
	case Registered, Cancelled, Changed, Waitlisted, LeftWaitlist:
		return true
	}
	return false
}

// AdmissionGate returns an error (queue_required) when the student may not take a seat in the
// round now. Called under the round lock, inside the request's transaction, only once the round
// is known to be open.
type AdmissionGate func(ctx context.Context, q db.Querier, roundID int) error

// ClubRef is a club as a student's seat or waitlist entry names it (studentClubRefSchema).
type ClubRef struct {
	ID       int    `json:"id"`
	ClubCode string `json:"clubCode"`
	Name     string `json:"name"`
}

// Registration is the student's own seat in the round (studentRegistrationSchema).
// PromotedFromWaitlist: the last thing that moved the student's seat in this round was a
// promotion off a waitlist (not their own register or change).
type Registration struct {
	Club                 ClubRef     `json:"club"`
	RegisteredAt         jstime.Time `json:"registeredAt"`
	PromotedFromWaitlist bool        `json:"promotedFromWaitlist"`
}

// Waitlist is the student's place on a club's waitlist in the round (studentWaitlistSchema).
// Position 1 = next in line for that club.
type Waitlist struct {
	Club     ClubRef     `json:"club"`
	Position int         `json:"position"`
	JoinedAt jstime.Time `json:"joinedAt"`
}

// AdminChangeKind is what an admin last did to the student (ADMIN_CHANGE_KINDS).
type AdminChangeKind string

// The kinds.
const (
	Assigned        AdminChangeKind = "assigned"
	Moved           AdminChangeKind = "moved"
	Removed         AdminChangeKind = "removed"
	WaitlistRemoved AdminChangeKind = "waitlist_removed"
)

// AdminChange is what an admin last did to the student's seat or waitlist place in the round,
// while it is still the latest thing that happened to them there (studentAdminChangeSchema,
// README Phase 4, P3). Never who did it. FromClub is set for Moved only. The fields are in the
// schema's order, which is the order the Node api's serializer writes them in.
type AdminChange struct {
	Kind     AdminChangeKind `json:"kind"`
	Club     ClubRef         `json:"club"`
	At       jstime.Time     `json:"at"`
	FromClub *ClubRef        `json:"fromClub,omitempty"`
}

// Promotion is a student a freed seat moved off a waitlist (ids only, for the log). FromClubID
// is the club they left, or nil.
type Promotion struct {
	StudentID  int  `json:"studentId"`
	ClubID     int  `json:"clubId"`
	FromClubID *int `json:"fromClubId"`
}

// RegistrationResult is what a register, change or cancel did.
type RegistrationResult struct {
	Outcome Outcome
	RoundID int
	ClubID  *int
	// FromClubID: only for a change that moved the seat, the club given back.
	FromClubID *int
	// Registration is the student's registration in the round after the request.
	Registration *Registration
	// Promotions are the students the request's freed seat promoted off a waitlist, in order.
	Promotions []Promotion
}

// WaitlistResult is what a waitlist join or leave did.
type WaitlistResult struct {
	Outcome Outcome
	RoundID int
	ClubID  *int
	// FromClubID: only for a join that gave up the entry for another club, that club.
	FromClubID *int
	// Waitlist is the student's entry in the round after the request.
	Waitlist *Waitlist
}

// AdminChangeAfter is the adminChange of a student write's answer (README Phase 4, P3), read in
// the write's own transaction, after its promotions, so it agrees with the registration or entry
// beside it.
func AdminChangeAfter(ctx context.Context, q db.Querier, studentID int, outcome Outcome,
	roundID int,
) (*AdminChange, error) {
	if outcome.wroteOwnEvent() {
		return nil, nil
	}
	return FindAdminChange(ctx, q, roundID, studentID)
}

func intPtr(n int) *int { return &n }
