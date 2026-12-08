package storage

import (
	"testing"
	"time"
)

// Postgres keeps microseconds, so a stored time and its payload time are the
// same instant when they differ by less than one microsecond, in either
// direction. A difference of a whole microsecond or more is a different
// instant.
func TestSameEvidenceInstantMatchesWithinOneMicrosecond(t *testing.T) {
	payload := time.Date(2026, 12, 5, 10, 30, 15, 123456789, time.UTC)
	for _, test := range []struct {
		name   string
		stored time.Time
		want   bool
	}{
		{name: "identical", stored: payload, want: true},
		{name: "cut to the microsecond", stored: payload.Truncate(time.Microsecond), want: true},
		{name: "just under a microsecond earlier", stored: payload.Add(-999 * time.Nanosecond), want: true},
		{name: "just under a microsecond later", stored: payload.Add(999 * time.Nanosecond), want: true},
		{name: "exactly a microsecond earlier", stored: payload.Add(-time.Microsecond), want: false},
		{name: "exactly a microsecond later", stored: payload.Add(time.Microsecond), want: false},
		{name: "a different second", stored: payload.Add(time.Second), want: false},
		{name: "same instant in another zone", stored: payload.In(time.FixedZone("plus7", 7*3600)), want: true},
	} {
		if got := SameEvidenceInstant(test.stored, payload); got != test.want {
			t.Errorf("%s: SameEvidenceInstant = %v, want %v", test.name, got, test.want)
		}
	}
}
