package broker_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/store/memory"
	"github.com/hop-/goi/internal/testutil"
)

// R-17: topic and group names.
func TestR17Names(t *testing.T) {
	tests := []struct {
		name string
		ok   bool
	}{
		{"a", true},
		{"A9._-z", true},
		{"0topic", true},
		{"orders.dlq", true}, // a valid name; only creation is refused
		{strings.Repeat("a", 200), true},
		{strings.Repeat("a", 201), false},
		{"", false},
		{".a", false},
		{"-a", false},
		{"_a", false},
		{"a b", false},
		{"a/b", false},
		{"ä", false},
		{"a\n", false},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprintf("%.20q", tc.name), func(t *testing.T) {
			for _, kind := range []string{"topic", "group"} {
				err := broker.ValidateName(kind, tc.name)
				if tc.ok && err != nil {
					t.Errorf("%s: %v", kind, err)
				}
				if !tc.ok {
					wantCode(t, kind, err, broker.ErrInvalidName)
					if err != nil && !strings.Contains(err.Error(), kind) {
						t.Errorf("error %q doesn't name the %s", err, kind)
					}
				}
			}
		})
	}
	if broker.MaxNameLength != 200 {
		t.Errorf("MaxNameLength = %d", broker.MaxNameLength)
	}
}

// R-17: names ending in .dlq can't be created directly, but appear through
// R-8 and are read and consumed like any topic.
func TestR17DLQNames(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	_, err := e.b.CreateTopic(ctx, "x.dlq", broker.SettingsUpdate{})
	wantCode(t, "CreateTopic(x.dlq)", err, broker.ErrInvalidName)
	_, err = e.b.CreateTopic(ctx, "bad name", broker.SettingsUpdate{})
	wantCode(t, "CreateTopic(bad name)", err, broker.ErrInvalidName)

	// R-18: publishing never auto-creates a DLQ.
	_, err = e.b.Publish(ctx, "x.dlq", []broker.NewMessage{{Payload: []byte("p")}})
	wantCode(t, "Publish(x.dlq) missing", err, broker.ErrNotFound)

	e.publish(t, "x", "1")
	e.fetch(t, "x", "g", 1)
	if _, err := e.b.Nack(ctx, broker.NackRequest{Topic: "x", Group: "g", Items: broker.AnyAttempt(1), DeadLetter: true}); err != nil {
		t.Fatal(err)
	}
	// An existing DLQ accepts publishes and fetches.
	e.publish(t, "x.dlq", "manual")
	eqOffsets(t, "fetch x.dlq", offsets(e.fetch(t, "x.dlq", "g", 10)), []int64{1, 2})

	if !broker.IsDLQ("x.dlq") || broker.IsDLQ("x") || broker.IsDLQ("dlq") || broker.DLQName("x") != "x.dlq" {
		t.Error("IsDLQ/DLQName")
	}
}

