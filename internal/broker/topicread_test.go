package broker_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/store/memory"
	"github.com/hop-/goi/internal/testutil/fakeclock"
)

// F-026: Ack, Nack, Extend, ReleaseDeliveries and Fetch read the topic
// once per call when no other call holds it: the read that checks the
// topic exists before its lock is reused under the lock.
func TestF026OneTopicReadPerCall(t *testing.T) {
	ctx := context.Background()
	calls := map[string]func(e *env, off int64) error{
		"ack": func(e *env, off int64) error {
			_, err := e.b.Ack(ctx, "t", "g", broker.AnyAttempt(off))
			return err
		},
		"nack": func(e *env, off int64) error {
			_, err := e.b.Nack(ctx, broker.NackRequest{Topic: "t", Group: "g", Items: broker.AnyAttempt(off)})
			return err
		},
		"extend": func(e *env, off int64) error {
			_, err := e.b.Extend(ctx, "t", "g", broker.AnyAttempt(off))
			return err
		},
		"release": func(e *env, off int64) error {
			_, _, err := e.b.ReleaseDeliveries(ctx, "t", "g", []broker.AckItem{{Offset: off, DeliveryCount: 1}})
			return err
		},
		"fetch": func(e *env, _ int64) error {
			_, err := e.b.Fetch(ctx, broker.FetchRequest{Topic: "t", Group: "g", Max: 1})
			return err
		},
		"fetch wait": func(e *env, _ int64) error {
			_, err := e.b.Fetch(ctx, broker.FetchRequest{Topic: "t", Group: "g", Max: 1, Wait: time.Second})
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.createTopic(t, "t", broker.SettingsUpdate{})
			offs := e.publish(t, "t", "a", "b")
			if ds := e.fetch(t, "t", "g", 1); len(ds) != 1 {
				t.Fatalf("setup fetch = %v", ds)
			}
			e.store.methodCalls() // reset
			if err := call(e, offs[0]); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if n := e.store.methodCalls()["GetTopic"]; n != 1 {
				t.Errorf("%s read the topic %d times, want 1", name, n)
			}
		})
	}
}

// afterReadStore runs hook once, right after a GetTopic has read the
// store and before it returns: a topic write lands between a call's
// pre-lock read and its lock.
type afterReadStore struct {
	broker.Store
	mu   sync.Mutex
	hook func()
}

func (s *afterReadStore) arm(hook func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hook = hook
}

func (s *afterReadStore) GetTopic(ctx context.Context, name string) (broker.TopicInfo, error) {
	info, err := s.Store.GetTopic(ctx, name)
	s.mu.Lock()
	hook := s.hook
	s.hook = nil
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	return info, err
}

// F-026: a pre-lock read is not reused when the topic was updated after
// it: Extend sets the new deadline from the updated ack_wait, not from
// the stale read.
func TestF026StaleReadNotReused(t *testing.T) {
	ctx := context.Background()
	mem := memory.New()
	t.Cleanup(func() { _ = mem.Close() })
	st := &afterReadStore{Store: mem}
	clk := fakeclock.New(t0)
	b, err := broker.New(st, clk, nil, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.CreateTopic(ctx, "t", broker.SettingsUpdate{AckWait: ptr(10 * time.Second)}); err != nil {
		t.Fatal(err)
	}
	offs, err := b.Publish(ctx, "t", []broker.NewMessage{{Payload: []byte("a")}})
	if err != nil {
		t.Fatal(err)
	}
	if ds, err := b.Fetch(ctx, broker.FetchRequest{Topic: "t", Group: "g"}); err != nil || len(ds) != 1 {
		t.Fatalf("Fetch = %v, %v", ds, err)
	}
	updated := false
	st.arm(func() {
		_, err := b.UpdateTopic(ctx, "t", broker.SettingsUpdate{AckWait: ptr(time.Minute)})
		if err != nil {
			t.Errorf("UpdateTopic = %v", err)
		}
		updated = true
	})
	res, err := b.Extend(ctx, "t", "g", broker.AnyAttempt(offs[0]))
	if err != nil || len(res.Extended) != 1 {
		t.Fatalf("Extend = %+v, %v", res, err)
	}
	if !updated {
		t.Fatal("the update didn't run between the read and the lock")
	}
	// With the stale 10 s ack wait the message would be due again at 30 s.
	clk.Advance(30 * time.Second)
	if ds, err := b.Fetch(ctx, broker.FetchRequest{Topic: "t", Group: "g"}); err != nil || len(ds) != 0 {
		t.Errorf("Fetch at 30 s = %v, %v; want nothing (the extend used the new 1 min ack wait)", ds, err)
	}
	clk.Advance(31 * time.Second)
	if ds, err := b.Fetch(ctx, broker.FetchRequest{Topic: "t", Group: "g"}); err != nil || len(ds) != 1 {
		t.Errorf("Fetch at 61 s = %v, %v; want the redelivery", ds, err)
	}
}

// 019 F-038, 020 F-013: a topic deleted between a call's pre-lock read and
// its lock fails the call not_found. The broker rereads the topic under the
// lock (a delete counts as a topic write); the store's group read would
// report not_found too, so this checks the outcome, and
// TestF026StaleReadNotReused is the guard for the reread itself.
func TestF026DeletedBetweenReadAndLock(t *testing.T) {
	ctx := context.Background()
	calls := map[string]func(b *broker.Broker, off int64) error{
		"ack": func(b *broker.Broker, off int64) error {
			_, err := b.Ack(ctx, "t", "g", broker.AnyAttempt(off))
			return err
		},
		"nack": func(b *broker.Broker, off int64) error {
			_, err := b.Nack(ctx, broker.NackRequest{Topic: "t", Group: "g", Items: broker.AnyAttempt(off)})
			return err
		},
		"extend": func(b *broker.Broker, off int64) error {
			_, err := b.Extend(ctx, "t", "g", broker.AnyAttempt(off))
			return err
		},
		"release": func(b *broker.Broker, off int64) error {
			_, _, err := b.ReleaseDeliveries(ctx, "t", "g", []broker.AckItem{{Offset: off, DeliveryCount: 1}})
			return err
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			mem := memory.New()
			t.Cleanup(func() { _ = mem.Close() })
			st := &afterReadStore{Store: mem}
			b, err := broker.New(st, fakeclock.New(t0), nil, testOptions())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := b.CreateTopic(ctx, "t", broker.SettingsUpdate{}); err != nil {
				t.Fatal(err)
			}
			offs, err := b.Publish(ctx, "t", []broker.NewMessage{{Payload: []byte("a")}})
			if err != nil {
				t.Fatal(err)
			}
			if ds, err := b.Fetch(ctx, broker.FetchRequest{Topic: "t", Group: "g"}); err != nil || len(ds) != 1 {
				t.Fatalf("Fetch = %v, %v", ds, err)
			}
			deleted := false
			st.arm(func() {
				if err := b.DeleteTopic(ctx, "t"); err != nil {
					t.Errorf("DeleteTopic = %v", err)
				}
				deleted = true
			})
			err = call(b, offs[0])
			if !deleted {
				t.Fatal("the delete didn't run between the read and the lock")
			}
			if !errors.Is(err, broker.ErrNotFound) {
				t.Errorf("%s on a topic deleted before its lock = %v, want not_found", name, err)
			}
		})
	}
}
