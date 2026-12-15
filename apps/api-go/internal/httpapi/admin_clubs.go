package httpapi

import (
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/club"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seat"
)

// The admin's clubs (routes/admin-clubs.ts). Same convention as the round routes: a club edit
// takes no idempotency key and writes no event of its own (registration_events rows need a
// student). A retried PATCH sets the same values again. It is an in-round write, though, so it
// runs in a transaction that takes the round's advisory lock first (club.Update), and an edit
// that raises capacity promotes waiters in that same transaction: those are waitlist_promote
// events with this admin as actor and no key, as every promotion has. Responses carry advisors'
// contact details, so the only log line is logAdminChange's, with ids, field names, the capacity
// and the promotions (count and student ids): never a club's text, an advisor or a student's
// name.

type clubResponse struct {
	Club club.Club `json:"club"`
}

// updateClubRequest is updateClubRequestSchema, strict so an attempt to change club_code,
// round_id or registered fails loudly instead of being dropped: the code keys the Excel upsert
// and registered belongs to registrations. At least one field; none may be null.
type updateClubRequest struct {
	Name        Optional[json.RawMessage] `json:"name"`
	Description Optional[json.RawMessage] `json:"description"`
	Capacity    Optional[json.RawMessage] `json:"capacity"`
	changes     club.Changes
}

func (*updateClubRequest) JSONFields() []string {
	return []string{"name", "description", "capacity"}
}

// optionalText is a trimmed text field's .optional(): absent, or a string that passes.
func optionalText(o Optional[json.RawMessage], lo, hi int, allowed ...rune) (*string, bool) {
	if !o.Set {
		return nil, true
	}
	s, ok := jsonString(o.Value)
	if o.Null || !ok {
		return nil, false
	}
	text, ok := trimmedText(s, lo, hi, allowed...)
	return &text, ok
}

// Validate checks the fields sent: the name (clubNameSchema: 1–200, no control character), the
// description (clubDescriptionSchema: up to 2000, line breaks and tabs allowed) and the capacity
// (capacitySchema: a whole number 0–10000).
func (r *updateClubRequest) Validate() error {
	name, okName := optionalText(r.Name, 1, clubNameMaxLength)
	description, okDescription := optionalText(r.Description, 0, descriptionMaxLength, '\t', '\n', '\r')
	okCapacity := true
	if r.Capacity.Set {
		var capacity int
		capacity, okCapacity = jsonInt(r.Capacity.Value, 0, capacityMax)
		okCapacity = okCapacity && !r.Capacity.Null
		r.changes.Capacity = &capacity
	}
	if !okName || !okDescription || !okCapacity || (!r.Name.Set && !r.Description.Set && !r.Capacity.Set) {
		return errInvalidField
	}
	r.changes.Name, r.changes.Description = name, description
	return nil
}

func (r *updateClubRequest) sent() []string {
	return sentFields(map[string]bool{"name": r.Name.Set, "description": r.Description.Set,
		"capacity": r.Capacity.Set})
}

func (a *api) adminClubRoutes(rt *router) {
	rt.handle(http.MethodGet, "/api/admin/rounds/{roundId}/clubs", a.listRoundClubs)
	rt.handle(http.MethodPatch, "/api/admin/clubs/{id}", a.updateClub)
}

func (a *api) listRoundClubs(w http.ResponseWriter, r *http.Request, _ Body) error {
	if _, err := a.adminGuard(r); err != nil {
		return err
	}
	roundID, err := pathID(r, "roundId")
	if err != nil {
		return err
	}
	resp, err := club.ListOfRound(r.Context(), a.db, roundID, a.now(), a.queue)
	if err != nil {
		return err
	}
	return respond(w, http.StatusOK, resp)
}

func (a *api) updateClub(w http.ResponseWriter, r *http.Request, body Body) error {
	u, err := a.adminGuard(r)
	if err != nil {
		return err
	}
	clubID, err := pathID(r, "id")
	if err != nil {
		return err
	}
	var req updateClubRequest
	if err := decode(body, &req, Strict); err != nil {
		return err
	}
	ctx := r.Context()
	var updated club.Club
	var promotions []seat.Promotion
	err = db.WithTx(ctx, a.db, func(tx pgx.Tx) error {
		var err error
		updated, promotions, err = club.Update(ctx, tx, clubID, req.changes, u.ID)
		return err
	})
	if err != nil {
		return err
	}
	logAdminChange(ctx, actionClubUpdate, u.ID, append([]slog.Attr{
		slog.Int("clubId", updated.ID), slog.Int("roundId", updated.RoundID),
		slog.Any("changed", req.sent()), slog.Int("capacity", updated.Capacity),
	}, promotionAttrs(promotions)...)...)
	return respond(w, http.StatusOK, clubResponse{Club: updated})
}
