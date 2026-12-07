package broker

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// --- topic management (admin) ---

// CreateTopic creates a topic with the default settings changed by upd
// (R-17, R-19). Dead-letter topics can't be created directly.
func (b *Broker) CreateTopic(ctx context.Context, name string, upd SettingsUpdate) (TopicInfo, error) {
	const op = "create topic"
	if err := b.authorize(ctx, op, ActionAdmin, Resource{Topic: name}); err != nil {
		return TopicInfo{}, err
	}
	if err := validateCreatable(name); err != nil {
		return TopicInfo{}, fmt.Errorf("%s: %w", op, err)
	}
	s := upd.apply(b.opts.Defaults)
	if err := validateSettings(s); err != nil {
		return TopicInfo{}, fmt.Errorf("%s: topic %q: %w", op, name, err)
	}
	info, err := b.store.CreateTopic(ctx, name, s, b.now())
	if err != nil {
		return TopicInfo{}, fmt.Errorf("%s: %w", op, err)
	}
	return info, nil
}

// UpdateTopic changes a topic's settings (R-19). A dead-letter topic's
// max_deliver stays 0 (R-8).
func (b *Broker) UpdateTopic(ctx context.Context, name string, upd SettingsUpdate) (TopicInfo, error) {
	const op = "update topic"
	if err := b.authorize(ctx, op, ActionAdmin, Resource{Topic: name}); err != nil {
		return TopicInfo{}, err
	}
	if err := ValidateName("topic", name); err != nil {
		return TopicInfo{}, fmt.Errorf("%s: %w", op, err)
	}
	if IsDLQ(name) && upd.MaxDeliver != nil && *upd.MaxDeliver != 0 {
		return TopicInfo{}, fmt.Errorf("%s: topic %q: %w: a dead-letter topic's max_deliver is always 0", op, name, ErrInvalidArgument)
	}
	unlock, read, err := b.lockExisting(ctx, name)
	if err != nil {
		return TopicInfo{}, fmt.Errorf("%s: %w", op, err)
	}
	defer unlock()
	info, err := b.topicInfo(ctx, name, read)
	if err != nil {
		return TopicInfo{}, fmt.Errorf("%s: %w", op, err)
	}
	s := upd.apply(info.Settings)
	if IsDLQ(name) {
		s.MaxDeliver = 0
	}
	if err := validateSettings(s); err != nil {
		return TopicInfo{}, fmt.Errorf("%s: topic %q: %w", op, name, err)
	}
	info, err = b.store.UpdateTopic(ctx, name, s)
	b.topicWritten() // even on an error: the write may have happened
	if err != nil {
		return TopicInfo{}, fmt.Errorf("%s: %w", op, err)
	}
	return info, nil
}

// apply returns s with the fields upd sets replaced.
func (upd SettingsUpdate) apply(s TopicSettings) TopicSettings {
	if upd.MaxAge != nil {
		s.MaxAge = *upd.MaxAge
	}
	if upd.MaxMessages != nil {
		s.MaxMessages = *upd.MaxMessages
	}
	if upd.AckWait != nil {
		s.AckWait = *upd.AckWait
	}
	if upd.MaxDeliver != nil {
		s.MaxDeliver = *upd.MaxDeliver
	}
	return s
}

// DeleteTopic deletes a topic, its messages, groups and pending state,
// but not its DLQ topic (R-22). Waiting fetches wake and fail not_found.
func (b *Broker) DeleteTopic(ctx context.Context, name string) error {
	const op = "delete topic"
	return b.adminTopic(ctx, op, name, func() error { return b.store.DeleteTopic(ctx, name) })
}

// PurgeTopic deletes every message of a topic and moves every group to
// the topic's next offset with nothing in flight (R-14).
func (b *Broker) PurgeTopic(ctx context.Context, name string) error {
	const op = "purge topic"
	return b.adminTopic(ctx, op, name, func() error { return b.store.PurgeTopic(ctx, name) })
}

// adminTopic runs a topic-wide admin change under the topic lock and
// wakes the topic's waiting fetches.
func (b *Broker) adminTopic(ctx context.Context, op, name string, f func() error) error {
	if err := b.authorize(ctx, op, ActionAdmin, Resource{Topic: name}); err != nil {
		return err
	}
	if err := ValidateName("topic", name); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	unlock, _, err := b.lockExisting(ctx, name)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	err = f()
	b.topicWritten() // a delete; a purge leaves the info alone, but counting it costs only a reread
	unlock()
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	b.signal(name)
	return nil
}

// --- group management (admin) ---

