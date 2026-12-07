package broker

import "time"

// Clock is the broker's source of time: deadlines, retention and long
// polls all use it, so tests drive them with fakeclock.Clock instead of
// sleeping.
type Clock interface {
	Now() time.Time
	// After returns a channel that receives once d has elapsed; d <= 0
	// fires at once.
	After(d time.Duration) <-chan time.Time
}

// SystemClock is the real clock.
type SystemClock struct{}

// Now returns time.Now().
func (SystemClock) Now() time.Time { return time.Now() }

// After returns time.After(d).
func (SystemClock) After(d time.Duration) <-chan time.Time { return time.After(d) }
