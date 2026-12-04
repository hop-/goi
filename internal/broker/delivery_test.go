package broker_test

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/hop-/goi/internal/broker"
)

// R-1: every group of a topic gets every message, independently.
func TestR1FanOut(t *testing.T) {
	e := newEnv(t)
	e.publish(t, "t", "a", "b", "c")
	for _, g := range []string{"g1", "g2", "g3"} {
		t.Run(g, func(t *testing.T) {
			eqOffsets(t, "fetch", offsets(e.fetch(t, "t", g, 10)), []int64{1, 2, 3})
		})
	}
	// Acking in one group doesn't affect another.
	e.ack(t, "t", "g1", 1, 2, 3)
	if st := e.groupStats(t, "t", "g2"); st.Pending != 3 {
		t.Errorf("g2 pending = %d after g1 acked, want 3", st.Pending)
	}
}

// R-2: within a group a message is in flight to at most one consumer.
func TestR2Sharing(t *testing.T) {
	e := newEnv(t)
	e.publish(t, "t", "a", "b", "c", "d")
	first := e.fetch(t, "t", "g", 2)
	second := e.fetch(t, "t", "g", 10)
	third := e.fetch(t, "t", "g", 10)
	eqOffsets(t, "consumer 1", offsets(first), []int64{1, 2})
	eqOffsets(t, "consumer 2", offsets(second), []int64{3, 4})
	eqOffsets(t, "consumer 3", offsets(third), nil)
	// Not even when one deadline is close: nothing is handed out twice
	// before it expires.
	e.clk.Advance(9 * time.Second)
	eqOffsets(t, "before the deadline", offsets(e.fetch(t, "t", "g", 10)), nil)
}

// R-3: expired pending messages first, lowest offset first, then new ones.
func TestR3FetchOrder(t *testing.T) {
	t.Run("expired before new", func(t *testing.T) {
		e := newEnv(t)
		e.publish(t, "t", "1", "2", "3", "4", "5")
		eqOffsets(t, "first", offsets(e.fetch(t, "t", "g", 3)), []int64{1, 2, 3})
		e.ack(t, "t", "g", 2)
		e.clk.Advance(10 * time.Second)
		got := e.fetch(t, "t", "g", 3)
		eqOffsets(t, "second", offsets(got), []int64{1, 3, 4})
		for _, d := range got {
			want := 2
			if d.Offset == 4 {
				want = 1
			}
			if d.DeliveryCount != want {
				t.Errorf("offset %d delivery_count = %d, want %d", d.Offset, d.DeliveryCount, want)
			}
		}
	})
	t.Run("lowest offset first, not earliest deadline", func(t *testing.T) {
		e := newEnv(t)
		e.publish(t, "t", "1", "2", "3")
		e.fetch(t, "t", "g", 3)
		ctx := context.Background()
		// Offset 3 becomes eligible before offset 1.
		if _, err := e.b.Nack(ctx, broker.NackRequest{Topic: "t", Group: "g", Items: broker.AnyAttempt(3)}); err != nil {
			t.Fatal(err)
		}
		e.clk.Advance(time.Second)
		if _, err := e.b.Nack(ctx, broker.NackRequest{Topic: "t", Group: "g", Items: broker.AnyAttempt(1)}); err != nil {
			t.Fatal(err)
		}
		eqOffsets(t, "redelivery", offsets(e.fetch(t, "t", "g", 10)), []int64{1, 3})
	})
	t.Run("first deliveries in offset order", func(t *testing.T) {
		e := newEnv(t)
		e.publish(t, "t", "1", "2", "3", "4", "5", "6")
		var all []int64
		for range 3 {
			all = append(all, offsets(e.fetch(t, "t", "g", 2))...)
		}
		eqOffsets(t, "first deliveries", all, []int64{1, 2, 3, 4, 5, 6})
	})
	t.Run("max stops in the expired pass", func(t *testing.T) {
		e := newEnv(t)
		e.publish(t, "t", "1", "2", "3", "4")
		e.fetch(t, "t", "g", 3)
		e.clk.Advance(10 * time.Second)
		eqOffsets(t, "max 2", offsets(e.fetch(t, "t", "g", 2)), []int64{1, 2})
		eqOffsets(t, "next", offsets(e.fetch(t, "t", "g", 2)), []int64{3, 4})
	})
	t.Run("expired message over the byte budget blocks new ones", func(t *testing.T) {
		e := newEnv(t, func(o *broker.Options) { o.MaxFetchBytes = 10 })
		e.publish(t, "t", "aaaa", "bbbbbbbb", "c") // 4, 8 and 1 bytes
		eqOffsets(t, "deliver 1", offsets(e.fetch(t, "t", "g", 1)), []int64{1})
		eqOffsets(t, "deliver 2", offsets(e.fetch(t, "t", "g", 1)), []int64{2})
		e.clk.Advance(10 * time.Second)
		// 1 (4 bytes) fits; 2 (8 bytes) doesn't; 3 (1 byte) would fit but
		// must not overtake the expired 2.
		eqOffsets(t, "budget hit in the expired pass", offsets(e.fetch(t, "t", "g", 10)), []int64{1})
		eqOffsets(t, "left-over expired first", offsets(e.fetch(t, "t", "g", 10)), []int64{2, 3})
	})
}

