package client

import (
	"context"
	"fmt"
	"time"

	goiv1 "github.com/hop-/goi/api/goi/v1"
	"github.com/hop-/goi/internal/wire"
)

// call sends a request and returns its response body, checking that the
// server answered with the expected type.
func call[T any](ctx context.Context, c *Client, op string, f *goiv1.Frame, get func(*goiv1.Frame) T, ok func(T) bool) (T, error) {
	var zero T
	resp, err := c.do(ctx, f)
	if err != nil {
		return zero, err
	}
	v := get(resp)
	if !ok(v) {
		return zero, fmt.Errorf("%s: %w: unexpected answer %q", op, ErrProtocol, wire.BodyName(resp))
	}
	return v, nil
}

func notNil[T comparable](v T) bool {
	var zero T
	return v != zero
}

// empty sends a request answered with Empty.
func (c *Client) empty(ctx context.Context, op string, f *goiv1.Frame) error {
	_, err := call(ctx, c, op, f, (*goiv1.Frame).GetEmpty, notNil)
	return err
}

// Publish publishes messages to topic as one batch (one transaction) and
// returns their offsets. The topic is created on first use when the
// server allows it (R-18).
func (c *Client) Publish(ctx context.Context, topic string, msgs ...Message) ([]int64, error) {
	ms := make([]*goiv1.NewMessage, len(msgs))
	for i, m := range msgs {
		ms[i] = &goiv1.NewMessage{Headers: m.Headers, Payload: m.Payload}
	}
	r, err := call(ctx, c, "publish", &goiv1.Frame{Body: &goiv1.Frame_Publish{Publish: &goiv1.Publish{Topic: topic, Messages: ms}}},
		(*goiv1.Frame).GetPublishResult, notNil)
	if err != nil {
		return nil, err
	}
	return r.GetOffsets(), nil
}

// Delivery is a message delivered to a consumer group. Settle it with
// Ack, Nack, Extend or DeadLetter before AckDeadline, or it is delivered
// again. Each method names this delivery's attempt (DeliveryCount), so
// it fails with ErrNotPending when the attempt is no longer the pending
// one.
type Delivery struct {
	Topic         string
	Group         string
	Offset        int64
	PublishedAt   time.Time
	Headers       map[string]string
	Payload       []byte
	DeliveryCount int // 1 for the first attempt
	AckDeadline   time.Time

	c *Client
}

func (d Delivery) item() []AckItem {
	return []AckItem{{Offset: d.Offset, DeliveryCount: d.DeliveryCount}}
}

// settled maps a one-item result to ErrNotPending.
func (d Delivery) settled(op string, notPending []int64, err error) error {
	if err != nil {
		return err
	}
	if len(notPending) > 0 {
		return fmt.Errorf("%s %s/%s offset %d (attempt %d): %w", op, d.Topic, d.Group, d.Offset, d.DeliveryCount, ErrNotPending)
	}
	return nil
}

// Ack acknowledges the delivery: it will not be delivered again.
func (d Delivery) Ack(ctx context.Context) error {
	r, err := d.c.Ack(ctx, d.Topic, d.Group, d.item())
	return d.settled("ack", r.NotPending, err)
}

// Nack gives the delivery back, to be delivered again after delay.
func (d Delivery) Nack(ctx context.Context, delay time.Duration) error {
	r, err := d.c.Nack(ctx, d.Topic, d.Group, d.item(), NackOptions{Delay: delay})
	return d.settled("nack", r.NotPending, err)
}

// DeadLetter moves the delivery to the topic's dead-letter topic now.
func (d Delivery) DeadLetter(ctx context.Context) error {
	r, err := d.c.Nack(ctx, d.Topic, d.Group, d.item(), NackOptions{DeadLetter: true})
	return d.settled("dead-letter", r.NotPending, err)
}

// Extend restarts the delivery's ack deadline (the topic's ack wait from
// now).
func (d Delivery) Extend(ctx context.Context) error {
	r, err := d.c.Extend(ctx, d.Topic, d.Group, d.item())
	return d.settled("extend", r.NotPending, err)
}

