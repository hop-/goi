// Package fakeclock is the tests' one fake clock. It imports only the
// standard library, so the tests of every package (internal/server and
// internal/broker included) can use it without an import cycle.
package fakeclock

import (
	"slices"
	"sync"
	"testing"
	"time"
)

// WaitTimeout bounds WaitTimers: a test that waits longer for the code under
// test to arm its timers has found a hang.
const WaitTimeout = 5 * time.Second

// Clock is a manually advanced clock for tests of deadlines, retention
// and long polls: time moves only through Advance and Set, and timers fire
// when the clock passes their deadline. It is safe for concurrent use. Its
// methods match the shape of a Now/After/AfterFunc clock interface, which
// the broker defines where it consumes it.
type Clock struct {
	mu      sync.Mutex
	cond    *sync.Cond // signalled when waiters change
	now     time.Time
	waiters []*fakeTimer
}

type fakeTimer struct {
	at time.Time
	ch chan time.Time // After; nil for AfterFunc
	fn func()         // AfterFunc; nil for After
}

// New returns a clock set to start.
func New(start time.Time) *Clock {
	c := &Clock{now: start}
	c.cond = sync.NewCond(&c.mu)
	return c
}

// Now returns the clock's current time.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// After returns a channel that receives the clock's time once it has
// advanced by d. d <= 0 fires immediately.
func (c *Clock) After(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	c.mu.Lock()
	defer c.mu.Unlock()
	if d <= 0 {
		ch <- c.now
		return ch
	}
	c.addLocked(&fakeTimer{at: c.now.Add(d), ch: ch})
	return ch
}

// Stopper cancels an AfterFunc.
type Stopper struct {
	c *Clock
	t *fakeTimer
}

// Stop prevents the function from running and reports whether it did so
// (false when it already ran or was stopped).
func (s Stopper) Stop() bool {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	i := slices.Index(s.c.waiters, s.t)
	if i < 0 {
		return false
	}
	s.c.waiters = slices.Delete(s.c.waiters, i, i+1)
	s.c.cond.Broadcast()
	return true
}

// AfterFunc runs f in its own goroutine once the clock has advanced by d.
// With d <= 0 it starts f at once, like time.AfterFunc (and like After);
// Stop on the returned stopper then reports false.
func (c *Clock) AfterFunc(d time.Duration, f func()) Stopper {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{at: c.now.Add(d), fn: f}
	if d <= 0 {
		go f()
		return Stopper{c: c, t: t}
	}
	c.addLocked(t)
	return Stopper{c: c, t: t}
}

func (c *Clock) addLocked(t *fakeTimer) {
	c.waiters = append(c.waiters, t)
	c.cond.Broadcast()
}

// Advance moves the clock forward by d and fires every timer that is due,
// in deadline order.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	t := c.now.Add(d)
	c.mu.Unlock()
	c.Set(t)
}

// Set moves the clock to t (never backwards: an earlier t is ignored) and
// fires every timer that is due, in deadline order.
func (c *Clock) Set(t time.Time) {
	c.mu.Lock()
	if t.After(c.now) {
		c.now = t
	}
	now := c.now
	var due, rest []*fakeTimer
	for _, w := range c.waiters {
		if !w.at.After(now) {
			due = append(due, w)
		} else {
			rest = append(rest, w)
		}
	}
	c.waiters = rest
	c.cond.Broadcast()
	c.mu.Unlock()

	slices.SortStableFunc(due, func(a, b *fakeTimer) int { return a.at.Compare(b.at) })
	for _, w := range due {
		if w.ch != nil {
			w.ch <- now // buffered, never blocks
		} else {
			go w.fn()
		}
	}
}

// Waiters returns the number of pending After and AfterFunc timers.
func (c *Clock) Waiters() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.waiters)
}

// BlockUntil waits until at least n timers are pending, so a test can
// advance the clock only after the code under test started waiting.
func (c *Clock) BlockUntil(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(c.waiters) < n {
		c.cond.Wait()
	}
}

// WaitTimers waits until at least n timers are pending, like BlockUntil, and
// fails the test after WaitTimeout instead of hanging. A long poll arms its
// wait timeout before it parks, so one timer per parked poll tells the test
// it may act. Call it from the test's goroutine.
func (c *Clock) WaitTimers(t testing.TB, n int) {
	t.Helper()
	deadline := time.Now().Add(WaitTimeout)
	wake := time.AfterFunc(WaitTimeout, func() {
		c.mu.Lock()
		c.cond.Broadcast()
		c.mu.Unlock()
	})
	defer wake.Stop()
	c.mu.Lock()
	for len(c.waiters) < n && time.Now().Before(deadline) {
		c.cond.Wait()
	}
	have := len(c.waiters)
	c.mu.Unlock()
	if have < n {
		t.Fatalf("timed out waiting for %d clock timers (have %d)", n, have)
	}
}
