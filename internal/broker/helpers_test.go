package broker_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/store/memory"
	"github.com/hop-/goi/internal/testutil"
)

// t0 is the start of every fake clock, at millisecond precision.
var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// env is a broker over a spied memory store with a fake clock.
type env struct {
	b     *broker.Broker
	clk   *testutil.FakeClock
	store *spyStore
	mem   *memory.Store
	logs  *recordHandler
}

// testOptions are small defaults that keep tests readable.
func testOptions() broker.Options {
	o := broker.DefaultOptions()
	o.Defaults = broker.TopicSettings{MaxAge: 0, AckWait: 10 * time.Second, MaxDeliver: 3}
	return o
}

func newEnv(t *testing.T, mutate ...func(*broker.Options)) *env {
	t.Helper()
	opts := testOptions()
	for _, m := range mutate {
		m(&opts)
	}
	logs := &recordHandler{}
	opts.Logger = slog.New(logs)
	mem := memory.New()
	t.Cleanup(func() {
		if err := mem.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	spy := &spyStore{Store: mem}
	clk := testutil.NewFakeClock(t0)
	b, err := broker.New(spy, clk, nil, opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return &env{b: b, clk: clk, store: spy, mem: mem, logs: logs}
}

func (e *env) createTopic(t *testing.T, name string, upd broker.SettingsUpdate) broker.TopicInfo {
	t.Helper()
	info, err := e.b.CreateTopic(context.Background(), name, upd)
	if err != nil {
		t.Fatalf("CreateTopic(%q): %v", name, err)
	}
	return info
}

func (e *env) publish(t *testing.T, topic string, payloads ...string) []int64 {
	t.Helper()
	msgs := make([]broker.NewMessage, len(payloads))
	for i, p := range payloads {
		msgs[i] = broker.NewMessage{Payload: []byte(p)}
	}
	offs, err := e.b.Publish(context.Background(), topic, msgs)
	if err != nil {
		t.Fatalf("Publish(%q): %v", topic, err)
	}
	return offs
}

func (e *env) fetch(t *testing.T, topic, group string, limit int) []broker.Delivery {
	t.Helper()
	ds, err := e.b.Fetch(context.Background(), broker.FetchRequest{Topic: topic, Group: group, Max: limit})
	if err != nil {
		t.Fatalf("Fetch(%q, %q): %v", topic, group, err)
	}
	return ds
}

func (e *env) ack(t *testing.T, topic, group string, offs ...int64) broker.AckResult {
	t.Helper()
	res, err := e.b.Ack(context.Background(), topic, group, broker.AnyAttempt(offs...))
	if err != nil {
		t.Fatalf("Ack: %v", err)
	}
	return res
}

func (e *env) groupStats(t *testing.T, topic, group string) broker.GroupStats {
	t.Helper()
	st, err := e.b.GroupStats(context.Background(), topic, group)
	if err != nil {
		t.Fatalf("GroupStats(%q, %q): %v", topic, group, err)
	}
	return st
}

func (e *env) topicStats(t *testing.T, topic string) broker.TopicStats {
	t.Helper()
	st, err := e.b.TopicStats(context.Background(), topic)
	if err != nil {
		t.Fatalf("TopicStats(%q): %v", topic, err)
	}
	return st
}

func (e *env) peekAll(t *testing.T, topic string) []broker.Message {
	t.Helper()
	msgs, err := e.b.Peek(context.Background(), topic, 0, broker.MaxFetchMessages, 0)
	if err != nil {
		t.Fatalf("Peek(%q): %v", topic, err)
	}
	return msgs
}

func ptr[T any](v T) *T { return &v }

func offsets(ds []broker.Delivery) []int64 {
	out := make([]int64, len(ds))
	for i, d := range ds {
		out[i] = d.Offset
	}
	return out
}

func msgOffsets(ms []broker.Message) []int64 {
	out := make([]int64, len(ms))
	for i, m := range ms {
		out[i] = m.Offset
	}
	return out
}

func payloads(ms []broker.Message) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = string(m.Payload)
	}
	return out
}

func eqOffsets(t *testing.T, what string, got, want []int64) {
	t.Helper()
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !slices.Equal(got, want) {
		t.Errorf("%s = %v, want %v", what, got, want)
	}
}

func wantCode(t *testing.T, what string, err error, target error) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Errorf("%s: error %v, want %v", what, err, target)
	}
}

// --- fetch in the background ---

