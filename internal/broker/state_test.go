package broker_test

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/hop-/goi/internal/broker"
)

// The broker's per-topic state is reference-counted: it exists only while
// a call holds it, whatever names clients send (Amendment 3).
func TestTopicStateReleasedForUnknownNames(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, func(o *broker.Options) { o.AutoCreateTopics = false })
	for i := range 200 {
		name := fmt.Sprintf("unknown-%d", i)
		calls := []error{
			func() error { _, err := e.b.Fetch(ctx, broker.FetchRequest{Topic: name, Group: "g"}); return err }(),
			func() error { _, err := e.b.Ack(ctx, name, "g", broker.AnyAttempt(1)); return err }(),
			func() error {
				_, err := e.b.Nack(ctx, broker.NackRequest{Topic: name, Group: "g", Items: broker.AnyAttempt(1)})
				return err
			}(),
			func() error { _, err := e.b.Extend(ctx, name, "g", broker.AnyAttempt(1)); return err }(),
			func() error { _, err := e.b.UpdateTopic(ctx, name, broker.SettingsUpdate{}); return err }(),
			func() error { _, err := e.b.ResetGroup(ctx, name, "g", broker.ResetTarget{}); return err }(),
			func() error { _, err := e.b.ReplayDLQ(ctx, name, 1); return err }(),
			e.b.DeleteGroup(ctx, name, "g"),
			e.b.PurgeTopic(ctx, name),
			e.b.DeleteTopic(ctx, name),
			func() error {
				_, err := e.b.Publish(ctx, name, []broker.NewMessage{{Payload: []byte("x")}})
				return err
			}(),
		}
		for j, err := range calls {
			wantCode(t, fmt.Sprintf("%s call %d", name, j), err, broker.ErrNotFound)
		}
	}
	if n := broker.TopicStates(e.b); n != 0 {
		t.Errorf("topic states = %d after calls on unknown names, want 0", n)
	}
}

func TestTopicStateReleasedAfterUseAndDelete(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.publish(t, "t", "1", "2")
	e.fetch(t, "t", "g", 1)
	e.ack(t, "t", "g", 1)
	if _, err := e.b.Nack(ctx, broker.NackRequest{Topic: "t", Group: "g", Items: broker.AnyAttempt(1)}); err != nil {
		t.Fatal(err)
	}
	broker.RetainOnce(ctx, e.b)
	if n := broker.TopicStates(e.b); n != 0 {
		t.Errorf("topic states = %d after calls on an existing topic, want 0", n)
	}

	// Concurrent publishes, fetches and acks, then a delete.
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				if _, err := e.b.Publish(ctx, "t", []broker.NewMessage{{Payload: []byte("x")}}); err != nil {
					t.Error(err)
					return
				}
				ds, err := e.b.Fetch(ctx, broker.FetchRequest{Topic: "t", Group: fmt.Sprint("g", i%3), Max: 5})
				if err != nil {
					t.Error(err)
					return
				}
				offs := offsets(ds)
				if _, err := e.b.Ack(ctx, "t", fmt.Sprint("g", i%3), broker.AnyAttempt(offs...)); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if err := e.b.DeleteTopic(ctx, "t"); err != nil {
		t.Fatal(err)
	}
	if n := broker.TopicStates(e.b); n != 0 {
		t.Errorf("topic states = %d after DeleteTopic, want 0", n)
	}
}

// R-2 under concurrency: consumers of one group never get the same message
// while it is in flight.
func TestR2SharingConcurrent(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	const n = 300
	batch := make([]broker.NewMessage, n)
	for i := range batch {
		batch[i] = broker.NewMessage{Payload: []byte("x")}
	}
	if _, err := e.b.Publish(ctx, "t", batch); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	seen := map[int64]int{}
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				ds, err := e.b.Fetch(ctx, broker.FetchRequest{Topic: "t", Group: "g", Max: 7})
				if err != nil {
					t.Error(err)
					return
				}
				if len(ds) == 0 {
					return
				}
				mu.Lock()
				for _, d := range ds {
					seen[d.Offset]++
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(seen) != n {
		t.Errorf("%d distinct offsets delivered, want %d", len(seen), n)
	}
	for off, c := range seen {
		if c != 1 {
			t.Errorf("offset %d delivered %d times", off, c)
		}
	}
}

func TestTopicStateHeldWhileWaiting(t *testing.T) {
	e := newEnv(t)
	e.createTopic(t, "t", broker.SettingsUpdate{})
	ch := startFetch(context.Background(), e.b, broker.FetchRequest{Topic: "t", Group: "g", Wait: broker.MaxWait})
	waitTimers(t, e.clk, 1)
	if n := broker.TopicStates(e.b); n != 1 {
		t.Errorf("topic states = %d while a fetch waits, want 1", n)
	}
	// A publish to another topic signals nothing and creates no state.
	e.publish(t, "other", "x")
	if n := broker.TopicStates(e.b); n != 1 {
		t.Errorf("topic states = %d after a publish elsewhere, want 1", n)
	}
	e.clk.Advance(broker.MaxWait)
	if r := result(t, ch); r.err != nil || len(r.ds) != 0 {
		t.Errorf("fetch = %v, %v", offsets(r.ds), r.err)
	}
	if n := broker.TopicStates(e.b); n != 0 {
		t.Errorf("topic states = %d after the wait, want 0", n)
	}
}
