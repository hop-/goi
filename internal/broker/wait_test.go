package broker_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hop-/goi/internal/broker"
)

// R-11, AC-9: a waiting fetch returns within 50 ms of a publish. The fake
// clock never moves, so only the publish can wake the fetch; the 50 ms
// latency is real time, so it is the best of a few attempts, which a
// loaded CI box under -race doesn't fail by chance.
func TestR11WakesOnPublish(t *testing.T) {
	const attempts = 3
	best := time.Duration(-1)
	for range attempts {
		e := newEnv(t)
		e.createTopic(t, "t", broker.SettingsUpdate{})
		ch := startFetch(context.Background(), e.b, broker.FetchRequest{Topic: "t", Group: "g", Max: 10, Wait: broker.MaxWait})
		waitTimers(t, e.clk, 1) // the wait timeout: the fetch is waiting
		notReturned(t, ch)

		start := time.Now()
		e.publish(t, "t", "hello")
		r := result(t, ch)
		elapsed := time.Since(start)
		if r.err != nil || len(r.ds) != 1 || string(r.ds[0].Payload) != "hello" {
			t.Fatalf("fetch = %+v, %v", r.ds, r.err)
		}
		if broker.TopicStates(e.b) != 0 {
			t.Fatalf("topic states = %d after the fetch returned", broker.TopicStates(e.b))
		}
		if best < 0 || elapsed < best {
			best = elapsed
		}
		if best <= 50*time.Millisecond {
			return
		}
	}
	t.Errorf("fetch returned %v after the publish at best (%d attempts), want within 50ms", best, attempts)
}

// R-11: a message already available returns at once, without arming any
// wait timer.
func TestR11ReturnsAtOnceWhenAvailable(t *testing.T) {
	e := newEnv(t)
	e.publish(t, "t", "x")
	ds, err := e.b.Fetch(context.Background(), broker.FetchRequest{Topic: "t", Group: "g", Wait: broker.MaxWait})
	if err != nil || len(ds) != 1 {
		t.Fatalf("fetch = %v, %v", offsets(ds), err)
	}
	if n := e.clk.Waiters(); n != 0 {
		t.Errorf("%d timers armed by a fetch that had a message", n)
	}
}

// R-11: woken by the deadline expiry of the group's pending messages.
func TestR11WakesOnDeadlineExpiry(t *testing.T) {
	e := newEnv(t) // ack_wait 10s
	e.publish(t, "t", "x")
	e.fetch(t, "t", "g", 1)
	ch := startFetch(context.Background(), e.b, broker.FetchRequest{Topic: "t", Group: "g", Wait: broker.MaxWait})
	waitTimers(t, e.clk, 2) // timeout and expiry
	e.clk.Advance(10*time.Second - time.Millisecond)
	notReturned(t, ch)
	e.clk.Advance(time.Millisecond)
	r := result(t, ch)
	if r.err != nil || len(r.ds) != 1 || r.ds[0].DeliveryCount != 2 {
		t.Errorf("fetch = %+v, %v, want the redelivery", r.ds, r.err)
	}
}

// R-11: a pending deadline of another group doesn't hand anything to this
// one, and the fetch keeps waiting.
func TestR11OtherGroupsExpiry(t *testing.T) {
	e := newEnv(t)
	e.publish(t, "t", "x")
	e.fetch(t, "t", "other", 1)
	e.fetch(t, "t", "g", 1)
	e.ack(t, "t", "g", 1)
	ch := startFetch(context.Background(), e.b, broker.FetchRequest{Topic: "t", Group: "g", Wait: 20 * time.Second})
	waitTimers(t, e.clk, 1)
	e.clk.Advance(10 * time.Second) // "other"'s deadline
	notReturned(t, ch)
	e.clk.Advance(10 * time.Second)
	if r := result(t, ch); r.err != nil || len(r.ds) != 0 {
		t.Errorf("fetch = %v, %v, want empty", offsets(r.ds), r.err)
	}
}

