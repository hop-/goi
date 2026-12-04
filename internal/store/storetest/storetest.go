// Package storetest is the conformance suite every broker.Store must pass
// (spec §5.1). A store package runs it from its own tests:
//
//	func TestConformance(t *testing.T) {
//		storetest.Run(t, func(t *testing.T) broker.Store { return memory.New() })
//	}
//
// newStore must return an empty store and arrange its cleanup (t.Cleanup);
// the suite closes a store only in its Close test. The suite covers storage
// contracts only; delivery rules are tested at the broker level.
package storetest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/hop-/goi/internal/broker"
)

// NewStore returns a fresh, empty store for one subtest.
type NewStore func(t *testing.T) broker.Store

// base is the suite's start time, at millisecond precision.
var base = time.UnixMilli(1_750_000_000_000)

var settings = broker.TopicSettings{MaxAge: time.Hour, MaxMessages: 10, AckWait: 30 * time.Second, MaxDeliver: 5}

// Run runs every conformance test against stores from newStore.
func Run(t *testing.T, newStore NewStore) {
	tests := []struct {
		name string
		fn   func(t *testing.T, s broker.Store)
	}{
		{"TopicCRUD", testTopicCRUD},
		{"TopicNotFound", testTopicNotFound},
		{"DeleteTopicCascades", testDeleteTopicCascades},
		{"AppendOffsets", testAppendOffsets},
		{"AppendConcurrent", testAppendConcurrent},
		{"ReadRange", testReadRange},
		{"ReadMessages", testReadMessages},
		{"Isolation", testIsolation},
		{"Counts", testCounts},
		{"GroupGetOrCreate", testGroupGetOrCreate},
		{"GroupListDelete", testGroupListDelete},
		{"ApplyGroupChange", testApplyGroupChange},
		{"ApplyGroupChangeDeadLetters", testApplyGroupChangeDeadLetters},
		{"ApplyGroupChangeAtomic", testApplyGroupChangeAtomic},
		{"ResetGroup", testResetGroup},
		{"RetentionByAge", testRetentionByAge},
		{"RetentionByCount", testRetentionByCount},
		{"Purge", testPurge},
		{"ReplayDLQ", testReplayDLQ},
		{"Cancelled", testCancelled},
		{"Close", testClose},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { tc.fn(t, newStore(t)) })
	}
}

// --- helpers ---

func mustCreate(t *testing.T, s broker.Store, name string) broker.TopicInfo {
	t.Helper()
	info, err := s.CreateTopic(context.Background(), name, settings, base)
	if err != nil {
		t.Fatalf("CreateTopic(%q): %v", name, err)
	}
	return info
}

func msg(payload string, kv ...string) broker.NewMessage {
	m := broker.NewMessage{Payload: []byte(payload)}
	if len(kv) > 0 {
		m.Headers = map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m.Headers[kv[i]] = kv[i+1]
		}
	}
	return m
}

func mustAppend(t *testing.T, s broker.Store, topic string, at time.Time, payloads ...string) []int64 {
	t.Helper()
	msgs := make([]broker.NewMessage, len(payloads))
	for i, p := range payloads {
		msgs[i] = msg(p)
	}
	offs, err := s.Append(context.Background(), topic, msgs, at)
	if err != nil {
		t.Fatalf("Append(%q): %v", topic, err)
	}
	return offs
}

func mustGroup(t *testing.T, s broker.Store, topic, group string, start broker.Start) broker.GroupState {
	t.Helper()
	g, err := s.GetOrCreateGroup(context.Background(), topic, group, start, base)
	if err != nil {
		t.Fatalf("GetOrCreateGroup(%q, %q): %v", topic, group, err)
	}
	return g
}

func getGroup(t *testing.T, s broker.Store, topic, group string) broker.GroupState {
	t.Helper()
	g, err := s.GetGroup(context.Background(), topic, group)
	if err != nil {
		t.Fatalf("GetGroup(%q, %q): %v", topic, group, err)
	}
	return g
}

func offsetsOf(msgs []broker.Message) []int64 {
	out := make([]int64, len(msgs))
	for i, m := range msgs {
		out[i] = m.Offset
	}
	return out
}

func payloadsOf(msgs []broker.Message) []string {
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = string(m.Payload)
	}
	return out
}

func readAll(t *testing.T, s broker.Store, topic string) []broker.Message {
	t.Helper()
	msgs, err := s.ReadRange(context.Background(), topic, 1, 1_000_000, 0)
	if err != nil {
		t.Fatalf("ReadRange(%q): %v", topic, err)
	}
	return msgs
}

func wantErr(t *testing.T, what string, err, target error) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Fatalf("%s: err = %v, want %v", what, err, target)
	}
}

func eqOffsets(t *testing.T, what string, got, want []int64) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

func pending(entries ...any) map[int64]broker.PendingEntry {
	m := map[int64]broker.PendingEntry{}
	for i := 0; i+2 < len(entries); i += 3 {
		m[int64(entries[i].(int))] = broker.PendingEntry{DeliveryCount: entries[i+1].(int), Deadline: entries[i+2].(time.Time)}
	}
	return m
}

func eqPending(t *testing.T, what string, got, want map[int64]broker.PendingEntry) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
	for off, w := range want {
		g, ok := got[off]
		if !ok || g.DeliveryCount != w.DeliveryCount || !g.Deadline.Equal(w.Deadline) {
			t.Fatalf("%s = %v, want %v", what, got, want)
		}
	}
}

// --- topics ---

