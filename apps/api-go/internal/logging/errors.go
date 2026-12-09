package logging

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
)

// Class 22 (data exception) messages quote the offending value itself, e.g.
// invalid input syntax for type integer: "...". Other classes name only identifiers.
const dataExceptionClass = "22"

// encodeArgsMessage starts pgx's error for an argument it cannot encode, which has no type of
// its own (extended_query_builder.go) and goes on to print the argument.
const encodeArgsMessage = "failed to encode args["

// Network error codes by name, as Node reports them (err.code), so a log line about an
// unreachable database reads the same from both apis.
var errnoNames = []struct {
	errno syscall.Errno
	name  string
}{
	{syscall.ECONNREFUSED, "ECONNREFUSED"},
	{syscall.ECONNRESET, "ECONNRESET"},
	{syscall.ETIMEDOUT, "ETIMEDOUT"},
	{syscall.EHOSTUNREACH, "EHOSTUNREACH"},
	{syscall.ENETUNREACH, "ENETUNREACH"},
	{syscall.EADDRINUSE, "EADDRINUSE"},
	{syscall.EPIPE, "EPIPE"},
}

// Err is the "err" attribute for err. It keeps what says where and why something failed: the
// error's type and message, and for a Postgres error its code, severity, constraint, table,
// column, schema and routine. Left out on purpose: Postgres's detail and where, which quote row
// values ("Key (login_id)=(...) already exists"), and hint, position and internal query, which can
// quote the statement's input. A data exception's message quotes the value it choked on, so it
// is replaced. Go errors carry no stack, so none is written.
func Err(err error) slog.Attr {
	return slog.Attr{Key: "err", Value: slog.GroupValue(errAttrs(err)...)}
}

func errAttrs(err error) []slog.Attr {
	if err == nil {
		return []slog.Attr{slog.String("type", "nil"), slog.String("message", "no error")}
	}
	attrs := []slog.Attr{
		slog.String("type", fmt.Sprintf("%T", innermost(err))),
		slog.String("message", safeMessage(err)),
	}

	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return append(attrs, nonEmpty(
			"code", pgErr.Code,
			"severity", pgErr.Severity,
			"constraint", pgErr.ConstraintName,
			"table", pgErr.TableName,
			"column", pgErr.ColumnName,
			"schema", pgErr.SchemaName,
			"routine", pgErr.Routine,
		)...)
	}
	var appErr *apperr.Error
	if errors.As(err, &appErr) {
		return append(attrs, slog.String("code", string(appErr.Code)),
			slog.Int("statusCode", appErr.Status()))
	}
	return append(attrs, networkAttrs(err)...)
}

// Panic is the "err" attribute for a value recovered from a panic. A value that is not an error
// could be anything, a whole row included, so only its type is written, never the value.
func Panic(value any, stack []byte) slog.Attr {
	attrs := []slog.Attr{
		slog.String("type", fmt.Sprintf("%T", value)),
		slog.String("message", "non-error value panicked"),
	}
	if err, ok := value.(error); ok {
		attrs = errAttrs(err)
	}
	attrs = append(attrs, slog.String("stack", string(stack)))
	return slog.Attr{Key: "err", Value: slog.GroupValue(attrs...)}
}

// safeMessage is err's message unless it may quote a value: Postgres's data exceptions, and
// pgx's own errors about a query argument it could not encode or a column it could not scan,
// which print the value (a login, a name) in the message.
func safeMessage(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && strings.HasPrefix(pgErr.Code, dataExceptionClass) {
		return "data exception " + pgErr.Code + " (message withheld: it quotes input values)"
	}
	var scanErr pgx.ScanArgError
	if errors.As(err, &scanErr) {
		return fmt.Sprintf("can't scan into dest[%d] (col: %s) (message withheld: it can quote the value)",
			scanErr.ColumnIndex, scanErr.FieldName)
	}
	if strings.Contains(err.Error(), encodeArgsMessage) {
		return "failed to encode a query argument (message withheld: it can quote the value)"
	}
	return err.Error()
}

// innermost follows the chain of single wrapping to the error that started it, whose type says
// more than that of a wrapper such as *fmt.wrapError.
func innermost(err error) error {
	for {
		next := errors.Unwrap(err)
		if next == nil {
			return err
		}
		err = next
	}
}

func networkAttrs(err error) []slog.Attr {
	var attrs []slog.Attr
	for _, e := range errnoNames {
		if errors.Is(err, e.errno) {
			attrs = append(attrs, slog.String("code", e.name))
			break
		}
	}
	var sysErr *os.SyscallError
	if errors.As(err, &sysErr) {
		attrs = append(attrs, slog.String("syscall", sysErr.Syscall))
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Addr != nil {
		if host, port, splitErr := net.SplitHostPort(opErr.Addr.String()); splitErr == nil {
			attrs = append(attrs, slog.String("address", host))
			if n, convErr := strconv.Atoi(port); convErr == nil {
				attrs = append(attrs, slog.Int("port", n))
			}
		}
	}
	return attrs
}

// nonEmpty turns key, value pairs into attributes, leaving out empty values.
func nonEmpty(pairs ...string) []slog.Attr {
	var attrs []slog.Attr
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] != "" {
			attrs = append(attrs, slog.String(pairs[i], pairs[i+1]))
		}
	}
	return attrs
}
