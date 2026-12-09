package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
)

// Ported from apps/api/test/same-origin.test.ts. No database: a request is enough to see what
// the check decides per header set.

const appHost = "club-registration.example.test"

func probe(headers map[string]string, trustProxy bool) bool {
	r := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/probe", nil)
	r.Host = appHost
	for name, value := range headers {
		if strings.EqualFold(name, "host") {
			r.Host = value
			continue
		}
		r.Header.Set(name, value)
	}
	return isSameOriginRequest(r, trustProxy)
}

func TestSameOriginDecidesSecFetchSite(t *testing.T) {
	tests := map[string]bool{
		"same-origin": true, "none": true, "SAME-ORIGIN": true, "same-site": false, "cross-site": false,
	}
	for value, allowed := range tests {
		if got := probe(map[string]string{"Sec-Fetch-Site": value}, false); got != allowed {
			t.Errorf("Sec-Fetch-Site: %s → %v, want %v", value, got, allowed)
		}
	}
}

func TestSameOriginTrustsSecFetchSiteOverOrigin(t *testing.T) {
	headers := map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://" + appHost}

	if probe(headers, false) {
		t.Error("allowed")
	}
}

func TestSameOriginDecidesOriginWithoutSecFetchSite(t *testing.T) {
	tests := []struct {
		label, origin string
		allowed       bool
	}{
		{"the same host", "https://" + appHost, true},
		{"the same host in other case", "https://" + strings.ToUpper(appHost), true},
		{"another host", "https://attacker.example.test", false},
		{"the same host on another port", "https://" + appHost + ":8443", false},
		{"a subdomain", "https://evil." + appHost, false},
		{`"null"`, "null", false},
		{"garbage", "not a url", false},
	}
	for _, tt := range tests {
		if got := probe(map[string]string{"Origin": tt.origin}, false); got != tt.allowed {
			t.Errorf("Origin of %s → %v, want %v", tt.label, got, tt.allowed)
		}
	}
}

func TestSameOriginAllowsARequestWithNeitherHeader(t *testing.T) {
	if !probe(nil, false) {
		t.Error("refused")
	}
}

func TestSameOriginComparesWithXForwardedHostOnlyWhenTheProxyIsTrusted(t *testing.T) {
	headers := map[string]string{
		"Host": "api:3000", "X-Forwarded-Host": appHost, "Origin": "https://" + appHost,
	}

	if !probe(headers, true) {
		t.Error("refused behind a trusted proxy")
	}
	if probe(headers, false) {
		t.Error("allowed without a trusted proxy")
	}
}

func TestAssertSameOriginIsForbiddenForACrossSiteRequest(t *testing.T) {
	r := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/guarded", nil)
	r.Header.Set("Sec-Fetch-Site", "cross-site")

	err := assertSameOrigin(r, false)

	var appErr *apperr.Error
	if !errors.As(err, &appErr) || appErr.Code != apperr.Forbidden || appErr.Status() != http.StatusForbidden {
		t.Errorf("assertSameOrigin = %v", err)
	}
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	if err := assertSameOrigin(r, false); err != nil {
		t.Errorf("same-origin: %v", err)
	}
}

func TestSameOriginRefusesARepeatedHeader(t *testing.T) {
	r := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/probe", nil)
	r.Header.Add("Sec-Fetch-Site", "same-origin")
	r.Header.Add("Sec-Fetch-Site", "same-origin")

	if isSameOriginRequest(r, false) {
		t.Error("allowed")
	}
}

type requestVectors struct {
	ClientIP []struct {
		Remote string
		XFF    *string
		IP     string
	}
	OriginHost []struct {
		Origin string
		Host   *string
	}
}

func loadRequestVectors(t *testing.T) requestVectors {
	t.Helper()
	raw, err := os.ReadFile("testdata/node-request-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v requestVectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.ClientIP) == 0 || len(v.OriginHost) == 0 {
		t.Fatal("no vectors")
	}
	return v
}

// The one origin whose host Node turns into punycode (WHATWG URL's domain to ASCII); Go has no
// IDNA without golang.org/x/net. A browser's Origin header is ASCII already.
const idnOrigin = "https://bücher.example"

func TestHostOfOriginAsNodesURL(t *testing.T) {
	for _, v := range loadRequestVectors(t).OriginHost {
		if v.Origin == idnOrigin {
			continue
		}
		host, ok := hostOfOrigin(v.Origin)

		switch {
		case v.Host == nil && ok:
			t.Errorf("hostOfOrigin(%q) = %q, Node threw", v.Origin, host)
		case v.Host != nil && (!ok || host != *v.Host):
			t.Errorf("hostOfOrigin(%q) = %q, %v; Node %q", v.Origin, host, ok, *v.Host)
		}
	}
}

func TestClientIPAsFastifysRequestIP(t *testing.T) {
	for _, v := range loadRequestVectors(t).ClientIP {
		r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
		r.RemoteAddr = v.Remote + ":51234"
		if v.XFF != nil {
			r.Header.Set("X-Forwarded-For", *v.XFF)
		}

		if got := clientIP(r, true); got != v.IP {
			t.Errorf("clientIP(XFF %q) = %q, Node %q", deref(v.XFF), got, v.IP)
		}
		if got := clientIP(r, false); got != v.Remote {
			t.Errorf("without TRUST_PROXY: %q", got)
		}
	}
}

func deref(s *string) string {
	if s == nil {
		return "<none>"
	}
	return *s
}

func TestClientIPJoinsRepeatedHeadersAsNode(t *testing.T) {
	r := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/", nil)
	r.RemoteAddr = "[2001:db8::7]:443"
	r.Header.Add("X-Forwarded-For", "")
	r.Header.Add("X-Forwarded-For", "203.0.113.9")

	if got := clientIP(r, true); got != "203.0.113.9" {
		t.Errorf("clientIP = %q", got)
	}
	if got := clientIP(r, false); got != "2001:db8::7" {
		t.Errorf("socket address = %q", got)
	}
	r.RemoteAddr = "no-port"
	if got := clientIP(r, false); got != "no-port" {
		t.Errorf("an address without a port = %q", got)
	}
}