func testTopicCRUD(t *testing.T, s broker.Store) {
	ctx := context.Background()
	info := mustCreate(t, s, "b")
	if info.Name != "b" || info.Settings != settings || !info.CreatedAt.Equal(base) {
		t.Fatalf("CreateTopic = %+v", info)
	}
	if _, err := s.CreateTopic(ctx, "b", settings, base); !errors.Is(err, broker.ErrAlreadyExists) {
		t.Fatalf("duplicate CreateTopic: err = %v, want ErrAlreadyExists", err)
	}
	mustCreate(t, s, "a")
	mustCreate(t, s, "c.dlq")

	got, err := s.GetTopic(ctx, "b")
	if err != nil || got.Name != "b" || got.Settings != settings || !got.CreatedAt.Equal(base) {
		t.Fatalf("GetTopic = %+v, %v", got, err)
	}
	list, err := s.ListTopics(ctx)
	if err != nil {
		t.Fatalf("ListTopics: %v", err)
	}
	var names []string
	for _, ti := range list {
		names = append(names, ti.Name)
	}
	if !slices.Equal(names, []string{"a", "b", "c.dlq"}) {
		t.Fatalf("ListTopics names = %v", names)
	}

	upd := broker.TopicSettings{AckWait: time.Minute, MaxDeliver: 0}
	info, err = s.UpdateTopic(ctx, "b", upd)
	if err != nil || info.Settings != upd || !info.CreatedAt.Equal(base) {
		t.Fatalf("UpdateTopic = %+v, %v", info, err)
	}
	if got, _ := s.GetTopic(ctx, "b"); got.Settings != upd {
		t.Fatalf("settings after update = %+v", got.Settings)
	}

	if err := s.DeleteTopic(ctx, "b"); err != nil {
		t.Fatalf("DeleteTopic: %v", err)
	}
	_, err = s.GetTopic(ctx, "b")
	wantErr(t, "GetTopic after delete", err, broker.ErrNotFound)
	list, _ = s.ListTopics(ctx)
	if len(list) != 2 {
		t.Fatalf("ListTopics after delete = %v", list)
	}
}

func testTopicNotFound(t *testing.T, s broker.Store) {
	ctx := context.Background()
	calls := map[string]func() error{
		"GetTopic":    func() error { _, err := s.GetTopic(ctx, "x"); return err },
		"UpdateTopic": func() error { _, err := s.UpdateTopic(ctx, "x", settings); return err },
		"DeleteTopic": func() error { return s.DeleteTopic(ctx, "x") },
		"Append":      func() error { _, err := s.Append(ctx, "x", []broker.NewMessage{msg("a")}, base); return err },
		"ReadRange":   func() error { _, err := s.ReadRange(ctx, "x", 1, 1, 0); return err },
		"ReadMessages": func() error {
			_, err := s.ReadMessages(ctx, "x", []int64{1})
			return err
		},
		"Counts": func() error { _, err := s.Counts(ctx, "x"); return err },
		"GetOrCreateGroup": func() error {
			_, err := s.GetOrCreateGroup(ctx, "x", "g", broker.StartEarliest, base)
			return err
		},
		"GetGroup":    func() error { _, err := s.GetGroup(ctx, "x", "g"); return err },
		"ListGroups":  func() error { _, err := s.ListGroups(ctx, "x"); return err },
		"DeleteGroup": func() error { return s.DeleteGroup(ctx, "x", "g") },
		"ApplyGroupChange": func() error {
			return s.ApplyGroupChange(ctx, broker.GroupChange{Topic: "x", Group: "g", NextOffset: 2})
		},
		"ResetGroup": func() error {
			_, err := s.ResetGroup(ctx, "x", "g", broker.ResetTarget{Kind: broker.ResetLatest}, base)
			return err
		},
		"ApplyRetention": func() error { _, err := s.ApplyRetention(ctx, "x", base, 1); return err },
		"PurgeTopic":     func() error { return s.PurgeTopic(ctx, "x") },
		"ReplayDLQ": func() error {
			_, err := s.ReplayDLQ(ctx, "x.dlq", "x", 1, base, func(m broker.Message) broker.NewMessage { return broker.NewMessage{Payload: m.Payload} })
			return err
		},
	}
	for _, name := range slices.Sorted(maps.Keys(calls)) {
		wantErr(t, name+" on a missing topic", calls[name](), broker.ErrNotFound)
	}

	// A missing group of an existing topic.
	mustCreate(t, s, "t")
	_, err := s.GetGroup(ctx, "t", "g")
	wantErr(t, "GetGroup missing group", err, broker.ErrNotFound)
	wantErr(t, "DeleteGroup missing group", s.DeleteGroup(ctx, "t", "g"), broker.ErrNotFound)
	err = s.ApplyGroupChange(ctx, broker.GroupChange{Topic: "t", Group: "g", NextOffset: 1})
	wantErr(t, "ApplyGroupChange missing group", err, broker.ErrNotFound)
}