// R-4: a delivery sets deadline = now + ack_wait and increments
// delivery_count.
func TestR4DeadlineAndDeliveryCount(t *testing.T) {
	e := newEnv(t)
	e.createTopic(t, "t", broker.SettingsUpdate{AckWait: ptr(7 * time.Second), MaxDeliver: ptr(0)})
	e.publish(t, "t", "x")
	for i := 1; i <= 4; i++ {
		ds := e.fetch(t, "t", "g", 1)
		if len(ds) != 1 {
			t.Fatalf("attempt %d: got %d deliveries", i, len(ds))
		}
		d := ds[0]
		if d.DeliveryCount != i {
			t.Errorf("attempt %d: delivery_count = %d", i, d.DeliveryCount)
		}
		if want := e.clk.Now().Add(7 * time.Second); !d.AckDeadline.Equal(want) {
			t.Errorf("attempt %d: ack_deadline = %v, want %v", i, d.AckDeadline, want)
		}
		if d.Topic != "t" || string(d.Payload) != "x" || !d.PublishedAt.Equal(t0) {
			t.Errorf("attempt %d: delivery = %+v", i, d)
		}
		// Not redelivered a millisecond before the deadline.
		e.clk.Advance(7*time.Second - time.Millisecond)
		if got := e.fetch(t, "t", "g", 1); len(got) != 0 {
			t.Fatalf("attempt %d: redelivered before the deadline", i)
		}
		e.clk.Advance(time.Millisecond)
	}
}

// R-5 (revised 2026-12-04, D12, F-023): consumer A's late ack for its
// expired attempt doesn't acknowledge the redelivery to consumer B; B's
// ack for the current attempt still works.
func TestR5LateAckAfterRedelivery(t *testing.T) {
	e := newEnv(t)
	e.publish(t, "t", "1")
	a := e.fetch(t, "t", "g", 1) // consumer A, attempt 1
	e.clk.Advance(10 * time.Second)
	b := e.fetch(t, "t", "g", 1) // expired: redelivered to consumer B, attempt 2
	if len(a) != 1 || len(b) != 1 || b[0].DeliveryCount != 2 {
		t.Fatalf("deliveries: A %+v, B %+v", a, b)
	}
	ctx := context.Background()
	late, err := e.b.Ack(ctx, "t", "g", []broker.AckItem{{Offset: 1, DeliveryCount: a[0].DeliveryCount}})
	if err != nil {
		t.Fatal(err)
	}
	eqOffsets(t, "late ack: acked", late.Acked, nil)
	eqOffsets(t, "late ack: not_pending", late.NotPending, []int64{1})
	if st := e.groupStats(t, "t", "g"); st.Pending != 1 {
		t.Fatalf("late ack changed pending: %+v", st)
	}
	res, err := e.b.Ack(ctx, "t", "g", []broker.AckItem{{Offset: 1, DeliveryCount: b[0].DeliveryCount}})
	if err != nil {
		t.Fatal(err)
	}
	eqOffsets(t, "current ack: acked", res.Acked, []int64{1})
}

