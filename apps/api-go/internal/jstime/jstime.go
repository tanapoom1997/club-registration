// Package jstime writes times the way the Node api's responses carry them: Date's toISOString(),
// always UTC with exactly three fraction digits (docs/go-migration.md "Contract ที่ต้องรักษา").
package jstime

import (
	"time"
)

// Layout is toISOString()'s format for the years the api stores.
const Layout = "2006-01-02T15:04:05.000Z"

// Time is a time that marshals to JSON as toISOString() would. node-postgres reads a timestamptz
// into a Date by cutting the microseconds off (postgres-date: Date.UTC truncates a fractional
// millisecond), so a time is cut to the millisecond here too, never rounded.
type Time struct {
	time.Time
}

// Of is t as the Node api would have it after reading it from Postgres.
func Of(t time.Time) Time {
	return Time{t.UTC().Truncate(time.Millisecond)}
}

// String is the toISOString() text.
func (t Time) String() string {
	return t.UTC().Truncate(time.Millisecond).Format(Layout)
}

// MarshalJSON writes the toISOString() text as a JSON string.
func (t Time) MarshalJSON() ([]byte, error) {
	s := t.String()
	b := make([]byte, 0, len(s)+2)
	b = append(b, '"')
	b = append(b, s...)
	return append(b, '"'), nil
}