func testDeleteTopicCascades(t *testing.T, s broker.Store) {
	ctx := context.Background()
	mustCreate(t, s, "t")
	mustCreate(t, s, "t.dlq")
	mustAppend(t, s, "t", base, "a", "b")
	mustAppend(t, s, "t.dlq", base, "d")
	mustGroup(t, s, "t", "g", broker.StartEarliest)
	if err := s.DeleteTopic(ctx, "t"); err != nil {
		t.Fatalf("DeleteTopic: %v", err)
	}
	// R-22: the DLQ topic is kept.
	if got := payloadsOf(readAll(t, s, "t.dlq")); !slices.Equal(got, []string{"d"}) {
		t.Fatalf("DLQ after DeleteTopic = %v", got)
	}
	// A topic recreated under the same name starts empty, at offset 1,
	// without the old groups.
	mustCreate(t, s, "t")
	if msgs := readAll(t, s, "t"); len(msgs) != 0 {
		t.Fatalf("recreated topic has messages %v", offsetsOf(msgs))
	}
	groups, err := s.ListGroups(ctx, "t")
	if err != nil || len(groups) != 0 {
		t.Fatalf("recreated topic groups = %v, %v", groups, err)
	}
	eqOffsets(t, "offsets in recreated topic", mustAppend(t, s, "t", base, "x"), []int64{1})
}

// --- messages ---

func testAppendOffsets(t *testing.T, s broker.Store) {
	ctx := context.Background()
	mustCreate(t, s, "t")
	mustCreate(t, s, "u")
	eqOffsets(t, "first batch", mustAppend(t, s, "t", base, "a", "b", "c"), []int64{1, 2, 3})
	later := base.Add(1500 * time.Millisecond)
	eqOffsets(t, "second batch", mustAppend(t, s, "t", later, "d"), []int64{4})
	eqOffsets(t, "other topic", mustAppend(t, s, "u", base, "x"), []int64{1})
	offs, err := s.Append(ctx, "t", nil, base)
	if err != nil || len(offs) != 0 {
		t.Fatalf("empty Append = %v, %v", offs, err)
	}

	in := []broker.NewMessage{msg("h", "k1", "v1", "k2", ""), {Payload: nil}}
	eqOffsets(t, "headers batch", must(s.Append(ctx, "t", in, later))(t), []int64{5, 6})

	msgs := readAll(t, s, "t")
	eqOffsets(t, "stored offsets", offsetsOf(msgs), []int64{1, 2, 3, 4, 5, 6})
	for _, m := range msgs[:3] {
		if !m.PublishedAt.Equal(base) {
			t.Fatalf("offset %d published_at = %v, want %v", m.Offset, m.PublishedAt, base)
		}
	}
	if !msgs[3].PublishedAt.Equal(later) {
		t.Fatalf("offset 4 published_at = %v, want %v", msgs[3].PublishedAt, later)
	}
	if !maps.Equal(msgs[4].Headers, map[string]string{"k1": "v1", "k2": ""}) {
		t.Fatalf("headers = %v", msgs[4].Headers)
	}
	if len(msgs[5].Headers) != 0 || len(msgs[5].Payload) != 0 {
		t.Fatalf("empty message read back as %+v", msgs[5])
	}
}

func must[T any](v T, err error) func(t *testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		return v
	}
}

