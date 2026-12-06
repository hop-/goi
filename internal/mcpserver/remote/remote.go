// Package remote is the MCP Backend of the "goi mcp" stdio bridge: every
// tool call becomes a request to a running goi server through the public
// client library (R-31). It is a package of its own because the client's
// tests start a server through internal/app, which imports mcpserver.
package remote

import (
	"context"
	"errors"
	"fmt"

	"github.com/hop-/goi/client"
	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/mcpserver"
)

// Backend implements mcpserver.Backend over a client connection. The
// connection belongs to the caller, which closes it.
type Backend struct {
	c *client.Client
}

var _ mcpserver.Backend = (*Backend)(nil)

// New returns the backend that calls c.
func New(c *client.Client) *Backend { return &Backend{c: c} }

// wrap returns a client error as the tools expect it. A server error
// (*client.Error) reads "[code] message"; the tools add the code
// themselves, so it becomes its message alone, still wrapping the
// client error (and through it the broker's sentinel), so both transports
// give the same text (R-31, R-34). A closed connection (client.ErrClosed)
// is unavailable.
func wrap(err error) error {
	if err == nil {
		return nil
	}
	var ce *client.Error
	if errors.As(err, &ce) {
		return &serverError{err: ce}
	}
	if errors.Is(err, client.ErrClosed) && !errors.Is(err, broker.ErrUnavailable) {
		return fmt.Errorf("%w: %w", broker.ErrUnavailable, err)
	}
	return err
}

// serverError is a server's error without the client's "[code] " prefix.
type serverError struct{ err *client.Error }

func (e *serverError) Error() string {
	if len(e.err.SupportedVersions) > 0 {
		return fmt.Sprintf("%s (supported versions: %v)", e.err.Message, e.err.SupportedVersions)
	}
	return e.err.Message
}

func (e *serverError) Unwrap() error { return e.err }

func (b *Backend) Publish(ctx context.Context, topic string, msgs []mcpserver.NewMessage) ([]int64, error) {
	cm := make([]client.Message, len(msgs))
	for i, m := range msgs {
		cm[i] = client.Message{Headers: m.Headers, Payload: m.Payload}
	}
	offs, err := b.c.Publish(ctx, topic, cm...)
	return offs, wrap(err)
}

// Fetch delivers messages. The wire protocol bounds a fetch by the
// server's MAX_FETCH_BYTES only, so with req.MaxBytes set the backend
// fetches one message at a time (the first with the wait, the rest
// without) until req.Max deliveries or req.MaxBytes bytes are reached. The
// one delivery that would pass the byte bound is given back at once (a
// nack without delay): at most one per call, instead of every delivery
// over the bound. Without req.MaxBytes it is one fetch of req.Max.
func (b *Backend) Fetch(ctx context.Context, req mcpserver.FetchRequest) ([]mcpserver.Delivery, error) {
	opts := client.FetchOptions{Max: req.Max, Wait: req.Wait, Start: client.StartEarliest}
	if req.Start == mcpserver.StartLatest {
		opts.Start = client.StartLatest
	}
	if req.MaxBytes <= 0 {
		ds, err := b.c.Fetch(ctx, req.Topic, req.Group, opts)
		if err != nil {
			return nil, wrap(err)
		}
		return deliveries(ds), nil
	}
	opts.Max = 1
	ds, err := b.c.Fetch(ctx, req.Topic, req.Group, opts)
	if err != nil || len(ds) == 0 {
		return nil, wrap(err)
	}
	out := deliveries(ds)
	total := out[0].Size()
	opts.Wait = 0
	for len(out) < req.Max && total < req.MaxBytes {
		ds, err := b.c.Fetch(ctx, req.Topic, req.Group, opts)
		if err != nil || len(ds) == 0 {
			// The deliveries so far are pending and must reach the
			// caller; a later failure only ends the batch early.
			break
		}
		d := deliveries(ds)[0]
		if total+d.Size() > req.MaxBytes {
			b.giveBack(ctx, req.Topic, req.Group, d)
			break
		}
		out = append(out, d)
		total += d.Size()
	}
	return out, nil
}

