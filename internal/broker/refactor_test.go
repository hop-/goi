package broker_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/hop-/goi/internal/broker"
)

// stateProbe is a Store that records how many per-topic states the broker
// held each time GetTopic ran, so a test can tell whether state was
// allocated before the topic's existence was known.
type stateProbe struct {
	broker.Store
	b *broker.Broker

	mu   sync.Mutex
	seen []int
}

func (p *stateProbe) GetTopic(ctx context.Context, name string) (broker.TopicInfo, error) {
	p.mu.Lock()
	p.seen = append(p.seen, broker.TopicStates(p.b))
	p.mu.Unlock()
	return p.Store.GetTopic(ctx, name)
}

func (p *stateProbe) take() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.seen
	p.seen = nil
	return s
}

// F-022: calls on unknown topic names fail not_found without allocating
// topic state: the topic's existence is checked while the broker holds no
// state for it, and nothing is left behind.
func TestUnknownTopicAllocatesNoState(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, func(o *broker.Options) { o.AutoCreateTopics = false })
	probe := &stateProbe{Store: e.mem}
	b, err := broker.New(probe, e.clk, nil, testOptionsWith(func(o *broker.Options) { o.AutoCreateTopics = false }))
	if err != nil {
		t.Fatal(err)
	}
	probe.b = b
	calls := map[string]func() error{
		"fetch": func() error { _, err := b.Fetch(ctx, broker.FetchRequest{Topic: "nope", Group: "g"}); return err },
		"fetch wait": func() error {
			_, err := b.Fetch(ctx, broker.FetchRequest{Topic: "nope", Group: "g", Wait: time.Second})
			return err
		},
		"ack": func() error { _, err := b.Ack(ctx, "nope", "g", broker.AnyAttempt(1)); return err },
		"nack": func() error {
			_, err := b.Nack(ctx, broker.NackRequest{Topic: "nope", Group: "g", Items: broker.AnyAttempt(1)})
			return err
		},
		"extend": func() error { _, err := b.Extend(ctx, "nope", "g", broker.AnyAttempt(1)); return err },
		"release": func() error {
			_, _, err := b.ReleaseDeliveries(ctx, "nope", "g", []broker.AckItem{{Offset: 1, DeliveryCount: 1}})
			return err
		},
		"update topic": func() error { _, err := b.UpdateTopic(ctx, "nope", broker.SettingsUpdate{}); return err },
		"reset group":  func() error { _, err := b.ResetGroup(ctx, "nope", "g", broker.ResetTarget{}); return err },
		"replay dlq":   func() error { _, err := b.ReplayDLQ(ctx, "nope", 1); return err },
		"delete group": func() error { return b.DeleteGroup(ctx, "nope", "g") },
		"purge topic":  func() error { return b.PurgeTopic(ctx, "nope") },
		"delete topic": func() error { return b.DeleteTopic(ctx, "nope") },
	}
	for name, call := range calls {
		probe.take()
		wantCode(t, name, call(), broker.ErrNotFound)
		seen := probe.take()
		if len(seen) == 0 {
			t.Errorf("%s: GetTopic never ran", name)
		}
		for _, n := range seen {
			if n != 0 {
				t.Errorf("%s: %d topic state(s) held while checking an unknown topic, want 0", name, n)
			}
		}
		if n := broker.TopicStates(b); n != 0 {
			t.Errorf("%s: %d topic state(s) left, want 0", name, n)
		}
	}
}

// F-022: a topic held by another call (a waiting fetch) is used through
// its existing state; a call on it finds the topic and works.
func TestKnownTopicReusesHeldState(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.publish(t, "t", "1")
	e.fetch(t, "t", "g", 1)
	ch := startFetch(ctx, e.b, broker.FetchRequest{Topic: "t", Group: "g", Wait: time.Minute})
	waitTimers(t, e.clk, 1) // the fetch is parked, holding the topic's state
	if n := broker.TopicStates(e.b); n != 1 {
		t.Fatalf("topic states = %d with a waiting fetch, want 1", n)
	}
	e.ack(t, "t", "g", 1)
	e.publish(t, "t", "2")
	if r := result(t, ch); r.err != nil || len(r.ds) != 1 || r.ds[0].Offset != 2 {
		t.Fatalf("waiting fetch = %+v", r)
	}
	if n := broker.TopicStates(e.b); n != 0 {
		t.Errorf("topic states = %d after the calls, want 0", n)
	}
}