// Fetch delivers up to opts.Max messages of topic to group, creating the
// group on first use. With opts.Wait it waits that long for a first
// message. If ctx ends while waiting, Fetch returns ctx's error and
// tells the server, which ends the wait and gives back anything it had
// already handed out without using up an attempt (R-38). Deliveries
// already on their way are given back by the client with a Nack, which
// does count as an attempt.
func (c *Client) Fetch(ctx context.Context, topic, group string, opts FetchOptions) ([]Delivery, error) {
	n, err := count("fetch", opts.Max)
	if err != nil {
		return nil, err
	}
	maxBytes, err := byteBound("fetch", opts.MaxBytes)
	if err != nil {
		return nil, err
	}
	start := goiv1.Start_START_EARLIEST
	if opts.Start == StartLatest {
		start = goiv1.Start_START_LATEST
	}
	r, err := call(ctx, c, "fetch", &goiv1.Frame{Body: &goiv1.Frame_Fetch{Fetch: &goiv1.Fetch{
		Topic: topic, Group: group, Max: n, WaitMs: opts.Wait.Milliseconds(), Start: start, MaxBytes: maxBytes,
	}}}, (*goiv1.Frame).GetFetchResult, notNil)
	if err != nil {
		return nil, err
	}
	out := make([]Delivery, len(r.GetDeliveries()))
	for i, d := range r.GetDeliveries() {
		out[i] = Delivery{
			Topic:         d.GetTopic(),
			Group:         group,
			Offset:        d.GetOffset(),
			PublishedAt:   fromMillis(d.GetPublishedAtMs()),
			Headers:       d.GetHeaders(),
			Payload:       d.GetPayload(),
			DeliveryCount: int(d.GetDeliveryCount()),
			AckDeadline:   fromMillis(d.GetAckDeadlineMs()),
			c:             c,
		}
		if out[i].Topic == "" {
			out[i].Topic = topic
		}
	}
	return out, nil
}

// Ack acknowledges delivery attempts of group (R-5). An item with
// DeliveryCount 0 acks the offset whatever its attempt.
func (c *Client) Ack(ctx context.Context, topic, group string, items []AckItem) (AckResult, error) {
	its, err := ackItemsProto("ack", items)
	if err != nil {
		return AckResult{}, err
	}
	r, err := call(ctx, c, "ack", &goiv1.Frame{Body: &goiv1.Frame_Ack{Ack: &goiv1.Ack{Topic: topic, Group: group, Items: its}}},
		(*goiv1.Frame).GetAckResult, notNil)
	if err != nil {
		return AckResult{}, err
	}
	return AckResult{Acked: r.GetAcked(), NotPending: r.GetNotPending()}, nil
}

// Nack gives delivery attempts back for redelivery after opts.Delay, or
// dead-letters them with opts.DeadLetter (R-6).
func (c *Client) Nack(ctx context.Context, topic, group string, items []AckItem, opts NackOptions) (NackResult, error) {
	its, err := ackItemsProto("nack", items)
	if err != nil {
		return NackResult{}, err
	}
	r, err := call(ctx, c, "nack", &goiv1.Frame{Body: &goiv1.Frame_Nack{Nack: &goiv1.Nack{
		Topic: topic, Group: group, Items: its, DelayMs: opts.Delay.Milliseconds(), DeadLetter: opts.DeadLetter,
	}}}, (*goiv1.Frame).GetNackResult, notNil)
	if err != nil {
		return NackResult{}, err
	}
	return NackResult{Nacked: r.GetNacked(), NotPending: r.GetNotPending()}, nil
}

// Extend restarts the ack deadline of delivery attempts (R-7).
func (c *Client) Extend(ctx context.Context, topic, group string, items []AckItem) (ExtendResult, error) {
	its, err := ackItemsProto("extend", items)
	if err != nil {
		return ExtendResult{}, err
	}
	r, err := call(ctx, c, "extend", &goiv1.Frame{Body: &goiv1.Frame_Extend{Extend: &goiv1.Extend{Topic: topic, Group: group, Items: its}}},
		(*goiv1.Frame).GetExtendResult, notNil)
	if err != nil {
		return ExtendResult{}, err
	}
	return ExtendResult{Extended: r.GetExtended(), NotPending: r.GetNotPending()}, nil
}

