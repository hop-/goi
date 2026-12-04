package broker

import (
	"context"
	"time"
)

// Store is the storage the broker consumes (spec §5.1). Every method is
// one atomic operation: a mutation that spans topics, messages, groups and
// pending entries is a single call, so an implementation can run it in one
// transaction, and it either applies fully or not at all.
//
// Errors wrap the broker sentinels: a missing topic or group wraps
// ErrNotFound, a duplicate ErrAlreadyExists, a bad argument
// ErrInvalidArgument. Names and settings arrive validated by the broker.
// Returned values never alias the store's internal state, and the store
// never keeps slices or maps passed to it. Times are stored with
// millisecond precision. The conformance suite internal/store/storetest
// defines the contract in detail.
type Store interface {
	// CreateTopic creates a topic with its next offset at 1.
	CreateTopic(ctx context.Context, name string, s TopicSettings, now time.Time) (TopicInfo, error)
	// GetTopic returns a topic.
	GetTopic(ctx context.Context, name string) (TopicInfo, error)
	// ListTopics returns every topic, sorted by name.
	ListTopics(ctx context.Context) ([]TopicInfo, error)
	// UpdateTopic replaces a topic's settings.
	UpdateTopic(ctx context.Context, name string, s TopicSettings) (TopicInfo, error)
	// DeleteTopic deletes a topic, its messages, its groups and their
	// pending entries (R-22). Its DLQ topic is untouched.
	DeleteTopic(ctx context.Context, name string) error

	// Append appends msgs to a topic with published_at = now and returns
	// their offsets, consecutive from the topic's next offset.
	Append(ctx context.Context, topic string, msgs []NewMessage, now time.Time) ([]int64, error)
	// ReadRange returns up to limit messages with offset >= from in offset
	// order, stopping before the total Size would exceed maxBytes but
	// always returning at least one message when one exists. maxBytes <= 0
	// means no byte bound.
	ReadRange(ctx context.Context, topic string, from int64, limit int, maxBytes int64) ([]Message, error)
	// ReadMessages returns the messages at offsets that still exist, in
	// offset order; missing offsets are skipped.
	ReadMessages(ctx context.Context, topic string, offsets []int64) ([]Message, error)
	// Counts returns a topic's offsets and totals.
	Counts(ctx context.Context, topic string) (TopicCounts, error)

	// GetOrCreateGroup returns a group, creating it when missing with its
	// next offset at the topic's earliest available offset
	// (StartEarliest) or its next offset (StartLatest) (R-9). start is
	// ignored for an existing group.
	GetOrCreateGroup(ctx context.Context, topic, group string, start Start, now time.Time) (GroupState, error)
	// GetGroup returns a group.
	GetGroup(ctx context.Context, topic, group string) (GroupState, error)
	// ListGroups returns a topic's groups, sorted by name.
	ListGroups(ctx context.Context, topic string) ([]GroupState, error)
	// DeleteGroup deletes a group and its pending entries.
	DeleteGroup(ctx context.Context, topic, group string) error
	// ApplyGroupChange applies a change set to one group atomically
	// (deliveries, acks, nacks, extends, dead-letters with their DLQ
	// appends; R-8, R-12).
	ApplyGroupChange(ctx context.Context, c GroupChange) error
	// ResetGroup sets a group's next offset from target and clears its
	// pending entries, creating the group when missing (R-15). An offset
	// target must be between 1 and the topic's next offset.
	ResetGroup(ctx context.Context, topic, group string, target ResetTarget, now time.Time) (GroupState, error)

	// ApplyRetention deletes a topic's messages published before
	// olderThan (zero: no age limit) and the oldest beyond maxMessages
	// (0: no cap), drops the pending entries of deleted offsets, and moves
	// every group's next offset below the earliest available offset up to
	// it (R-10).
	ApplyRetention(ctx context.Context, topic string, olderThan time.Time, maxMessages int64) (RetentionResult, error)
	// PurgeTopic deletes every message of a topic and resets every group
	// to the topic's next offset with no pending entries (R-14).
	PurgeTopic(ctx context.Context, topic string) error
	// ReplayDLQ moves up to limit of the oldest messages of the topic dlq to
	// topic, appending rewrite(m) for each with published_at = now and
	// deleting them from dlq (dropping the dlq groups' pending entries for
	// them and moving those groups' next offsets as retention does), in
	// one transaction (R-16). It returns the new offsets in topic.
	ReplayDLQ(ctx context.Context, dlq, topic string, limit int, now time.Time, rewrite func(Message) NewMessage) ([]int64, error)

	// Close releases the store.
	Close() error
}

// GroupChange is a set of changes to one group's state, applied
// atomically by Store.ApplyGroupChange. The group must exist.
type GroupChange struct {
	Topic string
	Group string
	// NextOffset is the group's new next offset; 0 leaves it unchanged.
	NextOffset int64
	// Set adds or replaces pending entries (deliveries, nacks, extends).
	Set map[int64]PendingEntry
	// Remove deletes pending entries (acks, dead-letters); offsets that
	// are not pending are ignored.
	Remove []int64
	// DeadLetters are appended to DLQTopic, which is created with
	// DLQSettings when missing.
	DeadLetters []NewMessage
	DLQTopic    string
	DLQSettings TopicSettings
	// Now is the time for DLQ creation and appends.
	Now time.Time
}

// RetentionResult reports what Store.ApplyRetention removed.
type RetentionResult struct {
	DeletedMessages int64
	DroppedPending  int64
}