// R-11: woken by a nack (delay 0 at once, a delay at its new deadline).
func TestR11WakesOnNack(t *testing.T) {
	ctx := context.Background()
	t.Run("delay 0", func(t *testing.T) {
		e := newEnv(t)
		e.publish(t, "t", "x")
		e.fetch(t, "t", "g", 1)
		ch := startFetch(ctx, e.b, broker.FetchRequest{Topic: "t", Group: "g", Wait: broker.MaxWait})
		waitTimers(t, e.clk, 2)
		if _, err := e.b.Nack(ctx, broker.NackRequest{Topic: "t", Group: "g", Items: broker.AnyAttempt(1)}); err != nil {
			t.Fatal(err)
		}
		if r := result(t, ch); r.err != nil || len(r.ds) != 1 || r.ds[0].Offset != 1 {
			t.Errorf("fetch = %v, %v", offsets(r.ds), r.err)
		}
	})
	t.Run("delay re-arms the expiry", func(t *testing.T) {
		e := newEnv(t)
		e.publish(t, "t", "x")
		e.fetch(t, "t", "g", 1) // deadline t0+10s
		ch := startFetch(ctx, e.b, broker.FetchRequest{Topic: "t", Group: "g", Wait: broker.MaxWait})
		waitTimers(t, e.clk, 2)
		if _, err := e.b.Nack(ctx, broker.NackRequest{Topic: "t", Group: "g", Items: broker.AnyAttempt(1), Delay: 2 * time.Second}); err != nil {
			t.Fatal(err)
		}
		waitTimers(t, e.clk, 3) // woken, nothing yet, a new expiry timer at t0+2s
		notReturned(t, ch)
		e.clk.Advance(2 * time.Second)
		if r := result(t, ch); r.err != nil || len(r.ds) != 1 {
			t.Errorf("fetch = %v, %v", offsets(r.ds), r.err)
		}
	})
}

// R-7/R-11: an extend that moves a deadline earlier (ack_wait lowered since
// the delivery) wakes waiting fetches so they re-arm their expiry timers.
func TestR7ExtendEarlierDeadlineWakesWaiters(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.createTopic(t, "t", broker.SettingsUpdate{AckWait: ptr(20 * time.Second)})
	e.publish(t, "t", "x")
	e.fetch(t, "t", "g", 1) // deadline t0+20s
	ch := startFetch(ctx, e.b, broker.FetchRequest{Topic: "t", Group: "g", Wait: broker.MaxWait})
	waitTimers(t, e.clk, 2) // timeout t0+30s, expiry t0+20s
	if _, err := e.b.UpdateTopic(ctx, "t", broker.SettingsUpdate{AckWait: ptr(5 * time.Second)}); err != nil {
		t.Fatal(err)
	}
	res, err := e.b.Extend(ctx, "t", "g", broker.AnyAttempt(1)) // deadline t0+5s
	if err != nil || len(res.Extended) != 1 {
		t.Fatalf("Extend = %+v, %v", res, err)
	}
	waitTimers(t, e.clk, 3) // re-armed at t0+5s
	e.clk.Advance(5 * time.Second)
	r := result(t, ch)
	if r.err != nil || len(r.ds) != 1 || r.ds[0].DeliveryCount != 2 {
		t.Errorf("fetch = %+v, %v, want the redelivery at the new deadline", r.ds, r.err)
	}
}

