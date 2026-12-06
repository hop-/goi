package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	goiv1 "github.com/hop-/goi/api/goi/v1"
	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/wire"
)

// Broker is what sessions need from the broker: every spec §4.4 request.
// *broker.Broker implements it.
type Broker interface {
	Publish(ctx context.Context, topic string, msgs []broker.NewMessage) ([]int64, error)
	Fetch(ctx context.Context, req broker.FetchRequest) ([]broker.Delivery, error)
	Ack(ctx context.Context, topic, group string, items []broker.AckItem) (broker.AckResult, error)
	Nack(ctx context.Context, req broker.NackRequest) (broker.NackResult, error)
	Extend(ctx context.Context, topic, group string, items []broker.AckItem) (broker.ExtendResult, error)
	Peek(ctx context.Context, topic string, from int64, limit int, maxBytes int64) ([]broker.Message, error)
	ListTopics(ctx context.Context) ([]broker.TopicInfo, error)
	TopicStats(ctx context.Context, topic string) (broker.TopicStats, error)
	ListGroups(ctx context.Context, topic string) ([]broker.GroupInfo, error)
	GroupStats(ctx context.Context, topic, group string) (broker.GroupStats, error)
	CreateTopic(ctx context.Context, name string, upd broker.SettingsUpdate) (broker.TopicInfo, error)
	UpdateTopic(ctx context.Context, name string, upd broker.SettingsUpdate) (broker.TopicInfo, error)
	DeleteTopic(ctx context.Context, name string) error
	PurgeTopic(ctx context.Context, name string) error
	ResetGroup(ctx context.Context, topic, group string, target broker.ResetTarget) (broker.GroupInfo, error)
	DeleteGroup(ctx context.Context, topic, group string) error
	ReplayDLQ(ctx context.Context, topic string, limit int) (int, error)
	// ReleaseDeliveries gives back a cancelled fetch's deliveries without
	// using up an attempt (R-38); it is not a wire request.
	ReleaseDeliveries(ctx context.Context, topic, group string, items []broker.AckItem) (released, notPending []int64, err error)
}

// errNotARequest is the error for a frame body a client may not send
// after the handshake (a second Hello, a response, an unknown case).
var errNotARequest = errors.New("not a request")

// isRequest reports whether a frame body is one of the §4.4 requests.
func isRequest(f *goiv1.Frame) bool {
	switch f.GetBody().(type) {
	case *goiv1.Frame_Publish, *goiv1.Frame_Fetch, *goiv1.Frame_Ack, *goiv1.Frame_Nack,
		*goiv1.Frame_Extend, *goiv1.Frame_Peek, *goiv1.Frame_ListTopics, *goiv1.Frame_TopicStats,
		*goiv1.Frame_ListGroups, *goiv1.Frame_GroupStats, *goiv1.Frame_CreateTopic,
		*goiv1.Frame_UpdateTopic, *goiv1.Frame_DeleteTopic, *goiv1.Frame_PurgeTopic,
		*goiv1.Frame_ResetGroup, *goiv1.Frame_DeleteGroup, *goiv1.Frame_ReplayDlq:
		return true
	}
	return false
}

