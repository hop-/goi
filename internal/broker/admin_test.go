package broker_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/hop-/goi/internal/broker"
)

// R-14: purge deletes every message and resets every group to the topic's
// next offset with nothing pending.
func TestR14Purge(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.publish(t, "t", "1", "2", "3")
	e.fetch(t, "t", "a", 2)
	e.fetch(t, "t", "b", 1)
	if err := e.b.PurgeTopic(ctx, "t"); err != nil {
		t.Fatal(err)
	}
	st := e.topicStats(t, "t")
	if st.Count != 0 || st.Bytes != 0 || st.FirstOffset != 0 || st.NextOffset != 4 {
		t.Errorf("topic after purge: %+v", st.TopicCounts)
	}
	for _, g := range []string{"a", "b"} {
		gs := e.groupStats(t, "t", g)
		if gs.NextOffset != 4 || gs.Pending != 0 || gs.Lag != 0 || gs.AckFloor != 3 {
			t.Errorf("group %s after purge: %+v", g, gs)
		}
	}
	e.clk.Advance(time.Hour)
	eqOffsets(t, "nothing to redeliver", offsets(e.fetch(t, "t", "a", 10)), nil)
	e.publish(t, "t", "4")
	eqOffsets(t, "new message", offsets(e.fetch(t, "t", "a", 10)), []int64{4})

	wantCode(t, "purge missing", e.b.PurgeTopic(ctx, "nope"), broker.ErrNotFound)
	wantCode(t, "purge bad name", e.b.PurgeTopic(ctx, ""), broker.ErrInvalidName)
}

// R-15: reset to earliest, latest, an offset or a time sets next_offset
// and clears pending; it creates a missing group.
func TestR15Reset(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name   string
		target broker.ResetTarget
		want   int64 // next_offset
	}{
		{"earliest", broker.ResetTarget{Kind: broker.ResetEarliest}, 1},
		{"latest", broker.ResetTarget{Kind: broker.ResetLatest}, 4},
		{"offset", broker.ResetTarget{Kind: broker.ResetOffset, Offset: 2}, 2},
		{"offset = next offset", broker.ResetTarget{Kind: broker.ResetOffset, Offset: 4}, 4},
		{"time", broker.ResetTarget{Kind: broker.ResetTime, Time: t0.Add(time.Minute)}, 2},
		{"time between messages", broker.ResetTarget{Kind: broker.ResetTime, Time: t0.Add(30 * time.Second)}, 2},
		{"time before all", broker.ResetTarget{Kind: broker.ResetTime, Time: t0.Add(-time.Hour)}, 1},
		{"time after all", broker.ResetTarget{Kind: broker.ResetTime, Time: t0.Add(time.Hour)}, 4},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			for i := range 3 { // published at t0, t0+1m, t0+2m
				e.publish(t, "t", "m")
				if i < 2 {
					e.clk.Advance(time.Minute)
				}
			}
			e.fetch(t, "t", "g", 3)
			info, err := e.b.ResetGroup(ctx, "t", "g", tc.target)
			if err != nil {
				t.Fatal(err)
			}
			if info.NextOffset != tc.want || info.Topic != "t" || info.Name != "g" {
				t.Errorf("ResetGroup = %+v, want next_offset %d", info, tc.want)
			}
			if gs := e.groupStats(t, "t", "g"); gs.Pending != 0 || gs.NextOffset != tc.want {
				t.Errorf("group after reset: %+v", gs)
			}
			// A missing group is created at the target.
			info, err = e.b.ResetGroup(ctx, "t", "fresh", tc.target)
			if err != nil || info.NextOffset != tc.want {
				t.Errorf("reset of a missing group = %+v, %v", info, err)
			}
		})
	}
	t.Run("errors", func(t *testing.T) {
		e := newEnv(t)
		e.publish(t, "t", "1")
		errTests := []struct {
			name         string
			topic, group string
			target       broker.ResetTarget
			want         error
		}{
			{"offset 0", "t", "g", broker.ResetTarget{Kind: broker.ResetOffset}, broker.ErrInvalidArgument},
			{"offset past next", "t", "g", broker.ResetTarget{Kind: broker.ResetOffset, Offset: 3}, broker.ErrInvalidArgument},
			{"unknown kind", "t", "g", broker.ResetTarget{Kind: broker.ResetKind(99)}, broker.ErrInvalidArgument},
			{"missing topic", "nope", "g", broker.ResetTarget{}, broker.ErrNotFound},
			{"bad group", "t", "", broker.ResetTarget{}, broker.ErrInvalidName},
			{"bad topic", ".t", "g", broker.ResetTarget{}, broker.ErrInvalidName},
		}
		for _, tc := range errTests {
			t.Run(tc.name, func(t *testing.T) {
				_, err := e.b.ResetGroup(ctx, tc.topic, tc.group, tc.target)
				wantCode(t, "ResetGroup", err, tc.want)
			})
		}
	})
}