// R-5: ack removes offsets from pending; others are reported not_pending.
func TestR5Ack(t *testing.T) {
	e := newEnv(t)
	e.publish(t, "t", "1", "2", "3")
	e.fetch(t, "t", "g", 2)
	res := e.ack(t, "t", "g", 2, 1, 2, 3, 99)
	eqOffsets(t, "acked", res.Acked, []int64{1, 2})
	eqOffsets(t, "not_pending (never delivered, unknown)", res.NotPending, []int64{3, 99})

	again := e.ack(t, "t", "g", 1)
	eqOffsets(t, "acked twice: acked", again.Acked, nil)
	eqOffsets(t, "acked twice: not_pending", again.NotPending, []int64{1})

	// Acked messages are never redelivered.
	e.clk.Advance(time.Hour)
	eqOffsets(t, "after ack", offsets(e.fetch(t, "t", "g", 10)), []int64{3})

	ctx := context.Background()
	t.Run("errors", func(t *testing.T) {
		tests := []struct {
			name         string
			topic, group string
			offs         []int64
			want         error
		}{
			{"missing group", "t", "nope", []int64{1}, broker.ErrNotFound},
			{"missing topic", "nope", "g", []int64{1}, broker.ErrNotFound},
			{"bad topic name", "-t", "g", []int64{1}, broker.ErrInvalidName},
			{"bad group name", "t", "g g", []int64{1}, broker.ErrInvalidName},
			{"too many offsets", "t", "g", make([]int64, broker.MaxFetchMessages+1), broker.ErrLimitExceeded},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				_, err := e.b.Ack(ctx, tc.topic, tc.group, broker.AnyAttempt(tc.offs...))
				wantCode(t, "Ack", err, tc.want)
			})
		}
	})
	t.Run("1000 offsets is fine", func(t *testing.T) {
		offs := make([]int64, broker.MaxFetchMessages)
		for i := range offs {
			offs[i] = int64(1000 + i)
		}
		res, err := e.b.Ack(ctx, "t", "g", broker.AnyAttempt(offs...))
		if err != nil || len(res.NotPending) != broker.MaxFetchMessages {
			t.Errorf("Ack 1000: %d not_pending, %v", len(res.NotPending), err)
		}
	})
}

// R-6: nack makes offsets eligible after delay; dead_letter dead-letters
// them at once.
func TestR6Nack(t *testing.T) {
	ctx := context.Background()
	t.Run("delay 0 redelivers at once", func(t *testing.T) {
		e := newEnv(t)
		e.publish(t, "t", "1", "2")
		e.fetch(t, "t", "g", 2)
		res, err := e.b.Nack(ctx, broker.NackRequest{Topic: "t", Group: "g", Items: broker.AnyAttempt(2, 1, 5, 2)})
		if err != nil {
			t.Fatal(err)
		}
		eqOffsets(t, "nacked", res.Nacked, []int64{1, 2})
		eqOffsets(t, "not_pending", res.NotPending, []int64{5})
		ds := e.fetch(t, "t", "g", 10)
		eqOffsets(t, "redelivered", offsets(ds), []int64{1, 2})
		if ds[0].DeliveryCount != 2 {
			t.Errorf("delivery_count = %d, want 2", ds[0].DeliveryCount)
		}
	})
	t.Run("delay", func(t *testing.T) {
		e := newEnv(t)
		e.publish(t, "t", "1")
		e.fetch(t, "t", "g", 1)
		if _, err := e.b.Nack(ctx, broker.NackRequest{Topic: "t", Group: "g", Items: broker.AnyAttempt(1), Delay: 3 * time.Second}); err != nil {
			t.Fatal(err)
		}
		e.clk.Advance(3*time.Second - time.Millisecond)
		eqOffsets(t, "before the delay", offsets(e.fetch(t, "t", "g", 1)), nil)
		e.clk.Advance(time.Millisecond)
		eqOffsets(t, "after the delay", offsets(e.fetch(t, "t", "g", 1)), []int64{1})
	})
	t.Run("dead_letter", func(t *testing.T) {
		e := newEnv(t)
		e.publish(t, "t", "1", "2")
		e.fetch(t, "t", "g", 2)
		res, err := e.b.Nack(ctx, broker.NackRequest{Topic: "t", Group: "g", Items: broker.AnyAttempt(2, 7), DeadLetter: true})
		if err != nil {
			t.Fatal(err)
		}
		eqOffsets(t, "nacked", res.Nacked, []int64{2})
		eqOffsets(t, "not_pending", res.NotPending, []int64{7})
		dlq := e.peekAll(t, "t.dlq")
		if len(dlq) != 1 || string(dlq[0].Payload) != "2" {
			t.Fatalf("dlq = %v", payloads(dlq))
		}
		h := dlq[0].Headers
		if h[broker.HeaderDLQReason] != broker.ReasonNack || h[broker.HeaderDLQOffset] != "2" ||
			h[broker.HeaderDLQGroup] != "g" || h[broker.HeaderDLQTopic] != "t" {
			t.Errorf("dlq headers = %v", h)
		}
		if st := e.groupStats(t, "t", "g"); st.Pending != 1 {
			t.Errorf("pending = %d, want 1 (only offset 1)", st.Pending)
		}
		e.clk.Advance(time.Hour)
		eqOffsets(t, "dead-lettered never redelivered", offsets(e.fetch(t, "t", "g", 10)), []int64{1})
	})
	t.Run("dead_letter of a message retention removed", func(t *testing.T) {
		e := newEnv(t)
		e.publish(t, "t", "1", "2")
		e.fetch(t, "t", "g", 2)
		// Retention deleted the messages but the pending entries are still
		// there: nothing is left to dead-letter, so they are dropped and
		// reported not_pending.
		e.store.hideMessages.Store(true)
		res, err := e.b.Nack(ctx, broker.NackRequest{Topic: "t", Group: "g", Items: broker.AnyAttempt(1, 2), DeadLetter: true})
		if err != nil {
			t.Fatal(err)
		}
		eqOffsets(t, "nacked", res.Nacked, nil)
		eqOffsets(t, "not_pending", res.NotPending, []int64{1, 2})
		if st := e.groupStats(t, "t", "g"); st.Pending != 0 {
			t.Errorf("pending = %d, want 0", st.Pending)
		}
		if _, err := e.b.TopicStats(ctx, "t.dlq"); !errors.Is(err, broker.ErrNotFound) {
			t.Errorf("t.dlq created with nothing to dead-letter: %v", err)
		}
	})
	t.Run("errors", func(t *testing.T) {
		e := newEnv(t)
		e.publish(t, "t", "1")
		e.fetch(t, "t", "g", 1)
		if _, err := e.b.Nack(ctx, broker.NackRequest{Topic: "t", Group: "g", Items: broker.AnyAttempt(1), DeadLetter: true}); err != nil {
			t.Fatal(err)
		}
		e.fetch(t, "t.dlq", "d", 1)
		tests := []struct {
			name string
			req  broker.NackRequest
			want error
		}{
			{"negative delay", broker.NackRequest{Topic: "t", Group: "g", Delay: -time.Second}, broker.ErrInvalidArgument},
			{"dead_letter on a dlq", broker.NackRequest{Topic: "t.dlq", Group: "d", Items: broker.AnyAttempt(1), DeadLetter: true}, broker.ErrInvalidArgument},
			{"missing group", broker.NackRequest{Topic: "t", Group: "x", Items: broker.AnyAttempt(1)}, broker.ErrNotFound},
			{"bad name", broker.NackRequest{Topic: "t!", Group: "g"}, broker.ErrInvalidName},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				_, err := e.b.Nack(ctx, tc.req)
				wantCode(t, "Nack", err, tc.want)
			})
		}
		// A plain nack on a DLQ topic is fine.
		if _, err := e.b.Nack(ctx, broker.NackRequest{Topic: "t.dlq", Group: "d", Items: broker.AnyAttempt(1)}); err != nil {
			t.Errorf("plain nack on a dlq: %v", err)
		}
	})
}

