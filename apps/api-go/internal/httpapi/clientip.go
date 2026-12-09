package httpapi

import (
	"net"
	"net/http"
	"strings"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/jsstring"
)

// clientIP is Fastify's request.ip, which the rate limits count by. Without TRUST_PROXY it is
// the connection's address. With it, Fastify trusts every hop (trustProxy: true), so it is the
// leftmost address of X-Forwarded-For: the one the first proxy saw, which behind Caddy (it
// overwrites the header) is the student's. README open item 16 says why that is only safe while
// Caddy is the first hop; it is kept as Node has it until that is decided.
func clientIP(r *http.Request, trustProxy bool) string {
	socket := remoteAddress(r)
	if !trustProxy {
		return socket
	}
	// Node joins repeated X-Forwarded-For headers with ", ".
	header := strings.Join(r.Header.Values("X-Forwarded-For"), ", ")
	if leftmost, ok := leftmostForwarded(header); ok {
		return leftmost
	}
	return socket
}

// remoteAddress is the connection's address without its port, as Node's socket.remoteAddress.
func remoteAddress(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// leftmostForwarded is the last address @fastify/forwarded's parser yields (it walks the header
// from the right): a header without a comma is trimmed as JavaScript's trim does; a list is split
// at commas, each entry trimmed of spaces and tabs only, and empty entries are skipped.
func leftmostForwarded(header string) (string, bool) {
	if header == "" {
		return "", false
	}
	if !strings.Contains(header, ",") {
		remote := jsstring.Trim(header)
		return remote, remote != ""
	}
	for entry := range strings.SplitSeq(header, ",") {
		if trimmed := strings.Trim(entry, " \t"); trimmed != "" {
			return trimmed, true
		}
	}
	return "", false
}
