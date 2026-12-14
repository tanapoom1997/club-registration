package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/auth"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/logging"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/queue"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seat"
)

// What a logged-in student reads and writes in their own grade's round (routes/student.ts). The
// student, and through their profile the grade and round, come from the session alone (CLAUDE.md
// rule 5): no path, query or body field can choose them. Responses carry club and advisor names,
// so logs carry ids and outcomes only.
//
// The queue gate (README Phase 3, Q2) is always on here: the club list and the writes that take a
// seat or a place in line (register, change, waitlist join) need a live admitted queue ticket
// while the round is open. It runs inside each request's own transaction, after the round lock,
// the idempotency replay and the window check (package seat says why), never before it: a
// replayed key must still get its stored answer once the ticket ended, and a closed round must
// still answer round_not_open. Cancel, leaving the waitlist and the student's own result are not
// gated: they take nobody's seat.

// Register, change, cancel and the waitlist's join and leave share one budget per student. A real
// visit is a handful of clicks plus automatic retries; 30 a minute leaves room for that and still
// stops a script hammering the round lock. The store is in memory, which is right for the single
// instance we run.
const (
	writesPerStudent   = 30
	studentWriteWindow = time.Minute
)

// pgIntMax is the largest integer column value (PG_INT_MAX).
const pgIntMax = math.MaxInt32

// idempotencyKeyPattern is idempotencyKeySchema: one key per user action, safe to store and
// compare as it is.
var idempotencyKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)

// bodyID reads dbIdBodySchema (z.number().int().positive().max(PG_INT_MAX)) from a JSON value as
// JavaScript would: JSON.parse turns every number into a double, so 1.0 and 1e0 are the integer
// 1 and pass, 1.5 and -0 do not, and a string, null or a missing key is no number at all.
func bodyID(raw json.RawMessage) (int, bool) {
	if len(raw) == 0 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
		return 0, false
	}
	f, err := strconv.ParseFloat(string(raw), 64)
	if err != nil || f != math.Trunc(f) || f < 1 || f > pgIntMax {
		return 0, false
	}
	return int(f), true
}

// clubRequest is registerRequestSchema, changeRegistrationRequestSchema and
// joinWaitlistRequestSchema, all strict: a body that tries to name a student, grade or round is
// refused rather than ignored.
type clubRequest struct {
	ClubID         json.RawMessage `json:"clubId"`
	IdempotencyKey string          `json:"idempotencyKey"`
	clubID         int
}

func (*clubRequest) JSONFields() []string { return []string{"clubId", "idempotencyKey"} }

// Validate checks both fields; a key that is absent or null is left empty and fails the pattern.
func (r *clubRequest) Validate() error {
	id, ok := bodyID(r.ClubID)
	if !ok || !idempotencyKeyPattern.MatchString(r.IdempotencyKey) {
		return errInvalidField
	}
	r.clubID = id
	return nil
}

// keyRequest is cancelRegistrationRequestSchema and leaveWaitlistRequestSchema, strict: there is
// one registration and one entry per round, so no club id.
type keyRequest struct {
	IdempotencyKey string `json:"idempotencyKey"`
}

func (*keyRequest) JSONFields() []string { return []string{"idempotencyKey"} }

// Validate checks the key.
func (r *keyRequest) Validate() error {
	if !idempotencyKeyPattern.MatchString(r.IdempotencyKey) {
		return errInvalidField
	}
	return nil
}

type registrationResponse struct {
	Registration *seat.Registration `json:"registration"`
	AdminChange  *seat.AdminChange  `json:"adminChange"`
}

type waitlistResponse struct {
	Waitlist    *seat.Waitlist    `json:"waitlist"`
	AdminChange *seat.AdminChange `json:"adminChange"`
}

func (a *api) studentRoutes(rt *router) {
	rt.handle(http.MethodGet, "/api/student/round", a.studentRound)
	rt.handle(http.MethodGet, "/api/student/clubs", a.studentClubs)
	// JSON bodies only (any other content type is a 415), which with the SameSite=Strict cookie
	// is the CSRF defence (docs/security.md): a cross-site form cannot send JSON.
	rt.handle(http.MethodPost, "/api/student/registration", a.register)
	// PUT: it replaces which club the student's one registration is for. The club given back is
	// the one held in the DB, never named by the client.
	rt.handle(http.MethodPut, "/api/student/registration", a.changeClub)
	rt.handle(http.MethodPost, "/api/student/registration/cancel", a.cancel)
	// POST, not PUT: joining another club's waitlist gives up the current entry and its place.
	rt.handle(http.MethodPost, "/api/student/waitlist", a.joinWaitlist)
	rt.handle(http.MethodPost, "/api/student/waitlist/leave", a.leaveWaitlist)
}