// R-7: extend resets the deadline to now + ack_wait, keeping
// delivery_count.
func TestR7Extend(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.publish(t, "t", "1", "2")
	e.fetch(t, "t", "g", 1)
	e.clk.Advance(8 * time.Second)
	res, err := e.b.Extend(ctx, "t", "g", broker.AnyAttempt(1, 2, 1))
	if err != nil {
		t.Fatal(err)
	}
	eqOffsets(t, "extended", res.Extended, []int64{1})
	eqOffsets(t, "not_pending", res.NotPending, []int64{2})

	// The old deadline (t0+10s) passes without a redelivery.
	e.clk.Advance(9 * time.Second) // t0+17s; new deadline is t0+18s
	if got := e.fetch(t, "t", "g", 1); len(got) != 1 || got[0].Offset != 2 {
		t.Fatalf("before the new deadline: %v, want only the new offset 2", offsets(got))
	}
	e.ack(t, "t", "g", 2)
	e.clk.Advance(time.Second)
	ds := e.fetch(t, "t", "g", 1)
	if len(ds) != 1 || ds[0].Offset != 1 || ds[0].DeliveryCount != 2 {
		t.Fatalf("after the new deadline: %+v, want offset 1 with delivery_count 2", ds)
	}

	_, err = e.b.Extend(ctx, "t", "nope", broker.AnyAttempt(1))
	wantCode(t, "Extend on a missing group", err, broker.ErrNotFound)
}