// R-11, R-8: a fetch waiting on <topic>.dlq wakes when a message is
// dead-lettered into it, by nack or by max_deliver.
func TestR11WakesOnDeadLetter(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.createTopic(t, "t", broker.SettingsUpdate{MaxDeliver: ptr(1), AckWait: ptr(time.Second)})
	e.publish(t, "t", "1", "2", "3")
	e.fetch(t, "t", "g", 2)
	// Create t.dlq with a first dead letter and drain it.
	if _, err := e.b.Nack(ctx, broker.NackRequest{Topic: "t", Group: "g", Items: broker.AnyAttempt(1), DeadLetter: true}); err != nil {
		t.Fatal(err)
	}
	d := e.fetch(t, "t.dlq", "d", 10)
	e.ack(t, "t.dlq", "d", offsets(d)...)

	// The fake clock keeps the After timers of earlier fetches that
	// returned, so wait for one timer more than are armed right before the
	// fetch starts: a fetch on a group with nothing pending parks with one
	// timer, its wait timeout.
	var armed int
	parked := func(t *testing.T) {
		t.Helper()
		waitTimers(t, e.clk, armed+1)
	}

	t.Run("nack dead_letter", func(t *testing.T) {
		armed = e.clk.Waiters()
		ch := startFetch(ctx, e.b, broker.FetchRequest{Topic: "t.dlq", Group: "d", Wait: broker.MaxWait})
		parked(t)
		if _, err := e.b.Nack(ctx, broker.NackRequest{Topic: "t", Group: "g", Items: broker.AnyAttempt(2), DeadLetter: true}); err != nil {
			t.Fatal(err)
		}
		r := result(t, ch)
		if r.err != nil || len(r.ds) != 1 || string(r.ds[0].Payload) != "2" {
			t.Fatalf("dlq fetch = %+v, %v", r.ds, r.err)
		}
		e.ack(t, "t.dlq", "d", r.ds[0].Offset)
	})
	t.Run("max_deliver", func(t *testing.T) {
		e.fetch(t, "t", "g", 1) // offset 3, deadline now+1s
		armed = e.clk.Waiters()
		ch := startFetch(ctx, e.b, broker.FetchRequest{Topic: "t.dlq", Group: "d", Wait: broker.MaxWait})
		parked(t)
		e.clk.Advance(time.Second)
		if ds := e.fetch(t, "t", "g", 1); len(ds) != 0 { // dead-letters offset 3
			t.Fatalf("delivered past max_deliver: %v", offsets(ds))
		}
		r := result(t, ch)
		if r.err != nil || len(r.ds) != 1 || string(r.ds[0].Payload) != "3" {
			t.Fatalf("dlq fetch = %+v, %v", r.ds, r.err)
		}
	})
}

// R-11, R-15: a reset that makes messages available wakes waiting fetches.
func TestR11WakesOnReset(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.publish(t, "t", "1")
	e.fetch(t, "t", "g", 1)
	e.ack(t, "t", "g", 1)
	ch := startFetch(ctx, e.b, broker.FetchRequest{Topic: "t", Group: "g", Wait: broker.MaxWait})
	waitTimers(t, e.clk, 1)
	if _, err := e.b.ResetGroup(ctx, "t", "g", broker.ResetTarget{Kind: broker.ResetEarliest}); err != nil {
		t.Fatal(err)
	}
	if r := result(t, ch); r.err != nil || len(r.ds) != 1 || r.ds[0].Offset != 1 {
		t.Errorf("fetch = %v, %v", offsets(r.ds), r.err)
	}
}

// R-11, R-16: a replay into the topic wakes waiting fetches.
func TestR11WakesOnReplay(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.publish(t, "t", "1")
	e.fetch(t, "t", "g", 1)
	if _, err := e.b.Nack(ctx, broker.NackRequest{Topic: "t", Group: "g", Items: broker.AnyAttempt(1), DeadLetter: true}); err != nil {
		t.Fatal(err)
	}
	ch := startFetch(ctx, e.b, broker.FetchRequest{Topic: "t", Group: "g", Wait: broker.MaxWait})
	waitTimers(t, e.clk, 1)
	if n, err := e.b.ReplayDLQ(ctx, "t", 0); err != nil || n != 1 {
		t.Fatalf("ReplayDLQ = %d, %v", n, err)
	}
	if r := result(t, ch); r.err != nil || len(r.ds) != 1 || r.ds[0].Offset != 2 {
		t.Errorf("fetch = %v, %v", offsets(r.ds), r.err)
	}
}