// R-18: publish auto-creates a missing topic with default settings when
// AutoCreateTopics is on, and fails not_found otherwise; fetch never
// creates.
func TestR18AutoCreate(t *testing.T) {
	ctx := context.Background()
	t.Run("on", func(t *testing.T) {
		e := newEnv(t)
		offs := e.publish(t, "new", "1", "2")
		eqOffsets(t, "offsets", offs, []int64{1, 2})
		if st := e.topicStats(t, "new"); st.Settings != testOptions().Defaults {
			t.Errorf("auto-created settings = %+v", st.Settings)
		}
	})
	t.Run("off", func(t *testing.T) {
		e := newEnv(t, func(o *broker.Options) { o.AutoCreateTopics = false })
		_, err := e.b.Publish(ctx, "new", []broker.NewMessage{{Payload: []byte("x")}})
		wantCode(t, "Publish", err, broker.ErrNotFound)
		if _, err := e.b.TopicStats(ctx, "new"); !errors.Is(err, broker.ErrNotFound) {
			t.Errorf("topic created with auto-create off: %v", err)
		}
		e.createTopic(t, "new", broker.SettingsUpdate{})
		e.publish(t, "new", "x")
	})
	t.Run("fetch never creates", func(t *testing.T) {
		e := newEnv(t)
		for _, wait := range []time.Duration{0, time.Second} {
			_, err := e.b.Fetch(ctx, broker.FetchRequest{Topic: "missing", Group: "g", Wait: wait})
			wantCode(t, "Fetch", err, broker.ErrNotFound)
		}
		if _, err := e.b.TopicStats(ctx, "missing"); !errors.Is(err, broker.ErrNotFound) {
			t.Errorf("fetch created the topic: %v", err)
		}
	})
	t.Run("already_exists from a racing create is tolerated", func(t *testing.T) {
		e := newEnv(t)
		e.store.failOn("CreateTopic", fmt.Errorf("lost a race: %w", broker.ErrAlreadyExists))
		if _, err := e.b.Publish(ctx, "raced", []broker.NewMessage{{Payload: []byte("x")}}); !errors.Is(err, broker.ErrNotFound) {
			// The spy refused the create, so the append finds no topic.
			t.Errorf("Publish after a lost create race: %v", err)
		}
	})
	// F-021: Publish appends first; only an append that finds no topic
	// leads to the create and one more append. GetTopic isn't called.
	t.Run("appends first", func(t *testing.T) {
		e := newEnv(t)
		e.createTopic(t, "there", broker.SettingsUpdate{})
		e.store.methodCalls()
		e.publish(t, "there", "x")
		if got := e.store.methodCalls(); got["Append"] != 1 || got["GetTopic"] != 0 || got["CreateTopic"] != 0 {
			t.Errorf("publish to an existing topic: store calls %v, want one Append", got)
		}
		e.publish(t, "fresh", "x")
		if got := e.store.methodCalls(); got["Append"] != 2 || got["CreateTopic"] != 1 || got["GetTopic"] != 0 {
			t.Errorf("publish to a missing topic: store calls %v, want Append, CreateTopic, Append", got)
		}
	})
	t.Run("store errors", func(t *testing.T) {
		for _, method := range []string{"CreateTopic", "Append"} {
			t.Run(method, func(t *testing.T) {
				e := newEnv(t)
				e.store.failOn(method, broker.ErrUnavailable)
				_, err := e.b.Publish(ctx, "t", []broker.NewMessage{{Payload: []byte("x")}})
				wantCode(t, "Publish", err, broker.ErrUnavailable)
			})
		}
	})
}

// R-20: message and batch limits.
func TestR20PublishLimits(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, func(o *broker.Options) { o.MaxMessageBytes = 10 })
	msg := func(n int) broker.NewMessage { return broker.NewMessage{Payload: make([]byte, n)} }
	batch := func(count, size int) []broker.NewMessage {
		out := make([]broker.NewMessage, count)
		for i := range out {
			out[i] = msg(size)
		}
		return out
	}
	tests := []struct {
		name string
		msgs []broker.NewMessage
		want error // nil: accepted
	}{
		{"message at the limit", []broker.NewMessage{msg(10)}, nil},
		{"message over the limit", []broker.NewMessage{msg(11)}, broker.ErrLimitExceeded},
		{"headers count", []broker.NewMessage{{Headers: map[string]string{"kk": "vv"}, Payload: make([]byte, 7)}}, broker.ErrLimitExceeded},
		{"headers at the limit", []broker.NewMessage{{Headers: map[string]string{"kk": "vv"}, Payload: make([]byte, 6)}}, nil},
		{"batch at 4x", batch(4, 10), nil},
		{"batch over 4x", batch(5, 9), broker.ErrLimitExceeded},
		{"1000 messages", batch(1000, 0), nil},
		{"1001 messages", batch(1001, 0), broker.ErrLimitExceeded},
		{"empty batch", nil, broker.ErrInvalidArgument},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			offs, err := e.b.Publish(ctx, "t", tc.msgs)
			if tc.want == nil {
				if err != nil || len(offs) != len(tc.msgs) {
					t.Errorf("Publish = %d offsets, %v", len(offs), err)
				}
				return
			}
			wantCode(t, "Publish", err, tc.want)
		})
	}
	_, err := e.b.Publish(ctx, "-bad", batch(1, 1))
	wantCode(t, "bad name", err, broker.ErrInvalidName)

	m := broker.NewMessage{Headers: map[string]string{"a": "bc"}, Payload: []byte("xyz")}
	if m.Size() != 6 || (broker.Message{Headers: m.Headers, Payload: m.Payload}).Size() != 6 {
		t.Errorf("Size = %d", m.Size())
	}
}

