package queue

import (
	"context"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
)

// ReadOn is the read under Read, for the external tests that run it on a transaction of their
// own.
func ReadOn(ctx context.Context, q db.Querier, studentID int, s config.Queue) (Response, error) {
	return read(ctx, q, studentID, s)
}
