package seat

import (
	"context"
	"time"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
)

// ReadSelection and ListClubs are the reads under ReadStudentRound and ListStudentClubs, for the
// external tests that run them on a transaction of their own.
func ReadSelection(ctx context.Context, q db.Querier, studentID int, now time.Time) (RoundResponse, error) {
	return readSelection(ctx, q, studentID, now)
}

// ListClubs is listClubs.
func ListClubs(ctx context.Context, q db.Querier, roundID int) ([]Club, error) {
	return listClubs(ctx, q, roundID)
}