// R-21: fetch max 1–1,000 (default 1), results bounded by MAX_FETCH_BYTES
// with at least one message.
func TestR21FetchBounds(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, func(o *broker.Options) { o.MaxFetchBytes = 10 })
	e.publish(t, "t", "aaaa", "bbbb", "cccc", strings.Repeat("x", 30), "d")
	tests := []struct {
		name  string
		group string
		limit int
		want  []int64
	}{
		{"max 0 is 1", "g0", 0, []int64{1}},
		{"byte budget", "g1", 100, []int64{1, 2}},
		{"max", "g2", 1, []int64{1}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			eqOffsets(t, "fetch", offsets(e.fetch(t, "t", tc.group, tc.limit)), tc.want)
		})
	}
	t.Run("one message over the budget still comes", func(t *testing.T) {
		if _, err := e.b.ResetGroup(ctx, "t", "big", broker.ResetTarget{Kind: broker.ResetOffset, Offset: 4}); err != nil {
			t.Fatal(err)
		}
		eqOffsets(t, "fetch", offsets(e.fetch(t, "t", "big", 10)), []int64{4})
		eqOffsets(t, "then", offsets(e.fetch(t, "t", "big", 10)), []int64{5})
	})
	t.Run("max 1000", func(t *testing.T) {
		e := newEnv(t)
		batch := make([]broker.NewMessage, 1000)
		for i := range batch {
			batch[i] = broker.NewMessage{Payload: []byte("x")}
		}
		for range 2 {
			if _, err := e.b.Publish(ctx, "t", batch); err != nil {
				t.Fatal(err)
			}
		}
		if n := len(e.fetch(t, "t", "g", 1000)); n != 1000 {
			t.Errorf("fetched %d", n)
		}
	})
	t.Run("invalid", func(t *testing.T) {
		tests := []struct {
			name string
			req  broker.FetchRequest
			want error
		}{
			{"max 1001", broker.FetchRequest{Topic: "t", Group: "g", Max: 1001}, broker.ErrInvalidArgument},
			{"max -1", broker.FetchRequest{Topic: "t", Group: "g", Max: -1}, broker.ErrInvalidArgument},
			{"negative wait", broker.FetchRequest{Topic: "t", Group: "g", Wait: -time.Second}, broker.ErrInvalidArgument},
			{"unknown start", broker.FetchRequest{Topic: "t", Group: "g", Start: broker.Start(7)}, broker.ErrInvalidArgument},
			{"bad topic", broker.FetchRequest{Topic: "", Group: "g"}, broker.ErrInvalidName},
			{"bad group", broker.FetchRequest{Topic: "t", Group: "g!"}, broker.ErrInvalidName},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				_, err := e.b.Fetch(ctx, tc.req)
				wantCode(t, "Fetch", err, tc.want)
			})
		}
	})
	t.Run("store errors", func(t *testing.T) {
		for _, method := range []string{"GetOrCreateGroup", "ReadRange", "ReadMessages"} {
			t.Run(method, func(t *testing.T) {
				e := newEnv(t)
				e.publish(t, "t", "1", "2")
				e.fetch(t, "t", "g", 1)
				e.clk.Advance(time.Minute) // offset 1 expired: ReadMessages runs
				e.store.failOn(method, broker.ErrUnavailable)
				_, err := e.b.Fetch(ctx, broker.FetchRequest{Topic: "t", Group: "g", Max: 10})
				wantCode(t, "Fetch", err, broker.ErrUnavailable)
			})
		}
	})
}

