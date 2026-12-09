package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
)

// render writes one line with attr and returns it decoded.
func render(t *testing.T, attr slog.Attr) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	New(&buf, slog.LevelInfo).LogAttrs(context.Background(), slog.LevelError, "fictional", attr)
	var line map[string]any
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatalf("%q: %v", buf.String(), err)
	}
	return line
}

func errOf(t *testing.T, err error) map[string]any {
	t.Helper()
	got, ok := render(t, Err(err))["err"].(map[string]any)
	if !ok {
		t.Fatal("no err group")
	}
	return got
}

func TestErr(t *testing.T) {
	refused := fmt.Errorf("connect: %w", &net.OpError{
		Op:   "dial",
		Net:  "tcp",
		Addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 55432},
		Err:  os.NewSyscallError("connect", syscall.ECONNREFUSED),
	})
	tests := []struct {
		name string
		err  error
		want map[string]any
	}{
		{
			"a Postgres error keeps its identifiers, never its detail",
			fmt.Errorf("insert user: %w", &pgconn.PgError{
				Severity: "ERROR", Code: "23505", Message: `duplicate key value violates unique constraint "users_login_id_key"`,
				Detail: "Key (login_id)=(fictional-login) already exists.", ConstraintName: "users_login_id_key",
				TableName: "users", SchemaName: "public", Routine: "_bt_check_unique",
			}),
			map[string]any{
				"type":       "*pgconn.PgError",
				"message":    `insert user: ERROR: duplicate key value violates unique constraint "users_login_id_key" (SQLSTATE 23505)`,
				"code":       "23505",
				"severity":   "ERROR",
				"constraint": "users_login_id_key",
				"table":      "users",
				"schema":     "public",
				"routine":    "_bt_check_unique",
			},
		},
		{
			"a data exception's message is withheld",
			&pgconn.PgError{Severity: "ERROR", Code: "22P02",
				Message: `invalid input syntax for type integer: "fictional-value"`},
			map[string]any{
				"type":     "*pgconn.PgError",
				"message":  "data exception 22P02 (message withheld: it quotes input values)",
				"code":     "22P02",
				"severity": "ERROR",
			},
		},
		{
			"a column pgx could not scan is named, its value withheld",
			pgx.ScanArgError{ColumnIndex: 1, FieldName: "full_name",
				Err: errors.New(`cannot scan "Fictional Name"`)},
			map[string]any{
				"type":    "*errors.errorString",
				"message": "can't scan into dest[1] (col: full_name) (message withheld: it can quote the value)",
			},
		},
		{
			"an argument pgx could not encode is withheld",
			errors.New("failed to encode args[0]: unable to encode 1099511627776 into binary format for int4"),
			map[string]any{
				"type":    "*errors.errorString",
				"message": "failed to encode a query argument (message withheld: it can quote the value)",
			},
		},
		{
			"a refused connection reads as Node reports it",
			refused,
			map[string]any{
				"type":    "syscall.Errno",
				"message": "connect: dial tcp 127.0.0.1:55432: connect: connection refused",
				"code":    "ECONNREFUSED",
				"syscall": "connect",
				"address": "127.0.0.1",
				"port":    float64(55432),
			},
		},
		{
			"a business error keeps its code and status",
			apperr.New(apperr.ClubFull),
			map[string]any{
				"type":       "*apperr.Error",
				"message":    "club_full: This club is full",
				"code":       "club_full",
				"statusCode": float64(409),
			},
		},
		{"no error", nil, map[string]any{"type": "nil", "message": "no error"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := errOf(t, tt.err); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("err = %v\nwant %v", got, tt.want)
			}
		})
	}
}

func TestPanic(t *testing.T) {
	tests := []struct {
		name  string
		value any
		want  map[string]any
	}{
		{"an error", errors.New("fictional bug"),
			map[string]any{"type": "*errors.errorString", "message": "fictional bug", "stack": "fictional stack"}},
		{"any other value is never written", struct{ LoginID string }{"fictional-login"},
			map[string]any{"type": "struct { LoginID string }", "message": "non-error value panicked",
				"stack": "fictional stack"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := render(t, Panic(tt.value, []byte("fictional stack")))["err"]
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("err = %v\nwant %v", got, tt.want)
			}
		})
	}
}

