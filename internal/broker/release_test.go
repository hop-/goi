package broker_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/store/memory"
	"github.com/hop-/goi/internal/store/sqlite"
	"github.com/hop-/goi/internal/testutil/fakeclock"
)

// R-38: ReleaseDeliveries gives back a fetch's deliveries without using up
// an attempt: the deadline becomes now and delivery_count goes back down by
// one, only where the current count is the released one (D12).
func TestR38ReleaseDeliveries(t *testing.T) {
	ctx := context.Background()
	t.Run("first delivery comes back at once as attempt 1", func(t *testing.T) {
		e := newEnv(t)
		e.publish(t, "t", "a", "b")
		ds := e.fetch(t, "t", "g", 2)
		rel, np, err := e.b.ReleaseDeliveries(ctx, "t", "g", []broker.AckItem{{Offset: 2, DeliveryCount: 1}, {Offset: 1, DeliveryCount: 1}})
		if err != nil {
			t.Fatal(err)
		}
		eqOffsets(t, "released", rel, []int64{1, 2})
		eqOffsets(t, "not pending", np, nil)
		if len(ds) != 2 {
			t.Fatalf("fetched %d", len(ds))
		}
		// No clock advance: released messages are due now.
		again := e.fetch(t, "t", "g", 10)
		eqOffsets(t, "refetch", offsets(again), []int64{1, 2})
		for _, d := range again {
			if d.DeliveryCount != 1 {
				t.Errorf("offset %d: delivery_count %d after release, want 1", d.Offset, d.DeliveryCount)
			}
		}
	})
	t.Run("does not use up max_deliver", func(t *testing.T) {
		e := newEnv(t)
		e.createTopic(t, "t", broker.SettingsUpdate{MaxDeliver: ptr(1)})
		e.publish(t, "t", "a")
		for i := range 3 {
			ds := e.fetch(t, "t", "g", 1)
			if len(ds) != 1 || ds[0].DeliveryCount != 1 {
				t.Fatalf("round %d: fetch %+v", i, ds)
			}
			if _, _, err := e.b.ReleaseDeliveries(ctx, "t", "g", []broker.AckItem{{Offset: 1, DeliveryCount: 1}}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := e.b.TopicStats(ctx, "t.dlq"); err == nil {
			t.Error("a dead-letter topic exists: the releases used up attempts")
		}
	})
	t.Run("a later attempt is released to the earlier count", func(t *testing.T) {
		e := newEnv(t)
		e.publish(t, "t", "a")
		e.fetch(t, "t", "g", 1)
		e.clk.Advance(time.Minute) // expired: redelivered as attempt 2
		ds := e.fetch(t, "t", "g", 1)
		if len(ds) != 1 || ds[0].DeliveryCount != 2 {
			t.Fatalf("redelivery %+v", ds)
		}
		if _, _, err := e.b.ReleaseDeliveries(ctx, "t", "g", []broker.AckItem{{Offset: 1, DeliveryCount: 2}}); err != nil {
			t.Fatal(err)
		}
		if ds := e.fetch(t, "t", "g", 1); len(ds) != 1 || ds[0].DeliveryCount != 2 {
			t.Errorf("after release: %+v, want attempt 2 again", ds)
		}
	})
	t.Run("attempt-scoped: a redelivery since is left alone", func(t *testing.T) {
		e := newEnv(t)
		e.publish(t, "t", "a")
		e.fetch(t, "t", "g", 1)
		e.clk.Advance(time.Minute)
		e.fetch(t, "t", "g", 1) // attempt 2 is now pending
		rel, np, err := e.b.ReleaseDeliveries(ctx, "t", "g", []broker.AckItem{{Offset: 1, DeliveryCount: 1}, {Offset: 9, DeliveryCount: 1}})
		if err != nil {
			t.Fatal(err)
		}
		eqOffsets(t, "released", rel, nil)
		eqOffsets(t, "not pending", np, []int64{1, 9})
		if ds := e.fetch(t, "t", "g", 1); len(ds) != 0 {
			t.Errorf("attempt 2 was released: %+v", ds)
		}
		if st := e.groupStats(t, "t", "g"); st.Pending != 1 || st.Expired != 0 {
			t.Errorf("group: %+v", st)
		}
	})
	t.Run("wakes a waiting fetch", func(t *testing.T) {
		e := newEnv(t)
		e.publish(t, "t", "a")
		e.fetch(t, "t", "g", 1)
		got := make(chan []broker.Delivery, 1)
		go func() {
			ds, err := e.b.Fetch(ctx, broker.FetchRequest{Topic: "t", Group: "g", Wait: 20 * time.Second})
			if err != nil {
				t.Error(err)
			}
			got <- ds
		}()
		e.clk.BlockUntil(2) // the wait and the pending deadline timers
		if _, _, err := e.b.ReleaseDeliveries(ctx, "t", "g", []broker.AckItem{{Offset: 1, DeliveryCount: 1}}); err != nil {
			t.Fatal(err)
		}
		select {
		case ds := <-got:
			if len(ds) != 1 || ds[0].DeliveryCount != 1 {
				t.Errorf("woken fetch: %+v", ds)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("waiting fetch not woken by the release")
		}
	})
	t.Run("group stats after a release", func(t *testing.T) {
		e := newEnv(t)
		e.publish(t, "t", "a", "b")
		e.fetch(t, "t", "g", 1)
		if _, _, err := e.b.ReleaseDeliveries(ctx, "t", "g", []broker.AckItem{{Offset: 1, DeliveryCount: 1}}); err != nil {
			t.Fatal(err)
		}
		st := e.groupStats(t, "t", "g")
		if st.Pending != 1 || st.Expired != 1 || st.AckFloor != 0 || st.NextOffset != 2 {
			t.Errorf("group: %+v", st)
		}
		// An ack of the released attempt is stale; an any-attempt ack works.
		res, err := e.b.Ack(ctx, "t", "g", []broker.AckItem{{Offset: 1, DeliveryCount: 1}})
		if err != nil || !slices.Equal(res.NotPending, []int64{1}) {
			t.Errorf("stale ack: %+v %v", res, err)
		}
	})
	t.Run("invalid", func(t *testing.T) {
		e := newEnv(t)
		e.publish(t, "t", "a")
		e.fetch(t, "t", "g", 1)
		for name, items := range map[string][]broker.AckItem{
			"any attempt":    {{Offset: 1}},
			"negative count": {{Offset: 1, DeliveryCount: -1}},
		} {
			t.Run(name, func(t *testing.T) {
				_, _, err := e.b.ReleaseDeliveries(ctx, "t", "g", items)
				wantCode(t, "ReleaseDeliveries", err, broker.ErrInvalidArgument)
			})
		}
		_, _, err := e.b.ReleaseDeliveries(ctx, "t", "nope", []broker.AckItem{{Offset: 1, DeliveryCount: 1}})
		wantCode(t, "ReleaseDeliveries unknown group", err, broker.ErrNotFound)
		_, _, err = e.b.ReleaseDeliveries(ctx, "t!", "g", []broker.AckItem{{Offset: 1, DeliveryCount: 1}})
		wantCode(t, "ReleaseDeliveries bad topic", err, broker.ErrInvalidName)
	})
}

// R-38 on both stores: a released first delivery (pending with
// delivery_count 0) persists and is redelivered as attempt 1.
func TestR38ReleasePersistsOnEveryStore(t *testing.T) {
	ctx := context.Background()
	stores := map[string]func(t *testing.T) broker.Store{
		"memory": func(*testing.T) broker.Store { return memory.New() },
		"sqlite": func(t *testing.T) broker.Store {
			s, err := sqlite.Open(ctx, t.TempDir(), sqlite.Options{})
			if err != nil {
				t.Fatal(err)
			}
			return s
		},
	}
	for name, open := range stores {
		t.Run(name, func(t *testing.T) {
			s := open(t)
			t.Cleanup(func() { _ = s.Close() })
			b, err := broker.New(s, fakeclock.New(t0), nil, testOptions())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := b.Publish(ctx, "t", []broker.NewMessage{{Payload: []byte("a")}}); err != nil {
				t.Fatal(err)
			}
			if _, err := b.Fetch(ctx, broker.FetchRequest{Topic: "t", Group: "g"}); err != nil {
				t.Fatal(err)
			}
			if rel, _, err := b.ReleaseDeliveries(ctx, "t", "g", []broker.AckItem{{Offset: 1, DeliveryCount: 1}}); err != nil || len(rel) != 1 {
				t.Fatalf("release: %v %v", rel, err)
			}
			g, err := s.GetGroup(ctx, "t", "g")
			if err != nil {
				t.Fatal(err)
			}
			if p := g.Pending[1]; p.DeliveryCount != 0 || !p.Deadline.Equal(t0) {
				t.Errorf("pending after release = %+v", p)
			}
			ds, err := b.Fetch(ctx, broker.FetchRequest{Topic: "t", Group: "g"})
			if err != nil || len(ds) != 1 || ds[0].DeliveryCount != 1 {
				t.Errorf("refetch: %+v %v", ds, err)
			}
		})
	}
}

// R-39: Peek and Fetch take a per-call byte bound, min with MaxFetchBytes,
// always returning at least one message.
func TestR39ByteBound(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, func(o *broker.Options) { o.MaxFetchBytes = 10 })
	e.publish(t, "t", "aaaa", "bbbb", "cccc", strings.Repeat("x", 30))
	peek := func(from int64, maxBytes int64) []int64 {
		t.Helper()
		ms, err := e.b.Peek(ctx, "t", from, 100, maxBytes)
		if err != nil {
			t.Fatal(err)
		}
		return msgOffsets(ms)
	}
	eqOffsets(t, "peek 0 = MaxFetchBytes", peek(0, 0), []int64{1, 2})
	eqOffsets(t, "peek 5", peek(0, 5), []int64{1})
	eqOffsets(t, "peek 8", peek(0, 8), []int64{1, 2})
	eqOffsets(t, "peek above MaxFetchBytes is capped", peek(0, 1000), []int64{1, 2})
	eqOffsets(t, "peek one over the bound still comes", peek(4, 1), []int64{4})
	_, err := e.b.Peek(ctx, "t", 0, 1, -1)
	wantCode(t, "Peek negative", err, broker.ErrInvalidArgument)

	fetch := func(group string, maxBytes int64) []int64 {
		t.Helper()
		ds, err := e.b.Fetch(ctx, broker.FetchRequest{Topic: "t", Group: group, Max: 100, MaxBytes: maxBytes})
		if err != nil {
			t.Fatal(err)
		}
		return offsets(ds)
	}
	eqOffsets(t, "fetch 5", fetch("g1", 5), []int64{1})
	eqOffsets(t, "fetch above MaxFetchBytes is capped", fetch("g2", 1000), []int64{1, 2})
	eqOffsets(t, "fetch 1 still returns one", fetch("g3", 1), []int64{1})
}
