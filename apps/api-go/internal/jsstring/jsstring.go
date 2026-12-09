// Package jsstring does to strings what the JavaScript the Node api ran does, where Go's own
// functions differ in ways a client could tell apart (Zod's trim and toLowerCase).
package jsstring

import "strings"

// Trim is String.prototype.trim: it removes ECMAScript WhiteSpace and LineTerminator code
// points, which include U+FEFF but not U+0085 (unicode.IsSpace has it the other way round).
func Trim(s string) string { return strings.TrimFunc(s, isJSSpace) }

func isJSSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', '\u00A0', '\u1680', '\u2028', '\u2029', '\u202F',
		'\u205F', '\u3000', '\uFEFF':
		return true
	}
	return r >= '\u2000' && r <= '\u200A'
}

// ToLower is String.prototype.toLowerCase as far as the api's patterns can tell: Go's ToLower maps
// U+0130 (İ) to a plain "i", while JavaScript gives "i" and a combining dot (U+0307), which the
// login ID pattern refuses. Without this, "ADMİN" would sign in as "admin" here and nowhere else.
func ToLower(s string) string {
	return strings.ToLower(strings.ReplaceAll(s, "\u0130", "i\u0307"))
}