// studentGuard is the routes' preValidation guard: other roles learn nothing about the schema
// from a 400, so it runs before the query or body is validated.
func (a *api) studentGuard(r *http.Request) (auth.User, error) {
	return a.guard(r, guardOptions{roles: []auth.Role{auth.RoleStudent}})
}

// emptyQuery is studentQuerySchema, z.strictObject({}): the reads take no parameters, so an
// attempt to pick a grade, student or round (?studentId=) is a 400 instead of being ignored. A
// query has a parameter as Fastify's parser (fast-querystring) reads it: any non-empty piece
// between "&", "=" alone included.
func emptyQuery(r *http.Request) error {
	for piece := range strings.SplitSeq(r.URL.RawQuery, "&") {
		if piece != "" {
			return errValidation
		}
	}
	return nil
}

// gate is the queue gate of one student's request.
func (a *api) gate(studentID int) seat.AdmissionGate {
	return queue.RequireAdmittedTicket(studentID, a.queue)
}

func (a *api) studentRound(w http.ResponseWriter, r *http.Request, _ Body) error {
	u, err := a.studentGuard(r)
	if err != nil {
		return err
	}
	if err := emptyQuery(r); err != nil {
		return err
	}
	resp, err := seat.ReadStudentRound(r.Context(), a.db, u.ID)
	if err != nil {
		return err
	}
	return respond(w, http.StatusOK, resp)
}

func (a *api) studentClubs(w http.ResponseWriter, r *http.Request, _ Body) error {
	u, err := a.studentGuard(r)
	if err != nil {
		return err
	}
	if err := emptyQuery(r); err != nil {
		return err
	}
	ctx := r.Context()
	resp, err := seat.ListStudentClubs(ctx, a.db, u.ID, a.gate(u.ID))
	if err != nil {
		// Ids and the code only, like the writes' refusals.
		var appErr *apperr.Error
		if errors.As(err, &appErr) && appErr.Code == apperr.QueueRequired {
			logging.FromContext(ctx).LogAttrs(ctx, slog.LevelInfo, "student clubs refused",
				slog.Int("studentId", u.ID), slog.String("outcome", string(appErr.Code)))
		}
		return err
	}
	return respond(w, http.StatusOK, resp)
}

// studentWrite is the shared start of every write: the guard, the strict body, then the budget
// (after the guard and body validation, so only well-formed requests use it up).
func (a *api) studentWrite(w http.ResponseWriter, r *http.Request, body Body, req RequestBody) (auth.User, error) {
	u, err := a.studentGuard(r)
	if err != nil {
		return auth.User{}, err
	}
	if err := decode(body, req, Strict); err != nil {
		return auth.User{}, err
	}
	if err := enforce(w, a.studentWrites.Incr(strconv.Itoa(u.ID))); err != nil {
		return auth.User{}, err
	}
	return u, nil
}

// logged is what a write's log line says: ids and the outcome only, never a student, club or
// advisor name. Promotions a freed seat caused are logged as ids too, and their count.
type logged struct {
	outcome    seat.Outcome
	roundID    int
	clubID     *int
	fromClubID *int
	promotions []seat.Promotion
}

func registrationLogged(res seat.RegistrationResult) logged {
	return logged{res.Outcome, res.RoundID, res.ClubID, res.FromClubID, res.Promotions}
}

func waitlistLogged(res seat.WaitlistResult) logged {
	return logged{res.Outcome, res.RoundID, res.ClubID, res.FromClubID, nil}
}

// runLogged runs work in one transaction together with the answer's adminChange (README Phase 4,
// P3, read after the write and its promotions; it is not logged), then logs the outcome, or the
// code of a refusal. action names the write in the log line.
func (a *api) runLogged(r *http.Request, studentID int, action string, requestedClubID *int,
	work func(ctx context.Context, tx pgx.Tx) (logged, error),
) (*seat.AdminChange, error) {
	ctx := r.Context()
	log := logging.FromContext(ctx)
	var done logged
	var change *seat.AdminChange
	err := db.WithTx(ctx, a.db, func(tx pgx.Tx) error {
		var err error
		if done, err = work(ctx, tx); err != nil {
			return err
		}
		change, err = seat.AdminChangeAfter(ctx, tx, studentID, done.outcome, done.roundID)
		return err
	})
	if err != nil {
		var appErr *apperr.Error
		if errors.As(err, &appErr) {
			log.LogAttrs(ctx, slog.LevelInfo, "student "+action+" refused",
				slog.Int("studentId", studentID), slog.Any("clubId", requestedClubID),
				slog.String("outcome", string(appErr.Code)))
		}
		return nil, err
	}
	attrs := []slog.Attr{
		slog.Int("studentId", studentID),
		slog.Int("roundId", done.roundID),
		slog.Any("clubId", done.clubID),
	}
	if done.fromClubID != nil {
		attrs = append(attrs, slog.Int("fromClubId", *done.fromClubID))
	}
	attrs = append(attrs, slog.String("outcome", string(done.outcome)))
	if len(done.promotions) > 0 {
		attrs = append(attrs, slog.Int("promoted", len(done.promotions)),
			slog.Any("promotions", done.promotions))
	}
	log.LogAttrs(ctx, slog.LevelInfo, "student "+action, attrs...)
	return change, nil
}