// giveBack makes a delivery the caller has no room for available again at
// once. If that fails, it comes back after its ack wait anyway.
func (b *Backend) giveBack(ctx context.Context, topic, group string, d mcpserver.Delivery) {
	// The result is not needed and a failure is harmless (see above).
	_, _ = b.c.Nack(ctx, topic, group, []client.AckItem{{Offset: d.Offset, DeliveryCount: d.DeliveryCount}}, client.NackOptions{})
}

func deliveries(ds []client.Delivery) []mcpserver.Delivery {
	out := make([]mcpserver.Delivery, len(ds))
	for i, d := range ds {
		out[i] = mcpserver.Delivery{
			Topic: d.Topic,
			Message: mcpserver.Message{
				Offset: d.Offset, PublishedAt: d.PublishedAt, Headers: d.Headers, Payload: d.Payload,
			},
			DeliveryCount: d.DeliveryCount,
			AckDeadline:   d.AckDeadline,
		}
	}
	return out
}

func items(in []mcpserver.AckItem) []client.AckItem {
	out := make([]client.AckItem, len(in))
	for i, it := range in {
		out[i] = client.AckItem{Offset: it.Offset, DeliveryCount: it.DeliveryCount}
	}
	return out
}

func (b *Backend) Ack(ctx context.Context, topic, group string, its []mcpserver.AckItem) (mcpserver.AckResult, error) {
	r, err := b.c.Ack(ctx, topic, group, items(its))
	return mcpserver.AckResult{Acked: r.Acked, NotPending: r.NotPending}, wrap(err)
}

func (b *Backend) Nack(ctx context.Context, req mcpserver.NackRequest) (mcpserver.NackResult, error) {
	r, err := b.c.Nack(ctx, req.Topic, req.Group, items(req.Items), client.NackOptions{Delay: req.Delay, DeadLetter: req.DeadLetter})
	return mcpserver.NackResult{Nacked: r.Nacked, NotPending: r.NotPending}, wrap(err)
}

func (b *Backend) Extend(ctx context.Context, topic, group string, its []mcpserver.AckItem) (mcpserver.ExtendResult, error) {
	r, err := b.c.Extend(ctx, topic, group, items(its))
	return mcpserver.ExtendResult{Extended: r.Extended, NotPending: r.NotPending}, wrap(err)
}

func (b *Backend) Peek(ctx context.Context, topic string, from int64, limit int, _ int64) ([]mcpserver.Message, error) {
	ms, err := b.c.Peek(ctx, topic, client.PeekOptions{From: from, Max: limit})
	if err != nil {
		return nil, wrap(err)
	}
	out := make([]mcpserver.Message, len(ms))
	for i, m := range ms {
		out[i] = mcpserver.Message{Offset: m.Offset, PublishedAt: m.PublishedAt, Headers: m.Headers, Payload: m.Payload}
	}
	return out, nil
}

func topicInfo(t client.TopicInfo) mcpserver.TopicInfo {
	return mcpserver.TopicInfo{
		Name:      t.Name,
		CreatedAt: t.CreatedAt,
		Settings: mcpserver.TopicSettings{
			MaxAge: t.Settings.MaxAge, MaxMessages: t.Settings.MaxMessages,
			AckWait: t.Settings.AckWait, MaxDeliver: t.Settings.MaxDeliver,
		},
	}
}

func groupInfo(g client.GroupInfo) mcpserver.GroupInfo {
	return mcpserver.GroupInfo{Topic: g.Topic, Name: g.Name, CreatedAt: g.CreatedAt, NextOffset: g.NextOffset}
}

func (b *Backend) ListTopics(ctx context.Context) ([]mcpserver.TopicInfo, error) {
	ts, err := b.c.ListTopics(ctx)
	if err != nil {
		return nil, wrap(err)
	}
	out := make([]mcpserver.TopicInfo, len(ts))
	for i, t := range ts {
		out[i] = topicInfo(t)
	}
	return out, nil
}

