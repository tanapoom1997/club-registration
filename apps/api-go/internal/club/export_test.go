package club

import (
	"context"
	"time"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
)

// ListOfRoundOn is the read under ListOfRound, for the external tests that run it on a
// transaction of their own.
func ListOfRoundOn(ctx context.Context, q db.Querier, roundID int, now time.Time, s config.Queue) (RoundClubs, error) {
	return listOfRound(ctx, q, roundID, now, s)
}
