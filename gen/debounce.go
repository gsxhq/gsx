package gen

import "time"

// debouncer is a watch loop's trailing-edge debounce: C delivers one value
// delay after the latest schedule. It is one time.Timer read through its own
// channel. The module's go directive (1.26) gives timers the Go 1.23
// semantics: once Reset or Stop returns, no value from before the call is
// received. A timer that fired while the loop was busy in a cycle therefore
// cannot start the next cycle early, which a token sent by time.AfterFunc
// into a separate buffered channel could.
type debouncer struct {
	delay time.Duration
	timer *time.Timer
}

func newDebouncer(delay time.Duration) *debouncer {
	t := time.NewTimer(delay)
	t.Stop()
	return &debouncer{delay: delay, timer: t}
}

// schedule (re)starts the quiet period.
func (d *debouncer) schedule() { d.timer.Reset(d.delay) }

// C delivers a value once a quiet period ends.
func (d *debouncer) C() <-chan time.Time { return d.timer.C }

func (d *debouncer) stop() { d.timer.Stop() }
