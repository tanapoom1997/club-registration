package apperr

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
)

// The Node sources stay the specification until the cutover (docs/go-migration.md G9), so this
// table is checked against them rather than copied by hand: a code added on one side fails here.
// packages/shared stays after the cutover; apps/api/src/errors.ts goes with the Node api.
var (
	sharedErrorFile = filepath.Join("..", "..", "..", "..", "packages", "shared", "src", "error.ts")
	nodeErrorsFile  = filepath.Join("..", "..", "..", "api", "src", "errors.ts")

	// `  badRequest: 'bad_request',` inside ERROR_CODES.
	codeEntry = regexp.MustCompile(`(?m)^\s+(\w+): '([a-z_]+)',$`)
	// `  [ERROR_CODES.badRequest]: 400,`
	statusEntry = regexp.MustCompile(`\[ERROR_CODES\.(\w+)\]:\s*(\d{3}),`)
	// `  [ERROR_CODES.badRequest]: 'Invalid request',` with the string on the same or next line.
	messageEntry = regexp.MustCompile(`\[ERROR_CODES\.(\w+)\]:\s*('([^']*)'|"([^"]*)"),`)
)

func readSource(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // G304: the repo's own sources, named above
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

// sharedCodes maps ERROR_CODES keys (badRequest) to their values (bad_request).
func sharedCodes(t *testing.T) map[string]Code {
	t.Helper()
	codes := map[string]Code{}
	for _, m := range codeEntry.FindAllStringSubmatch(readSource(t, sharedErrorFile), -1) {
		codes[m[1]] = Code(m[2])
	}
	if len(codes) == 0 {
		t.Fatal("found no codes in ERROR_CODES; has packages/shared/src/error.ts changed shape?")
	}
	return codes
}

func TestTableCoversEveryCode(t *testing.T) {
	codes := sharedCodes(t)

	for key, code := range codes {
		if _, ok := table[code]; !ok {
			t.Errorf("ERROR_CODES.%s (%q) has no entry in the Go table", key, code)
		}
	}
	if len(table) != len(codes) {
		t.Errorf("Go table has %d codes, ERROR_CODES has %d", len(table), len(codes))
	}
}

func TestStatusAndMessageMatchNode(t *testing.T) {
	codes := sharedCodes(t)
	source := readSource(t, nodeErrorsFile)
	statuses := statusEntry.FindAllStringSubmatch(source, -1)
	messages := messageEntry.FindAllStringSubmatch(source, -1)
	if len(statuses) != len(codes) || len(messages) != len(codes) {
		t.Fatalf("errors.ts has %d statuses and %d messages for %d codes",
			len(statuses), len(messages), len(codes))
	}

	for _, m := range statuses {
		code := codes[m[1]]
		want, err := strconv.Atoi(m[2])
		if err != nil {
			t.Fatal(err)
		}
		if got := Status(code); got != want {
			t.Errorf("Status(%q) = %d, Node answers %d", code, got, want)
		}
	}
	for _, m := range messages {
		code := codes[m[1]]
		want := m[3] + m[4]
		if got := New(code).Message; got != want {
			t.Errorf("New(%q).Message = %q, Node says %q", code, got, want)
		}
	}
}

func TestError(t *testing.T) {
	tests := []struct {
		name        string
		err         *Error
		wantStatus  int
		wantMessage string
	}{
		{"default message", New(ClubFull), http.StatusConflict, "This club is full"},
		{
			"own message",
			WithMessage(ValidationError, "fictional detail"),
			http.StatusBadRequest,
			"fictional detail",
		},
		{"unknown code is a server error", New(Code("fictional_code")), 500, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.err.Status(); got != tt.wantStatus {
				t.Errorf("Status() = %d, want %d", got, tt.wantStatus)
			}
			if tt.err.Message != tt.wantMessage {
				t.Errorf("Message = %q, want %q", tt.err.Message, tt.wantMessage)
			}
			if got, want := tt.err.Error(), string(tt.err.Code)+": "+tt.wantMessage; got != want {
				t.Errorf("Error() = %q, want %q", got, want)
			}
		})
	}
}