// dispatch runs one request against b and returns its response frame
// (without the request_id, which the session sets).
// pollCtx bounds a long-poll fetch's wait: it ends when the session
// drains, and a wait cut short that way is an empty result, not an error.
// Both end when the client cancels the request (R-38).
func dispatch(ctx, pollCtx context.Context, b Broker, f *goiv1.Frame, log *slog.Logger) (*goiv1.Frame, error) {
	switch body := f.GetBody().(type) {
	case *goiv1.Frame_Publish:
		r := body.Publish
		msgs := make([]broker.NewMessage, len(r.GetMessages()))
		for i, m := range r.GetMessages() {
			msgs[i] = broker.NewMessage{Headers: m.GetHeaders(), Payload: m.GetPayload()}
		}
		offs, err := b.Publish(ctx, r.GetTopic(), msgs)
		if err != nil {
			return nil, err
		}
		return &goiv1.Frame{Body: &goiv1.Frame_PublishResult{PublishResult: &goiv1.PublishResult{Offsets: offs}}}, nil

	case *goiv1.Frame_Fetch:
		return fetch(ctx, pollCtx, b, body.Fetch, log)

	case *goiv1.Frame_Ack:
		r := body.Ack
		res, err := b.Ack(ctx, r.GetTopic(), r.GetGroup(), ackItems(r.GetItems()))
		if err != nil {
			return nil, err
		}
		return &goiv1.Frame{Body: &goiv1.Frame_AckResult{AckResult: &goiv1.AckResult{Acked: res.Acked, NotPending: res.NotPending}}}, nil

	case *goiv1.Frame_Nack:
		r := body.Nack
		delay, err := millis("nack", "delay_ms", r.GetDelayMs())
		if err != nil {
			return nil, err
		}
		res, err := b.Nack(ctx, broker.NackRequest{
			Topic: r.GetTopic(), Group: r.GetGroup(), Items: ackItems(r.GetItems()),
			Delay: delay, DeadLetter: r.GetDeadLetter(),
		})
		if err != nil {
			return nil, err
		}
		return &goiv1.Frame{Body: &goiv1.Frame_NackResult{NackResult: &goiv1.NackResult{Nacked: res.Nacked, NotPending: res.NotPending}}}, nil

	case *goiv1.Frame_Extend:
		r := body.Extend
		res, err := b.Extend(ctx, r.GetTopic(), r.GetGroup(), ackItems(r.GetItems()))
		if err != nil {
			return nil, err
		}
		return &goiv1.Frame{Body: &goiv1.Frame_ExtendResult{ExtendResult: &goiv1.ExtendResult{Extended: res.Extended, NotPending: res.NotPending}}}, nil

	case *goiv1.Frame_Peek:
		r := body.Peek
		msgs, err := b.Peek(ctx, r.GetTopic(), r.GetFromOffset(), int(r.GetMax()), maxBytes(r.GetMaxBytes()))
		if err != nil {
			return nil, err
		}
		out := make([]*goiv1.Message, len(msgs))
		for i, m := range msgs {
			out[i] = messageProto(m)
		}
		return &goiv1.Frame{Body: &goiv1.Frame_PeekResult{PeekResult: &goiv1.PeekResult{Messages: out}}}, nil

	case *goiv1.Frame_ListTopics:
		topics, err := b.ListTopics(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]*goiv1.TopicInfo, len(topics))
		for i, t := range topics {
			out[i] = topicInfoProto(t)
		}
		return &goiv1.Frame{Body: &goiv1.Frame_TopicList{TopicList: &goiv1.TopicList{Topics: out}}}, nil

	case *goiv1.Frame_TopicStats:
		st, err := b.TopicStats(ctx, body.TopicStats.GetTopic())
		if err != nil {
			return nil, err
		}
		return &goiv1.Frame{Body: &goiv1.Frame_TopicStatsResult{TopicStatsResult: &goiv1.TopicStatsResult{
			Topic:       topicInfoProto(st.TopicInfo),
			FirstOffset: st.FirstOffset,
			NextOffset:  st.NextOffset,
			Count:       st.Count,
			Bytes:       st.Bytes,
			Groups:      st.Groups,
		}}}, nil

	case *goiv1.Frame_ListGroups:
		groups, err := b.ListGroups(ctx, body.ListGroups.GetTopic())
		if err != nil {
			return nil, err
		}
		out := make([]*goiv1.GroupInfo, len(groups))
		for i, g := range groups {
			out[i] = groupInfoProto(g)
		}
		return &goiv1.Frame{Body: &goiv1.Frame_GroupList{GroupList: &goiv1.GroupList{Groups: out}}}, nil

	case *goiv1.Frame_GroupStats:
		r := body.GroupStats
		st, err := b.GroupStats(ctx, r.GetTopic(), r.GetGroup())
		if err != nil {
			return nil, err
		}
		return &goiv1.Frame{Body: &goiv1.Frame_GroupStatsResult{GroupStatsResult: &goiv1.GroupStatsResult{
			Group:    groupInfoProto(st.GroupInfo),
			AckFloor: st.AckFloor,
			Pending:  st.Pending,
			Expired:  st.Expired,
			Lag:      st.Lag,
		}}}, nil

	case *goiv1.Frame_CreateTopic:
		r := body.CreateTopic
		upd, err := settingsUpdate("create topic", r.GetSettings())
		if err != nil {
			return nil, err
		}
		info, err := b.CreateTopic(ctx, r.GetTopic(), upd)
		if err != nil {
			return nil, err
		}
		return &goiv1.Frame{Body: &goiv1.Frame_TopicInfo{TopicInfo: topicInfoProto(info)}}, nil

	case *goiv1.Frame_UpdateTopic:
		r := body.UpdateTopic
		upd, err := settingsUpdate("update topic", r.GetSettings())
		if err != nil {
			return nil, err
		}
		info, err := b.UpdateTopic(ctx, r.GetTopic(), upd)
		if err != nil {
			return nil, err
		}
		return &goiv1.Frame{Body: &goiv1.Frame_TopicInfo{TopicInfo: topicInfoProto(info)}}, nil

	case *goiv1.Frame_DeleteTopic:
		if err := b.DeleteTopic(ctx, body.DeleteTopic.GetTopic()); err != nil {
			return nil, err
		}
		return &goiv1.Frame{Body: &goiv1.Frame_Empty{Empty: &goiv1.Empty{}}}, nil

	case *goiv1.Frame_PurgeTopic:
		if err := b.PurgeTopic(ctx, body.PurgeTopic.GetTopic()); err != nil {
			return nil, err
		}
		return &goiv1.Frame{Body: &goiv1.Frame_Empty{Empty: &goiv1.Empty{}}}, nil

	case *goiv1.Frame_ResetGroup:
		r := body.ResetGroup
		target, err := resetTarget(r)
		if err != nil {
			return nil, err
		}
		info, err := b.ResetGroup(ctx, r.GetTopic(), r.GetGroup(), target)
		if err != nil {
			return nil, err
		}
		return &goiv1.Frame{Body: &goiv1.Frame_GroupInfo{GroupInfo: groupInfoProto(info)}}, nil

	case *goiv1.Frame_DeleteGroup:
		r := body.DeleteGroup
		if err := b.DeleteGroup(ctx, r.GetTopic(), r.GetGroup()); err != nil {
			return nil, err
		}
		return &goiv1.Frame{Body: &goiv1.Frame_Empty{Empty: &goiv1.Empty{}}}, nil

	case *goiv1.Frame_ReplayDlq:
		r := body.ReplayDlq
		n, err := b.ReplayDLQ(ctx, r.GetTopic(), int(r.GetMax()))
		if err != nil {
			return nil, err
		}
		return &goiv1.Frame{Body: &goiv1.Frame_ReplayResult{ReplayResult: &goiv1.ReplayResult{Count: uint32(n)}}}, nil
	}
	return nil, fmt.Errorf("%w: %w: frame body %q", broker.ErrInvalidArgument, errNotARequest, wire.BodyName(f))
}

