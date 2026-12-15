package jsnumber

import (
	"math"
	"testing"
)

func TestFromString(t *testing.T) {
	tests := []struct {
		in   string
		want float64
	}{
		{"", 0},
		{" \t", 0},
		{"0x1F", 31},
		{"0o17", 15},
		{"0B101", 5},
		{"0x1fffffffffffff", 1<<53 - 1},
		{"1e400", math.Inf(1)},
		{"-1e400", math.Inf(-1)},
		{"-Infinity", math.Inf(-1)},
		{"+Infinity", math.Inf(1)},
		{"1e-400", 0},
		{"\u2028 12.5e1 \uFEFF", 125},
	}
	for _, tt := range tests {
		if got := FromString(tt.in); got != tt.want {
			t.Errorf("FromString(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
	for _, in := range []string{"0x", "1_000", "infinity", "inf", "NaN", "0x1p3", "- 1"} {
		if got := FromString(in); !math.IsNaN(got) {
			t.Errorf("FromString(%q) = %v, want NaN", in, got)
		}
	}
}
