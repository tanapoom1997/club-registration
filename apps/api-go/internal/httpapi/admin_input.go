package httpapi

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/jsnumber"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/jsstring"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/jstime"
)

// The admin routes' input read as their Zod schemas in packages/shared read it (rounds.ts,
// clubs.ts, import.ts). Only whether a value passes matters to a client: every refusal is the
// same 400 validation_error. Lengths are counted in code points, as Zod 4.6 counts them.

// Bounds of the shared schemas.
const (
	termMaxLength        = 32     // TERM_MAX_LENGTH
	maxActiveLimit       = 10_000 // MAX_ACTIVE_LIMIT
	capacityMax          = 10_000 // CAPACITY_MAX
	clubNameMaxLength    = 200    // NAME_MAX_LENGTH
	descriptionMaxLength = 2_000  // DESCRIPTION_MAX_LENGTH
	minGrade, maxGrade   = 1, 6
)

// jsonNumber is a JSON number as JSON.parse reads it: a double. A number past the double range
// is ±Infinity, and one too small for it is 0, as in JavaScript; anything that is not a number
// token (a string, null, true, an array) is no number.
func jsonNumber(raw json.RawMessage) (float64, bool) {
	if len(raw) == 0 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
		return 0, false
	}
	f, err := strconv.ParseFloat(string(raw), 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return 0, false
	}
	return f, true
}

// jsonInt is z.number().int().min(lo).max(hi) on a JSON value: 1.0 and 1e0 are the integer 1, -0
// is 0, and Infinity is no integer.
func jsonInt(raw json.RawMessage, lo, hi int) (int, bool) {
	f, ok := jsonNumber(raw)
	if !ok || f != math.Trunc(f) || f < float64(lo) || f > float64(hi) {
		return 0, false
	}
	return int(f), true
}