func testAppendConcurrent(t *testing.T, s broker.Store) {
	mustCreate(t, s, "t")
	const writers, batches = 8, 20
	var wg sync.WaitGroup
	errs := make(chan error, writers*batches)
	for w := range writers {
		wg.Go(func() {
			for i := range batches {
				_, err := s.Append(context.Background(), "t", []broker.NewMessage{msg(fmt.Sprint(w, i)), msg("x")}, base)
				if err != nil {
					errs <- err
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Append: %v", err)
	}
	msgs := readAll(t, s, "t")
	if len(msgs) != writers*batches*2 {
		t.Fatalf("stored %d messages, want %d", len(msgs), writers*batches*2)
	}
	for i, m := range msgs {
		if m.Offset != int64(i+1) {
			t.Fatalf("offset at %d = %d: not gapless", i, m.Offset)
		}
	}
}

func testReadRange(t *testing.T, s broker.Store) {
	ctx := context.Background()
	mustCreate(t, s, "t")
	mustAppend(t, s, "t", base, "aaaa", "bbbb", "cccc", "dddd", "eeee")
	tests := []struct {
		name     string
		from     int64
		max      int
		maxBytes int64
		want     []int64
	}{
		{"all", 1, 10, 0, []int64{1, 2, 3, 4, 5}},
		{"from zero", 0, 10, 0, []int64{1, 2, 3, 4, 5}},
		{"count bound", 2, 2, 0, []int64{2, 3}},
		{"byte bound", 1, 10, 9, []int64{1, 2}},
		{"byte bound exact", 1, 10, 12, []int64{1, 2, 3}},
		{"at least one", 3, 10, 1, []int64{3}},
		{"past the end", 6, 10, 0, nil},
		{"max zero", 1, 0, 0, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := s.ReadRange(ctx, "t", tc.from, tc.max, tc.maxBytes)
			if err != nil {
				t.Fatalf("ReadRange: %v", err)
			}
			eqOffsets(t, "offsets", offsetsOf(got), tc.want)
		})
	}
	// Headers count toward the byte bound.
	mustCreate(t, s, "h")
	if _, err := s.Append(ctx, "h", []broker.NewMessage{msg("ab", "k", "v"), msg("cd", "k", "v")}, base); err != nil {
		t.Fatal(err)
	}
	got, err := s.ReadRange(ctx, "h", 1, 10, 7)
	if err != nil {
		t.Fatal(err)
	}
	eqOffsets(t, "byte bound with headers", offsetsOf(got), []int64{1})
	// After retention, from below the earliest offset starts at it.
	if _, err := s.ApplyRetention(ctx, "t", time.Time{}, 2); err != nil {
		t.Fatal(err)
	}
	got, err = s.ReadRange(ctx, "t", 1, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	eqOffsets(t, "after retention", offsetsOf(got), []int64{4, 5})
}

func testReadMessages(t *testing.T, s broker.Store) {
	ctx := context.Background()
	mustCreate(t, s, "t")
	mustAppend(t, s, "t", base, "a", "b", "c", "d")
	got, err := s.ReadMessages(ctx, "t", []int64{4, 2, 9, 2, 0})
	if err != nil {
		t.Fatalf("ReadMessages: %v", err)
	}
	eqOffsets(t, "offsets", offsetsOf(got), []int64{2, 4})
	if !slices.Equal(payloadsOf(got), []string{"b", "d"}) {
		t.Fatalf("payloads = %v", payloadsOf(got))
	}
	got, err = s.ReadMessages(ctx, "t", nil)
	if err != nil || len(got) != 0 {
		t.Fatalf("ReadMessages(nil) = %v, %v", got, err)
	}
}

func testIsolation(t *testing.T, s broker.Store) {
	ctx := context.Background()
	mustCreate(t, s, "t")
	in := msg("abc", "k", "v")
	if _, err := s.Append(ctx, "t", []broker.NewMessage{in}, base); err != nil {
		t.Fatal(err)
	}
	in.Payload[0] = 'X'
	in.Headers["k"] = "changed"

	out := wantStored(t, "ReadRange", readAll(t, s, "t"))
	out.Payload[1] = 'Y'
	out.Headers["k"] = "mutated"
	out2, err := s.ReadMessages(ctx, "t", []int64{1})
	if err != nil {
		t.Fatal(err)
	}
	wantStored(t, "ReadMessages", out2).Payload[2] = 'Z'

	wantStored(t, "ReadRange after outside mutation", readAll(t, s, "t"))

	mustGroup(t, s, "t", "g", broker.StartEarliest)
	set := pending(1, 1, base)
	if err := s.ApplyGroupChange(ctx, broker.GroupChange{Topic: "t", Group: "g", Set: set, Now: base}); err != nil {
		t.Fatal(err)
	}
	set[1] = broker.PendingEntry{DeliveryCount: 9, Deadline: base}
	g := getGroup(t, s, "t", "g")
	if g.Pending == nil {
		t.Fatalf("GetGroup returned a nil pending map: %+v", g)
	}
	g.Pending[1] = broker.PendingEntry{DeliveryCount: 8}
	g.Pending[7] = broker.PendingEntry{}
	eqPending(t, "pending after outside mutation", getGroup(t, s, "t", "g").Pending, pending(1, 1, base))
}

// wantStored fails unless msgs is exactly the message testIsolation
// stored (payload "abc", header k=v), and returns it.
func wantStored(t *testing.T, what string, msgs []broker.Message) broker.Message {
	t.Helper()
	if len(msgs) != 1 {
		t.Fatalf("%s returned %d messages, want 1", what, len(msgs))
	}
	m := msgs[0]
	if !bytes.Equal(m.Payload, []byte("abc")) || len(m.Headers) != 1 || m.Headers["k"] != "v" {
		t.Fatalf("%s: stored message changed through aliasing or read back wrong: %q %v", what, m.Payload, m.Headers)
	}
	return m
}

func testCounts(t *testing.T, s broker.Store) {
	ctx := context.Background()
	mustCreate(t, s, "t")
	c, err := s.Counts(ctx, "t")
	if err != nil || c != (broker.TopicCounts{NextOffset: 1}) {
		t.Fatalf("Counts of an empty topic = %+v, %v", c, err)
	}
	if _, err := s.Append(ctx, "t", []broker.NewMessage{msg("abc", "k", "vv"), msg("de")}, base); err != nil {
		t.Fatal(err)
	}
	mustAppend(t, s, "t", base, "fghi")
	c, err = s.Counts(ctx, "t")
	want := broker.TopicCounts{FirstOffset: 1, NextOffset: 4, Count: 3, Bytes: 6 + 2 + 4}
	if err != nil || c != want {
		t.Fatalf("Counts = %+v, %v; want %+v", c, err, want)
	}
	if _, err := s.ApplyRetention(ctx, "t", time.Time{}, 1); err != nil {
		t.Fatal(err)
	}
	c, _ = s.Counts(ctx, "t")
	if want := (broker.TopicCounts{FirstOffset: 3, NextOffset: 4, Count: 1, Bytes: 4}); c != want {
		t.Fatalf("Counts after retention = %+v, want %+v", c, want)
	}
	if err := s.PurgeTopic(ctx, "t"); err != nil {
		t.Fatal(err)
	}
	c, _ = s.Counts(ctx, "t")
	if want := (broker.TopicCounts{NextOffset: 4}); c != want {
		t.Fatalf("Counts after purge = %+v, want %+v", c, want)
	}
}

// --- groups ---

func testGroupGetOrCreate(t *testing.T, s broker.Store) {
	ctx := context.Background()
	mustCreate(t, s, "t")

	// Empty topic: earliest and latest are both the next offset.
	if g := mustGroup(t, s, "t", "e0", broker.StartEarliest); g.NextOffset != 1 {
		t.Fatalf("earliest on empty topic = %d, want 1", g.NextOffset)
	}
	mustAppend(t, s, "t", base, "a", "b", "c", "d")
	if _, err := s.ApplyRetention(ctx, "t", time.Time{}, 3); err != nil {
		t.Fatal(err)
	}
	g := mustGroup(t, s, "t", "early", broker.StartEarliest)
	if g.Topic != "t" || g.Name != "early" || g.NextOffset != 2 || len(g.Pending) != 0 || !g.CreatedAt.Equal(base) {
		t.Fatalf("earliest group = %+v", g)
	}
	if g := mustGroup(t, s, "t", "late", broker.StartLatest); g.NextOffset != 5 {
		t.Fatalf("latest group next = %d, want 5", g.NextOffset)
	}
	// start is ignored for an existing group.
	if g := mustGroup(t, s, "t", "early", broker.StartLatest); g.NextOffset != 2 {
		t.Fatalf("existing group next = %d, want 2", g.NextOffset)
	}
	if g := getGroup(t, s, "t", "late"); g.NextOffset != 5 {
		t.Fatalf("GetGroup next = %d, want 5", g.NextOffset)
	}
}

func testGroupListDelete(t *testing.T, s broker.Store) {
	ctx := context.Background()
	mustCreate(t, s, "t")
	mustCreate(t, s, "u")
	for _, name := range []string{"b", "a", "c"} {
		mustGroup(t, s, "t", name, broker.StartEarliest)
	}
	mustGroup(t, s, "u", "z", broker.StartEarliest)
	groups, err := s.ListGroups(ctx, "t")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, g := range groups {
		names = append(names, g.Name)
		if g.Topic != "t" {
			t.Fatalf("group %q has topic %q", g.Name, g.Topic)
		}
	}
	if !slices.Equal(names, []string{"a", "b", "c"}) {
		t.Fatalf("ListGroups = %v", names)
	}
	if err := s.DeleteGroup(ctx, "t", "b"); err != nil {
		t.Fatal(err)
	}
	_, err = s.GetGroup(ctx, "t", "b")
	wantErr(t, "GetGroup after delete", err, broker.ErrNotFound)
	groups, _ = s.ListGroups(ctx, "t")
	if len(groups) != 2 {
		t.Fatalf("ListGroups after delete = %v", groups)
	}
	// Deleting a group drops its pending entries: a new group of the
	// same name starts fresh.
	mustAppend(t, s, "t", base, "a")
	if err := s.ApplyGroupChange(ctx, broker.GroupChange{Topic: "t", Group: "a", NextOffset: 2, Set: pending(1, 1, base), Now: base}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteGroup(ctx, "t", "a"); err != nil {
		t.Fatal(err)
	}
	g := mustGroup(t, s, "t", "a", broker.StartEarliest)
	if g.NextOffset != 1 || len(g.Pending) != 0 {
		t.Fatalf("recreated group = %+v", g)
	}
}

func testApplyGroupChange(t *testing.T, s broker.Store) {
	ctx := context.Background()
	mustCreate(t, s, "t")
	mustAppend(t, s, "t", base, "a", "b", "c", "d")
	mustGroup(t, s, "t", "g", broker.StartEarliest)
	d1 := base.Add(30 * time.Second)

	// Deliver 1–3.
	err := s.ApplyGroupChange(ctx, broker.GroupChange{Topic: "t", Group: "g", NextOffset: 4, Set: pending(1, 1, d1, 2, 1, d1, 3, 1, d1), Now: base})
	if err != nil {
		t.Fatalf("deliver: %v", err)
	}
	g := getGroup(t, s, "t", "g")
	if g.NextOffset != 4 {
		t.Fatalf("next = %d, want 4", g.NextOffset)
	}
	eqPending(t, "pending after deliver", g.Pending, pending(1, 1, d1, 2, 1, d1, 3, 1, d1))

	// Ack 2 (and a non-pending 9), redeliver 1, keep the cursor.
	d2 := base.Add(time.Minute)
	err = s.ApplyGroupChange(ctx, broker.GroupChange{Topic: "t", Group: "g", Set: pending(1, 2, d2), Remove: []int64{2, 9}, Now: base})
	if err != nil {
		t.Fatalf("ack/redeliver: %v", err)
	}
	g = getGroup(t, s, "t", "g")
	if g.NextOffset != 4 {
		t.Fatalf("next after unchanged cursor = %d, want 4", g.NextOffset)
	}
	eqPending(t, "pending after ack", g.Pending, pending(1, 2, d2, 3, 1, d1))
	if floor := g.AckFloor(); floor != 0 {
		t.Fatalf("AckFloor = %d, want 0", floor)
	}

	// An empty change set is a no-op.
	if err := s.ApplyGroupChange(ctx, broker.GroupChange{Topic: "t", Group: "g", Now: base}); err != nil {
		t.Fatalf("empty change: %v", err)
	}
	eqPending(t, "pending after empty change", getGroup(t, s, "t", "g").Pending, pending(1, 2, d2, 3, 1, d1))

	// Other groups are untouched.
	if g := mustGroup(t, s, "t", "other", broker.StartEarliest); g.NextOffset != 1 || len(g.Pending) != 0 {
		t.Fatalf("other group = %+v", g)
	}
}

func testApplyGroupChangeDeadLetters(t *testing.T, s broker.Store) {
	ctx := context.Background()
	mustCreate(t, s, "t")
	mustAppend(t, s, "t", base, "a", "b")
	mustGroup(t, s, "t", "g", broker.StartEarliest)
	if err := s.ApplyGroupChange(ctx, broker.GroupChange{Topic: "t", Group: "g", NextOffset: 3, Set: pending(1, 5, base, 2, 1, base), Now: base}); err != nil {
		t.Fatal(err)
	}
	dlqSettings := broker.TopicSettings{AckWait: time.Minute}
	later := base.Add(time.Second)
	// The DLQ topic is created by the change when missing.
	err := s.ApplyGroupChange(ctx, broker.GroupChange{
		Topic: "t", Group: "g", Remove: []int64{1},
		DeadLetters: []broker.NewMessage{msg("a", broker.HeaderDLQOffset, "1")},
		DLQTopic:    "t.dlq", DLQSettings: dlqSettings, Now: later,
	})
	if err != nil {
		t.Fatalf("dead-letter: %v", err)
	}
	eqPending(t, "pending after dead-letter", getGroup(t, s, "t", "g").Pending, pending(2, 1, base))
	info, err := s.GetTopic(ctx, "t.dlq")
	if err != nil || info.Settings != dlqSettings || !info.CreatedAt.Equal(later) {
		t.Fatalf("DLQ topic = %+v, %v", info, err)
	}
	dl := readAll(t, s, "t.dlq")
	if len(dl) != 1 || dl[0].Offset != 1 || string(dl[0].Payload) != "a" || dl[0].Headers[broker.HeaderDLQOffset] != "1" || !dl[0].PublishedAt.Equal(later) {
		t.Fatalf("DLQ messages = %+v", dl)
	}
	// An existing DLQ topic keeps its settings and gets the next offset.
	err = s.ApplyGroupChange(ctx, broker.GroupChange{
		Topic: "t", Group: "g", Remove: []int64{2},
		DeadLetters: []broker.NewMessage{msg("b")},
		DLQTopic:    "t.dlq", DLQSettings: settings, Now: later,
	})
	if err != nil {
		t.Fatal(err)
	}
	if info, _ := s.GetTopic(ctx, "t.dlq"); info.Settings != dlqSettings {
		t.Fatalf("existing DLQ settings changed to %+v", info.Settings)
	}
	eqOffsets(t, "DLQ offsets", offsetsOf(readAll(t, s, "t.dlq")), []int64{1, 2})
	if g := getGroup(t, s, "t", "g"); len(g.Pending) != 0 || g.AckFloor() != 2 {
		t.Fatalf("group after dead-letters = %+v", g)
	}
}

func testApplyGroupChangeAtomic(t *testing.T, s broker.Store) {
	ctx := context.Background()
	mustCreate(t, s, "t")
	mustAppend(t, s, "t", base, "a")
	// A change to a missing group fails without creating the DLQ topic.
	err := s.ApplyGroupChange(ctx, broker.GroupChange{
		Topic: "t", Group: "missing", NextOffset: 2, Set: pending(1, 1, base),
		DeadLetters: []broker.NewMessage{msg("a")}, DLQTopic: "t.dlq", DLQSettings: settings, Now: base,
	})
	wantErr(t, "change to missing group", err, broker.ErrNotFound)
	if _, err := s.GetTopic(ctx, "t.dlq"); !errors.Is(err, broker.ErrNotFound) {
		t.Fatalf("DLQ topic exists after a failed change: %v", err)
	}
	if _, err := s.GetGroup(ctx, "t", "missing"); !errors.Is(err, broker.ErrNotFound) {
		t.Fatalf("group exists after a failed change: %v", err)
	}
	// A rejected change (dead letters without a DLQ topic) changes nothing.
	mustGroup(t, s, "t", "g", broker.StartEarliest)
	err = s.ApplyGroupChange(ctx, broker.GroupChange{
		Topic: "t", Group: "g", NextOffset: 2, Set: pending(1, 1, base),
		DeadLetters: []broker.NewMessage{msg("a")}, Now: base,
	})
	if err == nil {
		t.Fatal("dead letters without a DLQ topic: want an error")
	}
	if g := getGroup(t, s, "t", "g"); g.NextOffset != 1 || len(g.Pending) != 0 {
		t.Fatalf("group changed by a failed change: %+v", g)
	}
}

func testResetGroup(t *testing.T, s broker.Store) {
	ctx := context.Background()
	mustCreate(t, s, "t")
	mustAppend(t, s, "t", base, "a", "b")
	mustAppend(t, s, "t", base.Add(time.Minute), "c", "d")
	mustAppend(t, s, "t", base.Add(2*time.Minute), "e")
	if _, err := s.ApplyRetention(ctx, "t", time.Time{}, 4); err != nil {
		t.Fatal(err)
	}
	mustGroup(t, s, "t", "g", broker.StartEarliest)
	tests := []struct {
		name   string
		target broker.ResetTarget
		want   int64
	}{
		{"earliest", broker.ResetTarget{Kind: broker.ResetEarliest}, 2},
		{"latest", broker.ResetTarget{Kind: broker.ResetLatest}, 6},
		{"offset", broker.ResetTarget{Kind: broker.ResetOffset, Offset: 4}, 4},
		{"offset at next", broker.ResetTarget{Kind: broker.ResetOffset, Offset: 6}, 6},
		{"offset below earliest", broker.ResetTarget{Kind: broker.ResetOffset, Offset: 1}, 1},
		{"time exact", broker.ResetTarget{Kind: broker.ResetTime, Time: base.Add(time.Minute)}, 3},
		{"time between", broker.ResetTarget{Kind: broker.ResetTime, Time: base.Add(90 * time.Second)}, 5},
		{"time before all", broker.ResetTarget{Kind: broker.ResetTime, Time: base.Add(-time.Hour)}, 2},
		{"time after all", broker.ResetTarget{Kind: broker.ResetTime, Time: base.Add(time.Hour)}, 6},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := s.ApplyGroupChange(ctx, broker.GroupChange{Topic: "t", Group: "g", Set: pending(3, 1, base), Now: base}); err != nil {
				t.Fatal(err)
			}
			g, err := s.ResetGroup(ctx, "t", "g", tc.target, base)
			if err != nil {
				t.Fatalf("ResetGroup: %v", err)
			}
			if g.NextOffset != tc.want || len(g.Pending) != 0 {
				t.Fatalf("ResetGroup = next %d pending %v; want next %d, no pending", g.NextOffset, g.Pending, tc.want)
			}
			if g := getGroup(t, s, "t", "g"); g.NextOffset != tc.want || len(g.Pending) != 0 {
				t.Fatalf("stored group = %+v", g)
			}
		})
	}
	for _, off := range []int64{0, -1, 7} {
		_, err := s.ResetGroup(ctx, "t", "g", broker.ResetTarget{Kind: broker.ResetOffset, Offset: off}, base)
		wantErr(t, fmt.Sprintf("reset to offset %d", off), err, broker.ErrInvalidArgument)
	}
	_, err := s.ResetGroup(ctx, "t", "g", broker.ResetTarget{Kind: broker.ResetKind(99)}, base)
	wantErr(t, "unknown reset kind", err, broker.ErrInvalidArgument)
	// A missing group is created.
	g, err := s.ResetGroup(ctx, "t", "new", broker.ResetTarget{Kind: broker.ResetLatest}, base)
	if err != nil || g.Name != "new" || g.NextOffset != 6 || !g.CreatedAt.Equal(base) {
		t.Fatalf("ResetGroup of a new group = %+v, %v", g, err)
	}
	if g := getGroup(t, s, "t", "new"); g.NextOffset != 6 {
		t.Fatalf("created group next = %d", g.NextOffset)
	}
}

// --- retention, purge, replay ---

func testRetentionByAge(t *testing.T, s broker.Store) {
	ctx := context.Background()
	mustCreate(t, s, "t")
	mustAppend(t, s, "t", base, "a", "b")
	mustAppend(t, s, "t", base.Add(time.Minute), "c")
	mustAppend(t, s, "t", base.Add(2*time.Minute), "d")
	mustGroup(t, s, "t", "slow", broker.StartEarliest)    // next 1
	mustGroup(t, s, "t", "pending", broker.StartEarliest) // 1, 3 in flight
	mustGroup(t, s, "t", "ahead", broker.StartLatest)     // next 5
	if err := s.ApplyGroupChange(ctx, broker.GroupChange{Topic: "t", Group: "pending", NextOffset: 4, Set: pending(1, 1, base, 3, 1, base), Remove: nil, Now: base}); err != nil {
		t.Fatal(err)
	}

	// No limits: nothing happens.
	res, err := s.ApplyRetention(ctx, "t", time.Time{}, 0)
	if err != nil || res != (broker.RetentionResult{}) {
		t.Fatalf("retention without limits = %+v, %v", res, err)
	}
	// Strictly older than the cut-off: offsets 1, 2 (base) and 3 (base+1m).
	res, err = s.ApplyRetention(ctx, "t", base.Add(90*time.Second), 0)
	if err != nil {
		t.Fatal(err)
	}
	if res != (broker.RetentionResult{DeletedMessages: 3, DroppedPending: 2}) {
		t.Fatalf("retention result = %+v", res)
	}
	eqOffsets(t, "remaining", offsetsOf(readAll(t, s, "t")), []int64{4})
	if g := getGroup(t, s, "t", "slow"); g.NextOffset != 4 {
		t.Fatalf("slow group next = %d, want 4", g.NextOffset)
	}
	if g := getGroup(t, s, "t", "pending"); g.NextOffset != 4 || len(g.Pending) != 0 {
		t.Fatalf("pending group = %+v", g)
	}
	if g := getGroup(t, s, "t", "ahead"); g.NextOffset != 5 {
		t.Fatalf("ahead group next = %d, want 5", g.NextOffset)
	}
	// A message exactly at the cut-off is kept.
	res, _ = s.ApplyRetention(ctx, "t", base.Add(2*time.Minute), 0)
	if res.DeletedMessages != 0 {
		t.Fatalf("message at the cut-off deleted: %+v", res)
	}
	// Everything gone: cursors move to the next offset.
	if _, err := s.ApplyRetention(ctx, "t", base.Add(time.Hour), 0); err != nil {
		t.Fatal(err)
	}
	if g := getGroup(t, s, "t", "slow"); g.NextOffset != 5 {
		t.Fatalf("slow group next after full retention = %d, want 5", g.NextOffset)
	}
	eqOffsets(t, "next append", mustAppend(t, s, "t", base, "e"), []int64{5})
}

func testRetentionByCount(t *testing.T, s broker.Store) {
	ctx := context.Background()
	mustCreate(t, s, "t")
	mustAppend(t, s, "t", base, "a", "b", "c", "d", "e")
	mustGroup(t, s, "t", "g", broker.StartEarliest)
	if err := s.ApplyGroupChange(ctx, broker.GroupChange{Topic: "t", Group: "g", NextOffset: 3, Set: pending(2, 1, base), Now: base}); err != nil {
		t.Fatal(err)
	}
	res, err := s.ApplyRetention(ctx, "t", time.Time{}, 2)
	if err != nil || res != (broker.RetentionResult{DeletedMessages: 3, DroppedPending: 1}) {
		t.Fatalf("retention = %+v, %v", res, err)
	}
	eqOffsets(t, "remaining", offsetsOf(readAll(t, s, "t")), []int64{4, 5})
	if g := getGroup(t, s, "t", "g"); g.NextOffset != 4 || len(g.Pending) != 0 {
		t.Fatalf("group = %+v", g)
	}
	// Under the cap: nothing more.
	res, _ = s.ApplyRetention(ctx, "t", time.Time{}, 2)
	if res.DeletedMessages != 0 {
		t.Fatalf("second retention = %+v", res)
	}
	// Age and count together: the larger deletion wins.
	mustAppend(t, s, "t", base.Add(time.Hour), "f")
	res, _ = s.ApplyRetention(ctx, "t", base.Add(time.Second), 2)
	if res.DeletedMessages != 2 {
		t.Fatalf("combined retention = %+v", res)
	}
	eqOffsets(t, "remaining after combined", offsetsOf(readAll(t, s, "t")), []int64{6})
}

func testPurge(t *testing.T, s broker.Store) {
	ctx := context.Background()
	mustCreate(t, s, "t")
	mustAppend(t, s, "t", base, "a", "b", "c")
	mustGroup(t, s, "t", "g", broker.StartEarliest)
	mustGroup(t, s, "t", "h", broker.StartEarliest)
	if err := s.ApplyGroupChange(ctx, broker.GroupChange{Topic: "t", Group: "g", NextOffset: 3, Set: pending(1, 1, base, 2, 1, base), Now: base}); err != nil {
		t.Fatal(err)
	}
	if err := s.PurgeTopic(ctx, "t"); err != nil {
		t.Fatalf("PurgeTopic: %v", err)
	}
	if msgs := readAll(t, s, "t"); len(msgs) != 0 {
		t.Fatalf("messages after purge: %v", offsetsOf(msgs))
	}
	for _, name := range []string{"g", "h"} {
		if g := getGroup(t, s, "t", name); g.NextOffset != 4 || len(g.Pending) != 0 {
			t.Fatalf("group %s after purge = %+v", name, g)
		}
	}
	eqOffsets(t, "offsets continue after purge", mustAppend(t, s, "t", base, "d"), []int64{4})
}

func testReplayDLQ(t *testing.T, s broker.Store) {
	ctx := context.Background()
	mustCreate(t, s, "t")
	mustCreate(t, s, "t.dlq")
	mustAppend(t, s, "t", base, "x")
	if _, err := s.Append(ctx, "t.dlq", []broker.NewMessage{msg("a", "k", "1"), msg("b", "k", "2"), msg("c", "k", "3")}, base); err != nil {
		t.Fatal(err)
	}
	mustGroup(t, s, "t.dlq", "g", broker.StartEarliest)
	if err := s.ApplyGroupChange(ctx, broker.GroupChange{Topic: "t.dlq", Group: "g", NextOffset: 3, Set: pending(1, 1, base, 2, 1, base), Now: base}); err != nil {
		t.Fatal(err)
	}
	later := base.Add(time.Minute)
	var seen []int64
	rewrite := func(m broker.Message) broker.NewMessage {
		seen = append(seen, m.Offset)
		return broker.NewMessage{Headers: map[string]string{"from": m.Headers["k"]}, Payload: append([]byte("r-"), m.Payload...)}
	}
	offs, err := s.ReplayDLQ(ctx, "t.dlq", "t", 2, later, rewrite)
	if err != nil {
		t.Fatalf("ReplayDLQ: %v", err)
	}
	eqOffsets(t, "replayed offsets", offs, []int64{2, 3})
	eqOffsets(t, "rewritten DLQ offsets", seen, []int64{1, 2})
	msgs := readAll(t, s, "t")
	if !slices.Equal(payloadsOf(msgs), []string{"x", "r-a", "r-b"}) || msgs[2].Headers["from"] != "2" || !msgs[2].PublishedAt.Equal(later) {
		t.Fatalf("topic after replay = %+v", msgs)
	}
	eqOffsets(t, "DLQ after replay", offsetsOf(readAll(t, s, "t.dlq")), []int64{3})
	if g := getGroup(t, s, "t.dlq", "g"); g.NextOffset != 3 || len(g.Pending) != 0 {
		t.Fatalf("DLQ group after replay = %+v", g)
	}
	// More than available: replays the rest; then nothing.
	offs, err = s.ReplayDLQ(ctx, "t.dlq", "t", 10, later, rewrite)
	if err != nil {
		t.Fatal(err)
	}
	eqOffsets(t, "second replay", offs, []int64{4})
	offs, err = s.ReplayDLQ(ctx, "t.dlq", "t", 10, later, rewrite)
	if err != nil || len(offs) != 0 {
		t.Fatalf("replay of an empty DLQ = %v, %v", offs, err)
	}
	// A missing target topic fails without touching the DLQ.
	mustAppend(t, s, "t.dlq", base, "z")
	_, err = s.ReplayDLQ(ctx, "t.dlq", "gone", 10, later, rewrite)
	wantErr(t, "replay to a missing topic", err, broker.ErrNotFound)
	eqOffsets(t, "DLQ after failed replay", offsetsOf(readAll(t, s, "t.dlq")), []int64{4})
}

// --- lifecycle ---

func testCancelled(t *testing.T, s broker.Store) {
	mustCreate(t, s, "t")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Append(ctx, "t", []broker.NewMessage{msg("a")}, base); err == nil {
		t.Fatal("Append with a cancelled context: want an error")
	}
	if _, err := s.CreateTopic(ctx, "u", settings, base); err == nil {
		t.Fatal("CreateTopic with a cancelled context: want an error")
	}
	if msgs := readAll(t, s, "t"); len(msgs) != 0 {
		t.Fatalf("cancelled Append stored %v", offsetsOf(msgs))
	}
}

func testClose(t *testing.T, s broker.Store) {
	mustCreate(t, s, "t")
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := s.GetTopic(context.Background(), "t"); err == nil {
		t.Fatal("GetTopic after Close: want an error")
	}
}
