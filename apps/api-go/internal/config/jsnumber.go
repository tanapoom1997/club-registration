package config

import (
	"errors"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// The Node api reads numbers from env with Zod's z.coerce.number(), which is JavaScript's
// Number(string). Operators may already rely on what it accepts (" 35 ", "35.0", "1e3", "0x10"),
// so the same grammar is accepted here: ECMAScript StringToNumber.
var (
	jsDecimal    = regexp.MustCompile(`^[+-]?(?:Infinity|(?:[0-9]+\.?[0-9]*|\.[0-9]+)(?:[eE][+-]?[0-9]+)?)$`)
	jsNonDecimal = regexp.MustCompile(`^0(?:[xX][0-9a-fA-F]+|[oO][0-7]+|[bB][01]+)$`)
)

// isJSWhitespace is StrWhiteSpaceChar: WhiteSpace and LineTerminator.
func isJSWhitespace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', '\u2028', '\u2029', '\uFEFF':
		return true
	}
	return unicode.Is(unicode.Zs, r)
}

// jsNumber is Number(s). It returns NaN for text Number would not read.
func jsNumber(s string) float64 {
	s = strings.TrimFunc(s, isJSWhitespace)
	switch {
	case s == "":
		return 0
	case jsNonDecimal.MatchString(s):
		n, ok := new(big.Int).SetString(s[2:], nonDecimalBase(s[1]))
		if !ok {
			return math.NaN()
		}
		// The accuracy is dropped on purpose: Number rounds a long literal to the nearest double too.
		f, _ := new(big.Float).SetInt(n).Float64()
		return f
	case !jsDecimal.MatchString(s):
		return math.NaN()
	}
	if strings.HasSuffix(s, "Infinity") {
		if s[0] == '-' {
			return math.Inf(-1)
		}
		return math.Inf(1)
	}
	f, err := strconv.ParseFloat(s, 64)
	// Out of range is ±Inf (or 0 for an underflow), as Number gives; the grammar is already checked.
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return math.NaN()
	}
	return f
}

func nonDecimalBase(prefix byte) int {
	switch prefix {
	case 'x', 'X':
		return 16
	case 'o', 'O':
		return 8
	default:
		return 2
	}
}