// R-11, R-22: deleting the topic wakes waiting fetches, which fail
// not_found; a purge wakes them and they keep waiting.
func TestR11DeleteAndPurgeWakeWaiters(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.createTopic(t, "t", broker.SettingsUpdate{})
	ch := startFetch(ctx, e.b, broker.FetchRequest{Topic: "t", Group: "g", Wait: broker.MaxWait})
	waitTimers(t, e.clk, 1)
	if err := e.b.PurgeTopic(ctx, "t"); err != nil {
		t.Fatal(err)
	}
	notReturned(t, ch)
	if err := e.b.DeleteTopic(ctx, "t"); err != nil {
		t.Fatal(err)
	}
	r := result(t, ch)
	wantCode(t, "fetch after delete", r.err, broker.ErrNotFound)
}

// R-11: an empty result after wait; wait is capped at MaxWait.
func TestR11EmptyAfterWait(t *testing.T) {
	tests := []struct {
		name  string
		wait  time.Duration
		after time.Duration
	}{
		{"wait", 5 * time.Second, 5 * time.Second},
		{"capped at 30s", time.Hour, broker.MaxWait},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.createTopic(t, "t", broker.SettingsUpdate{})
			ch := startFetch(context.Background(), e.b, broker.FetchRequest{Topic: "t", Group: "g", Wait: tc.wait})
			waitTimers(t, e.clk, 1)
			e.clk.Advance(tc.after - time.Millisecond)
			notReturned(t, ch)
			e.clk.Advance(time.Millisecond)
			r := result(t, ch)
			if r.err != nil || len(r.ds) != 0 {
				t.Errorf("fetch = %v, %v, want empty", offsets(r.ds), r.err)
			}
		})
	}
}

// R-11: wait 0 returns at once with an empty result.
func TestR11WaitZero(t *testing.T) {
	e := newEnv(t)
	e.createTopic(t, "t", broker.SettingsUpdate{})
	if ds := e.fetch(t, "t", "g", 1); len(ds) != 0 {
		t.Errorf("fetch = %v", offsets(ds))
	}
	if n := e.clk.Waiters(); n != 0 {
		t.Errorf("wait 0 armed %d timers", n)
	}
}

// R-11: cancelling ctx ends a waiting fetch promptly with a cancelled error.
func TestR11ContextCancel(t *testing.T) {
	e := newEnv(t)
	e.createTopic(t, "t", broker.SettingsUpdate{})
	ctx, cancel := context.WithCancel(context.Background())
	ch := startFetch(ctx, e.b, broker.FetchRequest{Topic: "t", Group: "g", Wait: broker.MaxWait})
	waitTimers(t, e.clk, 1)
	start := time.Now()
	cancel()
	r := result(t, ch)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("returned %v after cancel", elapsed)
	}
	if !errors.Is(r.err, context.Canceled) || broker.Code(r.err) != broker.CodeCancelled {
		t.Errorf("err = %v (code %q), want cancelled", r.err, broker.Code(r.err))
	}
	if broker.TopicStates(e.b) != 0 {
		t.Errorf("topic states = %d after the cancelled fetch", broker.TopicStates(e.b))
	}
}