// jsonString is a JSON string's value; anything else (null included) is no string.
func jsonString(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// controlChar is \p{Cc}; allowed are the ones a club description may hold (\t, \n, \r).
func controlChar(s string, allowed ...rune) bool {
	return strings.ContainsFunc(s, func(r rune) bool {
		return unicode.Is(unicode.Cc, r) && !slices.Contains(allowed, r)
	})
}

// trimmedText is z.string().trim() then min(lo).max(hi) in code points and no control
// character but allowed: the trimmed value, which is what Zod hands on.
func trimmedText(s string, lo, hi int, allowed ...rune) (string, bool) {
	s = jsstring.Trim(s)
	n := utf8.RuneCountInString(s)
	if n < lo || n > hi || controlChar(s, allowed...) {
		return "", false
	}
	return s, true
}

// termText is termSchema (trimmed, 1–32, no control character).
func termText(s string) (string, bool) { return trimmedText(s, 1, termMaxLength) }

// instantPattern is z.iso.datetime({ offset: true }) of Zod 4.6.7 (regexes.ts datetime): a real
// date (leap years included), seconds required, any number of fraction digits, and Z or an
// offset of hours and minutes. Upper-case T and Z only.
var instantPattern = regexp.MustCompile(`^(?:(?:\d\d[2468][048]|\d\d[13579][26]|\d\d0[48]|[02468][048]00|[13579][26]00)-02-29|\d{4}-(?:(?:0[13578]|1[02])-(?:0[1-9]|[12]\d|3[01])|(?:0[469]|11)-(?:0[1-9]|[12]\d|30)|(?:02)-(?:0[1-9]|1\d|2[0-8])))T(?:(?:[01]\d|2[0-3]):[0-5]\d:[0-5]\d(?:\.\d+)?(?:Z|([+-](?:[01]\d|2[0-3]):[0-5]\d)))$`)

// The years a round may open or close in, by Thai time (ROUND_YEAR_MIN, ROUND_YEAR_MAX): an
// admin who types the Buddhist year 2569 out of habit means 2026.
var (
	roundTimeMin = time.Date(2000, 1, 1, 0, 0, 0, 0, time.FixedZone("ICT", 7*3600)).UnixMilli()
	roundTimeEnd = time.Date(2100, 1, 1, 0, 0, 0, 0, time.FixedZone("ICT", 7*3600)).UnixMilli()
)

// instant is a validated time of a round's window: the request's own text, which Postgres reads
// to the microsecond, and Date.parse's milliseconds of it, which the schema compares.
type instant struct {
	text string
	ms   int64
}

// iso is toISOString() of the instant, as new Date(text).toISOString() would write it.
func (i instant) iso() string { return jstime.Of(time.UnixMilli(i.ms)).String() }

// isoMillis is Date.parse of a string instantPattern matched. V8 keeps the first three fraction
// digits and drops the rest (it truncates, never rounds).
func isoMillis(s string) int64 {
	num := func(from, to int) int {
		n, _ := strconv.Atoi(s[from:to]) // digits only: the pattern matched
		return n
	}
	rest := s[19:]
	ms := 0
	if strings.HasPrefix(rest, ".") {
		end := 1 + strings.IndexFunc(rest[1:], func(r rune) bool { return r < '0' || r > '9' })
		fraction := (rest[1:end] + "00")[:3]
		ms, _ = strconv.Atoi(fraction) // three digits
		rest = rest[end:]
	}
	offsetMinutes := 0
	if rest != "Z" {
		offsetMinutes = 60*atoi2(rest[1:3]) + atoi2(rest[4:6])
		if rest[0] == '-' {
			offsetMinutes = -offsetMinutes
		}
	}
	t := time.Date(num(0, 4), time.Month(num(5, 7)), num(8, 10), num(11, 13), num(14, 16),
		num(17, 19), ms*int(time.Millisecond), time.UTC)
	return t.UnixMilli() - int64(offsetMinutes)*60_000
}

func atoi2(s string) int {
	n, _ := strconv.Atoi(s) // two digits: the pattern matched
	return n
}

// instantOf is the schema's instant: a datetime with a timezone (a time typed in Thailand can
// never be read as UTC or the other way round), in the years a round may use.
func instantOf(raw json.RawMessage) (instant, bool) {
	s, ok := jsonString(raw)
	if !ok || !instantPattern.MatchString(s) {
		return instant{}, false
	}
	ms := isoMillis(s)
	if ms < roundTimeMin || ms >= roundTimeEnd {
		return instant{}, false
	}
	return instant{text: s, ms: ms}, true
}

// maxActiveOf is roundMaxActiveSchema: null (no queue) or a whole number 1–10000.
func maxActiveOf(raw json.RawMessage) (*int, bool) {
	if string(raw) == "null" {
		return nil, true
	}
	n, ok := jsonInt(raw, 1, maxActiveLimit)
	if !ok {
		return nil, false
	}
	return &n, true
}

// pathID is dbIdSchema on a path parameter: z.coerce.number() is Number(text), so "01", "1.0",
// "1e0", " 1" and "0x1" are 1, then a positive integer column value.
func pathID(r *http.Request, name string) (int, error) {
	n := jsnumber.FromString(r.PathValue(name))
	if math.IsInf(n, 0) || n != math.Trunc(n) || n < 1 || n > pgIntMax {
		return 0, errValidation
	}
	return int(n), nil
}

// queryValues are the values fast-querystring (Fastify's query parser) gives key: each piece
// between "&" with that key, its "+" read as a space and its %-escapes decoded when they decode
// to valid UTF-8 (otherwise the text stays as sent). A key without "=" has the value "".
func queryValues(rawQuery, key string) []string {
	var values []string
	for piece := range strings.SplitSeq(rawQuery, "&") {
		k, v, _ := strings.Cut(piece, "=")
		if piece == "" || queryDecode(k) != key {
			continue
		}
		values = append(values, queryDecode(v))
	}
	return values
}

func queryDecode(s string) string {
	s = strings.ReplaceAll(s, "+", " ")
	if !strings.Contains(s, "%") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '%' {
			b.WriteByte(s[i])
			continue
		}
		if i+2 >= len(s) {
			return s
		}
		n, err := strconv.ParseUint(s[i+1:i+3], 16, 8)
		if err != nil {
			return s
		}
		b.WriteByte(byte(n))
		i += 2
	}
	if !utf8.ValidString(b.String()) {
		return s
	}
	return b.String()
}

// sentFields is the "changed" entry of an edit's audit line: the fields the body sent, sorted.
func sentFields(fields map[string]bool) []string {
	var sent []string
	for name, set := range fields {
		if set {
			sent = append(sent, name)
		}
	}
	slices.Sort(sent)
	return sent
}
