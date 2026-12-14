package jstime_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/jstime"
)

// Go: the Node api writes a timestamptz as node-postgres reads it into a Date (cut to the
// millisecond) and then toISOString(): UTC, three fraction digits, Z.
func TestTimeMarshalsAsToISOString(t *testing.T) {
	bangkok := time.FixedZone("ICT", 7*3600)
	for _, tc := range []struct {
		name string
		in   time.Time
		want string
	}{
		{"whole seconds keep three zeros", time.Date(2026, 12, 4, 3, 0, 0, 0, time.UTC), `"2026-12-04T03:00:00.000Z"`},
		{"another zone is written in UTC", time.Date(2026, 12, 4, 10, 0, 0, 0, bangkok), `"2026-12-04T03:00:00.000Z"`},
		{"microseconds are cut, not rounded", time.Date(2026, 1, 2, 3, 4, 5, 999_999_000, time.UTC), `"2026-01-02T03:04:05.999Z"`},
		{"a millisecond stays", time.Date(2026, 1, 2, 3, 4, 5, 29_000_000, time.UTC), `"2026-01-02T03:04:05.029Z"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := json.Marshal(struct{ At jstime.Time }{jstime.Of(tc.in)})
			if err != nil {
				t.Fatal(err)
			}
			if want := `{"At":` + tc.want + `}`; string(got) != want {
				t.Errorf("got %s, want %s", got, want)
			}
			// A Time made without Of (the zero value's own precision) writes the same.
			if s := (jstime.Time{Time: tc.in}).String(); `"`+s+`"` != tc.want {
				t.Errorf("String %s", s)
			}
		})
	}
}
