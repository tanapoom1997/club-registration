package httpapi

import (
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
)

// isSameOriginRequest is the CSRF check of routes a cross-site HTML form can reach
// (apps/api/src/http/same-origin.ts). A form may POST multipart/form-data with no CORS
// preflight, so the JSON-only defence does not cover uploads and SameSite=Strict would be the
// only barrier. Browsers send Sec-Fetch-Site (modern) or Origin (older ones) on such a POST; a
// request with neither is not from a browser form and carries no ambient cookie risk. The host
// follows TRUST_PROXY, so behind Caddy it is the host the browser used.
func isSameOriginRequest(r *http.Request, trustProxy bool) bool {
	// Node joins a repeated header with ", ", which then matches neither value.
	if values := r.Header.Values("Sec-Fetch-Site"); len(values) > 0 {
		switch strings.ToLower(strings.Join(values, ", ")) {
		case "same-origin", "none":
			return true
		}
		return false
	}
	values := r.Header.Values("Origin")
	if len(values) == 0 {
		return true
	}
	originHost, ok := hostOfOrigin(strings.Join(values, ", "))
	return ok && originHost == strings.ToLower(requestHost(r, trustProxy))
}

// assertSameOrigin is called first by every route that accepts writes a cross-site form could
// send.
func assertSameOrigin(r *http.Request, trustProxy bool) error {
	if !isSameOriginRequest(r, trustProxy) {
		return apperr.New(apperr.Forbidden)
	}
	return nil
}

// defaultPorts are the WHATWG URL standard's special schemes and their default ports; a URL's
// host leaves its default port out.
var defaultPorts = map[string]string{"http": "80", "https": "443", "ws": "80", "wss": "443", "ftp": "21"}

// hostOfOrigin is new URL(origin).host.toLowerCase() in Node, false where that throws: "null"
// (sandboxed or file pages) and anything else unparsable. It follows the WHATWG URL standard as
// far as an Origin header can carry: a scheme, an authority, an IPv6 literal, a port that is left
// out when it is the scheme's default. A host that is not ASCII would be turned into punycode by
// Node; here it is left as it is (an Origin header from a browser is ASCII already).
func hostOfOrigin(origin string) (string, bool) {
	// The URL parser drops leading and trailing C0 controls and spaces, and every tab and newline.
	s := strings.TrimFunc(origin, func(r rune) bool { return r <= ' ' })
	s = strings.NewReplacer("\t", "", "\n", "", "\r", "").Replace(s)

	colon := strings.IndexByte(s, ':')
	if colon < 1 || !validScheme(s[:colon]) {
		return "", false
	}
	scheme, rest := strings.ToLower(s[:colon]), s[colon+1:]
	defaultPort, special := defaultPorts[scheme]

	switch {
	case scheme == "file":
		return "", true // what file: URLs from browsers carry: no host
	case special:
		// Any number of slashes or backslashes, even none, start the authority.
		rest = strings.TrimLeft(rest, `/\`)
	case strings.HasPrefix(rest, "//"):
		rest = rest[2:]
	default:
		return "", true // an opaque URL (javascript:, data:) has an empty host
	}

	terminators := "/?#"
	if special {
		terminators += `\`
	}
	authority := rest
	if end := strings.IndexAny(rest, terminators); end >= 0 {
		authority = rest[:end]
	}
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		authority = authority[at+1:]
	}
	host, port, ok := splitHostPort(authority)
	if !ok {
		return "", false
	}
	host, ok = parseHost(host, special)
	if !ok {
		return "", false
	}
	if port == "" || port == defaultPort {
		return host, true
	}
	return host + ":" + port, true
}

func validScheme(s string) bool {
	for i, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.'):
		default:
			return false
		}
	}
	return true
}

// splitHostPort splits an authority's host and port, the port normalised to its number (":0443"
// is 443) and empty when there is none.
func splitHostPort(authority string) (string, string, bool) {
	host, port := authority, ""
	if strings.HasPrefix(authority, "[") {
		end := strings.IndexByte(authority, ']')
		if end < 0 {
			return "", "", false
		}
		host = authority[:end+1]
		after := authority[end+1:]
		if after != "" {
			if after[0] != ':' {
				return "", "", false
			}
			port = after[1:]
		}
	} else if i := strings.LastIndexByte(authority, ':'); i >= 0 {
		host, port = authority[:i], authority[i+1:]
	}
	if port == "" {
		return host, "", true
	}
	n, err := strconv.ParseUint(port, 10, 32)
	if err != nil || n > 65535 {
		return "", "", false
	}
	return host, strconv.FormatUint(n, 10), true
}

// forbiddenHostChars are the URL standard's forbidden host code points (with "%", which a
// percent-decoded host of a special URL may not keep either).
const forbiddenHostChars = "\x00\t\n\r #/:<>?@[\\]^|%"

func parseHost(host string, special bool) (string, bool) {
	if strings.HasPrefix(host, "[") {
		addr, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"))
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			return "", false
		}
		return "[" + addr.String() + "]", true
	}
	if special {
		decoded, err := url.PathUnescape(host)
		if err != nil || decoded == "" || strings.ContainsAny(decoded, forbiddenHostChars) {
			return "", false
		}
		host = decoded
	} else if strings.ContainsAny(host, strings.ReplaceAll(forbiddenHostChars, "%", "")) {
		return "", false
	}
	return strings.ToLower(host), true
}