// Peek reads messages of topic without touching any consumer group.
func (c *Client) Peek(ctx context.Context, topic string, opts PeekOptions) ([]StoredMessage, error) {
	n, err := count("peek", opts.Max)
	if err != nil {
		return nil, err
	}
	maxBytes, err := byteBound("peek", opts.MaxBytes)
	if err != nil {
		return nil, err
	}
	r, err := call(ctx, c, "peek", &goiv1.Frame{Body: &goiv1.Frame_Peek{Peek: &goiv1.Peek{Topic: topic, FromOffset: opts.From, Max: n, MaxBytes: maxBytes}}},
		(*goiv1.Frame).GetPeekResult, notNil)
	if err != nil {
		return nil, err
	}
	out := make([]StoredMessage, len(r.GetMessages()))
	for i, m := range r.GetMessages() {
		out[i] = StoredMessage{Offset: m.GetOffset(), PublishedAt: fromMillis(m.GetPublishedAtMs()), Headers: m.GetHeaders(), Payload: m.GetPayload()}
	}
	return out, nil
}

// ListTopics lists the topics, dead-letter topics included.
func (c *Client) ListTopics(ctx context.Context) ([]TopicInfo, error) {
	r, err := call(ctx, c, "list topics", &goiv1.Frame{Body: &goiv1.Frame_ListTopics{ListTopics: &goiv1.ListTopics{}}},
		(*goiv1.Frame).GetTopicList, notNil)
	if err != nil {
		return nil, err
	}
	out := make([]TopicInfo, len(r.GetTopics()))
	for i, t := range r.GetTopics() {
		out[i] = topicInfo(t)
	}
	return out, nil
}

// TopicStats returns a topic's settings and counts.
func (c *Client) TopicStats(ctx context.Context, topic string) (TopicStats, error) {
	r, err := call(ctx, c, "topic stats", &goiv1.Frame{Body: &goiv1.Frame_TopicStats{TopicStats: &goiv1.TopicStats{Topic: topic}}},
		(*goiv1.Frame).GetTopicStatsResult, notNil)
	if err != nil {
		return TopicStats{}, err
	}
	return TopicStats{
		TopicInfo:   topicInfo(r.GetTopic()),
		FirstOffset: r.GetFirstOffset(),
		NextOffset:  r.GetNextOffset(),
		Count:       r.GetCount(),
		Bytes:       r.GetBytes(),
		Groups:      r.GetGroups(),
	}, nil
}

// ListGroups lists the consumer groups of a topic.
func (c *Client) ListGroups(ctx context.Context, topic string) ([]GroupInfo, error) {
	r, err := call(ctx, c, "list groups", &goiv1.Frame{Body: &goiv1.Frame_ListGroups{ListGroups: &goiv1.ListGroups{Topic: topic}}},
		(*goiv1.Frame).GetGroupList, notNil)
	if err != nil {
		return nil, err
	}
	out := make([]GroupInfo, len(r.GetGroups()))
	for i, g := range r.GetGroups() {
		out[i] = groupInfo(g)
	}
	return out, nil
}

// GroupStats returns a consumer group's counts.
func (c *Client) GroupStats(ctx context.Context, topic, group string) (GroupStats, error) {
	r, err := call(ctx, c, "group stats", &goiv1.Frame{Body: &goiv1.Frame_GroupStats{GroupStats: &goiv1.GroupStats{Topic: topic, Group: group}}},
		(*goiv1.Frame).GetGroupStatsResult, notNil)
	if err != nil {
		return GroupStats{}, err
	}
	return GroupStats{
		GroupInfo: groupInfo(r.GetGroup()),
		AckFloor:  r.GetAckFloor(),
		Pending:   r.GetPending(),
		Expired:   r.GetExpired(),
		Lag:       r.GetLag(),
	}, nil
}

