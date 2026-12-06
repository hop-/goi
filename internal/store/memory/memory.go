// Package memory is an in-memory broker.Store: maps and slices behind one
// mutex. It backs tests and STORAGE=memory; its data is lost on restart.
package memory

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/hop-/goi/internal/broker"
)

// Store is an in-memory broker.Store. The zero value is not usable; call
// New.
type Store struct {
	mu     sync.Mutex
	topics map[string]*topic
	closed bool
}

type topic struct {
	info       broker.TopicInfo
	nextOffset int64
	messages   []broker.Message // ascending offsets, possibly with gaps
	// dead is the number of zeroed slots before messages[0] in its
	// backing array, left by dropFirst. Every reassignment of messages
	// must reset it (a new backing array) or adjust it (a reslice of the
	// same array).
	dead   int
	bytes  int64
	groups map[string]*group
}

type group struct {
	name       string
	createdAt  time.Time
	nextOffset int64
	pending    map[int64]broker.PendingEntry
}

var _ broker.Store = (*Store)(nil)

// New returns an empty store.
func New() *Store {
	return &Store{topics: make(map[string]*topic)}
}

func ms(t time.Time) time.Time { return time.UnixMilli(t.UnixMilli()) }

func copyHeaders(h map[string]string) map[string]string {
	if len(h) == 0 {
		return nil
	}
	return maps.Clone(h)
}

func copyMessage(m broker.Message) broker.Message {
	m.Headers = copyHeaders(m.Headers)
	m.Payload = slices.Clone(m.Payload)
	if m.Payload == nil {
		m.Payload = []byte{}
	}
	return m
}

func (s *Store) check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.closed {
		return fmt.Errorf("memory store: %w: closed", broker.ErrUnavailable)
	}
	return nil
}

// getTopic returns the named topic or a not-found error. The caller holds
// s.mu.
func (s *Store) getTopic(name string) (*topic, error) {
	t, ok := s.topics[name]
	if !ok {
		return nil, fmt.Errorf("topic %q %w", name, broker.ErrNotFound)
	}
	return t, nil
}

func (t *topic) getGroup(name string) (*group, error) {
	g, ok := t.groups[name]
	if !ok {
		return nil, fmt.Errorf("group %q of topic %q %w", name, t.info.Name, broker.ErrNotFound)
	}
	return g, nil
}

// earliest returns the topic's earliest available offset: the first
// stored message, or the next offset when it holds none.
func (t *topic) earliest() int64 {
	if len(t.messages) == 0 {
		return t.nextOffset
	}
	return t.messages[0].Offset
}

// index returns the position of the first message with offset >= off.
func (t *topic) index(off int64) int {
	return sort.Search(len(t.messages), func(i int) bool { return t.messages[i].Offset >= off })
}

func (g *group) state(topic string) broker.GroupState {
	return broker.GroupState{
		Topic:      topic,
		Name:       g.name,
		CreatedAt:  g.createdAt,
		NextOffset: g.nextOffset,
		Pending:    maps.Clone(g.pending),
	}
}

// CreateTopic implements broker.Store.
func (s *Store) CreateTopic(ctx context.Context, name string, set broker.TopicSettings, now time.Time) (broker.TopicInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return broker.TopicInfo{}, err
	}
	if _, ok := s.topics[name]; ok {
		return broker.TopicInfo{}, fmt.Errorf("topic %q %w", name, broker.ErrAlreadyExists)
	}
	t := &topic{
		info:       broker.TopicInfo{Name: name, CreatedAt: ms(now), Settings: set},
		nextOffset: 1,
		groups:     make(map[string]*group),
	}
	s.topics[name] = t
	return t.info, nil
}

// GetTopic implements broker.Store.
func (s *Store) GetTopic(ctx context.Context, name string) (broker.TopicInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return broker.TopicInfo{}, err
	}
	t, err := s.getTopic(name)
	if err != nil {
		return broker.TopicInfo{}, err
	}
	return t.info, nil
}