// Ack, Nack and Extend report store failures.
func TestUpdatePendingStoreErrors(t *testing.T) {
	ctx := context.Background()
	for _, method := range []string{"GetTopic", "GetGroup", "ApplyGroupChange", "ReadMessages"} {
		t.Run(method, func(t *testing.T) {
			e := newEnv(t)
			e.publish(t, "t", "1")
			e.fetch(t, "t", "g", 1)
			e.store.failOn(method, broker.ErrUnavailable)
			var errs []error
			if method != "ReadMessages" { // only a dead-letter nack reads messages
				_, err := e.b.Ack(ctx, "t", "g", broker.AnyAttempt(1))
				errs = append(errs, err)
				_, err = e.b.Extend(ctx, "t", "g", broker.AnyAttempt(1))
				errs = append(errs, err)
			}
			_, err := e.b.Nack(ctx, broker.NackRequest{Topic: "t", Group: "g", Items: broker.AnyAttempt(1), DeadLetter: true})
			errs = append(errs, err)
			for i, err := range errs {
				wantCode(t, fmt.Sprint("call ", i), err, broker.ErrUnavailable)
			}
			e.store.failOn(method, nil)
			if st := e.groupStats(t, "t", "g"); st.Pending != 1 {
				t.Errorf("pending = %d after failed calls, want 1", st.Pending)
			}
		})
	}
}

func TestNewValidatesOptions(t *testing.T) {
	store := memory.New()
	clk := testutil.NewFakeClock(t0)
	tests := []struct {
		name   string
		store  broker.Store
		mutate func(*broker.Options)
	}{
		{"nil store", nil, func(*broker.Options) {}},
		{"ack_wait 0", store, func(o *broker.Options) { o.Defaults.AckWait = 0 }},
		{"negative max_deliver", store, func(o *broker.Options) { o.Defaults.MaxDeliver = -1 }},
		{"retention interval 0", store, func(o *broker.Options) { o.RetentionInterval = 0 }},
		{"max message bytes 0", store, func(o *broker.Options) { o.MaxMessageBytes = 0 }},
		{"max fetch bytes negative", store, func(o *broker.Options) { o.MaxFetchBytes = -1 }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			o := broker.DefaultOptions()
			tc.mutate(&o)
			b, err := broker.New(tc.store, clk, nil, o)
			if b != nil || !errors.Is(err, broker.ErrInvalidArgument) {
				t.Errorf("New = %v, %v; want ErrInvalidArgument", b, err)
			}
		})
	}
	t.Run("several problems are all reported", func(t *testing.T) {
		o := broker.DefaultOptions()
		o.RetentionInterval, o.MaxMessageBytes = 0, 0
		_, err := broker.New(store, clk, nil, o)
		if err == nil || !strings.Contains(err.Error(), "retention") || !strings.Contains(err.Error(), "message bytes") {
			t.Errorf("New = %v", err)
		}
	})
	t.Run("nil clock, authorizer and logger", func(t *testing.T) {
		b, err := broker.New(store, nil, nil, broker.DefaultOptions())
		if err != nil {
			t.Fatal(err)
		}
		before := time.Now().Truncate(time.Millisecond)
		offs, err := b.Publish(context.Background(), "t", []broker.NewMessage{{Payload: []byte("x")}})
		if err != nil || len(offs) != 1 {
			t.Fatalf("Publish = %v, %v", offs, err)
		}
		msgs, err := b.Peek(context.Background(), "t", 0, 1, 0)
		if err != nil || len(msgs) != 1 {
			t.Fatal(err)
		}
		if at := msgs[0].PublishedAt; at.Before(before) || at.After(time.Now()) {
			t.Errorf("published_at %v is not the real time", at)
		}
	})
}