func TestRequest(t *testing.T) {
	tests := []struct {
		name       string
		requestURI string
		want       map[string]any
	}{
		{"no query", "/api/health", map[string]any{"method": "GET", "url": "/api/health", "host": "h"}},
		{"an empty query", "/api/health?", map[string]any{"method": "GET", "url": "/api/health", "host": "h"}},
		{
			"names sorted and kept once, values never",
			"/api/x?b=1&a=2&b=3&&c",
			map[string]any{"method": "GET", "url": "/api/x", "host": "h", "queryKeys": []any{"a", "b", "c"}},
		},
		{
			"names decoded as URLSearchParams does",
			"/api/x?%6Cogin=1&with+space=2&bad%zz=3&=4",
			map[string]any{"method": "GET", "url": "/api/x", "host": "h", "queryKeys": []any{"login"},
				"queryKeysOmitted": float64(3)},
		},
		{
			"at most ten names",
			"/api/x?k1&k2&k3&k4&k5&k6&k7&k8&k9&k10&k11&k12",
			map[string]any{"method": "GET", "url": "/api/x", "host": "h",
				"queryKeys":        []any{"k1", "k10", "k11", "k12", "k2", "k3", "k4", "k5", "k6", "k7"},
				"queryKeysOmitted": float64(2)},
		},
		{
			"a name longer than 32 characters is counted",
			"/api/x?" + strings.Repeat("a", 33) + "=1",
			map[string]any{"method": "GET", "url": "/api/x", "host": "h", "queryKeys": []any{},
				"queryKeysOmitted": float64(1)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := render(t, Request("GET", tt.requestURI, "h"))["req"]
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("req = %v\nwant %v", got, tt.want)
			}
		})
	}
}

func TestLevelsAndTime(t *testing.T) {
	var buf bytes.Buffer
	log := New(&buf, slog.LevelDebug)
	ctx := context.Background()

	log.DebugContext(ctx, "d")
	log.WarnContext(ctx, "w")
	log.Log(ctx, LevelFatal, "f")

	var levels []string
	for line := range strings.Lines(buf.String()) {
		var e struct {
			Level string `json:"level"`
			Time  string `json:"time"`
		}
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(e.Time, "Z") || len(e.Time) != len("2026-12-05T01:02:03.000Z") {
			t.Errorf("time = %q", e.Time)
		}
		levels = append(levels, e.Level)
	}
	if want := []string{"debug", "warn", "fatal"}; !reflect.DeepEqual(levels, want) {
		t.Errorf("levels = %v, want %v", levels, want)
	}
	if got := levelName("not a level"); got != "unknown" {
		t.Errorf("levelName = %q", got)
	}
}

func TestNewSplit(t *testing.T) {
	var out, errOut bytes.Buffer
	log := NewSplit(&out, &errOut, slog.LevelInfo).With("command", "migrate").WithGroup("g")
	ctx := context.Background()

	log.DebugContext(ctx, "hidden")
	log.InfoContext(ctx, "to stdout")
	log.ErrorContext(ctx, "to stderr")

	if !strings.Contains(out.String(), "to stdout") || strings.Contains(out.String(), "to stderr") ||
		strings.Contains(out.String(), "hidden") {
		t.Errorf("stdout = %s", out.String())
	}
	if !strings.Contains(errOut.String(), "to stderr") || !strings.Contains(errOut.String(), `"command":"migrate"`) {
		t.Errorf("stderr = %s", errOut.String())
	}
}

func TestFromContext(t *testing.T) {
	var buf bytes.Buffer
	log := New(&buf, slog.LevelInfo)

	if got := FromContext(WithLogger(context.Background(), log)); got != log {
		t.Error("the logger put in the context did not come back")
	}
	if got := FromContext(context.Background()); got != slog.Default() {
		t.Error("no default logger for a context without one")
	}
}
