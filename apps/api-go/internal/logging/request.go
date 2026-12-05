package logging

import (
	"log/slog"
	"regexp"
	"slices"
	"strings"
)

// Parameter names as code would write them. Anything else (a student number, Thai text, a token
// sent as a bare name) may be data itself, so it is only counted.
var queryKeyPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,31}$`)

const maxQueryKeys = 10

// Request is the "req" attribute of a request: its method, path, host and the names of its query
// parameters, never their values. One route takes personal data in its query (the admin event
// log's loginId filter is a student's code), a client can put a password or a student's login in
// any query, and the line is written before validation. Caddy keeps no access log (Caddyfile), so
// this line is the only record of a request's URL. No client address either: next to the request
// id, which ties a request's lines to the student id the routes log, an IP points at a student's
// device or home.
//
// requestURI is the request target as sent (path and query, not decoded).
func Request(method, requestURI, host string) slog.Attr {
	path, query, _ := strings.Cut(requestURI, "?")
	attrs := []slog.Attr{
		slog.String("method", method),
		slog.String("url", path),
		slog.String("host", host),
	}
	if query != "" {
		names := queryNames(query)
		shown := make([]string, 0, len(names))
		for _, name := range names {
			if queryKeyPattern.MatchString(name) {
				shown = append(shown, name)
			}
		}
		slices.Sort(shown)
		kept := shown[:min(len(shown), maxQueryKeys)]
		attrs = append(attrs, slog.Any("queryKeys", kept))
		if omitted := len(names) - len(kept); omitted > 0 {
			attrs = append(attrs, slog.Int("queryKeysOmitted", omitted))
		}
	}
	return slog.Attr{Key: "req", Value: slog.GroupValue(attrs...)}
}

// queryNames is the distinct parameter names of a query string in first-seen order, decoded as
// URLSearchParams decodes them ("+" is a space, a malformed escape stays as it is).
func queryNames(query string) []string {
	seen := map[string]bool{}
	var names []string
	for pair := range strings.SplitSeq(query, "&") {
		if pair == "" {
			continue
		}
		name, _, _ := strings.Cut(pair, "=")
		name = decodeComponent(name)
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	return names
}

func decodeComponent(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '+':
			b.WriteByte(' ')
		case s[i] == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]):
			b.WriteByte(unhex(s[i+1])<<4 | unhex(s[i+2]))
			i += 2
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

func unhex(c byte) byte {
	switch {
	case c <= '9':
		return c - '0'
	case c <= 'F':
		return c - 'A' + 10
	default:
		return c - 'a' + 10
	}
}
