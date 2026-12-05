package gen

import (
	"testing"
	"time"
)

// TestDebouncerDropsFireFromBeforeSchedule pins the secondary defect of the
// edits-during-rebuild design: a quiet period that ended while the loop was
// busy (its value never read) must not survive a later schedule. Exactly one
// value arrives, a full delay after the latest schedule.
func TestDebouncerDropsFireFromBeforeSchedule(t *testing.T) {
	const delay = 30 * time.Millisecond
	d := newDebouncer(delay)
	defer d.stop()
	d.schedule()
	time.Sleep(3 * delay) // the timer fires; the busy loop does not read it
	rescheduled := time.Now()
	d.schedule()
	select {
	case <-d.C():
		if waited := time.Since(rescheduled); waited < delay {
			t.Fatalf("fired %v after the latest schedule, want at least %v: a value from before it leaked", waited, delay)
		}
	case <-time.After(20 * delay):
		t.Fatal("no fire after the latest schedule")
	}
	select {
	case <-d.C():
		t.Fatal("a second fire for one schedule")
	case <-time.After(3 * delay):
	}
}
