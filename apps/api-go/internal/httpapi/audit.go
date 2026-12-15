package httpapi

import (
	"context"
	"log/slog"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/logging"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seat"
)

// Admin writes that keep no row of their own say who did what here instead
// (apps/api/src/http/audit-log.ts). Registrations have registration_events, password issuance has
// password_issuances and the import logs its own line; round and club edits take no idempotency
// key and have no table, so without this line nothing would show which admin changed a window or
// a capacity. An admin seating or removing a student, or taking one off a waitlist, does write
// registration_events; it logs here too (G6) so every admin change, and the promotions it
// caused, is found with one grep. Logged only after the change commits: a refused request
// changed nothing.
//
// A log line, not a table: it lasts only as long as the container's log rotation keeps it, which
// covers investigating a registration day, not a long-term record.

// adminAction names an admin change (ADMIN_ACTIONS). G6 and G7 add theirs here.
type adminAction string

const (
	actionRoundCreate      adminAction = "round.create"
	actionRoundCreateBatch adminAction = "round.create_batch"
	actionRoundUpdate      adminAction = "round.update"
	actionRoundDelete      adminAction = "round.delete"
	actionClubUpdate       adminAction = "club.update"
)

// logAdminChange writes the "admin change" line: the action, the admin, then details. Ids,
// numbers, timestamps and field names only, never free text: a club's name and description are
// written by admins and may name people, so a change to them is logged as the field name. A nil
// value (a round's maxActive nil = no queue) is logged as null, not dropped.
func logAdminChange(ctx context.Context, action adminAction, adminID int, details ...slog.Attr) {
	attrs := append([]slog.Attr{slog.String("audit", string(action)), slog.Int("adminId", adminID)},
		details...)
	logging.FromContext(ctx).LogAttrs(ctx, slog.LevelInfo, "admin change", attrs...)
}

// promotionAttrs is how an admin change logs the promotions it caused: their count, and their
// student ids only when there were any.
func promotionAttrs(promotions []seat.Promotion) []slog.Attr {
	attrs := []slog.Attr{slog.Int("promoted", len(promotions))}
	if len(promotions) == 0 {
		return attrs
	}
	ids := make([]int, len(promotions))
	for i, p := range promotions {
		ids[i] = p.StudentID
	}
	return append(attrs, slog.Any("promotedStudentIds", ids))
}
