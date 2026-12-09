package auth

import (
	"testing"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/jsstring"
)

// The cases below were sent to the Node api's login on 2026-12-09 (see
// internal/httpapi/testdata/node-auth-parity.json): a login ID it accepted logged in, one it
// refused was a validation_error.
func TestNormalizeLoginIDAsLoginIDSchema(t *testing.T) {
	tests := []struct {
		name, in, want string
		ok             bool
	}{
		{"plain", "fictional-student", "fictional-student", true},
		{"trimmed and lower-cased", "  FICTIONAL-STUDENT  ", "fictional-student", true},
		{"64 characters", strings64("a"), strings64("a"), true},
		{"65 characters", strings64("a") + "a", "", false},
		{"empty", "", "", false},
		{"only spaces", "   ", "", false},
		{"a space inside", "bad id", "", false},
		{"dotted capital I lowers to i and a combining dot", "f\u0130ctional-student", "", false},
		{"Kelvin sign lowers to k", "fictional-\u212A", "fictional-k", true},
		{"BOM is JavaScript whitespace", "\uFEFFfictional-student", "fictional-student", true},
		{"NEL is not JavaScript whitespace", "\u0085fictional-student", "", false},
		{"NBSP and ideographic space are", "\u00A0fictional-student\u3000", "fictional-student", true},
		{"other punctuation", "fictional@student", "", false},
		{"allowed punctuation", "a.b_c-d", "a.b_c-d", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NormalizeLoginID(tt.in)

			if (err == nil) != tt.ok || got != tt.want {
				t.Errorf("NormalizeLoginID(%q) = %q, %v", tt.in, got, err)
			}
		})
	}
}

func strings64(s string) string {
	out := ""
	for range 64 {
		out += s
	}
	return out
}

// Zod 4 counts a string's length in code points (a surrogate pair once), which the Node capture
// confirmed: 65 emoji (130 UTF-16 units) passed max(128).
func TestCodePointsCountsAsZod(t *testing.T) {
	tests := map[string]int{"": 0, "abc": 3, "\U0001F600": 1, "\u0E01\u0E34": 2, "\uFFFD": 1}
	for in, want := range tests {
		if got := CodePoints(in); got != want {
			t.Errorf("CodePoints(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestJSStringTrimsAndLowersAsJavaScript(t *testing.T) {
	trims := map[string]string{
		" \t\n\v\f\r\u00A0\u1680\u2000\u200A\u2028\u2029\u202F\u205F\u3000\uFEFFx\uFEFF": "x",
		"\u0085x\u0085": "\u0085x\u0085",
		"\u200Bx":       "\u200Bx",
	}
	for in, want := range trims {
		if got := jsstring.Trim(in); got != want {
			t.Errorf("Trim(%q) = %q, want %q", in, got, want)
		}
	}
	if got := jsstring.ToLower("ADM\u0130N"); got != "admi\u0307n" {
		t.Errorf("ToLower = %q", got)
	}
}