// R-16: replay moves the oldest DLQ messages back as new messages, with
// the original headers restored, goi-dlq-* dropped and goi-replayed-from
// added, deleting them from the DLQ.
func TestR16ReplayDLQ(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	msgs := []broker.NewMessage{
		{Headers: map[string]string{"k": "1"}, Payload: []byte("a")},
		{Headers: map[string]string{"k": "2"}, Payload: []byte("b")},
		{Payload: []byte("c")},
	}
	if _, err := e.b.Publish(ctx, "t", msgs); err != nil {
		t.Fatal(err)
	}
	e.fetch(t, "t", "g", 3)
	if _, err := e.b.Nack(ctx, broker.NackRequest{Topic: "t", Group: "g", Items: broker.AnyAttempt(1, 2, 3), DeadLetter: true}); err != nil {
		t.Fatal(err)
	}
	// A DLQ consumer has one of them in flight.
	e.fetch(t, "t.dlq", "d", 1)
	e.clk.Advance(time.Minute)

	n, err := e.b.ReplayDLQ(ctx, "t", 2)
	if err != nil || n != 2 {
		t.Fatalf("ReplayDLQ(2) = %d, %v", n, err)
	}
	all := e.peekAll(t, "t")
	eqOffsets(t, "topic offsets", msgOffsets(all), []int64{1, 2, 3, 4, 5})
	for i, want := range []struct {
		payload, k, from string
	}{{"a", "1", "t.dlq:1"}, {"b", "2", "t.dlq:2"}} {
		m := all[3+i]
		if string(m.Payload) != want.payload || m.Headers["k"] != want.k || m.Headers[broker.HeaderReplayedFrom] != want.from {
			t.Errorf("replayed %d = %q %v", m.Offset, m.Payload, m.Headers)
		}
		if len(m.Headers) != 2 {
			t.Errorf("replayed %d keeps extra headers: %v", m.Offset, m.Headers)
		}
		if !m.PublishedAt.Equal(e.clk.Now()) {
			t.Errorf("replayed %d published_at = %v, want now", m.Offset, m.PublishedAt)
		}
	}
	if got := payloads(e.peekAll(t, "t.dlq")); len(got) != 1 || got[0] != "c" {
		t.Errorf("dlq after replay = %v", got)
	}
	if gs := e.groupStats(t, "t.dlq", "d"); gs.Pending != 0 || gs.NextOffset != 3 {
		t.Errorf("dlq group after replay: %+v", gs)
	}
	// The group sees the replayed messages as new ones.
	eqOffsets(t, "group fetch", offsets(e.fetch(t, "t", "g", 10)), []int64{4, 5})

	n, err = e.b.ReplayDLQ(ctx, "t", 0) // 0 = up to 1000
	if err != nil || n != 1 {
		t.Errorf("ReplayDLQ(0) = %d, %v", n, err)
	}
	if m := e.peekAll(t, "t"); len(m) != 6 || len(m[5].Headers) != 1 {
		t.Errorf("replayed message without headers: %+v", m[len(m)-1])
	}
	n, err = e.b.ReplayDLQ(ctx, "t", 0)
	if err != nil || n != 0 {
		t.Errorf("ReplayDLQ of an empty dlq = %d, %v", n, err)
	}

	t.Run("errors", func(t *testing.T) {
		tests := []struct {
			name  string
			topic string
			limit int
			want  error
		}{
			{"dlq name", "t.dlq", 1, broker.ErrInvalidName},
			{"bad name", "", 1, broker.ErrInvalidName},
			{"limit too big", "t", broker.MaxFetchMessages + 1, broker.ErrInvalidArgument},
			{"negative limit", "t", -1, broker.ErrInvalidArgument},
			{"no dlq", "other", 1, broker.ErrNotFound},
		}
		e.publish(t, "other", "x")
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				_, err := e.b.ReplayDLQ(ctx, tc.topic, tc.limit)
				wantCode(t, "ReplayDLQ", err, tc.want)
			})
		}
	})
}