// fetch runs a Fetch. A long poll cut short by a draining session returns
// what it has (nothing), so the client gets an answer before GoAway. A
// fetch the client cancelled (R-38) answers cancelled; deliveries the
// broker recorded before it saw the cancel are released first.
func fetch(ctx, pollCtx context.Context, b Broker, r *goiv1.Fetch, log *slog.Logger) (*goiv1.Frame, error) {
	wait, err := millis("fetch", "wait_ms", r.GetWaitMs())
	if err != nil {
		return nil, err
	}
	var start broker.Start
	switch r.GetStart() {
	case goiv1.Start_START_UNSPECIFIED, goiv1.Start_START_EARLIEST:
		start = broker.StartEarliest
	case goiv1.Start_START_LATEST:
		start = broker.StartLatest
	default:
		return nil, fmt.Errorf("fetch: %w: unknown start %d", broker.ErrInvalidArgument, r.GetStart())
	}
	fctx := ctx
	if wait > 0 {
		fctx = pollCtx
	}
	ds, err := b.Fetch(fctx, broker.FetchRequest{
		Topic: r.GetTopic(), Group: r.GetGroup(), Max: int(r.GetMax()), Wait: wait, Start: start,
		MaxBytes: maxBytes(r.GetMaxBytes()),
	})
	if cancelRequested(ctx) {
		if len(ds) > 0 {
			releaseCancelled(ctx, b, r.GetTopic(), r.GetGroup(), ds, log)
		}
		return nil, fmt.Errorf("fetch: %w", errCancelRequested)
	}
	if err != nil {
		if ctx.Err() == nil && pollCtx.Err() != nil && errors.Is(err, context.Canceled) {
			return &goiv1.Frame{Body: &goiv1.Frame_FetchResult{FetchResult: &goiv1.FetchResult{}}}, nil
		}
		return nil, err
	}
	out := make([]*goiv1.Delivery, len(ds))
	for i, d := range ds {
		out[i] = &goiv1.Delivery{
			Topic:         d.Topic,
			Offset:        d.Offset,
			PublishedAtMs: unixMilli(d.PublishedAt),
			Headers:       d.Headers,
			Payload:       d.Payload,
			DeliveryCount: uint32(d.DeliveryCount),
			AckDeadlineMs: unixMilli(d.AckDeadline),
		}
	}
	return &goiv1.Frame{Body: &goiv1.Frame_FetchResult{FetchResult: &goiv1.FetchResult{Deliveries: out}}}, nil
}

// releaseTimeout bounds the release of a cancelled fetch's deliveries,
// which runs after the request's context has ended.
const releaseTimeout = 5 * time.Second

