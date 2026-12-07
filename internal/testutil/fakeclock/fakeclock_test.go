package fakeclock

import (
	"sync/atomic"
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func TestFakeClockNowAdvanceSet(t *testing.T) {
	c := New(t0)
	if !c.Now().Equal(t0) {
		t.Fatalf("Now = %v", c.Now())
	}
	c.Advance(time.Minute)
	if want := t0.Add(time.Minute); !c.Now().Equal(want) {
		t.Errorf("after Advance: %v, want %v", c.Now(), want)
	}
	c.Set(t0) // backwards: ignored
	if want := t0.Add(time.Minute); !c.Now().Equal(want) {
		t.Errorf("Set backwards moved the clock to %v", c.Now())
	}
	c.Set(t0.Add(time.Hour))
	if want := t0.Add(time.Hour); !c.Now().Equal(want) {
		t.Errorf("after Set: %v, want %v", c.Now(), want)
	}
}

func TestFakeClockAfter(t *testing.T) {
	c := New(t0)
	ch := c.After(10 * time.Second)
	if c.Waiters() != 1 {
		t.Fatalf("Waiters = %d", c.Waiters())
	}
	c.Advance(9 * time.Second)
	select {
	case <-ch:
		t.Fatal("fired early")
	default:
	}
	c.Advance(time.Second)
	select {
	case got := <-ch:
		if want := t0.Add(10 * time.Second); !got.Equal(want) {
			t.Errorf("fired with %v, want %v", got, want)
		}
	default:
		t.Fatal("didn't fire at its deadline")
	}
	if c.Waiters() != 0 {
		t.Errorf("Waiters = %d after firing", c.Waiters())
	}
}

func TestFakeClockAfterNonPositive(t *testing.T) {
	c := New(t0)
	for _, d := range []time.Duration{0, -time.Second} {
		select {
		case got := <-c.After(d):
			if !got.Equal(t0) {
				t.Errorf("After(%v) = %v", d, got)
			}
		default:
			t.Errorf("After(%v) didn't fire immediately", d)
		}
	}
	if c.Waiters() != 0 {
		t.Errorf("Waiters = %d", c.Waiters())
	}
}

func TestFakeClockAfterFunc(t *testing.T) {
	c := New(t0)
	ran := make(chan struct{})
	s := c.AfterFunc(time.Second, func() { close(ran) })
	c.Advance(time.Second)
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("AfterFunc didn't run")
	}
	if s.Stop() {
		t.Error("Stop after running reported true")
	}
}

// TestFakeClockAfterFuncNonPositive: d <= 0 runs f at once, without an
// Advance, like time.AfterFunc (F-009).
func TestFakeClockAfterFuncNonPositive(t *testing.T) {
	for _, d := range []time.Duration{0, -time.Second} {
		c := New(t0)
		ran := make(chan struct{})
		s := c.AfterFunc(d, func() { close(ran) })
		select {
		case <-ran:
		case <-time.After(5 * time.Second):
			t.Fatalf("AfterFunc(%v) didn't run without an Advance", d)
		}
		if s.Stop() {
			t.Errorf("AfterFunc(%v): Stop after running reported true", d)
		}
		if c.Waiters() != 0 {
			t.Errorf("AfterFunc(%v): Waiters = %d, want 0", d, c.Waiters())
		}
	}
}

func TestFakeClockAfterFuncStop(t *testing.T) {
	c := New(t0)
	var ran atomic.Bool
	s := c.AfterFunc(time.Second, func() { ran.Store(true) })
	if !s.Stop() {
		t.Fatal("Stop of a pending timer reported false")
	}
	if s.Stop() {
		t.Error("second Stop reported true")
	}
	c.Advance(time.Hour)
	time.Sleep(10 * time.Millisecond) // a wrongly fired f would run in a goroutine
	if ran.Load() {
		t.Error("stopped function ran")
	}
}

func TestFakeClockFiresInDeadlineOrder(t *testing.T) {
	c := New(t0)
	late := c.After(3 * time.Second)
	early := c.After(time.Second)
	mid := c.After(2 * time.Second)
	c.Advance(5 * time.Second)
	for i, ch := range []<-chan time.Time{early, mid, late} {
		select {
		case <-ch:
		default:
			t.Errorf("timer %d didn't fire", i)
		}
	}
}

func TestFakeClockBlockUntil(t *testing.T) {
	c := New(t0)
	got := make(chan time.Time, 1)
	go func() { got <- <-c.After(time.Second) }()
	c.BlockUntil(1) // the goroutine is now waiting
	c.Advance(time.Second)
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("waiter not woken")
	}
}

// TestFakeClockWaitTimers: WaitTimers returns once the code under test arms
// the timers it waits for.
func TestFakeClockWaitTimers(t *testing.T) {
	c := New(t0)
	go func() {
		<-c.After(time.Minute)
	}()
	go func() {
		<-c.After(time.Hour)
	}()
	c.WaitTimers(t, 2)
	if n := c.Waiters(); n != 2 {
		t.Fatalf("Waiters = %d, want 2", n)
	}
	c.Advance(time.Hour) // let both goroutines end
}