// ResetGroup moves a group's cursor to target and clears its in-flight
// messages (R-15), creating the group when missing.
func (b *Broker) ResetGroup(ctx context.Context, topic, group string, target ResetTarget) (GroupInfo, error) {
	const op = "reset group"
	if err := b.authorize(ctx, op, ActionAdmin, Resource{Topic: topic, Group: group}); err != nil {
		return GroupInfo{}, err
	}
	if err := validateNames(topic, group); err != nil {
		return GroupInfo{}, fmt.Errorf("%s: %w", op, err)
	}
	unlock, _, err := b.lockExisting(ctx, topic)
	if err != nil {
		return GroupInfo{}, fmt.Errorf("%s: %w", op, err)
	}
	g, err := b.store.ResetGroup(ctx, topic, group, target, b.now())
	unlock()
	if err != nil {
		return GroupInfo{}, fmt.Errorf("%s: %w", op, err)
	}
	b.signal(topic) // a reset can make messages available to waiting fetches
	return g.Info(), nil
}

// DeleteGroup deletes a group and its in-flight state.
func (b *Broker) DeleteGroup(ctx context.Context, topic, group string) error {
	const op = "delete group"
	if err := b.authorize(ctx, op, ActionAdmin, Resource{Topic: topic, Group: group}); err != nil {
		return err
	}
	if err := validateNames(topic, group); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	unlock, _, err := b.lockExisting(ctx, topic)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	defer unlock()
	if err := b.store.DeleteGroup(ctx, topic, group); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	return nil
}

func validateNames(topic, group string) error {
	if err := ValidateName("topic", topic); err != nil {
		return err
	}
	return ValidateName("group", group)
}

// ReplayDLQ moves up to limit of the oldest messages of <topic>.dlq back to
// topic as new messages, with the original headers restored (goi-dlq-*
// dropped) and goi-replayed-from added, in one store call (R-16). limit 0
// means MaxFetchMessages. It returns the number of messages moved.
func (b *Broker) ReplayDLQ(ctx context.Context, topic string, limit int) (int, error) {
	const op = "replay dlq"
	if err := b.authorize(ctx, op, ActionAdmin, Resource{Topic: topic}); err != nil {
		return 0, err
	}
	if err := validateCreatable(topic); err != nil {
		return 0, fmt.Errorf("%s: %w", op, err)
	}
	if limit == 0 {
		limit = MaxFetchMessages
	}
	if limit < 1 || limit > MaxFetchMessages {
		return 0, fmt.Errorf("%s: %w: max %d must be 1-%d", op, ErrInvalidArgument, limit, MaxFetchMessages)
	}
	dlq := DLQName(topic)
	// Both must exist; checked DLQ first, as the stores do, so a missing
	// pair reports the DLQ. Unknown names allocate no topic state.
	dlqTS, _, err := b.acquireExisting(ctx, dlq)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", op, err)
	}
	topicTS, _, err := b.acquireExisting(ctx, topic)
	if err != nil {
		b.release(dlq, dlqTS)
		return 0, fmt.Errorf("%s: %w", op, err)
	}
	// Lock order: the topic, then its DLQ. Nothing else holds two topic
	// locks, so this can't deadlock.
	unlock := b.lockState(topic, topicTS)
	unlockDLQ := b.lockState(dlq, dlqTS)
	offsets, err := b.store.ReplayDLQ(ctx, dlq, topic, limit, b.now(), func(m Message) NewMessage {
		return replayed(dlq, m)
	})
	unlockDLQ()
	unlock()
	if err != nil {
		return 0, fmt.Errorf("%s: %w", op, err)
	}
	if len(offsets) > 0 {
		b.signal(topic)
	}
	return len(offsets), nil
}

// replayed returns the message a DLQ message becomes when replayed.
func replayed(dlq string, m Message) NewMessage {
	h := make(map[string]string, len(m.Headers))
	for k, v := range m.Headers {
		if !strings.HasPrefix(k, HeaderDLQPrefix) {
			h[k] = v
		}
	}
	h[HeaderReplayedFrom] = dlq + ":" + strconv.FormatInt(m.Offset, 10)
	return NewMessage{Headers: h, Payload: m.Payload}
}

// --- read views ---