// R-8: an expired message that reached max_deliver goes to <topic>.dlq
// with the goi-dlq-* headers and its own headers, removed from pending.
func TestR8DeadLetterMaxDeliver(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.createTopic(t, "t", broker.SettingsUpdate{MaxDeliver: ptr(2)})
	if _, err := e.b.Publish(ctx, "t", []broker.NewMessage{{Headers: map[string]string{"k": "v"}, Payload: []byte("p")}}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		ds := e.fetch(t, "t", "g", 1)
		if len(ds) != 1 || ds[0].DeliveryCount != i {
			t.Fatalf("attempt %d: %+v", i, ds)
		}
		e.clk.Advance(10 * time.Second)
	}
	if ds := e.fetch(t, "t", "g", 1); len(ds) != 0 {
		t.Fatalf("delivered past max_deliver: %+v", ds)
	}
	if st := e.groupStats(t, "t", "g"); st.Pending != 0 || st.AckFloor != 1 {
		t.Errorf("group after dead-letter: pending %d ack_floor %d, want 0 and 1", st.Pending, st.AckFloor)
	}
	dlq := e.peekAll(t, "t.dlq")
	if len(dlq) != 1 {
		t.Fatalf("dlq has %d messages", len(dlq))
	}
	want := map[string]string{
		"k":                    "v",
		broker.HeaderDLQTopic:  "t",
		broker.HeaderDLQOffset: "1",
		broker.HeaderDLQGroup:  "g",
		broker.HeaderDLQReason: broker.ReasonMaxDeliver,
	}
	if got := dlq[0].Headers; len(got) != len(want) {
		t.Errorf("dlq headers = %v, want %v", got, want)
	} else {
		for k, v := range want {
			if got[k] != v {
				t.Errorf("dlq header %s = %q, want %q", k, got[k], v)
			}
		}
	}
	if string(dlq[0].Payload) != "p" {
		t.Errorf("dlq payload = %q", dlq[0].Payload)
	}
	// The DLQ topic is created with max_deliver 0.
	if st := e.topicStats(t, "t.dlq"); st.Settings.MaxDeliver != 0 || st.Settings.AckWait != e.topicStats(t, "t").Settings.AckWait {
		t.Errorf("dlq settings = %+v", st.Settings)
	}
}

// R-8: the DLQ copy and the pending removal are one store call; when it
// fails, neither happens.
func TestR8DeadLetterAtomic(t *testing.T) {
	e := newEnv(t)
	e.createTopic(t, "t", broker.SettingsUpdate{MaxDeliver: ptr(1)})
	e.publish(t, "t", "x")
	e.fetch(t, "t", "g", 1)
	e.clk.Advance(10 * time.Second)

	before := len(e.store.groupChanges())
	e.store.failOn("ApplyGroupChange", broker.ErrUnavailable)
	_, err := e.b.Fetch(context.Background(), broker.FetchRequest{Topic: "t", Group: "g"})
	wantCode(t, "fetch with a failing store", err, broker.ErrUnavailable)
	if _, err := e.b.TopicStats(context.Background(), "t.dlq"); !errors.Is(err, broker.ErrNotFound) {
		t.Errorf("dlq exists after a failed dead-letter: %v", err)
	}
	if st := e.groupStats(t, "t", "g"); st.Pending != 1 {
		t.Errorf("pending = %d after a failed dead-letter, want 1", st.Pending)
	}

	e.store.failOn("ApplyGroupChange", nil)
	e.fetch(t, "t", "g", 1)
	changes := e.store.groupChanges()[before:]
	if len(changes) != 1 {
		t.Fatalf("%d group changes for one dead-letter, want 1", len(changes))
	}
	c := changes[0]
	if len(c.DeadLetters) != 1 || len(c.Remove) != 1 || c.Remove[0] != 1 || c.DLQTopic != "t.dlq" || c.DLQSettings.MaxDeliver != 0 {
		t.Errorf("change = %+v, want one dead letter and the removal of offset 1 into t.dlq", c)
	}
	if len(e.peekAll(t, "t.dlq")) != 1 {
		t.Error("dlq is empty after the retry")
	}
}