func (b *Backend) TopicStats(ctx context.Context, topic string) (mcpserver.TopicStats, error) {
	st, err := b.c.TopicStats(ctx, topic)
	if err != nil {
		return mcpserver.TopicStats{}, wrap(err)
	}
	return mcpserver.TopicStats{
		TopicInfo: topicInfo(st.TopicInfo),
		TopicCounts: broker.TopicCounts{
			FirstOffset: st.FirstOffset, NextOffset: st.NextOffset, Count: st.Count, Bytes: st.Bytes,
		},
		Groups: st.Groups,
	}, nil
}

func (b *Backend) ListGroups(ctx context.Context, topic string) ([]mcpserver.GroupInfo, error) {
	gs, err := b.c.ListGroups(ctx, topic)
	if err != nil {
		return nil, wrap(err)
	}
	out := make([]mcpserver.GroupInfo, len(gs))
	for i, g := range gs {
		out[i] = groupInfo(g)
	}
	return out, nil
}

func (b *Backend) GroupStats(ctx context.Context, topic, group string) (mcpserver.GroupStats, error) {
	st, err := b.c.GroupStats(ctx, topic, group)
	if err != nil {
		return mcpserver.GroupStats{}, wrap(err)
	}
	return mcpserver.GroupStats{
		GroupInfo: groupInfo(st.GroupInfo), AckFloor: st.AckFloor, Pending: st.Pending, Expired: st.Expired, Lag: st.Lag,
	}, nil
}

func settingsUpdate(u mcpserver.SettingsUpdate) client.TopicSettingsUpdate {
	return client.TopicSettingsUpdate{MaxAge: u.MaxAge, MaxMessages: u.MaxMessages, AckWait: u.AckWait, MaxDeliver: u.MaxDeliver}
}

func (b *Backend) CreateTopic(ctx context.Context, topic string, upd mcpserver.SettingsUpdate) (mcpserver.TopicInfo, error) {
	t, err := b.c.CreateTopic(ctx, topic, settingsUpdate(upd))
	if err != nil {
		return mcpserver.TopicInfo{}, wrap(err)
	}
	return topicInfo(t), nil
}

func (b *Backend) UpdateTopic(ctx context.Context, topic string, upd mcpserver.SettingsUpdate) (mcpserver.TopicInfo, error) {
	t, err := b.c.UpdateTopic(ctx, topic, settingsUpdate(upd))
	if err != nil {
		return mcpserver.TopicInfo{}, wrap(err)
	}
	return topicInfo(t), nil
}

func (b *Backend) DeleteTopic(ctx context.Context, topic string) error {
	return wrap(b.c.DeleteTopic(ctx, topic))
}

func (b *Backend) PurgeTopic(ctx context.Context, topic string) error {
	return wrap(b.c.PurgeTopic(ctx, topic))
}

// resetKinds maps the broker's reset kinds to the client's.
var resetKinds = map[broker.ResetKind]client.ResetKind{
	mcpserver.ResetEarliest: client.ResetEarliest,
	mcpserver.ResetLatest:   client.ResetLatest,
	mcpserver.ResetOffset:   client.ResetOffset,
	mcpserver.ResetTime:     client.ResetTime,
}

func (b *Backend) ResetGroup(ctx context.Context, topic, group string, to mcpserver.ResetTarget) (mcpserver.GroupInfo, error) {
	g, err := b.c.ResetGroup(ctx, topic, group, client.ResetTarget{Kind: resetKinds[to.Kind], Offset: to.Offset, Time: to.Time})
	if err != nil {
		return mcpserver.GroupInfo{}, wrap(err)
	}
	return groupInfo(g), nil
}

func (b *Backend) DeleteGroup(ctx context.Context, topic, group string) error {
	return wrap(b.c.DeleteGroup(ctx, topic, group))
}

func (b *Backend) ReplayDLQ(ctx context.Context, topic string, limit int) (int, error) {
	n, err := b.c.ReplayDLQ(ctx, topic, limit)
	return n, wrap(err)
}