// ListTopics implements broker.Store.
func (s *Store) ListTopics(ctx context.Context) ([]broker.TopicInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return nil, err
	}
	out := make([]broker.TopicInfo, 0, len(s.topics))
	for _, name := range slices.Sorted(maps.Keys(s.topics)) {
		out = append(out, s.topics[name].info)
	}
	return out, nil
}

// UpdateTopic implements broker.Store.
func (s *Store) UpdateTopic(ctx context.Context, name string, set broker.TopicSettings) (broker.TopicInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return broker.TopicInfo{}, err
	}
	t, err := s.getTopic(name)
	if err != nil {
		return broker.TopicInfo{}, err
	}
	t.info.Settings = set
	return t.info, nil
}

// DeleteTopic implements broker.Store.
func (s *Store) DeleteTopic(ctx context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return err
	}
	if _, err := s.getTopic(name); err != nil {
		return err
	}
	delete(s.topics, name)
	return nil
}

// appendLocked appends msgs to t at now and returns their offsets.
func (t *topic) appendLocked(msgs []broker.NewMessage, now time.Time) []int64 {
	offsets := make([]int64, len(msgs))
	for i, nm := range msgs {
		m := copyMessage(broker.Message{
			Offset:      t.nextOffset,
			PublishedAt: ms(now),
			Headers:     nm.Headers,
			Payload:     nm.Payload,
		})
		c := cap(t.messages)
		t.messages = append(t.messages, m)
		if cap(t.messages) != c { // a new backing array: no dead prefix
			t.dead = 0
		}
		t.bytes += m.Size()
		offsets[i] = t.nextOffset
		t.nextOffset++
	}
	return offsets
}

// Append implements broker.Store.
func (s *Store) Append(ctx context.Context, name string, msgs []broker.NewMessage, now time.Time) ([]int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return nil, err
	}
	t, err := s.getTopic(name)
	if err != nil {
		return nil, err
	}
	return t.appendLocked(msgs, now), nil
}

// ReadRange implements broker.Store.
func (s *Store) ReadRange(ctx context.Context, name string, from int64, limit int, maxBytes int64) ([]broker.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return nil, err
	}
	t, err := s.getTopic(name)
	if err != nil {
		return nil, err
	}
	var out []broker.Message
	var size int64
	for i := t.index(from); i < len(t.messages) && len(out) < limit; i++ {
		m := t.messages[i]
		if maxBytes > 0 && len(out) > 0 && size+m.Size() > maxBytes {
			break
		}
		size += m.Size()
		out = append(out, copyMessage(m))
	}
	return out, nil
}

// ReadMessages implements broker.Store.
func (s *Store) ReadMessages(ctx context.Context, name string, offsets []int64) ([]broker.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return nil, err
	}
	t, err := s.getTopic(name)
	if err != nil {
		return nil, err
	}
	sorted := slices.Clone(offsets)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	var out []broker.Message
	for _, off := range sorted {
		if i := t.index(off); i < len(t.messages) && t.messages[i].Offset == off {
			out = append(out, copyMessage(t.messages[i]))
		}
	}
	return out, nil
}

// Counts implements broker.Store.
func (s *Store) Counts(ctx context.Context, name string) (broker.TopicCounts, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return broker.TopicCounts{}, err
	}
	t, err := s.getTopic(name)
	if err != nil {
		return broker.TopicCounts{}, err
	}
	c := broker.TopicCounts{NextOffset: t.nextOffset, Count: int64(len(t.messages)), Bytes: t.bytes}
	if len(t.messages) > 0 {
		c.FirstOffset = t.messages[0].Offset
	}
	return c, nil
}

// GetOrCreateGroup implements broker.Store.
func (s *Store) GetOrCreateGroup(ctx context.Context, name, groupName string, start broker.Start, now time.Time) (broker.GroupState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return broker.GroupState{}, err
	}
	t, err := s.getTopic(name)
	if err != nil {
		return broker.GroupState{}, err
	}
	g, ok := t.groups[groupName]
	if !ok {
		next := t.earliest()
		if start == broker.StartLatest {
			next = t.nextOffset
		}
		g = &group{name: groupName, createdAt: ms(now), nextOffset: next, pending: map[int64]broker.PendingEntry{}}
		t.groups[groupName] = g
	}
	return g.state(name), nil
}