// R-8: a .dlq topic never has a DLQ of its own, and max_deliver 0 means
// unlimited attempts.
func TestR8NoDeadLetterWhenUnlimited(t *testing.T) {
	ctx := context.Background()
	t.Run("max_deliver 0", func(t *testing.T) {
		e := newEnv(t)
		e.createTopic(t, "t", broker.SettingsUpdate{MaxDeliver: ptr(0)})
		e.publish(t, "t", "x")
		for i := 1; i <= 20; i++ {
			ds := e.fetch(t, "t", "g", 1)
			if len(ds) != 1 || ds[0].DeliveryCount != i {
				t.Fatalf("attempt %d: %+v", i, ds)
			}
			e.clk.Advance(10 * time.Second)
		}
		if _, err := e.b.TopicStats(ctx, "t.dlq"); !errors.Is(err, broker.ErrNotFound) {
			t.Errorf("t.dlq exists with max_deliver 0: %v", err)
		}
	})
	t.Run(".dlq has no dlq", func(t *testing.T) {
		e := newEnv(t)
		e.createTopic(t, "t", broker.SettingsUpdate{MaxDeliver: ptr(1)})
		e.publish(t, "t", "x")
		e.fetch(t, "t", "g", 1)
		if _, err := e.b.Nack(ctx, broker.NackRequest{Topic: "t", Group: "g", Items: broker.AnyAttempt(1), DeadLetter: true}); err != nil {
			t.Fatal(err)
		}
		// Even if someone forces max_deliver on the DLQ topic in the store,
		// the broker treats it as 0.
		dlqInfo, err := e.mem.GetTopic(ctx, "t.dlq")
		if err != nil {
			t.Fatal(err)
		}
		s := dlqInfo.Settings
		s.MaxDeliver = 1
		if _, err := e.mem.UpdateTopic(ctx, "t.dlq", s); err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 5; i++ {
			ds := e.fetch(t, "t.dlq", "d", 1)
			if len(ds) != 1 || ds[0].DeliveryCount != i {
				t.Fatalf("attempt %d on the dlq: %+v", i, ds)
			}
			e.clk.Advance(10 * time.Second)
		}
		if _, err := e.b.TopicStats(ctx, "t.dlq.dlq"); !errors.Is(err, broker.ErrNotFound) {
			t.Errorf("t.dlq.dlq exists: %v", err)
		}
	})
}

// R-9: a group starts at the earliest available offset (default) or the
// topic's next offset; start is ignored for an existing group.
func TestR9GroupStart(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.createTopic(t, "t", broker.SettingsUpdate{MaxMessages: ptr(int64(3))})
	e.publish(t, "t", "1", "2", "3", "4", "5")
	broker.RetainOnce(ctx, e.b) // keeps 3, 4, 5

	tests := []struct {
		name  string
		group string
		start broker.Start
		want  []int64
	}{
		{"earliest is the earliest available", "early", broker.StartEarliest, []int64{3, 4, 5}},
		{"latest sees only new messages", "late", broker.StartLatest, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ds, err := e.b.Fetch(ctx, broker.FetchRequest{Topic: "t", Group: tc.group, Max: 10, Start: tc.start})
			if err != nil {
				t.Fatal(err)
			}
			eqOffsets(t, "fetch", offsets(ds), tc.want)
		})
	}
	e.publish(t, "t", "6")
	// "late" exists now: a later start=earliest doesn't move it back.
	ds, err := e.b.Fetch(ctx, broker.FetchRequest{Topic: "t", Group: "late", Max: 10, Start: broker.StartEarliest})
	if err != nil {
		t.Fatal(err)
	}
	eqOffsets(t, "existing group ignores start", offsets(ds), []int64{6})
	if st := e.groupStats(t, "t", "late"); !st.CreatedAt.Equal(t0) {
		t.Errorf("group created_at = %v, want %v", st.CreatedAt, t0)
	}
}