// CreateTopic creates a topic; unset settings take the server defaults.
func (c *Client) CreateTopic(ctx context.Context, topic string, settings TopicSettingsUpdate) (TopicInfo, error) {
	s, err := settingsProto("create topic", settings)
	if err != nil {
		return TopicInfo{}, err
	}
	r, err := call(ctx, c, "create topic", &goiv1.Frame{Body: &goiv1.Frame_CreateTopic{CreateTopic: &goiv1.CreateTopic{Topic: topic, Settings: s}}},
		(*goiv1.Frame).GetTopicInfo, notNil)
	if err != nil {
		return TopicInfo{}, err
	}
	return topicInfo(r), nil
}

// UpdateTopic changes the set fields of a topic's settings.
func (c *Client) UpdateTopic(ctx context.Context, topic string, settings TopicSettingsUpdate) (TopicInfo, error) {
	s, err := settingsProto("update topic", settings)
	if err != nil {
		return TopicInfo{}, err
	}
	r, err := call(ctx, c, "update topic", &goiv1.Frame{Body: &goiv1.Frame_UpdateTopic{UpdateTopic: &goiv1.UpdateTopic{Topic: topic, Settings: s}}},
		(*goiv1.Frame).GetTopicInfo, notNil)
	if err != nil {
		return TopicInfo{}, err
	}
	return topicInfo(r), nil
}

// DeleteTopic deletes a topic with its messages and groups, but not its
// dead-letter topic (R-22).
func (c *Client) DeleteTopic(ctx context.Context, topic string) error {
	return c.empty(ctx, "delete topic", &goiv1.Frame{Body: &goiv1.Frame_DeleteTopic{DeleteTopic: &goiv1.DeleteTopic{Topic: topic}}})
}

// PurgeTopic deletes every message of a topic and moves every group to
// the topic's next offset with nothing in flight (R-14).
func (c *Client) PurgeTopic(ctx context.Context, topic string) error {
	return c.empty(ctx, "purge topic", &goiv1.Frame{Body: &goiv1.Frame_PurgeTopic{PurgeTopic: &goiv1.PurgeTopic{Topic: topic}}})
}

// ResetGroup moves a consumer group to target and clears its in-flight
// deliveries (R-15), creating the group when missing.
func (c *Client) ResetGroup(ctx context.Context, topic, group string, target ResetTarget) (GroupInfo, error) {
	req := &goiv1.ResetGroup{Topic: topic, Group: group, Offset: target.Offset}
	switch target.Kind {
	case ResetEarliest:
		req.Kind = goiv1.ResetKind_RESET_KIND_EARLIEST
	case ResetLatest:
		req.Kind = goiv1.ResetKind_RESET_KIND_LATEST
	case ResetOffset:
		req.Kind = goiv1.ResetKind_RESET_KIND_OFFSET
	case ResetTime:
		req.Kind = goiv1.ResetKind_RESET_KIND_TIME
		req.TimestampMs = target.Time.UnixMilli()
	default:
		return GroupInfo{}, fmt.Errorf("reset group: %w: unknown reset kind %d", ErrInvalidArgument, target.Kind)
	}
	r, err := call(ctx, c, "reset group", &goiv1.Frame{Body: &goiv1.Frame_ResetGroup{ResetGroup: req}},
		(*goiv1.Frame).GetGroupInfo, notNil)
	if err != nil {
		return GroupInfo{}, err
	}
	return groupInfo(r), nil
}

// DeleteGroup deletes a consumer group.
func (c *Client) DeleteGroup(ctx context.Context, topic, group string) error {
	return c.empty(ctx, "delete group", &goiv1.Frame{Body: &goiv1.Frame_DeleteGroup{DeleteGroup: &goiv1.DeleteGroup{Topic: topic, Group: group}}})
}

// ReplayDLQ moves up to max of the oldest messages of topic's dead-letter
// topic back to topic as new messages (0 means 1,000) and returns how
// many it moved (R-16).
func (c *Client) ReplayDLQ(ctx context.Context, topic string, max int) (int, error) {
	n, err := count("replay dlq", max)
	if err != nil {
		return 0, err
	}
	r, err := call(ctx, c, "replay dlq", &goiv1.Frame{Body: &goiv1.Frame_ReplayDlq{ReplayDlq: &goiv1.ReplayDLQ{Topic: topic, Max: n}}},
		(*goiv1.Frame).GetReplayResult, notNil)
	if err != nil {
		return 0, err
	}
	return int(r.GetCount()), nil
}