// R-22: delete topic removes the topic, its messages, groups and pending
// state, but not its DLQ.
func TestR22DeleteTopicKeepsDLQ(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.publish(t, "t", "1", "2")
	e.fetch(t, "t", "g", 2)
	if _, err := e.b.Nack(ctx, broker.NackRequest{Topic: "t", Group: "g", Items: broker.AnyAttempt(1), DeadLetter: true}); err != nil {
		t.Fatal(err)
	}
	if err := e.b.DeleteTopic(ctx, "t"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.b.TopicStats(ctx, "t"); !errors.Is(err, broker.ErrNotFound) {
		t.Errorf("TopicStats after delete: %v", err)
	}
	if _, err := e.b.GroupStats(ctx, "t", "g"); !errors.Is(err, broker.ErrNotFound) {
		t.Errorf("GroupStats after delete: %v", err)
	}
	if len(e.peekAll(t, "t.dlq")) != 1 {
		t.Error("the dlq lost its message")
	}
	// Re-created, the topic starts empty, with no groups.
	e.publish(t, "t", "new")
	st := e.topicStats(t, "t")
	if st.NextOffset != 2 || st.Count != 1 || len(st.Groups) != 0 {
		t.Errorf("re-created topic: %+v", st)
	}
	eqOffsets(t, "fetch from a re-created topic", offsets(e.fetch(t, "t", "g", 10)), []int64{1})

	// The DLQ is deleted separately.
	if err := e.b.DeleteTopic(ctx, "t.dlq"); err != nil {
		t.Errorf("DeleteTopic(t.dlq): %v", err)
	}
	wantCode(t, "delete missing", e.b.DeleteTopic(ctx, "t.dlq"), broker.ErrNotFound)
}

// R-19: topic settings, their bounds and partial updates.
func TestR19TopicSettings(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, func(o *broker.Options) {
		o.Defaults = broker.TopicSettings{MaxAge: time.Hour, MaxMessages: 0, AckWait: 30 * time.Second, MaxDeliver: 5}
	})
	t.Run("defaults", func(t *testing.T) {
		info := e.createTopic(t, "d", broker.SettingsUpdate{})
		want := broker.TopicSettings{MaxAge: time.Hour, AckWait: 30 * time.Second, MaxDeliver: 5}
		if info.Settings != want || info.Name != "d" || !info.CreatedAt.Equal(t0) {
			t.Errorf("CreateTopic = %+v", info)
		}
	})
	t.Run("bounds", func(t *testing.T) {
		tests := []struct {
			name string
			upd  broker.SettingsUpdate
			ok   bool
		}{
			{"ack_wait 1s", broker.SettingsUpdate{AckWait: ptr(time.Second)}, true},
			{"ack_wait 12h", broker.SettingsUpdate{AckWait: ptr(12 * time.Hour)}, true},
			{"ack_wait below 1s", broker.SettingsUpdate{AckWait: ptr(999 * time.Millisecond)}, false},
			{"ack_wait above 12h", broker.SettingsUpdate{AckWait: ptr(12*time.Hour + time.Millisecond)}, false},
			{"max_age 0", broker.SettingsUpdate{MaxAge: ptr(time.Duration(0))}, true},
			{"max_age negative", broker.SettingsUpdate{MaxAge: ptr(-time.Second)}, false},
			{"max_messages negative", broker.SettingsUpdate{MaxMessages: ptr(int64(-1))}, false},
			{"max_messages 5", broker.SettingsUpdate{MaxMessages: ptr(int64(5))}, true},
			{"max_deliver 0", broker.SettingsUpdate{MaxDeliver: ptr(0)}, true},
			{"max_deliver negative", broker.SettingsUpdate{MaxDeliver: ptr(-1)}, false},
		}
		for i, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				name := "b" + string(rune('a'+i))
				_, err := e.b.CreateTopic(ctx, name, tc.upd)
				if tc.ok && err != nil {
					t.Errorf("CreateTopic: %v", err)
				}
				if !tc.ok {
					wantCode(t, "CreateTopic", err, broker.ErrInvalidArgument)
				}
				_, err = e.b.UpdateTopic(ctx, "d", tc.upd)
				if tc.ok && err != nil {
					t.Errorf("UpdateTopic: %v", err)
				}
				if !tc.ok {
					wantCode(t, "UpdateTopic", err, broker.ErrInvalidArgument)
				}
			})
		}
	})
	t.Run("partial update keeps the rest", func(t *testing.T) {
		e.createTopic(t, "p", broker.SettingsUpdate{MaxMessages: ptr(int64(7))})
		info, err := e.b.UpdateTopic(ctx, "p", broker.SettingsUpdate{AckWait: ptr(time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		want := broker.TopicSettings{MaxAge: time.Hour, MaxMessages: 7, AckWait: time.Minute, MaxDeliver: 5}
		if info.Settings != want {
			t.Errorf("settings = %+v, want %+v", info.Settings, want)
		}
		if st := e.topicStats(t, "p"); st.Settings != want {
			t.Errorf("stored settings = %+v", st.Settings)
		}
	})
	t.Run("dlq max_deliver stays 0", func(t *testing.T) {
		e.publish(t, "q", "1")
		e.fetch(t, "q", "g", 1)
		if _, err := e.b.Nack(ctx, broker.NackRequest{Topic: "q", Group: "g", Items: broker.AnyAttempt(1), DeadLetter: true}); err != nil {
			t.Fatal(err)
		}
		_, err := e.b.UpdateTopic(ctx, "q.dlq", broker.SettingsUpdate{MaxDeliver: ptr(3)})
		wantCode(t, "max_deliver 3 on a dlq", err, broker.ErrInvalidArgument)
		info, err := e.b.UpdateTopic(ctx, "q.dlq", broker.SettingsUpdate{MaxDeliver: ptr(0), AckWait: ptr(time.Minute)})
		if err != nil || info.Settings.MaxDeliver != 0 || info.Settings.AckWait != time.Minute {
			t.Errorf("update of a dlq = %+v, %v", info, err)
		}
	})
	t.Run("errors", func(t *testing.T) {
		_, err := e.b.CreateTopic(ctx, "d", broker.SettingsUpdate{})
		wantCode(t, "duplicate", err, broker.ErrAlreadyExists)
		_, err = e.b.UpdateTopic(ctx, "missing", broker.SettingsUpdate{})
		wantCode(t, "update missing", err, broker.ErrNotFound)
		_, err = e.b.UpdateTopic(ctx, "bad name", broker.SettingsUpdate{})
		wantCode(t, "update bad name", err, broker.ErrInvalidName)
	})
}

func TestDeleteGroup(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.publish(t, "t", "1")
	e.fetch(t, "t", "g", 1)
	e.fetch(t, "t", "h", 1)
	if err := e.b.DeleteGroup(ctx, "t", "g"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.b.GroupStats(ctx, "t", "g"); !errors.Is(err, broker.ErrNotFound) {
		t.Errorf("GroupStats after delete: %v", err)
	}
	if st := e.topicStats(t, "t"); !slices.Equal(st.Groups, []string{"h"}) {
		t.Errorf("groups = %v", st.Groups)
	}
	// A new group of the same name starts over (R-9).
	eqOffsets(t, "re-created group", offsets(e.fetch(t, "t", "g", 10)), []int64{1})
	wantCode(t, "delete missing", e.b.DeleteGroup(ctx, "t", "nope"), broker.ErrNotFound)
	wantCode(t, "bad name", e.b.DeleteGroup(ctx, "t", "a/b"), broker.ErrInvalidName)
}

// Peek reads without touching any group, from an offset, bounded by max and
// MAX_FETCH_BYTES (R-21).
func TestPeek(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, func(o *broker.Options) { o.MaxFetchBytes = 5 })
	e.publish(t, "t", "a", "b", "c", "d", "e", "f", "gggggggg")
	tests := []struct {
		name  string
		from  int64
		limit int
		want  []int64
	}{
		{"from 0 is the earliest; max 0 is 1", 0, 0, []int64{1}},
		{"from an offset", 3, 2, []int64{3, 4}},
		{"byte budget", 1, 100, []int64{1, 2, 3, 4, 5}},
		{"at least one message over the budget", 7, 10, []int64{7}},
		{"past the end", 99, 10, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			msgs, err := e.b.Peek(ctx, "t", tc.from, tc.limit, 0)
			if err != nil {
				t.Fatal(err)
			}
			eqOffsets(t, "peek", msgOffsets(msgs), tc.want)
		})
	}
	if gs, err := e.b.ListGroups(ctx, "t"); err != nil || len(gs) != 0 {
		t.Errorf("groups after peek = %+v, %v", gs, err)
	}
	errTests := []struct {
		name  string
		topic string
		from  int64
		limit int
		want  error
	}{
		{"max too big", "t", 0, broker.MaxFetchMessages + 1, broker.ErrInvalidArgument},
		{"negative max", "t", 0, -1, broker.ErrInvalidArgument},
		{"negative from", "t", -1, 1, broker.ErrInvalidArgument},
		{"missing topic", "nope", 0, 1, broker.ErrNotFound},
		{"bad name", "", 0, 1, broker.ErrInvalidName},
	}
	for _, tc := range errTests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := e.b.Peek(ctx, tc.topic, tc.from, tc.limit, 0)
			wantCode(t, "Peek", err, tc.want)
		})
	}
}