func TestDefaultOptions(t *testing.T) {
	o := broker.DefaultOptions()
	want := broker.Options{
		Defaults:          broker.TopicSettings{MaxAge: 168 * time.Hour, MaxMessages: 0, AckWait: 30 * time.Second, MaxDeliver: 5},
		AutoCreateTopics:  true,
		RetentionInterval: time.Minute,
		MaxMessageBytes:   1 << 20,
		MaxFetchBytes:     4 << 20,
	}
	if o != want {
		t.Errorf("DefaultOptions = %+v, want %+v", o, want)
	}
	if broker.MaxWait != 30*time.Second || broker.MaxBatchSize != 1000 || broker.MaxFetchMessages != 1000 {
		t.Error("limit constants differ from the spec")
	}
	if broker.MinAckWait != time.Second || broker.MaxAckWait != 12*time.Hour {
		t.Error("ack_wait bounds differ from the spec")
	}
}

func TestCode(t *testing.T) {
	tests := []struct {
		err  error
		want string
	}{
		{nil, ""},
		{broker.ErrNotFound, broker.CodeNotFound},
		{fmt.Errorf("fetch: topic %q %w", "x", broker.ErrNotFound), "not_found"},
		{fmt.Errorf("x: %w", broker.ErrAlreadyExists), "already_exists"},
		{fmt.Errorf("x: %w", broker.ErrInvalidName), "invalid_name"},
		{fmt.Errorf("x: %w", broker.ErrInvalidArgument), "invalid_argument"},
		{fmt.Errorf("x: %w", broker.ErrLimitExceeded), "limit_exceeded"},
		{fmt.Errorf("x: %w", broker.ErrPermissionDenied), "permission_denied"},
		{fmt.Errorf("x: %w", broker.ErrUnavailable), "unavailable"},
		{fmt.Errorf("x: %w", context.Canceled), "cancelled"},
		{fmt.Errorf("x: %w", context.DeadlineExceeded), "cancelled"},
		{fmt.Errorf("x: %w", broker.ErrInternal), "internal"},
		{errors.New("something else"), "internal"},
	}
	for _, tc := range tests {
		t.Run(tc.want, func(t *testing.T) {
			if got := broker.Code(tc.err); got != tc.want {
				t.Errorf("Code(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}

func TestAckFloorAndInfo(t *testing.T) {
	tests := []struct {
		name    string
		next    int64
		pending []int64
		want    int64
	}{
		{"nothing delivered", 1, nil, 0},
		{"all done", 5, nil, 4},
		{"lowest pending", 9, []int64{7, 3, 8}, 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := broker.GroupState{Topic: "t", Name: "g", NextOffset: tc.next, Pending: map[int64]broker.PendingEntry{}}
			for _, off := range tc.pending {
				g.Pending[off] = broker.PendingEntry{}
			}
			if got := g.AckFloor(); got != tc.want {
				t.Errorf("AckFloor = %d, want %d", got, tc.want)
			}
			if info := g.Info(); info.NextOffset != tc.next || info.Topic != "t" || info.Name != "g" {
				t.Errorf("Info = %+v", info)
			}
		})
	}
}

func TestSystemClock(t *testing.T) {
	var c broker.SystemClock
	before := time.Now()
	if now := c.Now(); now.Before(before) {
		t.Errorf("Now = %v", now)
	}
	select {
	case <-c.After(time.Millisecond):
	case <-time.After(5 * time.Second):
		t.Fatal("After did not fire")
	}
	var _ broker.Clock = testutil.NewFakeClock(t0) // the fake satisfies Clock
}
