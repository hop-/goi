// Package remote is the MCP Backend of the "goi mcp" stdio bridge: every
// tool call becomes a request to a running goi server through the public
// client library (R-31). It is a package of its own because the client's
// tests start a server through internal/app, which imports mcpserver.
package remote

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/hop-/goi/client"
	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/mcpserver"
)

// Backend implements mcpserver.Backend over a client connection. With a
// Dialer (NewRedialing) it redials lazily after the connection ends: the
// next call starts one dial, and failed dials back off from 100 ms to 5 s
// (calls in between fail unavailable at once). A call that failed is
// never retried, since a publish may have committed (F-062).
//
// The dial runs without the backend's lock (F-007): calls that arrive
// while it runs share it, and each waits only as long as its own ctx
// allows; Close cancels the dial's context and doesn't wait for it.
type Backend struct {
	dial Dialer

	mu      sync.Mutex
	c       *client.Client // nil after the connection ended and before a redial
	dialing *dialCall      // the dial in flight, if any
	backoff time.Duration  // the last wait after a failed dial
	next    time.Time      // no dial before this
	closed  bool
}

// dialCall is a dial in flight, shared by every call that waits for it.
// c and err are set before done closes.
type dialCall struct {
	done   chan struct{}
	cancel context.CancelFunc // Close cancels the dial
	c      *client.Client
	err    error
}

// Dialer opens a new connection to the server. Its ctx is the backend's
// own, which Close cancels; it is not any single call's, so the Dialer
// should bound itself (goi mcp gives it 10 s).
type Dialer func(ctx context.Context) (*client.Client, error)

// Redial backoff bounds (F-062).
const (
	minRedialBackoff = 100 * time.Millisecond
	maxRedialBackoff = 5 * time.Second
)

var _ mcpserver.Backend = (*Backend)(nil)

// New returns the backend that calls c and never redials. The connection
// belongs to the caller, which closes it.
func New(c *client.Client) *Backend { return &Backend{c: c} }

// NewRedialing returns the backend that calls c and, once c's connection
// has ended, redials with dial. The backend owns c and every connection it
// dials; Close closes the current one.
func NewRedialing(c *client.Client, dial Dialer) *Backend { return &Backend{c: c, dial: dial} }

// errClosed is the error of a call after Close.
func errClosed() error { return fmt.Errorf("%w: %w", broker.ErrUnavailable, client.ErrClosed) }

// Close closes the current connection of a redialing backend and stops
// redials: a dial in flight is cancelled, without waiting for it, and a
// connection it still makes is closed. Calls after it fail unavailable.
// For a backend from New it only stops calls; the caller still closes its
// connection.
func (b *Backend) Close() error {
	b.mu.Lock()
	b.closed = true
	c := b.c
	b.c = nil
	if b.dialing != nil {
		b.dialing.cancel()
	}
	b.mu.Unlock()
	if c == nil || b.dial == nil {
		return nil
	}
	return c.Close()
}

// conn returns the connection for a call: the current one while it is
// alive, else (with a Dialer) the result of the dial in flight, starting
// one if none is and the backoff after a failed dial has passed. It waits
// for the dial only as long as ctx allows.
func (b *Backend) conn(ctx context.Context) (*client.Client, error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, errClosed()
	}
	var ended *client.Client
	if b.c != nil {
		select {
		case <-b.c.Done():
		default:
			c := b.c
			b.mu.Unlock()
			return c, nil
		}
		if b.dial == nil {
			c := b.c
			b.mu.Unlock()
			return c, nil // its calls fail with why the connection ended
		}
		ended, b.c = b.c, nil
	}
	dc, err := b.startDialLocked(ctx)
	b.mu.Unlock()
	if ended != nil {
		// The connection has ended; closing it only releases what is left.
		_ = ended.Close()
	}
	if err != nil {
		return nil, err
	}
	select {
	case <-dc.done:
		return dc.c, dc.err
	case <-ctx.Done():
		return nil, fmt.Errorf("reconnecting to the goi server: %w", ctx.Err())
	}
}