// GetGroup implements broker.Store.
func (s *Store) GetGroup(ctx context.Context, name, groupName string) (broker.GroupState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return broker.GroupState{}, err
	}
	t, err := s.getTopic(name)
	if err != nil {
		return broker.GroupState{}, err
	}
	g, err := t.getGroup(groupName)
	if err != nil {
		return broker.GroupState{}, err
	}
	return g.state(name), nil
}

// ListGroups implements broker.Store.
func (s *Store) ListGroups(ctx context.Context, name string) ([]broker.GroupState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return nil, err
	}
	t, err := s.getTopic(name)
	if err != nil {
		return nil, err
	}
	out := make([]broker.GroupState, 0, len(t.groups))
	for _, gn := range slices.Sorted(maps.Keys(t.groups)) {
		out = append(out, t.groups[gn].state(name))
	}
	return out, nil
}

// DeleteGroup implements broker.Store.
func (s *Store) DeleteGroup(ctx context.Context, name, groupName string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return err
	}
	t, err := s.getTopic(name)
	if err != nil {
		return err
	}
	if _, err := t.getGroup(groupName); err != nil {
		return err
	}
	delete(t.groups, groupName)
	return nil
}

// ApplyGroupChange implements broker.Store. Every check happens before
// the first change, so an error leaves the state untouched.
func (s *Store) ApplyGroupChange(ctx context.Context, c broker.GroupChange) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return err
	}
	t, err := s.getTopic(c.Topic)
	if err != nil {
		return err
	}
	g, err := t.getGroup(c.Group)
	if err != nil {
		return err
	}
	if c.NextOffset < 0 {
		return fmt.Errorf("group %q of topic %q: %w: next offset %d", c.Group, c.Topic, broker.ErrInvalidArgument, c.NextOffset)
	}
	var dlq *topic
	if len(c.DeadLetters) > 0 {
		if c.DLQTopic == "" || c.DLQTopic == c.Topic {
			return fmt.Errorf("group %q of topic %q: %w: dead letters need a separate DLQ topic", c.Group, c.Topic, broker.ErrInvalidArgument)
		}
		dlq = s.topics[c.DLQTopic]
		if dlq == nil {
			dlq = &topic{
				info:       broker.TopicInfo{Name: c.DLQTopic, CreatedAt: ms(c.Now), Settings: c.DLQSettings},
				nextOffset: 1,
				groups:     make(map[string]*group),
			}
			s.topics[c.DLQTopic] = dlq
		}
	}
	if c.NextOffset > 0 {
		g.nextOffset = c.NextOffset
	}
	for off, p := range c.Set {
		p.Deadline = ms(p.Deadline)
		g.pending[off] = p
	}
	for _, off := range c.Remove {
		delete(g.pending, off)
	}
	if dlq != nil {
		dlq.appendLocked(c.DeadLetters, c.Now)
	}
	return nil
}

// ResetGroup implements broker.Store.
func (s *Store) ResetGroup(ctx context.Context, name, groupName string, target broker.ResetTarget, now time.Time) (broker.GroupState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return broker.GroupState{}, err
	}
	t, err := s.getTopic(name)
	if err != nil {
		return broker.GroupState{}, err
	}
	var next int64
	switch target.Kind {
	case broker.ResetEarliest:
		next = t.earliest()
	case broker.ResetLatest:
		next = t.nextOffset
	case broker.ResetOffset:
		if target.Offset < 1 || target.Offset > t.nextOffset {
			return broker.GroupState{}, fmt.Errorf("reset group %q of topic %q: %w: offset %d is outside 1-%d", groupName, name, broker.ErrInvalidArgument, target.Offset, t.nextOffset)
		}
		next = target.Offset
	case broker.ResetTime:
		at := ms(target.Time)
		i := sort.Search(len(t.messages), func(i int) bool { return !t.messages[i].PublishedAt.Before(at) })
		next = t.nextOffset
		if i < len(t.messages) {
			next = t.messages[i].Offset
		}
	default:
		return broker.GroupState{}, fmt.Errorf("reset group %q of topic %q: %w: unknown target kind %d", groupName, name, broker.ErrInvalidArgument, target.Kind)
	}
	g, ok := t.groups[groupName]
	if !ok {
		g = &group{name: groupName, createdAt: ms(now)}
		t.groups[groupName] = g
	}
	g.nextOffset = next
	g.pending = map[int64]broker.PendingEntry{}
	return g.state(name), nil
}