// releaseCancelled gives back the deliveries of a fetch the client
// cancelled after the broker recorded them (R-38). A failure is logged:
// the deliveries then come back after their ack wait.
func releaseCancelled(ctx context.Context, b Broker, topic, group string, ds []broker.Delivery, log *slog.Logger) {
	items := make([]broker.AckItem, len(ds))
	for i, d := range ds {
		items[i] = broker.AckItem{Offset: d.Offset, DeliveryCount: d.DeliveryCount}
	}
	// The request's context has ended; keep its values (the principal).
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	if _, _, err := b.ReleaseDeliveries(rctx, topic, group, items); err != nil {
		log.Warn("releasing a cancelled fetch's deliveries failed; they are redelivered after their ack wait",
			"topic", topic, "group", group, "count", len(items), "error", err)
	}
}

// maxMillis is the largest millisecond count a time.Duration holds.
const maxMillis = math.MaxInt64 / int64(time.Millisecond)

// millis converts a request's *_ms field to a duration. Negative values
// pass through for the broker to reject; values beyond time.Duration's
// range are invalid_argument here.
func millis(op, field string, ms int64) (time.Duration, error) {
	if ms > maxMillis {
		return 0, fmt.Errorf("%s: %w: %s %d is out of range", op, broker.ErrInvalidArgument, field, ms)
	}
	return time.Duration(ms) * time.Millisecond, nil
}

// maxBytes converts a request's max_bytes (R-39) to the broker's bound.
// The broker applies min(max_bytes, MAX_FETCH_BYTES), so a value beyond
// int64 is the same as the largest one.
func maxBytes(n uint64) int64 {
	if n > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(n)
}

func ackItems(items []*goiv1.AckItem) []broker.AckItem {
	out := make([]broker.AckItem, len(items))
	for i, it := range items {
		out[i] = broker.AckItem{Offset: it.GetOffset(), DeliveryCount: int(it.GetDeliveryCount())}
	}
	return out
}

func settingsUpdate(op string, s *goiv1.TopicSettingsUpdate) (broker.SettingsUpdate, error) {
	var upd broker.SettingsUpdate
	if s == nil {
		return upd, nil
	}
	if s.MaxAgeMs != nil {
		d, err := millis(op, "max_age_ms", s.GetMaxAgeMs())
		if err != nil {
			return upd, err
		}
		upd.MaxAge = &d
	}
	if s.MaxMessages != nil {
		n := s.GetMaxMessages()
		upd.MaxMessages = &n
	}
	if s.AckWaitMs != nil {
		d, err := millis(op, "ack_wait_ms", s.GetAckWaitMs())
		if err != nil {
			return upd, err
		}
		upd.AckWait = &d
	}
	if s.MaxDeliver != nil {
		n := int(s.GetMaxDeliver())
		upd.MaxDeliver = &n
	}
	return upd, nil
}

func resetTarget(r *goiv1.ResetGroup) (broker.ResetTarget, error) {
	switch r.GetKind() {
	case goiv1.ResetKind_RESET_KIND_EARLIEST:
		return broker.ResetTarget{Kind: broker.ResetEarliest}, nil
	case goiv1.ResetKind_RESET_KIND_LATEST:
		return broker.ResetTarget{Kind: broker.ResetLatest}, nil
	case goiv1.ResetKind_RESET_KIND_OFFSET:
		return broker.ResetTarget{Kind: broker.ResetOffset, Offset: r.GetOffset()}, nil
	case goiv1.ResetKind_RESET_KIND_TIME:
		return broker.ResetTarget{Kind: broker.ResetTime, Time: time.UnixMilli(r.GetTimestampMs())}, nil
	default:
		return broker.ResetTarget{}, fmt.Errorf("reset group: %w: kind must be earliest, latest, offset or time; got %d",
			broker.ErrInvalidArgument, r.GetKind())
	}
}

func messageProto(m broker.Message) *goiv1.Message {
	return &goiv1.Message{Offset: m.Offset, PublishedAtMs: unixMilli(m.PublishedAt), Headers: m.Headers, Payload: m.Payload}
}

func topicInfoProto(t broker.TopicInfo) *goiv1.TopicInfo {
	return &goiv1.TopicInfo{
		Name:        t.Name,
		CreatedAtMs: unixMilli(t.CreatedAt),
		Settings: &goiv1.TopicSettings{
			MaxAgeMs:    t.Settings.MaxAge.Milliseconds(),
			MaxMessages: t.Settings.MaxMessages,
			AckWaitMs:   t.Settings.AckWait.Milliseconds(),
			MaxDeliver:  uint32(t.Settings.MaxDeliver),
		},
	}
}

func groupInfoProto(g broker.GroupInfo) *goiv1.GroupInfo {
	return &goiv1.GroupInfo{Topic: g.Topic, Name: g.Name, CreatedAtMs: unixMilli(g.CreatedAt), NextOffset: g.NextOffset}
}

// unixMilli returns t in Unix milliseconds, 0 for the zero time.
func unixMilli(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}
