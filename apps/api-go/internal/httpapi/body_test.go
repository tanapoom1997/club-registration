package httpapi

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
)

// patchRound stands for a PATCH body whose fields tell "not sent" from null from a value.
type patchRound struct {
	MaxActive Optional[int]    `json:"maxActive"`
	Label     Optional[string] `json:"label"`
}

func (patchRound) JSONFields() []string { return []string{"maxActive", "label"} }

func jsonBody(t *testing.T, raw string) Body {
	t.Helper()
	body, err := parseJSON([]byte(raw))
	if err != nil {
		t.Fatalf("parseJSON(%s): %v", raw, err)
	}
	return body
}

func isValidationError(err error) bool {
	var appErr *apperr.Error
	return errors.As(err, &appErr) && appErr.Code == apperr.ValidationError
}

func TestOptionalTellsTheThreeStatesApart(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want patchRound
	}{
		{"not sent", `{}`, patchRound{}},
		{"sent as null", `{"maxActive":null}`, patchRound{MaxActive: Optional[int]{Set: true, Null: true}}},
		{"sent with a value", `{"maxActive":150}`, patchRound{MaxActive: Optional[int]{Set: true, Value: 150}}},
		{"each field on its own", `{"label":"x","maxActive":null}`, patchRound{
			MaxActive: Optional[int]{Set: true, Null: true},
			Label:     Optional[string]{Set: true, Value: "x"},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got patchRound

			if err := decode(jsonBody(t, tt.raw), &got, Strict); err != nil {
				t.Fatal(err)
			}

			if got != tt.want {
				t.Errorf("decoded %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestDecodeRefusesWhatZodRefuses(t *testing.T) {
	tests := []struct {
		name       string
		body       Body
		strictness Strictness
	}{
		{"no body", Body{}, Strip},
		{"text", Body{kind: bodyText, raw: []byte("{}")}, Strip},
		{"an array", jsonBody(t, "[]"), Strip},
		{"null", jsonBody(t, "null"), Strip},
		{"a number", jsonBody(t, "1"), Strip},
		{"a value of the wrong type", jsonBody(t, `{"maxActive":"150"}`), Strip},
		{"a fraction for an integer", jsonBody(t, `{"maxActive":1.5}`), Strip},
		{"a key in the wrong case, strict", jsonBody(t, `{"MaxActive":1}`), Strict},
		{"an unknown key, strict", jsonBody(t, `{"maxActive":1,"roundId":2}`), Strict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var dst patchRound

			if err := decode(tt.body, &dst, tt.strictness); !isValidationError(err) {
				t.Errorf("error = %v, want validation_error", err)
			}
		})
	}
}

func TestDecodeDropsUnknownKeysOfAPlainSchema(t *testing.T) {
	var got patchRound

	err := decode(jsonBody(t, `{"MaxActive":1,"maxActive":2,"roundId":3}`), &got, Strip)

	if err != nil || got.MaxActive != (Optional[int]{Set: true, Value: 2}) {
		t.Fatalf("decoded %+v, %v", got, err)
	}
}

func TestDecodeTakesTheLastOfDuplicateKeys(t *testing.T) {
	var got patchRound

	err := decode(jsonBody(t, `{"maxActive":1,"maxActive":2}`), &got, Strict)

	if err != nil || got.MaxActive.Value != 2 {
		t.Fatalf("decoded %+v, %v (JSON.parse keeps the last)", got, err)
	}
}

// listsAFieldItLacks is a programming error: JSONFields names a key no struct field takes.
type listsAFieldItLacks struct {
	Name string `json:"name"`
}

func (listsAFieldItLacks) JSONFields() []string { return []string{"name", "ghost"} }

func TestDecodeReportsAJSONFieldsMismatchAsABug(t *testing.T) {
	var dst listsAFieldItLacks

	err := decode(jsonBody(t, `{"name":"x","ghost":1}`), &dst, Strict)

	if err == nil || isValidationError(err) {
		t.Fatalf("error = %v, want an internal error", err)
	}
}

func TestParseMediaType(t *testing.T) {
	tests := []struct {
		header string
		want   string
		ok     bool
	}{
		{"application/json", "application/json", true},
		{"Application/JSON; charset=utf-8", "application/json", true},
		{" text/plain ", "text/plain", true},
		{"", "", false},
		{"json", "", false},
		{"application/json x", "", false},
		{"application/jsoné", "", false},
	}
	for _, tt := range tests {
		got, ok := parseMediaType(tt.header)
		if got != tt.want || ok != tt.ok {
			t.Errorf("parseMediaType(%q) = %q, %v; want %q, %v", tt.header, got, ok, tt.want, tt.ok)
		}
	}
}

func TestParseJSONKeepsTheValue(t *testing.T) {
	body := jsonBody(t, "\xEF\xBB\xBF {\"a\":[1,{\"constructor\":{}}]} ")

	var v map[string]any
	if err := json.Unmarshal(body.raw, &v); err != nil || body.kind != bodyJSON {
		t.Fatalf("body %+v: %v", body, err)
	}
	if got := (&parseError{status: 413}).Error(); got != "request body refused with 413" {
		t.Errorf("Error() = %q", got)
	}
}
