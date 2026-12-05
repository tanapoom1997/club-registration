// Package logging writes the JSON log lines of every command and keeps personal data out of them
// however a line is produced (CLAUDE.md rule 10), as apps/api/src/log.ts does for the Node api:
// errors are reduced to identifiers, requests to their path and parameter names.
package logging

import (
	"context"
	"io"
	"log/slog"
	"strings"
)

// LevelFatal is for the line a command writes just before it exits because it cannot go on.
const LevelFatal = slog.LevelError + 4

const timeLayout = "2006-01-02T15:04:05.000Z"

// New returns a JSON logger writing lines at level and above to w.
func New(w io.Writer, level slog.Leveler) *slog.Logger {
	return slog.New(newHandler(w, level))
}

// NewSplit returns a JSON logger that writes errors to errW and everything else to w, as the
// Node migrate command does with console.error and console.log.
func NewSplit(w, errW io.Writer, level slog.Leveler) *slog.Logger {
	return slog.New(splitHandler{out: newHandler(w, level), errOut: newHandler(errW, level)})
}

func newHandler(w io.Writer, level slog.Leveler) slog.Handler {
	return slog.NewJSONHandler(w, &slog.HandlerOptions{Level: level, ReplaceAttr: replaceAttr})
}

// replaceAttr writes the time as Node's toISOString() does (UTC, milliseconds) and the level in
// lower case, so `docker compose logs` reads the same for both commands.
func replaceAttr(groups []string, a slog.Attr) slog.Attr {
	if len(groups) > 0 {
		return a
	}
	switch a.Key {
	case slog.TimeKey:
		return slog.String(slog.TimeKey, a.Value.Time().UTC().Format(timeLayout))
	case slog.LevelKey:
		return slog.String(slog.LevelKey, levelName(a.Value.Any()))
	}
	return a
}

func levelName(v any) string {
	level, ok := v.(slog.Level)
	if !ok {
		return "unknown"
	}
	if level >= LevelFatal {
		return "fatal"
	}
	return strings.ToLower(level.String())
}

type splitHandler struct {
	out, errOut slog.Handler
}

func (h splitHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.out.Enabled(ctx, level)
}

func (h splitHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level >= slog.LevelError {
		return h.errOut.Handle(ctx, r)
	}
	return h.out.Handle(ctx, r)
}

func (h splitHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return splitHandler{out: h.out.WithAttrs(attrs), errOut: h.errOut.WithAttrs(attrs)}
}

func (h splitHandler) WithGroup(name string) slog.Handler {
	return splitHandler{out: h.out.WithGroup(name), errOut: h.errOut.WithGroup(name)}
}

type contextKey struct{}

// WithLogger returns a context that carries l, the request's logger.
func WithLogger(ctx context.Context, l *slog.Logger) context.Context {
	return context.WithValue(ctx, contextKey{}, l)
}

// FromContext returns the logger WithLogger put in ctx (the request's, with its request id), or
// slog's default when there is none.
func FromContext(ctx context.Context) *slog.Logger {
	if l, ok := ctx.Value(contextKey{}).(*slog.Logger); ok {
		return l
	}
	return slog.Default()
}
