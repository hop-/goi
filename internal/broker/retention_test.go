package broker_test

import (
	"context"
	"log/slog"
	"runtime"
	"testing"
	"time"

	"github.com/hop-/goi/internal/broker"
)

// R-10: retention deletes by max_age.
func TestR10RetentionMaxAge(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.createTopic(t, "t", broker.SettingsUpdate{MaxAge: ptr(3 * time.Hour)})
	e.publish(t, "t", "old")
	e.clk.Advance(2 * time.Hour)
	e.publish(t, "t", "new")
	e.clk.Advance(time.Hour) // "old" is exactly 3h old: kept

	broker.RetainOnce(ctx, e.b)
	if got := payloads(e.peekAll(t, "t")); len(got) != 2 {
		t.Fatalf("at max_age: %v, want both kept", got)
	}
	e.clk.Advance(time.Millisecond)
	broker.RetainOnce(ctx, e.b)
	if got := payloads(e.peekAll(t, "t")); len(got) != 1 || got[0] != "new" {
		t.Errorf("after max_age: %v, want [new]", got)
	}
}

// R-10: retention deletes the oldest beyond max_messages; it ignores group
// state, drops pending entries for deleted offsets with a WARN count, and
// moves next_offset forward to the earliest available offset.
func TestR10RetentionMaxMessages(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.createTopic(t, "t", broker.SettingsUpdate{MaxMessages: ptr(int64(2))})
	e.publish(t, "t", "1", "2", "3", "4", "5")
	e.fetch(t, "t", "inflight", 2)                                                                                // pending 1, 2
	if _, err := e.b.ResetGroup(ctx, "t", "behind", broker.ResetTarget{Kind: broker.ResetEarliest}); err != nil { // cursor 1
		t.Fatal(err)
	}

	broker.RetainOnce(ctx, e.b)
	eqOffsets(t, "kept", msgOffsets(e.peekAll(t, "t")), []int64{4, 5})

	in := e.groupStats(t, "t", "inflight")
	if in.Pending != 0 || in.NextOffset != 4 {
		t.Errorf("inflight group: pending %d next_offset %d, want 0 and 4", in.Pending, in.NextOffset)
	}
	if st := e.groupStats(t, "t", "behind"); st.NextOffset != 4 || st.Lag != 2 {
		t.Errorf("behind group: next_offset %d lag %d, want 4 and 2", st.NextOffset, st.Lag)
	}
	warns := e.logs.at(slog.LevelWarn)
	if len(warns) != 1 {
		t.Fatalf("%d WARN records, want 1: %+v", len(warns), warns)
	}
	if got := warns[0].attrs["pending_dropped"]; got.Int64() != 2 {
		t.Errorf("WARN pending_dropped = %v, want 2", got)
	}
	if got := warns[0].attrs["topic"]; got.String() != "t" {
		t.Errorf("WARN topic = %v", got)
	}
	eqOffsets(t, "after retention", offsets(e.fetch(t, "t", "inflight", 10)), []int64{4, 5})

	// Nothing dropped from pending: no WARN.
	e.publish(t, "t", "6")
	broker.RetainOnce(ctx, e.b)
	if n := len(e.logs.at(slog.LevelWarn)); n != 2 {
		// 4 and 5 are pending in "inflight"; publishing 6 pushes 4 out.
		t.Errorf("%d WARN records after the second pass, want 2", n)
	}
	e.ack(t, "t", "inflight", 5)
	e.fetch(t, "t", "inflight", 10)
	e.ack(t, "t", "inflight", 6)
	e.publish(t, "t", "7")
	broker.RetainOnce(ctx, e.b) // deletes 5: not pending anywhere
	if n := len(e.logs.at(slog.LevelWarn)); n != 2 {
		t.Errorf("%d WARN records, want no new one when nothing pending was dropped", n)
	}
	if n := len(e.logs.at(slog.LevelDebug)); n == 0 {
		t.Error("no DEBUG record for a deletion without dropped pending entries")
	}
}

