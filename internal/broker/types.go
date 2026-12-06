package broker

import "time"

// Offsets are 1-based int64 values, gapless at append time; 0 means "none"
// everywhere (spec §1). Times are kept at millisecond precision, the
// precision the stores persist.

// NewMessage is a message to publish.
type NewMessage struct {
	Headers map[string]string
	Payload []byte
}

// Size is the message's size for the R-20 and R-21 limits: payload bytes
// plus every header key and value.
func (m NewMessage) Size() int64 { return messageSize(m.Headers, m.Payload) }

// Message is a stored message. It is immutable once appended.
type Message struct {
	Offset      int64
	PublishedAt time.Time
	Headers     map[string]string
	Payload     []byte
}

// Size is the message's size for the R-20 and R-21 limits.
func (m Message) Size() int64 { return messageSize(m.Headers, m.Payload) }

func messageSize(h map[string]string, payload []byte) int64 {
	n := int64(len(payload))
	for k, v := range h {
		n += int64(len(k) + len(v))
	}
	return n
}

// Delivery is one hand-out of a message to a consumer of a group (spec
// §4.4).
type Delivery struct {
	Topic string
	Message
	DeliveryCount int
	AckDeadline   time.Time
}

// TopicSettings are the per-topic settings of R-19.
type TopicSettings struct {
	MaxAge      time.Duration // 0 = keep forever
	MaxMessages int64         // 0 = no cap
	AckWait     time.Duration // 1 s – 12 h
	MaxDeliver  int           // 0 = unlimited attempts, no DLQ
}

// Bounds of TopicSettings.AckWait (R-19).
const (
	MinAckWait = time.Second
	MaxAckWait = 12 * time.Hour
)

// SettingsUpdate changes some topic settings; nil fields keep their value
// (or the default, on CreateTopic).
type SettingsUpdate struct {
	MaxAge      *time.Duration
	MaxMessages *int64
	AckWait     *time.Duration
	MaxDeliver  *int
}

// TopicInfo describes a topic.
type TopicInfo struct {
	Name      string
	CreatedAt time.Time
	Settings  TopicSettings
}

// TopicCounts are a topic's message counters, as the store reports them.
type TopicCounts struct {
	FirstOffset int64 // earliest available offset, 0 when the topic is empty
	NextOffset  int64 // offset the next appended message gets
	Count       int64 // messages stored
	Bytes       int64 // sum of Message.Size
}

// TopicStats is the TopicStats result (spec §4.4).
type TopicStats struct {
	TopicInfo
	TopicCounts
	Groups []string
}

// PendingEntry is one in-flight message of a group.
type PendingEntry struct {
	DeliveryCount int
	Deadline      time.Time
}

// GroupState is a group's stored state (spec §2): the cursor and the
// in-flight messages. ack_floor is derived (AckFloor), never stored.
type GroupState struct {
	Topic      string
	Name       string
	CreatedAt  time.Time
	NextOffset int64
	Pending    map[int64]PendingEntry
}

// AckFloor returns (min(pending) or next_offset) − 1: every offset at or
// below it is done.
func (g GroupState) AckFloor() int64 {
	floor := g.NextOffset
	for off := range g.Pending {
		if off < floor {
			floor = off
		}
	}
	return floor - 1
}

// Info returns the group's description without its pending map.
func (g GroupState) Info() GroupInfo {
	return GroupInfo{Topic: g.Topic, Name: g.Name, CreatedAt: g.CreatedAt, NextOffset: g.NextOffset}
}

// GroupInfo describes a group.
type GroupInfo struct {
	Topic      string
	Name       string
	CreatedAt  time.Time
	NextOffset int64
}

// GroupStats is the GroupStats result (spec §4.4).
type GroupStats struct {
	GroupInfo
	AckFloor int64
	Pending  int64 // in-flight messages
	Expired  int64 // in-flight messages whose deadline has passed
	Lag      int64 // available messages not yet delivered to the group
}

// Start is where a new group begins (R-9).
type Start int

// Group start positions. The zero value is StartEarliest, the default.
const (
	StartEarliest Start = iota // the topic's earliest available offset
	StartLatest                // the topic's next offset
)

// ResetKind is the kind of ResetTarget (R-15).
type ResetKind int

// Reset targets.
const (
	ResetEarliest ResetKind = iota // earliest available offset
	ResetLatest                    // next offset
	ResetOffset                    // ResetTarget.Offset
	ResetTime                      // first message with published_at >= ResetTarget.Time
)

// ResetTarget is where ResetGroup moves a group's cursor.
type ResetTarget struct {
	Kind   ResetKind
	Offset int64
	Time   time.Time
}

// FetchRequest is a Fetch call (spec §4.4).
type FetchRequest struct {
	Topic string
	Group string
	Max   int           // 1–1,000; 0 means 1 (R-21)
	Wait  time.Duration // 0 returns at once; capped at MaxWait (R-11)
	Start Start         // for a new group only (R-9)
	// MaxBytes lowers the result's byte bound (R-21) below
	// Options.MaxFetchBytes for this call; 0 keeps MaxFetchBytes. At least
	// one message is still returned when one is available. The wire
	// Fetch.max_bytes (R-39) and MCP's MCP_MAX_RESULT_BYTES (R-33) set it.
	MaxBytes int64
}

// AckItem names one delivery attempt in Ack, Nack and Extend (R-5): the
// offset and the delivery count of the attempt being answered, as the
// Delivery carried it. DeliveryCount 0 means any attempt (by offset
// alone).
type AckItem struct {
	Offset        int64
	DeliveryCount int
}

// AnyAttempt returns items that name offsets regardless of the attempt
// (DeliveryCount 0), for callers that ack by offset alone.
func AnyAttempt(offsets ...int64) []AckItem {
	items := make([]AckItem, len(offsets))
	for i, off := range offsets {
		items[i] = AckItem{Offset: off}
	}
	return items
}

// NackRequest is a Nack call (spec §4.4).
type NackRequest struct {
	Topic      string
	Group      string
	Items      []AckItem
	Delay      time.Duration // redeliver after delay (R-6)
	DeadLetter bool          // dead-letter at once (R-6, R-8)
}

// AckResult is the Ack result (R-5).
type AckResult struct {
	Acked      []int64
	NotPending []int64
}

// NackResult is the Nack result (R-6).
type NackResult struct {
	Nacked     []int64
	NotPending []int64
}

// ExtendResult is the Extend result (R-7).
type ExtendResult struct {
	Extended   []int64
	NotPending []int64
}

// Headers the broker sets on dead-lettered and replayed messages (R-8,
// R-16).
const (
	HeaderDLQPrefix    = "goi-dlq-"
	HeaderDLQTopic     = "goi-dlq-topic"
	HeaderDLQOffset    = "goi-dlq-offset"
	HeaderDLQGroup     = "goi-dlq-group"
	HeaderDLQReason    = "goi-dlq-reason"
	HeaderReplayedFrom = "goi-replayed-from"
)

// Values of HeaderDLQReason.
const (
	ReasonMaxDeliver = "max_deliver"
	ReasonNack       = "nack"
)
