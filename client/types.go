package client

import (
	"fmt"
	"math"
	"time"

	goiv1 "github.com/hop-/goi/api/goi/v1"
)

// Message is a message to publish.
type Message struct {
	Headers map[string]string
	Payload []byte
}

// StoredMessage is a message as a topic stores it, returned by Peek.
type StoredMessage struct {
	Offset      int64
	PublishedAt time.Time
	Headers     map[string]string
	Payload     []byte
}

// Start is where a new consumer group starts reading (R-9).
type Start int

const (
	// StartEarliest starts a new group at the topic's earliest available
	// message (the default).
	StartEarliest Start = iota
	// StartLatest starts a new group at the topic's next message.
	StartLatest
)

// FetchOptions are the options of Fetch.
type FetchOptions struct {
	// Max is the most deliveries to return, 1–1,000; 0 means 1.
	Max int
	// Wait is how long to wait for a first message when none is
	// available (a long poll); 0 returns at once. The server caps it at
	// 30 s (R-11).
	Wait time.Duration
	// Start applies only when the fetch creates the group.
	Start Start
	// MaxBytes bounds the result's size in bytes (payloads plus header
	// keys and values); the server applies min(MaxBytes, its
	// MAX_FETCH_BYTES), and 0 means MAX_FETCH_BYTES. At least one message
	// is returned when one is available (R-21, R-39).
	MaxBytes int64
}

// AckItem names a delivery attempt to Ack, Nack or Extend: an offset and
// the delivery_count of the attempt. DeliveryCount 0 means any attempt
// (R-5–R-7).
type AckItem struct {
	Offset        int64
	DeliveryCount int
}

// AckResult is Ack's answer: the offsets acked, and those that were not
// pending (already acked, expired and redelivered, or dead-lettered).
type AckResult struct {
	Acked      []int64
	NotPending []int64
}

// NackResult is Nack's answer.
type NackResult struct {
	Nacked     []int64
	NotPending []int64
}

// ExtendResult is Extend's answer.
type ExtendResult struct {
	Extended   []int64
	NotPending []int64
}

// NackOptions are the options of Nack.
type NackOptions struct {
	// Delay redelivers the messages after this long; 0 at once.
	Delay time.Duration
	// DeadLetter moves the messages to the topic's dead-letter topic at
	// once (R-8).
	DeadLetter bool
}

// PeekOptions are the options of Peek.
type PeekOptions struct {
	// From is the first offset to read; 0 means the earliest.
	From int64
	// Max is the most messages to return, 1–1,000; 0 means 1.
	Max int
	// MaxBytes bounds the result's size like FetchOptions.MaxBytes.
	MaxBytes int64
}

// TopicSettings are a topic's settings (R-19).
type TopicSettings struct {
	MaxAge      time.Duration // 0 keeps messages forever
	MaxMessages int64         // 0 means no cap
	AckWait     time.Duration // how long a delivery stays pending
	MaxDeliver  int           // attempts before dead-lettering; 0 = unlimited
}

// TopicSettingsUpdate changes some of a topic's settings: nil fields keep
// their value (or the server default, for a new topic).
type TopicSettingsUpdate struct {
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

// TopicStats are a topic's counts.
type TopicStats struct {
	TopicInfo
	FirstOffset int64 // earliest available offset; 0 when empty
	NextOffset  int64 // offset of the next message published
	Count       int64 // messages stored
	Bytes       int64 // bytes stored
	Groups      []string
}

// GroupInfo describes a consumer group.
type GroupInfo struct {
	Topic      string
	Name       string
	CreatedAt  time.Time
	NextOffset int64
}

// GroupStats are a consumer group's counts.
type GroupStats struct {
	GroupInfo
	AckFloor int64 // every offset below it is acked
	Pending  int64 // deliveries in flight
	Expired  int64 // in-flight deliveries past their deadline
	Lag      int64 // available messages not yet delivered to the group
}

// ResetKind says where ResetGroup moves a group.
type ResetKind int

const (
	_ ResetKind = iota // the zero value is invalid
	// ResetEarliest moves the group to the earliest available message.
	ResetEarliest
	// ResetLatest moves the group to the next message.
	ResetLatest
	// ResetOffset moves the group to ResetTarget.Offset.
	ResetOffset
	// ResetTime moves the group to the first message published at or
	// after ResetTarget.Time.
	ResetTime
)

// ResetTarget is where ResetGroup moves a group.
type ResetTarget struct {
	Kind   ResetKind
	Offset int64
	Time   time.Time
}

func fromMillis(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

func topicInfo(t *goiv1.TopicInfo) TopicInfo {
	s := t.GetSettings()
	return TopicInfo{
		Name:      t.GetName(),
		CreatedAt: fromMillis(t.GetCreatedAtMs()),
		Settings: TopicSettings{
			MaxAge:      time.Duration(s.GetMaxAgeMs()) * time.Millisecond,
			MaxMessages: s.GetMaxMessages(),
			AckWait:     time.Duration(s.GetAckWaitMs()) * time.Millisecond,
			MaxDeliver:  int(s.GetMaxDeliver()),
		},
	}
}

func groupInfo(g *goiv1.GroupInfo) GroupInfo {
	return GroupInfo{
		Topic:      g.GetTopic(),
		Name:       g.GetName(),
		CreatedAt:  fromMillis(g.GetCreatedAtMs()),
		NextOffset: g.GetNextOffset(),
	}
}

func settingsProto(op string, u TopicSettingsUpdate) (*goiv1.TopicSettingsUpdate, error) {
	p := &goiv1.TopicSettingsUpdate{}
	if u.MaxAge != nil {
		ms := u.MaxAge.Milliseconds()
		p.MaxAgeMs = &ms
	}
	if u.MaxMessages != nil {
		n := *u.MaxMessages
		p.MaxMessages = &n
	}
	if u.AckWait != nil {
		ms := u.AckWait.Milliseconds()
		p.AckWaitMs = &ms
	}
	if u.MaxDeliver != nil {
		if *u.MaxDeliver < 0 || int64(*u.MaxDeliver) > math.MaxUint32 {
			return nil, fmt.Errorf("%s: %w: max_deliver %d is out of range", op, ErrInvalidArgument, *u.MaxDeliver)
		}
		n := uint32(*u.MaxDeliver)
		p.MaxDeliver = &n
	}
	return p, nil
}

func ackItemsProto(op string, items []AckItem) ([]*goiv1.AckItem, error) {
	out := make([]*goiv1.AckItem, len(items))
	for i, it := range items {
		if it.DeliveryCount < 0 || int64(it.DeliveryCount) > math.MaxUint32 {
			return nil, fmt.Errorf("%s: %w: offset %d: delivery count %d is out of range", op, ErrInvalidArgument, it.Offset, it.DeliveryCount)
		}
		out[i] = &goiv1.AckItem{Offset: it.Offset, DeliveryCount: uint32(it.DeliveryCount)}
	}
	return out, nil
}

// byteBound checks a MaxBytes option and converts it to the wire type
// (R-39); 0 means the server's bound.
func byteBound(op string, n int64) (uint64, error) {
	if n < 0 {
		return 0, fmt.Errorf("%s: %w: max bytes %d must not be negative", op, ErrInvalidArgument, n)
	}
	return uint64(n), nil
}

// count checks a Max option and converts it to the wire type.
func count(op string, n int) (uint32, error) {
	if n < 0 || int64(n) > math.MaxUint32 {
		return 0, fmt.Errorf("%s: %w: max %d is out of range", op, ErrInvalidArgument, n)
	}
	return uint32(n), nil
}
