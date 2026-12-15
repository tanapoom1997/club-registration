package httpapi

import (
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/auth"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/round"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seat"
)

// The admin's rounds (routes/admin-rounds.ts). These admin writes are not registration writes, so
// they take no idempotency key: a retried create or batch hits the (term, grade) unique
// constraint and answers 409 round_exists, a retried PATCH sets the same values again, and a
// retried DELETE answers 404. Who made each change is recorded by logAdminChange. A PATCH that
// reopens a closed round (open or upcoming) also promotes waiters into its free seats in the same
// transaction (round.Update): those are waitlist_promote events with this admin as actor and no
// key, and a retry promotes nobody more, since the seats are already taken. The rounds' queue
// counts use the app's queue settings, the queue's own idea of a live ticket.

type roundResponse struct {
	Round round.Round `json:"round"`
}

type roundListResponse struct {
	Rounds []round.Round `json:"rounds"`
}

// windowRequest is the part createRoundRequestSchema and createRoundBatchRequestSchema share:
// the window and maxActive, all required (maxActive may be null), closesAt after opensAt.
type windowRequest struct {
	OpensAt   json.RawMessage `json:"opensAt"`
	ClosesAt  json.RawMessage `json:"closesAt"`
	MaxActive json.RawMessage `json:"maxActive"`
	opensAt   instant
	closesAt  instant
	maxActive *int
}

func (w *windowRequest) validate() bool {
	var ok1, ok2, ok3 bool
	w.opensAt, ok1 = instantOf(w.OpensAt)
	w.closesAt, ok2 = instantOf(w.ClosesAt)
	w.maxActive, ok3 = maxActiveOf(w.MaxActive)
	return ok1 && ok2 && ok3 && w.closesAt.ms > w.opensAt.ms
}

func (w *windowRequest) window() round.Window {
	return round.Window{OpensAt: w.opensAt.text, ClosesAt: w.closesAt.text, MaxActive: w.maxActive}
}

// createRoundRequest is createRoundRequestSchema, strict: term and grade identify a round and
// must never arrive as silently ignored extras.
type createRoundRequest struct {
	Term  json.RawMessage `json:"term"`
	Grade json.RawMessage `json:"grade"`
	windowRequest
	term  string
	grade int
}

func (*createRoundRequest) JSONFields() []string {
	return []string{"term", "grade", "opensAt", "closesAt", "maxActive"}
}

// Validate checks every field and the window.
func (r *createRoundRequest) Validate() error {
	s, okString := jsonString(r.Term)
	term, okTerm := termText(s)
	grade, okGrade := jsonInt(r.Grade, minGrade, maxGrade)
	if !r.validate() || !okString || !okTerm || !okGrade {
		return errInvalidField
	}
	r.term, r.grade = term, grade
	return nil
}

// createBatchRequest is createRoundBatchRequestSchema, strict: every grade gets the same window.
type createBatchRequest struct {
	Term json.RawMessage `json:"term"`
	windowRequest
	term string
}

func (*createBatchRequest) JSONFields() []string {
	return []string{"term", "opensAt", "closesAt", "maxActive"}
}

// Validate checks every field and the window.
func (r *createBatchRequest) Validate() error {
	s, okString := jsonString(r.Term)
	term, okTerm := termText(s)
	if !r.validate() || !okString || !okTerm {
		return errInvalidField
	}
	r.term = term
	return nil
}

// updateRoundRequest is updateRoundRequestSchema, strict so a request trying to move a round to
// another term or grade fails instead of half-succeeding. At least one field; maxActive null
// turns the queue off (and counts as a change); a window given only partly is checked against
// the stored half by the DB.
type updateRoundRequest struct {
	OpensAt   Optional[json.RawMessage] `json:"opensAt"`
	ClosesAt  Optional[json.RawMessage] `json:"closesAt"`
	MaxActive Optional[json.RawMessage] `json:"maxActive"`
	changes   round.Changes
}

func (*updateRoundRequest) JSONFields() []string {
	return []string{"opensAt", "closesAt", "maxActive"}
}

// optionalInstant is instantSchema.optional(): absent, or an instant (null is neither).
func optionalInstant(o Optional[json.RawMessage]) (*instant, bool) {
	if !o.Set {
		return nil, true
	}
	if o.Null {
		return nil, false
	}
	i, ok := instantOf(o.Value)
	return &i, ok
}

// Validate checks the fields sent, that there is one, and the window when both ends are sent.
func (r *updateRoundRequest) Validate() error {
	opensAt, okOpens := optionalInstant(r.OpensAt)
	closesAt, okCloses := optionalInstant(r.ClosesAt)
	okMax := true
	if r.MaxActive.Set {
		raw := r.MaxActive.Value
		if r.MaxActive.Null {
			raw = json.RawMessage("null")
		}
		r.changes.MaxActiveSet = true
		r.changes.MaxActive, okMax = maxActiveOf(raw)
	}
	switch {
	case !okOpens || !okCloses || !okMax,
		!r.OpensAt.Set && !r.ClosesAt.Set && !r.MaxActive.Set,
		opensAt != nil && closesAt != nil && closesAt.ms <= opensAt.ms:
		return errInvalidField
	}
	if opensAt != nil {
		r.changes.OpensAt = &opensAt.text
	}
	if closesAt != nil {
		r.changes.ClosesAt = &closesAt.text
	}
	return nil
}