// R-12: a publish and each group-state change are committed to the store
// before the call returns; a new broker over the same store continues from
// it, redelivering what expired while it was down.
func TestR12CommittedBeforeReturn(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.publish(t, "t", "1", "2")
	if c, err := e.mem.Counts(ctx, "t"); err != nil || c.Count != 2 {
		t.Fatalf("store after publish: %+v, %v", c, err)
	}
	e.fetch(t, "t", "g", 2)
	g, err := e.mem.GetGroup(ctx, "t", "g")
	if err != nil || len(g.Pending) != 2 || g.NextOffset != 3 {
		t.Fatalf("store after fetch: %+v, %v", g, err)
	}
	e.ack(t, "t", "g", 1)
	if g, _ := e.mem.GetGroup(ctx, "t", "g"); len(g.Pending) != 1 {
		t.Errorf("store after ack: pending %v", g.Pending)
	}
	if _, err := e.b.Extend(ctx, "t", "g", broker.AnyAttempt(2)); err != nil {
		t.Fatal(err)
	}

	// "Restart": a second broker over the same store, later.
	e.clk.Advance(time.Minute)
	b2, err := broker.New(e.mem, e.clk, nil, testOptions())
	if err != nil {
		t.Fatal(err)
	}
	ds, err := b2.Fetch(ctx, broker.FetchRequest{Topic: "t", Group: "g", Max: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(ds) != 1 || ds[0].Offset != 2 || ds[0].DeliveryCount != 2 {
		t.Errorf("after restart: %+v, want offset 2 redelivered with delivery_count 2", ds)
	}
}

// R-13: a message that is never acked is delivered max_deliver times and
// then lands in the DLQ: at least once, duplicates possible.
func TestR13AtLeastOnce(t *testing.T) {
	e := newEnv(t) // max_deliver 3
	e.publish(t, "t", "a", "b")
	seen := map[int64]int{}
	for range 5 {
		for _, d := range e.fetch(t, "t", "g", 10) {
			seen[d.Offset]++
		}
		e.clk.Advance(10 * time.Second)
	}
	if seen[1] != 3 || seen[2] != 3 {
		t.Errorf("deliveries = %v, want 3 each", seen)
	}
	dlq := e.peekAll(t, "t.dlq")
	if got := payloads(dlq); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Errorf("dlq = %v", got)
	}
	for i, m := range dlq {
		if m.Headers[broker.HeaderDLQOffset] != strconv.Itoa(i+1) {
			t.Errorf("dlq message %d: %v", i, m.Headers)
		}
	}
}

// R-3/R-10: an expired pending entry whose message is gone is dropped from
// pending instead of delivered.
func TestR3ExpiredMessageGone(t *testing.T) {
	e := newEnv(t)
	e.publish(t, "t", "1", "2")
	e.fetch(t, "t", "g", 1)
	e.clk.Advance(10 * time.Second)
	e.store.hideMessages.Store(true)
	eqOffsets(t, "fetch", offsets(e.fetch(t, "t", "g", 10)), []int64{2})
	if st := e.groupStats(t, "t", "g"); st.Pending != 1 {
		t.Errorf("pending = %d, want 1 (only offset 2)", st.Pending)
	}
}

// pendingEntry reads a group's pending entry for off from the store.
func (e *env) pendingEntry(t *testing.T, topic, group string, off int64) (broker.PendingEntry, bool) {
	t.Helper()
	g, err := e.mem.GetGroup(context.Background(), topic, group)
	if err != nil {
		t.Fatalf("GetGroup: %v", err)
	}
	p, ok := g.Pending[off]
	return p, ok
}

// R-5, R-6, R-7 (revised 2026-12-04, D12): an item matches only when its
// delivery_count is 0 or the current attempt; a mismatch is not_pending
// and leaves the entry, its deadline and count untouched.
func TestR5R6R7MatchAttempt(t *testing.T) {
	ctx := context.Background()
	// redelivered returns an env whose offset 1 is in its second attempt.
	redelivered := func(t *testing.T) *env {
		t.Helper()
		e := newEnv(t)
		e.publish(t, "t", "1")
		e.fetch(t, "t", "g", 1)
		e.clk.Advance(10 * time.Second)
		if ds := e.fetch(t, "t", "g", 1); len(ds) != 1 || ds[0].DeliveryCount != 2 {
			t.Fatalf("redelivery = %+v", ds)
		}
		return e
	}
	stale := []broker.AckItem{{Offset: 1, DeliveryCount: 1}}
	untouched := func(t *testing.T, e *env, before broker.PendingEntry) {
		t.Helper()
		after, ok := e.pendingEntry(t, "t", "g", 1)
		if !ok || after != before {
			t.Fatalf("pending entry changed: %+v -> %+v (present %v)", before, after, ok)
		}
	}

	t.Run("nack with a stale count", func(t *testing.T) {
		e := redelivered(t)
		before, _ := e.pendingEntry(t, "t", "g", 1)
		res, err := e.b.Nack(ctx, broker.NackRequest{Topic: "t", Group: "g", Items: stale})
		if err != nil {
			t.Fatal(err)
		}
		eqOffsets(t, "nacked", res.Nacked, nil)
		eqOffsets(t, "not_pending", res.NotPending, []int64{1})
		untouched(t, e, before)
	})
	t.Run("dead-letter nack with a stale count", func(t *testing.T) {
		e := redelivered(t)
		before, _ := e.pendingEntry(t, "t", "g", 1)
		res, err := e.b.Nack(ctx, broker.NackRequest{Topic: "t", Group: "g", Items: stale, DeadLetter: true})
		if err != nil {
			t.Fatal(err)
		}
		eqOffsets(t, "not_pending", res.NotPending, []int64{1})
		untouched(t, e, before)
		if _, err := e.b.TopicStats(ctx, "t.dlq"); !errors.Is(err, broker.ErrNotFound) {
			t.Fatalf("a stale dead-letter nack created the DLQ: %v", err)
		}
	})
	t.Run("extend with a stale count", func(t *testing.T) {
		e := redelivered(t)
		before, _ := e.pendingEntry(t, "t", "g", 1)
		e.clk.Advance(3 * time.Second)
		res, err := e.b.Extend(ctx, "t", "g", stale)
		if err != nil {
			t.Fatal(err)
		}
		eqOffsets(t, "extended", res.Extended, nil)
		eqOffsets(t, "not_pending", res.NotPending, []int64{1})
		untouched(t, e, before)
	})
	t.Run("current count nacks, dead-letters and extends", func(t *testing.T) {
		cur := []broker.AckItem{{Offset: 1, DeliveryCount: 2}}
		e := redelivered(t)
		e.clk.Advance(3 * time.Second)
		res, err := e.b.Extend(ctx, "t", "g", cur)
		if err != nil {
			t.Fatal(err)
		}
		eqOffsets(t, "extended", res.Extended, []int64{1})
		if p, _ := e.pendingEntry(t, "t", "g", 1); p.DeliveryCount != 2 || !p.Deadline.Equal(e.clk.Now().Add(10*time.Second)) {
			t.Fatalf("extended entry = %+v", p)
		}
		nres, err := e.b.Nack(ctx, broker.NackRequest{Topic: "t", Group: "g", Items: cur, DeadLetter: true})
		if err != nil {
			t.Fatal(err)
		}
		eqOffsets(t, "dead-lettered", nres.Nacked, []int64{1})
		if _, ok := e.pendingEntry(t, "t", "g", 1); ok {
			t.Fatal("dead-lettered offset still pending")
		}
	})
	t.Run("count 0 means any attempt", func(t *testing.T) {
		e := redelivered(t)
		res, err := e.b.Ack(ctx, "t", "g", []broker.AckItem{{Offset: 1}})
		if err != nil {
			t.Fatal(err)
		}
		eqOffsets(t, "acked", res.Acked, []int64{1})
	})
	t.Run("a future count does not match", func(t *testing.T) {
		e := redelivered(t)
		res, err := e.b.Ack(ctx, "t", "g", []broker.AckItem{{Offset: 1, DeliveryCount: 3}})
		if err != nil {
			t.Fatal(err)
		}
		eqOffsets(t, "not_pending", res.NotPending, []int64{1})
	})
	t.Run("duplicates: a matching item wins over a stale one", func(t *testing.T) {
		e := redelivered(t)
		res, err := e.b.Ack(ctx, "t", "g", []broker.AckItem{{Offset: 1, DeliveryCount: 1}, {Offset: 1, DeliveryCount: 2}, {Offset: 1, DeliveryCount: 1}})
		if err != nil {
			t.Fatal(err)
		}
		eqOffsets(t, "acked", res.Acked, []int64{1})
		eqOffsets(t, "not_pending", res.NotPending, nil)
	})
	t.Run("duplicates: all stale is one not_pending", func(t *testing.T) {
		e := redelivered(t)
		res, err := e.b.Ack(ctx, "t", "g", []broker.AckItem{{Offset: 1, DeliveryCount: 1}, {Offset: 1, DeliveryCount: 3}})
		if err != nil {
			t.Fatal(err)
		}
		eqOffsets(t, "not_pending", res.NotPending, []int64{1})
	})
	t.Run("negative count is invalid", func(t *testing.T) {
		e := redelivered(t)
		bad := []broker.AckItem{{Offset: 1, DeliveryCount: -1}}
		_, err := e.b.Ack(ctx, "t", "g", bad)
		wantCode(t, "Ack", err, broker.ErrInvalidArgument)
		_, err = e.b.Nack(ctx, broker.NackRequest{Topic: "t", Group: "g", Items: bad})
		wantCode(t, "Nack", err, broker.ErrInvalidArgument)
		_, err = e.b.Extend(ctx, "t", "g", bad)
		wantCode(t, "Extend", err, broker.ErrInvalidArgument)
	})
}

// AnyAttempt builds count-0 items in order.
func TestAnyAttempt(t *testing.T) {
	got := broker.AnyAttempt(3, 1)
	if len(got) != 2 || got[0] != (broker.AckItem{Offset: 3}) || got[1] != (broker.AckItem{Offset: 1}) {
		t.Fatalf("AnyAttempt = %+v", got)
	}
	if len(broker.AnyAttempt()) != 0 {
		t.Fatal("AnyAttempt() not empty")
	}
}