type fetchResult struct {
	ds  []broker.Delivery
	err error
}

// startFetch runs a Fetch in a goroutine; the result arrives on the channel.
func startFetch(ctx context.Context, b *broker.Broker, req broker.FetchRequest) <-chan fetchResult {
	ch := make(chan fetchResult, 1)
	go func() {
		ds, err := b.Fetch(ctx, req)
		ch <- fetchResult{ds, err}
	}()
	return ch
}

// waitTimers waits until the fake clock has at least n timers, which tells
// that a long poll (or Run) reached its wait.
func waitTimers(t *testing.T, clk *testutil.FakeClock, n int) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		clk.BlockUntil(n)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %d clock timers (have %d)", n, clk.Waiters())
	}
}

// result waits for a background fetch, failing after a real-time timeout.
func result(t *testing.T, ch <-chan fetchResult) fetchResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("fetch did not return")
		return fetchResult{}
	}
}

// notReturned checks that a background fetch is still waiting.
func notReturned(t *testing.T, ch <-chan fetchResult) {
	t.Helper()
	select {
	case r := <-ch:
		t.Fatalf("fetch returned early: %v, %v", offsets(r.ds), r.err)
	case <-time.After(20 * time.Millisecond):
	}
}

// --- a store spy ---

// spyStore counts every Store call, records group changes, and fails the
// methods named in fail.
type spyStore struct {
	broker.Store
	calls atomic.Int64
	// hideMessages makes ReadMessages find nothing, as if retention had
	// deleted the messages while their pending entries stayed.
	hideMessages atomic.Bool

	mu       sync.Mutex
	fail     map[string]error
	hooks    map[string]func() // run on a call, before the store does it
	changes  []broker.GroupChange
	byMethod map[string]int
}

func (s *spyStore) failOn(method string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail == nil {
		s.fail = map[string]error{}
	}
	s.fail[method] = err
}

// onCall runs f on every later call of method, before the call's error
// (failOn) is returned or the store runs it.
func (s *spyStore) onCall(method string, f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hooks == nil {
		s.hooks = map[string]func(){}
	}
	s.hooks[method] = f
}

func (s *spyStore) hit(method string) error {
	s.calls.Add(1)
	s.mu.Lock()
	if s.byMethod == nil {
		s.byMethod = map[string]int{}
	}
	s.byMethod[method]++
	hook, err := s.hooks[method], s.fail[method]
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	return err
}

// methodCalls returns how many times each Store method was called since
// the last call, and resets the counts.
func (s *spyStore) methodCalls() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.byMethod
	s.byMethod = nil
	if m == nil {
		m = map[string]int{}
	}
	return m
}

func (s *spyStore) groupChanges() []broker.GroupChange {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.changes)
}

func (s *spyStore) CreateTopic(ctx context.Context, name string, st broker.TopicSettings, now time.Time) (broker.TopicInfo, error) {
	if err := s.hit("CreateTopic"); err != nil {
		return broker.TopicInfo{}, err
	}
	return s.Store.CreateTopic(ctx, name, st, now)
}

func (s *spyStore) GetTopic(ctx context.Context, name string) (broker.TopicInfo, error) {
	if err := s.hit("GetTopic"); err != nil {
		return broker.TopicInfo{}, err
	}
	return s.Store.GetTopic(ctx, name)
}

func (s *spyStore) ListTopics(ctx context.Context) ([]broker.TopicInfo, error) {
	if err := s.hit("ListTopics"); err != nil {
		return nil, err
	}
	return s.Store.ListTopics(ctx)
}

func (s *spyStore) UpdateTopic(ctx context.Context, name string, st broker.TopicSettings) (broker.TopicInfo, error) {
	if err := s.hit("UpdateTopic"); err != nil {
		return broker.TopicInfo{}, err
	}
	return s.Store.UpdateTopic(ctx, name, st)
}

func (s *spyStore) DeleteTopic(ctx context.Context, name string) error {
	if err := s.hit("DeleteTopic"); err != nil {
		return err
	}
	return s.Store.DeleteTopic(ctx, name)
}

func (s *spyStore) Append(ctx context.Context, topic string, msgs []broker.NewMessage, now time.Time) ([]int64, error) {
	if err := s.hit("Append"); err != nil {
		return nil, err
	}
	return s.Store.Append(ctx, topic, msgs, now)
}