// R-11: a cancel that lands together with the wait's timeout gives an empty
// result rather than an error (the wait is over anyway).
func TestR11CancelRacingTimeout(t *testing.T) {
	e := newEnv(t)
	e.createTopic(t, "t", broker.SettingsUpdate{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := startFetch(ctx, e.b, broker.FetchRequest{Topic: "t", Group: "g", Wait: time.Second})
	waitTimers(t, e.clk, 1)
	// The final look sees a cancelled ctx (the store reports it).
	e.store.failOn("GetTopic", context.Canceled)
	cancel()
	e.clk.Advance(time.Second)
	r := result(t, ch)
	// Either branch of the select may win: an empty result (timeout won and
	// the final look failed on the cancelled ctx) or cancelled (ctx won).
	if r.err != nil && !errors.Is(r.err, context.Canceled) {
		t.Errorf("err = %v", r.err)
	}
	if len(r.ds) != 0 {
		t.Errorf("deliveries = %v", offsets(r.ds))
	}
}

// R-11: when the timeout branch has run and the ctx ends during the final
// look, the fetch returns an empty result, not an error. The ctx is
// cancelled by the final look's own store call, so the timeout branch is
// the one that ran (unlike the racing test above).
func TestR11TimeoutThenCancelledFinalLook(t *testing.T) {
	e := newEnv(t)
	e.createTopic(t, "t", broker.SettingsUpdate{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := startFetch(ctx, e.b, broker.FetchRequest{Topic: "t", Group: "g", Wait: time.Second})
	waitTimers(t, e.clk, 1)
	e.store.onCall("GetTopic", cancel)
	e.store.failOn("GetTopic", context.Canceled)
	e.clk.Advance(time.Second)
	r := result(t, ch)
	if r.err != nil || len(r.ds) != 0 {
		t.Errorf("fetch = %v, %v, want an empty result", offsets(r.ds), r.err)
	}
	if ctx.Err() == nil {
		t.Error("the final look didn't run (ctx not cancelled by it)")
	}
}

// R-11: a store error on the final look after the timeout is returned.
func TestR11FinalLookError(t *testing.T) {
	e := newEnv(t)
	e.createTopic(t, "t", broker.SettingsUpdate{})
	ch := startFetch(context.Background(), e.b, broker.FetchRequest{Topic: "t", Group: "g", Wait: time.Second})
	waitTimers(t, e.clk, 1)
	e.store.failOn("GetTopic", broker.ErrUnavailable)
	e.clk.Advance(time.Second)
	wantCode(t, "final look", result(t, ch).err, broker.ErrUnavailable)
}

// R-11, AC-9: a waiting fetch never polls the store: with the real clock,
// a fetch that waits 300 ms makes at most two attempts' worth of store
// calls (the first look and the final one).
func TestR11NoStorePolling(t *testing.T) {
	e := newEnv(t)
	b, err := broker.New(e.store, nil, nil, testOptions()) // real clock
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := b.CreateTopic(ctx, "t", broker.SettingsUpdate{}); err != nil {
		t.Fatal(err)
	}
	before := e.store.calls.Load()
	if _, err := b.Fetch(ctx, broker.FetchRequest{Topic: "t", Group: "g"}); err != nil {
		t.Fatal(err)
	}
	perAttempt := e.store.calls.Load() - before

	before = e.store.calls.Load()
	start := time.Now()
	ds, err := b.Fetch(ctx, broker.FetchRequest{Topic: "t", Group: "g", Wait: 300 * time.Millisecond})
	if err != nil || len(ds) != 0 {
		t.Fatalf("fetch = %v, %v", offsets(ds), err)
	}
	if elapsed := time.Since(start); elapsed < 300*time.Millisecond {
		t.Errorf("returned after %v, before its wait", elapsed)
	}
	if calls := e.store.calls.Load() - before; calls > 2*perAttempt {
		t.Errorf("%d store calls during a 300ms wait; one attempt makes %d", calls, perAttempt)
	}
}

// R-11, AC-9: with the fake clock, no store call happens while a fetch
// waits and nothing wakes it.
func TestR11NoStoreCallsWhileWaiting(t *testing.T) {
	e := newEnv(t)
	e.publish(t, "t", "x")
	e.fetch(t, "t", "g", 1)
	ch := startFetch(context.Background(), e.b, broker.FetchRequest{Topic: "t", Group: "g", Wait: broker.MaxWait})
	waitTimers(t, e.clk, 2)
	before := e.store.calls.Load()
	time.Sleep(100 * time.Millisecond) // real time passes; the fake clock doesn't
	if calls := e.store.calls.Load() - before; calls != 0 {
		t.Errorf("%d store calls while waiting", calls)
	}
	e.clk.Advance(broker.MaxWait)
	result(t, ch)
}