// startDialLocked returns the dial in flight, or starts one. b.mu must be
// held.
func (b *Backend) startDialLocked(ctx context.Context) (*dialCall, error) {
	if b.dialing != nil {
		return b.dialing, nil
	}
	if b.dial == nil {
		return nil, errClosed()
	}
	if wait := time.Until(b.next); wait > 0 {
		return nil, fmt.Errorf("%w: the connection to the goi server was lost; reconnecting, next attempt in %s", broker.ErrUnavailable, wait.Round(time.Millisecond))
	}
	// The dial outlives the call that started it, whose ctx may end
	// first; it keeps that ctx's values and ends when the Dialer returns.
	dctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	dc := &dialCall{done: make(chan struct{}), cancel: cancel}
	b.dialing = dc
	go b.runDial(dctx, dc)
	return dc, nil
}

// runDial runs dc's dial and records its result: the new connection, or
// the backoff after a failure. After Close the waiters fail unavailable
// (closed), and a connection the dial still made is closed.
func (b *Backend) runDial(ctx context.Context, dc *dialCall) {
	c, err := b.dial(ctx)
	dc.cancel()
	var orphan *client.Client
	b.mu.Lock()
	b.dialing = nil
	switch {
	case b.closed: // whatever the Dialer returned, e.g. Close's cancel
		orphan = c
		dc.err = errClosed()
	case err != nil:
		b.backoff = min(max(2*b.backoff, minRedialBackoff), maxRedialBackoff)
		b.next = time.Now().Add(b.backoff)
		dc.err = wrap(fmt.Errorf("reconnecting to the goi server: %w", err))
	default:
		b.c, b.backoff, b.next = c, 0, time.Time{}
		dc.c = c
	}
	b.mu.Unlock()
	close(dc.done)
	if orphan != nil {
		_ = orphan.Close() // nobody can use it; there is no caller to report to
	}
}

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
	c, err := b.conn(ctx)
	if err != nil {
		return nil, err
	}
	cm := make([]client.Message, len(msgs))
	for i, m := range msgs {
		cm[i] = client.Message{Headers: m.Headers, Payload: m.Payload}
	}
	offs, err := c.Publish(ctx, topic, cm...)
	return offs, wrap(err)
}

// Fetch delivers messages in one request; req.MaxBytes is the wire
// Fetch's max_bytes, so the server bounds the result (R-39).
func (b *Backend) Fetch(ctx context.Context, req mcpserver.FetchRequest) ([]mcpserver.Delivery, error) {
	c, err := b.conn(ctx)
	if err != nil {
		return nil, err
	}
	opts := client.FetchOptions{Max: req.Max, Wait: req.Wait, Start: client.StartEarliest, MaxBytes: req.MaxBytes}
	if req.Start == mcpserver.StartLatest {
		opts.Start = client.StartLatest
	}
	ds, err := c.Fetch(ctx, req.Topic, req.Group, opts)
	if err != nil {
		return nil, wrap(err)
	}
	return deliveries(ds), nil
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
	c, err := b.conn(ctx)
	if err != nil {
		return mcpserver.AckResult{}, err
	}
	r, err := c.Ack(ctx, topic, group, items(its))
	return mcpserver.AckResult{Acked: r.Acked, NotPending: r.NotPending}, wrap(err)
}

func (b *Backend) Nack(ctx context.Context, req mcpserver.NackRequest) (mcpserver.NackResult, error) {
	c, err := b.conn(ctx)
	if err != nil {
		return mcpserver.NackResult{}, err
	}
	r, err := c.Nack(ctx, req.Topic, req.Group, items(req.Items), client.NackOptions{Delay: req.Delay, DeadLetter: req.DeadLetter})
	return mcpserver.NackResult{Nacked: r.Nacked, NotPending: r.NotPending}, wrap(err)
}

