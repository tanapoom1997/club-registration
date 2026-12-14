package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/logging"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/queue"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/ratelimit"
)

// The queue in front of the student's own round (routes/student-queue.ts, README Phase 3). The
// student, and through their profile the grade and round, come from the session alone; the
// bodies are the empty JSON object, strict, so nothing a client sends can name them. Logs carry
// ids, counts and outcomes only.

// The page polls the heartbeat every 3–5 s (12–20 a minute); 60 a minute, shared with the read,
// leaves room for a second tab and retries and still stops a script hammering the queue lock.
// Join and done are clicks (plus retries), so they get a smaller budget of their own. Both are
// apart from the seat writes' 30 a minute, so polling never eats into choosing a club. The stores
// are in memory, which is right for the single instance we run.
const (
	pollsPerStudent       = 60
	queueWritesPerStudent = 20
	queueWindow           = time.Minute
)

// queueLimiters are the two budgets, each shared by its routes.
func queueLimiters(now func() time.Time) (polls, writes *ratelimit.Limiter) {
	return ratelimit.New(pollsPerStudent, queueWindow, now),
		ratelimit.New(queueWritesPerStudent, queueWindow, now)
}

// emptyRequest is queueWriteRequestSchema, z.strictObject({}): join, heartbeat and done take no
// input, but still require the JSON body {}, so a body that tries to name a student, round or
// place ({"position": 1}) is refused with 400 instead of being ignored, and only JSON is taken,
// like every other write, so a cross-site form cannot send one (docs/security.md).
type emptyRequest struct{}

func (*emptyRequest) JSONFields() []string { return nil }

func (a *api) studentQueueRoutes(rt *router) {
	// A read only: no expiry, no admission, no heartbeat. The page shows what it says between
	// heartbeats; it is not counted as being present.
	rt.handle(http.MethodGet, "/api/student/queue", a.readQueue)
	rt.handle(http.MethodPost, "/api/student/queue/join", a.queueWrite("join", a.queueWrites, queue.Join))
	// A POST although the page polls it: it writes (last_seen_at, expiry, admission), and reads
	// must have no side effects.
	rt.handle(http.MethodPost, "/api/student/queue/heartbeat", a.queueWrite("heartbeat", a.queuePolls, queue.Heartbeat))
	rt.handle(http.MethodPost, "/api/student/queue/done", a.queueWrite("done", a.queueWrites, queue.Release))
}

// countQueueRequest spends one request of the student's budget in limiter.
func countQueueRequest(w http.ResponseWriter, limiter *ratelimit.Limiter, studentID int) error {
	return enforce(w, limiter.Incr(strconv.Itoa(studentID)))
}

func (a *api) readQueue(w http.ResponseWriter, r *http.Request, _ Body) error {
	u, err := a.studentGuard(r)
	if err != nil {
		return err
	}
	if err := emptyQuery(r); err != nil {
		return err
	}
	if err := countQueueRequest(w, a.queuePolls, u.ID); err != nil {
		return err
	}
	resp, err := queue.Read(r.Context(), a.db, u.ID, a.queue)
	if err != nil {
		return err
	}
	return respond(w, http.StatusOK, resp)
}

type queueWork func(ctx context.Context, q db.Querier, studentID int, s config.Queue) (queue.Result, error)

// queueWrite is one of the writes: the guard, the strict empty body, then the budget (after both,
// so only well-formed requests use it up), then work in one transaction and its log line.
func (a *api) queueWrite(action string, limiter *ratelimit.Limiter, work queueWork) handler {
	return func(w http.ResponseWriter, r *http.Request, body Body) error {
		u, err := a.studentGuard(r)
		if err != nil {
			return err
		}
		if err := decode(body, &emptyRequest{}, Strict); err != nil {
			return err
		}
		if err := countQueueRequest(w, limiter, u.ID); err != nil {
			return err
		}
		ctx := r.Context()
		log := logging.FromContext(ctx)
		var res queue.Result
		err = db.WithTx(ctx, a.db, func(tx pgx.Tx) error {
			var err error
			res, err = work(ctx, tx, u.ID, a.queue)
			return err
		})
		if err != nil {
			var appErr *apperr.Error
			if errors.As(err, &appErr) {
				log.LogAttrs(ctx, slog.LevelInfo, "student queue "+action+" refused",
					slog.Int("studentId", u.ID), slog.String("outcome", string(appErr.Code)))
			}
			return err
		}
		var ticket *queue.TicketStatus
		if res.Response.Ticket != nil {
			ticket = &res.Response.Ticket.Status
		}
		log.LogAttrs(ctx, slog.LevelInfo, "student queue "+action,
			slog.Int("studentId", u.ID), slog.Any("roundId", res.RoundID),
			slog.String("outcome", string(res.Outcome)), slog.Any("ticket", ticket),
			slog.Int("expired", res.Expired), slog.Int("admitted", res.Admitted))
		return respond(w, http.StatusOK, res.Response)
	}
}