// R-10: topics without limits are left alone; errors are logged and don't
// stop the pass.
func TestR10RetentionSkipsAndErrors(t *testing.T) {
	ctx := context.Background()
	t.Run("no limits", func(t *testing.T) {
		e := newEnv(t) // default max_age 0, max_messages 0
		e.publish(t, "t", "1")
		e.clk.Advance(10000 * time.Hour)
		broker.RetainOnce(ctx, e.b)
		if len(e.peekAll(t, "t")) != 1 {
			t.Error("message deleted from a topic with no limits")
		}
	})
	t.Run("list fails", func(t *testing.T) {
		e := newEnv(t)
		e.store.failOn("ListTopics", broker.ErrUnavailable)
		broker.RetainOnce(ctx, e.b)
		if len(e.logs.at(slog.LevelWarn)) != 1 {
			t.Errorf("WARN records = %+v", e.logs.at(slog.LevelWarn))
		}
	})
	t.Run("apply fails", func(t *testing.T) {
		e := newEnv(t)
		e.createTopic(t, "a", broker.SettingsUpdate{MaxMessages: ptr(int64(1))})
		e.createTopic(t, "b", broker.SettingsUpdate{MaxMessages: ptr(int64(1))})
		e.store.failOn("ApplyRetention", broker.ErrUnavailable)
		broker.RetainOnce(ctx, e.b)
		if n := len(e.logs.at(slog.LevelWarn)); n != 2 {
			t.Errorf("%d WARN records, want one per failing topic", n)
		}
	})
	t.Run("topic deleted since the listing", func(t *testing.T) {
		e := newEnv(t)
		e.createTopic(t, "a", broker.SettingsUpdate{MaxMessages: ptr(int64(1))})
		e.store.failOn("ApplyRetention", broker.ErrNotFound)
		broker.RetainOnce(ctx, e.b)
		if n := len(e.logs.at(slog.LevelWarn)); n != 0 {
			t.Errorf("%d WARN records for a vanished topic", n)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		e := newEnv(t)
		e.createTopic(t, "a", broker.SettingsUpdate{MaxMessages: ptr(int64(1))})
		e.publish(t, "a", "1", "2")
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		broker.RetainOnce(cctx, e.b)
		if n := len(e.logs.at(slog.LevelWarn)); n != 0 {
			t.Errorf("%d WARN records for a cancelled pass", n)
		}
		if len(e.peekAll(t, "a")) != 2 {
			t.Error("a cancelled pass deleted messages")
		}
	})
}

// R-10: Run applies retention every RETENTION_INTERVAL and returns nil
// when ctx ends, leaving no goroutine behind.
func TestR10RunAppliesRetentionOnInterval(t *testing.T) {
	e := newEnv(t, func(o *broker.Options) { o.RetentionInterval = time.Minute })
	e.createTopic(t, "t", broker.SettingsUpdate{MaxMessages: ptr(int64(1))})
	e.publish(t, "t", "1", "2", "3")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.b.Run(ctx) }()

	waitTimers(t, e.clk, 1)
	e.clk.Advance(time.Minute - time.Millisecond)
	if n := len(e.peekAll(t, "t")); n != 3 {
		t.Fatalf("retention ran before its interval: %d messages", n)
	}
	e.clk.Advance(time.Millisecond)
	waitTimers(t, e.clk, 1) // Run applied retention and waits for the next interval
	eqOffsets(t, "after one interval", msgOffsets(e.peekAll(t, "t")), []int64{3})

	e.publish(t, "t", "4")
	e.clk.Advance(time.Minute)
	waitTimers(t, e.clk, 1)
	eqOffsets(t, "after two intervals", msgOffsets(e.peekAll(t, "t")), []int64{4})

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

// Run runs on the caller's goroutine and starts none of its own.
// It counts the process's goroutines, so it must not run alongside other
// tests: no test in this package calls t.Parallel.
func TestRunStartsNoGoroutines(t *testing.T) {
	e := newEnv(t, func(o *broker.Options) { o.RetentionInterval = time.Millisecond })
	e.createTopic(t, "t", broker.SettingsUpdate{MaxMessages: ptr(int64(1))})

	// Already cancelled: returns at once, on this goroutine.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := e.b.Run(ctx); err != nil {
		t.Errorf("Run = %v", err)
	}

	// With the real clock, running several intervals.
	b, err := broker.New(e.store, nil, nil, func() broker.Options {
		o := testOptions()
		o.RetentionInterval = time.Millisecond
		return o
	}())
	if err != nil {
		t.Fatal(err)
	}
	before := runtime.NumGoroutine()
	ctx, cancel = context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := b.Run(ctx); err != nil {
		t.Errorf("Run = %v", err)
	}
	// time.After timers are not goroutines; allow the runtime a moment to
	// settle anything unrelated.
	deadline := time.Now().Add(time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > before {
		t.Errorf("goroutines: %d before Run, %d after", before, after)
	}
}