func (b *Backend) Extend(ctx context.Context, topic, group string, its []mcpserver.AckItem) (mcpserver.ExtendResult, error) {
	c, err := b.conn(ctx)
	if err != nil {
		return mcpserver.ExtendResult{}, err
	}
	r, err := c.Extend(ctx, topic, group, items(its))
	return mcpserver.ExtendResult{Extended: r.Extended, NotPending: r.NotPending}, wrap(err)
}

// Peek reads messages in one request; maxBytes is the wire Peek's
// max_bytes (R-39).
func (b *Backend) Peek(ctx context.Context, topic string, from int64, limit int, maxBytes int64) ([]mcpserver.Message, error) {
	c, err := b.conn(ctx)
	if err != nil {
		return nil, err
	}
	ms, err := c.Peek(ctx, topic, client.PeekOptions{From: from, Max: limit, MaxBytes: maxBytes})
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
	c, err := b.conn(ctx)
	if err != nil {
		return nil, err
	}
	ts, err := c.ListTopics(ctx)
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
	c, err := b.conn(ctx)
	if err != nil {
		return mcpserver.TopicStats{}, err
	}
	st, err := c.TopicStats(ctx, topic)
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
	c, err := b.conn(ctx)
	if err != nil {
		return nil, err
	}
	gs, err := c.ListGroups(ctx, topic)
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
	c, err := b.conn(ctx)
	if err != nil {
		return mcpserver.GroupStats{}, err
	}
	st, err := c.GroupStats(ctx, topic, group)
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
	c, err := b.conn(ctx)
	if err != nil {
		return mcpserver.TopicInfo{}, err
	}
	t, err := c.CreateTopic(ctx, topic, settingsUpdate(upd))
	if err != nil {
		return mcpserver.TopicInfo{}, wrap(err)
	}
	return topicInfo(t), nil
}

func (b *Backend) UpdateTopic(ctx context.Context, topic string, upd mcpserver.SettingsUpdate) (mcpserver.TopicInfo, error) {
	c, err := b.conn(ctx)
	if err != nil {
		return mcpserver.TopicInfo{}, err
	}
	t, err := c.UpdateTopic(ctx, topic, settingsUpdate(upd))
	if err != nil {
		return mcpserver.TopicInfo{}, wrap(err)
	}
	return topicInfo(t), nil
}

func (b *Backend) DeleteTopic(ctx context.Context, topic string) error {
	c, err := b.conn(ctx)
	if err != nil {
		return err
	}
	return wrap(c.DeleteTopic(ctx, topic))
}

func (b *Backend) PurgeTopic(ctx context.Context, topic string) error {
	c, err := b.conn(ctx)
	if err != nil {
		return err
	}
	return wrap(c.PurgeTopic(ctx, topic))
}

// resetKinds maps the broker's reset kinds to the client's.
var resetKinds = map[broker.ResetKind]client.ResetKind{
	mcpserver.ResetEarliest: client.ResetEarliest,
	mcpserver.ResetLatest:   client.ResetLatest,
	mcpserver.ResetOffset:   client.ResetOffset,
	mcpserver.ResetTime:     client.ResetTime,
}

func (b *Backend) ResetGroup(ctx context.Context, topic, group string, to mcpserver.ResetTarget) (mcpserver.GroupInfo, error) {
	c, err := b.conn(ctx)
	if err != nil {
		return mcpserver.GroupInfo{}, err
	}
	g, err := c.ResetGroup(ctx, topic, group, client.ResetTarget{Kind: resetKinds[to.Kind], Offset: to.Offset, Time: to.Time})
	if err != nil {
		return mcpserver.GroupInfo{}, wrap(err)
	}
	return groupInfo(g), nil
}

func (b *Backend) DeleteGroup(ctx context.Context, topic, group string) error {
	c, err := b.conn(ctx)
	if err != nil {
		return err
	}
	return wrap(c.DeleteGroup(ctx, topic, group))
}

func (b *Backend) ReplayDLQ(ctx context.Context, topic string, limit int) (int, error) {
	c, err := b.conn(ctx)
	if err != nil {
		return 0, err
	}
	n, err := c.ReplayDLQ(ctx, topic, limit)
	return n, wrap(err)
}