func (a *api) register(w http.ResponseWriter, r *http.Request, body Body) error {
	var req clubRequest
	u, err := a.studentWrite(w, r, body, &req)
	if err != nil {
		return err
	}
	var res seat.RegistrationResult
	change, err := a.runLogged(r, u.ID, "register", &req.clubID,
		func(ctx context.Context, tx pgx.Tx) (logged, error) {
			var err error
			res, err = seat.Register(ctx, tx, seat.Request{StudentID: u.ID, ClubID: req.clubID,
				IdempotencyKey: req.IdempotencyKey}, a.gate(u.ID))
			return registrationLogged(res), err
		})
	if err != nil {
		return err
	}
	return respond(w, http.StatusOK, registrationResponse{res.Registration, change})
}

func (a *api) changeClub(w http.ResponseWriter, r *http.Request, body Body) error {
	var req clubRequest
	u, err := a.studentWrite(w, r, body, &req)
	if err != nil {
		return err
	}
	var res seat.RegistrationResult
	change, err := a.runLogged(r, u.ID, "change", &req.clubID,
		func(ctx context.Context, tx pgx.Tx) (logged, error) {
			var err error
			res, err = seat.Change(ctx, tx, seat.Request{StudentID: u.ID, ClubID: req.clubID,
				IdempotencyKey: req.IdempotencyKey}, a.gate(u.ID))
			return registrationLogged(res), err
		})
	if err != nil {
		return err
	}
	return respond(w, http.StatusOK, registrationResponse{res.Registration, change})
}

func (a *api) cancel(w http.ResponseWriter, r *http.Request, body Body) error {
	var req keyRequest
	u, err := a.studentWrite(w, r, body, &req)
	if err != nil {
		return err
	}
	var res seat.RegistrationResult
	change, err := a.runLogged(r, u.ID, "cancel", nil,
		func(ctx context.Context, tx pgx.Tx) (logged, error) {
			var err error
			res, err = seat.Cancel(ctx, tx, u.ID, req.IdempotencyKey)
			return registrationLogged(res), err
		})
	if err != nil {
		return err
	}
	return respond(w, http.StatusOK, registrationResponse{res.Registration, change})
}

func (a *api) joinWaitlist(w http.ResponseWriter, r *http.Request, body Body) error {
	var req clubRequest
	u, err := a.studentWrite(w, r, body, &req)
	if err != nil {
		return err
	}
	var res seat.WaitlistResult
	change, err := a.runLogged(r, u.ID, "waitlist join", &req.clubID,
		func(ctx context.Context, tx pgx.Tx) (logged, error) {
			var err error
			res, err = seat.JoinWaitlist(ctx, tx, seat.Request{StudentID: u.ID, ClubID: req.clubID,
				IdempotencyKey: req.IdempotencyKey}, a.gate(u.ID))
			return waitlistLogged(res), err
		})
	if err != nil {
		return err
	}
	return respond(w, http.StatusOK, waitlistResponse{res.Waitlist, change})
}

func (a *api) leaveWaitlist(w http.ResponseWriter, r *http.Request, body Body) error {
	var req keyRequest
	u, err := a.studentWrite(w, r, body, &req)
	if err != nil {
		return err
	}
	var res seat.WaitlistResult
	change, err := a.runLogged(r, u.ID, "waitlist leave", nil,
		func(ctx context.Context, tx pgx.Tx) (logged, error) {
			var err error
			res, err = seat.LeaveWaitlist(ctx, tx, u.ID, req.IdempotencyKey)
			return waitlistLogged(res), err
		})
	if err != nil {
		return err
	}
	return respond(w, http.StatusOK, waitlistResponse{res.Waitlist, change})
}