// F-019: the shared lock helper unlocks when it fails: after a call on an
// existing topic fails on a missing group, the next calls on that topic
// don't block and no state is left.
func TestPendingCallsUnlockOnMissingGroup(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.createTopic(t, "t", broker.SettingsUpdate{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 3 {
			_, err := e.b.Ack(ctx, "t", "missing", broker.AnyAttempt(1))
			wantCode(t, "ack", err, broker.ErrNotFound)
			_, err = e.b.Nack(ctx, broker.NackRequest{Topic: "t", Group: "missing", Items: broker.AnyAttempt(1), DeadLetter: true})
			wantCode(t, "nack", err, broker.ErrNotFound)
			_, err = e.b.Extend(ctx, "t", "missing", broker.AnyAttempt(1))
			wantCode(t, "extend", err, broker.ErrNotFound)
			_, _, err = e.b.ReleaseDeliveries(ctx, "t", "missing", []broker.AckItem{{Offset: 1, DeliveryCount: 1}})
			wantCode(t, "release", err, broker.ErrNotFound)
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("calls on a missing group blocked: the topic lock was not released")
	}
	if n := broker.TopicStates(e.b); n != 0 {
		t.Errorf("topic states = %d, want 0", n)
	}
}

// F-019: each operation's own checks run after authorization and name
// checks and before the item checks, as before the refactor.
func TestPendingCallsCheckOrder(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	tooMany := broker.AnyAttempt(make([]int64, broker.MaxFetchMessages+1)...)
	// A bad name wins over an operation's own check.
	_, err := e.b.Nack(ctx, broker.NackRequest{Topic: "bad name", Group: "g", Delay: -1})
	wantCode(t, "nack bad name", err, broker.ErrInvalidName)
	// The operation's own check wins over the item count.
	_, err = e.b.Nack(ctx, broker.NackRequest{Topic: "t", Group: "g", Delay: -time.Second, Items: tooMany})
	wantCode(t, "nack negative delay", err, broker.ErrInvalidArgument)
	_, _, err = e.b.ReleaseDeliveries(ctx, "t", "g", append(tooMany, broker.AckItem{Offset: 1}))
	wantCode(t, "release count 0", err, broker.ErrInvalidArgument)
	// Item checks come before the topic is looked up.
	_, err = e.b.Ack(ctx, "nope", "g", tooMany)
	wantCode(t, "ack too many", err, broker.ErrLimitExceeded)
	_, err = e.b.Extend(ctx, "nope", "g", []broker.AckItem{{Offset: 1, DeliveryCount: -1}})
	wantCode(t, "extend negative count", err, broker.ErrInvalidArgument)
}

// F-049: ComputeGroupStats is the formula GroupStats reports, including a
// released first delivery (pending with delivery count 0), which is in
// flight and expired once its deadline is not after now.
func TestComputeGroupStats(t *testing.T) {
	now := time.UnixMilli(10_000)
	g := broker.GroupState{Topic: "t", Name: "g", NextOffset: 5, Pending: map[int64]broker.PendingEntry{
		2: {DeliveryCount: 0, Deadline: now},                       // released first delivery: due now
		3: {DeliveryCount: 1, Deadline: now.Add(time.Millisecond)}, // in flight
		4: {DeliveryCount: 2, Deadline: now.Add(-time.Second)},     // expired
	}}
	tests := []struct {
		name   string
		counts broker.TopicCounts
		lag    int64
	}{
		{"messages after the cursor", broker.TopicCounts{FirstOffset: 1, NextOffset: 9, Count: 8}, 4},
		{"cursor at the end", broker.TopicCounts{FirstOffset: 1, NextOffset: 5, Count: 4}, 0},
		{"empty topic", broker.TopicCounts{NextOffset: 9}, 0},
		{"retention passed the cursor", broker.TopicCounts{FirstOffset: 7, NextOffset: 9, Count: 2}, 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := broker.ComputeGroupStats(g, tc.counts, now)
			if st.Pending != 3 || st.Expired != 2 || st.AckFloor != 1 || st.Lag != tc.lag || st.Name != "g" || st.NextOffset != 5 {
				t.Errorf("stats = %+v, want pending 3, expired 2, ack floor 1, lag %d", st, tc.lag)
			}
		})
	}
	empty := broker.ComputeGroupStats(broker.GroupState{Name: "g", NextOffset: 1}, broker.TopicCounts{NextOffset: 1}, now)
	if empty.Pending != 0 || empty.Expired != 0 || empty.Lag != 0 || empty.AckFloor != 0 {
		t.Errorf("empty group stats = %+v", empty)
	}
}

// F-049: GroupStats reports what ComputeGroupStats derives from the
// store's state, with a released first delivery counted.
func TestGroupStatsMatchesComputeGroupStats(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.publish(t, "t", "1", "2", "3")
	ds := e.fetch(t, "t", "g", 2)
	if _, _, err := e.b.ReleaseDeliveries(ctx, "t", "g", []broker.AckItem{{Offset: ds[0].Offset, DeliveryCount: ds[0].DeliveryCount}}); err != nil {
		t.Fatal(err)
	}
	g, err := e.mem.GetGroup(ctx, "t", "g")
	if err != nil {
		t.Fatal(err)
	}
	if g.Pending[ds[0].Offset].DeliveryCount != 0 {
		t.Fatalf("released entry = %+v, want delivery count 0", g.Pending[ds[0].Offset])
	}
	counts, err := e.mem.Counts(ctx, "t")
	if err != nil {
		t.Fatal(err)
	}
	want := broker.ComputeGroupStats(g, counts, e.clk.Now())
	got := e.groupStats(t, "t", "g")
	if got.Pending != want.Pending || got.Expired != want.Expired || got.Lag != want.Lag || got.AckFloor != want.AckFloor {
		t.Fatalf("GroupStats = %+v, ComputeGroupStats = %+v", got, want)
	}
	if got.Pending != 2 || got.Expired != 1 || got.Lag != 1 {
		t.Errorf("GroupStats = %+v, want pending 2, expired 1 (the released one), lag 1", got)
	}
}

// testOptionsWith returns testOptions changed by mutate, for a second
// broker over an env's store.
func testOptionsWith(mutate ...func(*broker.Options)) broker.Options {
	o := testOptions()
	for _, m := range mutate {
		m(&o)
	}
	o.Logger = nil
	return o
}