func (s *spyStore) ReadRange(ctx context.Context, topic string, from int64, limit int, maxBytes int64) ([]broker.Message, error) {
	if err := s.hit("ReadRange"); err != nil {
		return nil, err
	}
	return s.Store.ReadRange(ctx, topic, from, limit, maxBytes)
}

func (s *spyStore) ReadMessages(ctx context.Context, topic string, offs []int64) ([]broker.Message, error) {
	if err := s.hit("ReadMessages"); err != nil {
		return nil, err
	}
	if s.hideMessages.Load() {
		return nil, nil
	}
	return s.Store.ReadMessages(ctx, topic, offs)
}

func (s *spyStore) Counts(ctx context.Context, topic string) (broker.TopicCounts, error) {
	if err := s.hit("Counts"); err != nil {
		return broker.TopicCounts{}, err
	}
	return s.Store.Counts(ctx, topic)
}

func (s *spyStore) GetOrCreateGroup(ctx context.Context, topic, group string, start broker.Start, now time.Time) (broker.GroupState, error) {
	if err := s.hit("GetOrCreateGroup"); err != nil {
		return broker.GroupState{}, err
	}
	return s.Store.GetOrCreateGroup(ctx, topic, group, start, now)
}

func (s *spyStore) GetGroup(ctx context.Context, topic, group string) (broker.GroupState, error) {
	if err := s.hit("GetGroup"); err != nil {
		return broker.GroupState{}, err
	}
	return s.Store.GetGroup(ctx, topic, group)
}

func (s *spyStore) ListGroups(ctx context.Context, topic string) ([]broker.GroupState, error) {
	if err := s.hit("ListGroups"); err != nil {
		return nil, err
	}
	return s.Store.ListGroups(ctx, topic)
}

func (s *spyStore) DeleteGroup(ctx context.Context, topic, group string) error {
	if err := s.hit("DeleteGroup"); err != nil {
		return err
	}
	return s.Store.DeleteGroup(ctx, topic, group)
}

func (s *spyStore) ApplyGroupChange(ctx context.Context, c broker.GroupChange) error {
	if err := s.hit("ApplyGroupChange"); err != nil {
		return err
	}
	s.mu.Lock()
	s.changes = append(s.changes, c)
	s.mu.Unlock()
	return s.Store.ApplyGroupChange(ctx, c)
}

func (s *spyStore) ResetGroup(ctx context.Context, topic, group string, target broker.ResetTarget, now time.Time) (broker.GroupState, error) {
	if err := s.hit("ResetGroup"); err != nil {
		return broker.GroupState{}, err
	}
	return s.Store.ResetGroup(ctx, topic, group, target, now)
}

func (s *spyStore) ApplyRetention(ctx context.Context, topic string, olderThan time.Time, maxMessages int64) (broker.RetentionResult, error) {
	if err := s.hit("ApplyRetention"); err != nil {
		return broker.RetentionResult{}, err
	}
	return s.Store.ApplyRetention(ctx, topic, olderThan, maxMessages)
}

func (s *spyStore) PurgeTopic(ctx context.Context, topic string) error {
	if err := s.hit("PurgeTopic"); err != nil {
		return err
	}
	return s.Store.PurgeTopic(ctx, topic)
}

func (s *spyStore) ReplayDLQ(ctx context.Context, dlq, topic string, limit int, now time.Time, rewrite func(broker.Message) broker.NewMessage) ([]int64, error) {
	if err := s.hit("ReplayDLQ"); err != nil {
		return nil, err
	}
	return s.Store.ReplayDLQ(ctx, dlq, topic, limit, now, rewrite)
}

// --- a recording slog handler ---

type logRecord struct {
	level slog.Level
	msg   string
	attrs map[string]slog.Value
}

type recordHandler struct {
	mu      sync.Mutex
	records []logRecord
}

func (h *recordHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordHandler) Handle(_ context.Context, r slog.Record) error {
	rec := logRecord{level: r.Level, msg: r.Message, attrs: map[string]slog.Value{}}
	r.Attrs(func(a slog.Attr) bool {
		rec.attrs[a.Key] = a.Value
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, rec)
	h.mu.Unlock()
	return nil
}

func (h *recordHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordHandler) WithGroup(string) slog.Handler      { return h }

func (h *recordHandler) at(level slog.Level) []logRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []logRecord
	for _, r := range h.records {
		if r.level == level {
			out = append(out, r)
		}
	}
	return out
}