// dropFirst deletes t's first n messages, drops the pending entries of
// deleted offsets and moves group cursors up to the new earliest offset.
// It returns the number of dropped pending entries.
func (t *topic) dropFirst(n int) int64 {
	if n <= 0 {
		return 0
	}
	deleted := make(map[int64]struct{}, n)
	for _, m := range t.messages[:n] {
		deleted[m.Offset] = struct{}{}
		t.bytes -= m.Size()
	}
	// Zero the dropped slots so their payloads can be freed, and reslice;
	// copy into a new array only once the dead prefix passes half of the
	// backing array, so a pass costs O(n), amortized.
	clear(t.messages[:n])
	t.messages = t.messages[n:]
	t.dead += n
	if t.dead > (t.dead+cap(t.messages))/2 {
		t.messages = slices.Clone(t.messages)
		t.dead = 0
	}
	earliest := t.earliest()
	var dropped int64
	for _, g := range t.groups {
		for off := range g.pending {
			if _, ok := deleted[off]; ok {
				delete(g.pending, off)
				dropped++
			}
		}
		if g.nextOffset < earliest {
			g.nextOffset = earliest
		}
	}
	return dropped
}

// ApplyRetention implements broker.Store.
func (s *Store) ApplyRetention(ctx context.Context, name string, olderThan time.Time, maxMessages int64) (broker.RetentionResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return broker.RetentionResult{}, err
	}
	t, err := s.getTopic(name)
	if err != nil {
		return broker.RetentionResult{}, err
	}
	n := 0
	if !olderThan.IsZero() {
		cut := ms(olderThan)
		// published_at is non-decreasing in offset order.
		n = sort.Search(len(t.messages), func(i int) bool { return !t.messages[i].PublishedAt.Before(cut) })
	}
	if maxMessages > 0 && int64(len(t.messages)-n) > maxMessages {
		n = len(t.messages) - int(maxMessages)
	}
	dropped := t.dropFirst(n)
	return broker.RetentionResult{DeletedMessages: int64(n), DroppedPending: dropped}, nil
}

// PurgeTopic implements broker.Store.
func (s *Store) PurgeTopic(ctx context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return err
	}
	t, err := s.getTopic(name)
	if err != nil {
		return err
	}
	t.messages = nil
	t.dead = 0
	t.bytes = 0
	for _, g := range t.groups {
		g.nextOffset = t.nextOffset
		g.pending = map[int64]broker.PendingEntry{}
	}
	return nil
}

// ReplayDLQ implements broker.Store.
func (s *Store) ReplayDLQ(ctx context.Context, dlqName, name string, limit int, now time.Time, rewrite func(broker.Message) broker.NewMessage) ([]int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(ctx); err != nil {
		return nil, err
	}
	if dlqName == name {
		return nil, fmt.Errorf("replay %q: %w: source and target are the same topic", name, broker.ErrInvalidArgument)
	}
	dlq, err := s.getTopic(dlqName)
	if err != nil {
		return nil, err
	}
	t, err := s.getTopic(name)
	if err != nil {
		return nil, err
	}
	n := min(limit, len(dlq.messages))
	if n <= 0 {
		return nil, nil
	}
	msgs := make([]broker.NewMessage, n)
	for i, m := range dlq.messages[:n] {
		msgs[i] = rewrite(copyMessage(m))
	}
	offsets := t.appendLocked(msgs, now)
	dlq.dropFirst(n)
	return offsets, nil
}

// Close implements broker.Store. Later calls fail with ErrUnavailable.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}