func (r *updateRoundRequest) sent() []string {
	return sentFields(map[string]bool{"opensAt": r.OpensAt.Set, "closesAt": r.ClosesAt.Set,
		"maxActive": r.MaxActive.Set})
}

func (a *api) adminRoundRoutes(rt *router) {
	rt.handle(http.MethodGet, "/api/admin/rounds", a.listRounds)
	rt.handle(http.MethodPost, "/api/admin/rounds", a.createRound)
	rt.handle(http.MethodPost, "/api/admin/rounds/batch", a.createRoundBatch)
	rt.handle(http.MethodPatch, "/api/admin/rounds/{id}", a.updateRound)
	rt.handle(http.MethodDelete, "/api/admin/rounds/{id}", a.deleteRound)
}

// adminGuard is the admin routes' preValidation guard: callers who are not admins learn nothing
// about the request schema from validation errors, so it runs before the params, query or body
// are validated.
func (a *api) adminGuard(r *http.Request) (auth.User, error) {
	return a.guard(r, guardOptions{roles: []auth.Role{auth.RoleAdmin}})
}

// listRoundsQuery is listRoundsQuerySchema, a plain object: a parameter it does not know is
// ignored, and term (trimmed, 1–32, no control character) may appear once.
func listRoundsQuery(r *http.Request) (*string, error) {
	values := queryValues(r.URL.RawQuery, "term")
	switch len(values) {
	case 0:
		return nil, nil
	case 1:
		term, ok := termText(values[0])
		if !ok {
			return nil, errValidation
		}
		return &term, nil
	}
	return nil, errValidation
}

func (a *api) listRounds(w http.ResponseWriter, r *http.Request, _ Body) error {
	if _, err := a.adminGuard(r); err != nil {
		return err
	}
	term, err := listRoundsQuery(r)
	if err != nil {
		return err
	}
	rounds, err := round.List(r.Context(), a.db, term, a.now(), a.queue)
	if err != nil {
		return err
	}
	return respond(w, http.StatusOK, roundListResponse{Rounds: rounds})
}

func (a *api) createRound(w http.ResponseWriter, r *http.Request, body Body) error {
	u, err := a.adminGuard(r)
	if err != nil {
		return err
	}
	var req createRoundRequest
	if err := decode(body, &req, Strict); err != nil {
		return err
	}
	ctx := r.Context()
	created, err := round.Create(ctx, a.db, req.term, req.grade, req.window(), a.now(), a.queue)
	if err != nil {
		return err
	}
	logAdminChange(ctx, actionRoundCreate, u.ID, slog.Int("roundId", created.ID),
		slog.String("term", created.Term), slog.Int("grade", created.Grade),
		slog.String("opensAt", created.OpensAt.String()),
		slog.String("closesAt", created.ClosesAt.String()), slog.Any("maxActive", created.MaxActive))
	return respond(w, http.StatusCreated, roundResponse{Round: created})
}

func (a *api) createRoundBatch(w http.ResponseWriter, r *http.Request, body Body) error {
	u, err := a.adminGuard(r)
	if err != nil {
		return err
	}
	var req createBatchRequest
	if err := decode(body, &req, Strict); err != nil {
		return err
	}
	ctx := r.Context()
	rounds, err := round.CreateBatch(ctx, a.db, req.term, req.window(), a.now(), a.queue)
	if err != nil {
		return err
	}
	ids := make([]int, len(rounds))
	for i, created := range rounds {
		ids[i] = created.ID
	}
	// The body may carry any offset (+07:00); the other round lines log the stored UTC form, so
	// one search finds a window whichever route set it.
	logAdminChange(ctx, actionRoundCreateBatch, u.ID, slog.String("term", req.term),
		slog.Any("roundIds", ids), slog.String("opensAt", req.opensAt.iso()),
		slog.String("closesAt", req.closesAt.iso()), slog.Any("maxActive", req.maxActive))
	return respond(w, http.StatusCreated, roundListResponse{Rounds: rounds})
}

func (a *api) updateRound(w http.ResponseWriter, r *http.Request, body Body) error {
	u, err := a.adminGuard(r)
	if err != nil {
		return err
	}
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	var req updateRoundRequest
	if err := decode(body, &req, Strict); err != nil {
		return err
	}
	ctx := r.Context()
	var updated round.Round
	var promotions []seat.Promotion
	err = db.WithTx(ctx, a.db, func(tx pgx.Tx) error {
		var err error
		updated, promotions, err = round.Update(ctx, tx, id, req.changes, u.ID, a.now(), a.queue)
		return err
	})
	if err != nil {
		return err
	}
	logAdminChange(ctx, actionRoundUpdate, u.ID, append([]slog.Attr{
		slog.Int("roundId", updated.ID), slog.Any("changed", req.sent()),
		slog.String("opensAt", updated.OpensAt.String()),
		slog.String("closesAt", updated.ClosesAt.String()),
		slog.Any("maxActive", updated.MaxActive),
	}, promotionAttrs(promotions)...)...)
	return respond(w, http.StatusOK, roundResponse{Round: updated})
}

func (a *api) deleteRound(w http.ResponseWriter, r *http.Request, _ Body) error {
	u, err := a.adminGuard(r)
	if err != nil {
		return err
	}
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	ctx := r.Context()
	if err := round.Delete(ctx, a.db, id); err != nil {
		return err
	}
	logAdminChange(ctx, actionRoundDelete, u.ID, slog.Int("roundId", id))
	w.WriteHeader(http.StatusNoContent)
	return nil
}