func TestListTopicsAndTopicStats(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.createTopic(t, "zeta", broker.SettingsUpdate{})
	e.clk.Advance(time.Second)
	if _, err := e.b.Publish(ctx, "alpha", []broker.NewMessage{
		{Headers: map[string]string{"ab": "cd"}, Payload: []byte("123")},
		{Payload: []byte("45")},
	}); err != nil {
		t.Fatal(err)
	}
	topics, err := e.b.ListTopics(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(topics) != 2 || topics[0].Name != "alpha" || topics[1].Name != "zeta" {
		t.Fatalf("ListTopics = %+v", topics)
	}
	if !topics[0].CreatedAt.Equal(t0.Add(time.Second)) || topics[0].Settings != testOptions().Defaults {
		t.Errorf("alpha = %+v", topics[0])
	}

	e.fetch(t, "alpha", "g2", 1)
	e.fetch(t, "alpha", "g1", 1)
	st := e.topicStats(t, "alpha")
	want := broker.TopicCounts{FirstOffset: 1, NextOffset: 3, Count: 2, Bytes: 9}
	if st.TopicCounts != want {
		t.Errorf("counts = %+v, want %+v", st.TopicCounts, want)
	}
	if !slices.Equal(st.Groups, []string{"g1", "g2"}) || st.Name != "alpha" || st.Settings != testOptions().Defaults {
		t.Errorf("stats = %+v", st)
	}
	if empty := e.topicStats(t, "zeta"); empty.FirstOffset != 0 || empty.NextOffset != 1 || empty.Groups == nil || len(empty.Groups) != 0 {
		t.Errorf("empty topic stats = %+v", empty)
	}

	for _, method := range []string{"GetTopic", "Counts", "ListGroups"} {
		t.Run("store "+method+" fails", func(t *testing.T) {
			e.store.failOn(method, broker.ErrUnavailable)
			defer e.store.failOn(method, nil)
			_, err := e.b.TopicStats(ctx, "alpha")
			wantCode(t, "TopicStats", err, broker.ErrUnavailable)
		})
	}
	_, err = e.b.TopicStats(ctx, "a b")
	wantCode(t, "bad name", err, broker.ErrInvalidName)
	e.store.failOn("ListTopics", broker.ErrUnavailable)
	_, err = e.b.ListTopics(ctx)
	wantCode(t, "ListTopics failing", err, broker.ErrUnavailable)
}

func TestListGroupsAndGroupStats(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t) // ack_wait 10s
	e.publish(t, "t", "1", "2", "3", "4", "5")
	e.fetch(t, "t", "b", 3) // pending 1, 2, 3; next 4
	e.ack(t, "t", "b", 1)
	e.clk.Advance(5 * time.Second)
	e.fetch(t, "t", "a", 1)

	groups, err := e.b.ListGroups(ctx, "t")
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 2 || groups[0].Name != "a" || groups[1].Name != "b" || groups[1].NextOffset != 4 || groups[0].Topic != "t" {
		t.Errorf("ListGroups = %+v", groups)
	}

	st := e.groupStats(t, "t", "b")
	if !st.CreatedAt.Equal(t0) {
		t.Errorf("created_at = %v, want %v", st.CreatedAt, t0)
	}
	st.CreatedAt = t0 // times come back in the local zone; compared above
	want := broker.GroupStats{
		GroupInfo: broker.GroupInfo{Topic: "t", Name: "b", CreatedAt: t0, NextOffset: 4},
		AckFloor:  1, Pending: 2, Expired: 0, Lag: 2,
	}
	if st != want {
		t.Errorf("GroupStats = %+v, want %+v", st, want)
	}
	e.clk.Advance(5 * time.Second) // b's deadlines pass; a's don't
	if st := e.groupStats(t, "t", "b"); st.Expired != 2 {
		t.Errorf("expired = %d, want 2", st.Expired)
	}
	if st := e.groupStats(t, "t", "a"); st.Expired != 0 || st.Pending != 1 || st.AckFloor != 0 || st.Lag != 4 {
		t.Errorf("group a = %+v", st)
	}

	t.Run("lag never counts deleted messages", func(t *testing.T) {
		if err := e.b.PurgeTopic(ctx, "t"); err != nil {
			t.Fatal(err)
		}
		if st := e.groupStats(t, "t", "a"); st.Lag != 0 {
			t.Errorf("lag after purge = %d", st.Lag)
		}
	})
	t.Run("errors", func(t *testing.T) {
		_, err := e.b.GroupStats(ctx, "t", "nope")
		wantCode(t, "missing group", err, broker.ErrNotFound)
		_, err = e.b.GroupStats(ctx, "t", "")
		wantCode(t, "bad name", err, broker.ErrInvalidName)
		_, err = e.b.ListGroups(ctx, "nope")
		wantCode(t, "ListGroups missing", err, broker.ErrNotFound)
		_, err = e.b.ListGroups(ctx, "")
		wantCode(t, "ListGroups bad name", err, broker.ErrInvalidName)
		e.store.failOn("Counts", broker.ErrUnavailable)
		_, err = e.b.GroupStats(ctx, "t", "a")
		wantCode(t, "Counts failing", err, broker.ErrUnavailable)
	})
}
