package mailboxes

import (
	"testing"
	"time"
)

// Spend on both sides of an hour boundary. Only the first batch can
// return when its minute ages out. A slower worker cannot free slots.
func TestRollingDeletionWindow(t *testing.T) {
	now := time.Date(2026, time.December, 29, 9, 59, 59, 0, time.UTC)
	w := newDeletionWindow(now)
	spend := func(when time.Time, n int) {
		t.Helper()
		for i := range n {
			if !w.reserve(when) {
				t.Fatalf("at %v, refused after %d of %d", when, i, n)
			}
		}
	}
	full := func(when time.Time) {
		t.Helper()
		if w.reserve(when) {
			t.Fatalf("an extra slot at %v", when)
		}
	}
	spend(now, 200)
	spend(now.Add(15*time.Minute), 100)
	full(now.Add(16 * time.Minute))
	full(now)
	full(now.Add(time.Hour + ClockSkew + IngestDeadline))
	next := now.Add(time.Hour + ClockSkew + IngestDeadline + time.Second)
	spend(next, 200)
	full(next)
	full(next.Add(-ClockSkew))
	spend(next.Add(15*time.Minute), 100)
	full(next.Add(15 * time.Minute))
	spend(now.Add(24*time.Hour), 300)
	full(now.Add(24 * time.Hour))
}