// Peek returns up to limit messages of a topic from offset from (0: the
// earliest) without touching any group (spec §4.4). limit is 1–1,000 (0
// means 1), and the result stops at min(maxBytes, MaxFetchBytes) bytes
// (maxBytes 0: MaxFetchBytes) with at least one message (R-21, R-39).
func (b *Broker) Peek(ctx context.Context, topic string, from int64, limit int, maxBytes int64) ([]Message, error) {
	const op = "peek"
	if err := b.authorize(ctx, op, ActionRead, Resource{Topic: topic}); err != nil {
		return nil, err
	}
	if err := ValidateName("topic", topic); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if limit == 0 {
		limit = 1
	}
	if limit < 1 || limit > MaxFetchMessages {
		return nil, fmt.Errorf("%s: %w: max %d must be 1-%d", op, ErrInvalidArgument, limit, MaxFetchMessages)
	}
	if from < 0 {
		return nil, fmt.Errorf("%s: %w: from_offset %d must not be negative", op, ErrInvalidArgument, from)
	}
	if maxBytes < 0 {
		return nil, fmt.Errorf("%s: %w: max bytes %d must not be negative", op, ErrInvalidArgument, maxBytes)
	}
	msgs, err := b.store.ReadRange(ctx, topic, from, limit, b.byteBound(maxBytes))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	return msgs, nil
}

// ListTopics returns every topic, sorted by name.
func (b *Broker) ListTopics(ctx context.Context) ([]TopicInfo, error) {
	const op = "list topics"
	if err := b.authorize(ctx, op, ActionRead, Resource{}); err != nil {
		return nil, err
	}
	topics, err := b.store.ListTopics(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	return topics, nil
}

// TopicStats returns a topic's settings, offsets, totals and group names.
func (b *Broker) TopicStats(ctx context.Context, topic string) (TopicStats, error) {
	const op = "topic stats"
	if err := b.authorize(ctx, op, ActionRead, Resource{Topic: topic}); err != nil {
		return TopicStats{}, err
	}
	if err := ValidateName("topic", topic); err != nil {
		return TopicStats{}, fmt.Errorf("%s: %w", op, err)
	}
	info, err := b.store.GetTopic(ctx, topic)
	if err != nil {
		return TopicStats{}, fmt.Errorf("%s: %w", op, err)
	}
	counts, err := b.store.Counts(ctx, topic)
	if err != nil {
		return TopicStats{}, fmt.Errorf("%s: %w", op, err)
	}
	groups, err := b.store.ListGroups(ctx, topic)
	if err != nil {
		return TopicStats{}, fmt.Errorf("%s: %w", op, err)
	}
	st := TopicStats{TopicInfo: info, TopicCounts: counts, Groups: make([]string, len(groups))}
	for i, g := range groups {
		st.Groups[i] = g.Name
	}
	return st, nil
}

// ListGroups returns a topic's groups, sorted by name.
func (b *Broker) ListGroups(ctx context.Context, topic string) ([]GroupInfo, error) {
	const op = "list groups"
	if err := b.authorize(ctx, op, ActionRead, Resource{Topic: topic}); err != nil {
		return nil, err
	}
	if err := ValidateName("topic", topic); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	groups, err := b.store.ListGroups(ctx, topic)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	out := make([]GroupInfo, len(groups))
	for i, g := range groups {
		out[i] = g.Info()
	}
	return out, nil
}

// GroupStats returns a group's cursor, derived ack floor, in-flight and
// expired counts, and lag (spec §4.4).
func (b *Broker) GroupStats(ctx context.Context, topic, group string) (GroupStats, error) {
	const op = "group stats"
	if err := b.authorize(ctx, op, ActionRead, Resource{Topic: topic, Group: group}); err != nil {
		return GroupStats{}, err
	}
	if err := validateNames(topic, group); err != nil {
		return GroupStats{}, fmt.Errorf("%s: %w", op, err)
	}
	g, err := b.store.GetGroup(ctx, topic, group)
	if err != nil {
		return GroupStats{}, fmt.Errorf("%s: %w", op, err)
	}
	counts, err := b.store.Counts(ctx, topic)
	if err != nil {
		return GroupStats{}, fmt.Errorf("%s: %w", op, err)
	}
	return ComputeGroupStats(g, counts, b.now()), nil
}

// ComputeGroupStats derives a group's stats from its state and its
// topic's counts at time now: every pending entry is in flight, including
// a released first delivery whose delivery count is 0, and it is expired
// once its deadline is not after now; lag counts the available messages
// at or after the group's next offset. GroupStats and goi utils stats use
// it.
func ComputeGroupStats(g GroupState, counts TopicCounts, now time.Time) GroupStats {
	st := GroupStats{GroupInfo: g.Info(), AckFloor: g.AckFloor(), Pending: int64(len(g.Pending))}
	for _, p := range g.Pending {
		if !p.Deadline.After(now) {
			st.Expired++
		}
	}
	earliest := counts.FirstOffset
	if earliest == 0 {
		earliest = counts.NextOffset
	}
	st.Lag = max(counts.NextOffset-max(g.NextOffset, earliest), 0)
	return st
}
