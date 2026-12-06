package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/payload"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Tool handlers. Each validates what only MCP defines (encodings, seconds,
// durations, defaults), calls the Backend, and converts the result. Backend
// errors become "[code] ..." tool errors (toolError).

// timeText formats a time for tool output: RFC 3339 in UTC with
// milliseconds, or "" for the zero time.
func timeText(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z07:00")
}

// nonNil keeps empty lists as [] in the output (the output schemas say
// array, not null).
func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func headersOrEmpty(h map[string]string) map[string]string {
	if h == nil {
		return map[string]string{}
	}
	return h
}

func settingsOutput(st TopicSettings) SettingsOutput {
	return SettingsOutput{
		MaxAge:      st.MaxAge.String(),
		MaxMessages: st.MaxMessages,
		AckWait:     st.AckWait.String(),
		MaxDeliver:  st.MaxDeliver,
	}
}

func topicOutput(t TopicInfo) TopicOutput {
	return TopicOutput{Name: t.Name, CreatedAt: timeText(t.CreatedAt), Settings: settingsOutput(t.Settings)}
}

func groupOutput(g GroupInfo) GroupOutput {
	return GroupOutput{Topic: g.Topic, Name: g.Name, CreatedAt: timeText(g.CreatedAt), NextOffset: g.NextOffset}
}

func messageOutput(m Message) MessageOutput {
	p, enc := payload.Encode(m.Payload)
	return MessageOutput{
		Offset: m.Offset, PublishedAt: timeText(m.PublishedAt), Headers: headersOrEmpty(m.Headers),
		Payload: p, Encoding: Encoding(enc),
	}
}

func deliveryOutput(group string, d Delivery) DeliveryOutput {
	p, enc := payload.Encode(d.Payload)
	return DeliveryOutput{
		Topic: d.Topic, Group: group, Offset: d.Offset, DeliveryCount: d.DeliveryCount,
		PublishedAt: timeText(d.PublishedAt), AckDeadline: timeText(d.AckDeadline),
		Headers: headersOrEmpty(d.Headers), Payload: p, Encoding: Encoding(enc),
	}
}

// fitBytes returns how many of n messages, with sizes size(i), fit in
// budget bytes: at least one when n > 0 (R-33).
func fitBytes(n int, budget int64, size func(i int) int64) int {
	var total int64
	for i := range n {
		total += size(i)
		if i > 0 && total > budget {
			return i
		}
	}
	return n
}

// resultMax applies the default and the range of a fetch or peek max.
func resultMax(action string, n int) (int, error) {
	if n == 0 {
		return DefaultMax, nil
	}
	if n < 1 || n > MaxFetchMessages {
		return 0, invalidArgf(action, "max %d must be 1-%d", n, MaxFetchMessages)
	}
	return n, nil
}

// seconds converts a non-negative number of seconds to a duration, capped
// at limit when limit > 0.
func seconds(action, name string, n int, limit time.Duration) (time.Duration, error) {
	const most = int64(math.MaxInt64 / time.Second)
	switch {
	case n < 0:
		return 0, invalidArgf(action, "%s %d must not be negative", name, n)
	case limit > 0 && int64(n) > int64(limit/time.Second):
		return limit, nil
	case int64(n) > most:
		return 0, invalidArgf(action, "%s %d is too large", name, n)
	}
	return time.Duration(n) * time.Second, nil
}

func ackItems(in []AckItemInput) []AckItem {
	out := make([]AckItem, len(in))
	for i, it := range in {
		out[i] = AckItem{Offset: it.Offset, DeliveryCount: it.DeliveryCount}
	}
	return out
}

// checkItems validates settle items: at least one, and no negative
// delivery count.
func checkItems(action string, items []AckItemInput) error {
	if len(items) == 0 {
		return invalidArgf(action, "items must name at least one delivery")
	}
	for _, it := range items {
		if it.DeliveryCount < 0 {
			return invalidArgf(action, "offset %d: delivery_count %d must not be negative", it.Offset, it.DeliveryCount)
		}
	}
	return nil
}

func (s *Server) listTopics(ctx context.Context, _ *mcp.CallToolRequest, _ ListTopicsInput) (*mcp.CallToolResult, ListTopicsOutput, error) {
	topics, err := s.backend.ListTopics(ctx)
	if err != nil {
		return nil, ListTopicsOutput{}, toolError(err)
	}
	out := ListTopicsOutput{Topics: make([]TopicSummary, 0, len(topics))}
	for _, t := range topics {
		st, err := s.backend.TopicStats(ctx, t.Name)
		if errors.Is(err, broker.ErrNotFound) {
			continue // deleted since it was listed
		}
		if err != nil {
			return nil, ListTopicsOutput{}, toolError(err)
		}
		out.Topics = append(out.Topics, TopicSummary{
			Name: st.Name, Messages: st.Count, FirstOffset: st.FirstOffset, NextOffset: st.NextOffset, Groups: len(st.Groups),
		})
	}
	return nil, out, nil
}

func (s *Server) topicStats(ctx context.Context, _ *mcp.CallToolRequest, in TopicInput) (*mcp.CallToolResult, TopicStatsOutput, error) {
	st, err := s.backend.TopicStats(ctx, in.Topic)
	if err != nil {
		return nil, TopicStatsOutput{}, toolError(err)
	}
	return nil, TopicStatsOutput{
		Name: st.Name, CreatedAt: timeText(st.CreatedAt), Settings: settingsOutput(st.Settings),
		Messages: st.Count, Bytes: st.Bytes, FirstOffset: st.FirstOffset, NextOffset: st.NextOffset,
		Groups: nonNil(st.Groups),
	}, nil
}

func (s *Server) publish(ctx context.Context, _ *mcp.CallToolRequest, in PublishInput) (*mcp.CallToolResult, PublishOutput, error) {
	msgs := make([]NewMessage, len(in.Messages))
	for i, m := range in.Messages {
		b, err := payload.Decode(m.Payload, string(m.Encoding))
		if err != nil {
			return nil, PublishOutput{}, invalidArgf("publish", "message %d: %v", i, err)
		}
		msgs[i] = NewMessage{Headers: m.Headers, Payload: b}
	}
	offsets, err := s.backend.Publish(ctx, in.Topic, msgs)
	if err != nil {
		return nil, PublishOutput{}, toolError(err)
	}
	return nil, PublishOutput{Offsets: nonNil(offsets)}, nil
}

func (s *Server) peek(ctx context.Context, _ *mcp.CallToolRequest, in PeekInput) (*mcp.CallToolResult, PeekOutput, error) {
	limit, err := resultMax("peek", in.Max)
	if err != nil {
		return nil, PeekOutput{}, err
	}
	if in.FromOffset < 0 {
		return nil, PeekOutput{}, invalidArgf("peek", "from_offset %d must not be negative", in.FromOffset)
	}
	msgs, err := s.backend.Peek(ctx, in.Topic, in.FromOffset, limit, s.maxResultBytes)
	if err != nil {
		return nil, PeekOutput{}, toolError(err)
	}
	msgs = msgs[:fitBytes(len(msgs), s.maxResultBytes, func(i int) int64 { return msgs[i].Size() })]
	out := PeekOutput{Messages: make([]MessageOutput, len(msgs))}
	for i, m := range msgs {
		out.Messages[i] = messageOutput(m)
	}
	return nil, out, nil
}

func parseStart(action string, s StartName) (Start, error) {
	switch s {
	case "", "earliest":
		return StartEarliest, nil
	case "latest":
		return StartLatest, nil
	default:
		return 0, invalidArgf(action, "start %q: use earliest or latest", string(s))
	}
}

func (s *Server) fetch(ctx context.Context, _ *mcp.CallToolRequest, in FetchInput) (*mcp.CallToolResult, FetchOutput, error) {
	const action = "fetch"
	limit, err := resultMax(action, in.Max)
	if err != nil {
		return nil, FetchOutput{}, err
	}
	wait, err := seconds(action, "wait_seconds", in.WaitSeconds, MaxWait)
	if err != nil {
		return nil, FetchOutput{}, err
	}
	start, err := parseStart(action, in.Start)
	if err != nil {
		return nil, FetchOutput{}, err
	}
	ds, err := s.fetchUntilDrain(ctx, FetchRequest{
		Topic: in.Topic, Group: in.Group, Max: limit, Wait: wait, Start: start, MaxBytes: s.maxResultBytes,
	})
	if err != nil {
		return nil, FetchOutput{}, toolError(err)
	}
	keep := fitBytes(len(ds), s.maxResultBytes, func(i int) int64 { return ds[i].Size() })
	if keep < len(ds) {
		s.release(ctx, in.Topic, in.Group, ds[keep:])
		ds = ds[:keep]
	}
	out := FetchOutput{Deliveries: make([]DeliveryOutput, len(ds))}
	for i, d := range ds {
		out.Deliveries[i] = deliveryOutput(in.Group, d)
	}
	return nil, out, nil
}

// fetchUntilDrain runs a fetch whose wait (long poll) ends early, with an
// empty result, when the server starts shutting down (Drain), like the
// wire protocol's long polls (R-26). A fetch cut short that way fails
// with the context's error, or with a remote server's cancelled error
// (R-38 answers a cancelled fetch so); any cancelled code counts as
// drained. A remote fetch that is cancelled after the server recorded its
// deliveries has them released by the server (R-38).
func (s *Server) fetchUntilDrain(ctx context.Context, req FetchRequest) ([]Delivery, error) {
	if req.Wait <= 0 {
		return s.backend.Fetch(ctx, req)
	}
	pollCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() { // ends with the fetch at the latest (deferred cancel)
		select {
		case <-s.drain:
			cancel()
		case <-pollCtx.Done():
		}
	}()
	ds, err := s.backend.Fetch(pollCtx, req)
	if err != nil && ctx.Err() == nil && s.Draining() && broker.Code(err) == broker.CodeCancelled {
		return nil, nil
	}
	return ds, err
}

// release gives back deliveries a fetch result has no room for, so they
// are delivered again at once instead of after their ack wait. Both
// backends bound a fetch by FetchRequest.MaxBytes themselves (the remote
// one through the wire Fetch's max_bytes, R-39), so this is a fallback for
// a backend that returns more. A failure is logged: the deliveries then
// come back after their ack wait.
func (s *Server) release(ctx context.Context, topic, group string, ds []Delivery) {
	items := make([]AckItem, len(ds))
	for i, d := range ds {
		items[i] = AckItem{Offset: d.Offset, DeliveryCount: d.DeliveryCount}
	}
	if _, err := s.backend.Nack(ctx, NackRequest{Topic: topic, Group: group, Items: items}); err != nil {
		s.log.Warn("MCP fetch: giving back deliveries over MCP_MAX_RESULT_BYTES failed; they are redelivered after their ack wait",
			"topic", topic, "group", group, "count", len(items), "error", err)
	}
}

func (s *Server) ack(ctx context.Context, _ *mcp.CallToolRequest, in AckInput) (*mcp.CallToolResult, AckOutput, error) {
	if err := checkItems("ack", in.Items); err != nil {
		return nil, AckOutput{}, err
	}
	r, err := s.backend.Ack(ctx, in.Topic, in.Group, ackItems(in.Items))
	if err != nil {
		return nil, AckOutput{}, toolError(err)
	}
	return nil, AckOutput{Acked: nonNil(r.Acked), NotPending: nonNil(r.NotPending)}, nil
}

func (s *Server) nack(ctx context.Context, _ *mcp.CallToolRequest, in NackInput) (*mcp.CallToolResult, NackOutput, error) {
	if err := checkItems("nack", in.Items); err != nil {
		return nil, NackOutput{}, err
	}
	delay, err := seconds("nack", "delay_seconds", in.DelaySeconds, 0)
	if err != nil {
		return nil, NackOutput{}, err
	}
	r, err := s.backend.Nack(ctx, NackRequest{
		Topic: in.Topic, Group: in.Group, Items: ackItems(in.Items), Delay: delay, DeadLetter: in.DeadLetter,
	})
	if err != nil {
		return nil, NackOutput{}, toolError(err)
	}
	return nil, NackOutput{Nacked: nonNil(r.Nacked), NotPending: nonNil(r.NotPending)}, nil
}

func (s *Server) extend(ctx context.Context, _ *mcp.CallToolRequest, in AckInput) (*mcp.CallToolResult, ExtendOutput, error) {
	if err := checkItems("extend", in.Items); err != nil {
		return nil, ExtendOutput{}, err
	}
	r, err := s.backend.Extend(ctx, in.Topic, in.Group, ackItems(in.Items))
	if err != nil {
		return nil, ExtendOutput{}, toolError(err)
	}
	return nil, ExtendOutput{Extended: nonNil(r.Extended), NotPending: nonNil(r.NotPending)}, nil
}

func (s *Server) listGroups(ctx context.Context, _ *mcp.CallToolRequest, in TopicInput) (*mcp.CallToolResult, ListGroupsOutput, error) {
	groups, err := s.backend.ListGroups(ctx, in.Topic)
	if err != nil {
		return nil, ListGroupsOutput{}, toolError(err)
	}
	out := ListGroupsOutput{Groups: make([]GroupSummary, 0, len(groups))}
	for _, g := range groups {
		st, err := s.backend.GroupStats(ctx, in.Topic, g.Name)
		if errors.Is(err, broker.ErrNotFound) {
			continue // deleted since it was listed
		}
		if err != nil {
			return nil, ListGroupsOutput{}, toolError(err)
		}
		out.Groups = append(out.Groups, GroupSummary{
			Name: st.Name, NextOffset: st.NextOffset, AckFloor: st.AckFloor, Pending: st.Pending, Lag: st.Lag,
		})
	}
	return nil, out, nil
}

func (s *Server) groupStats(ctx context.Context, _ *mcp.CallToolRequest, in GroupInput) (*mcp.CallToolResult, GroupStatsOutput, error) {
	st, err := s.backend.GroupStats(ctx, in.Topic, in.Group)
	if err != nil {
		return nil, GroupStatsOutput{}, toolError(err)
	}
	return nil, GroupStatsOutput{
		Topic: st.Topic, Name: st.Name, CreatedAt: timeText(st.CreatedAt), NextOffset: st.NextOffset,
		AckFloor: st.AckFloor, Pending: st.Pending, Expired: st.Expired, Lag: st.Lag,
	}, nil
}

// settingsUpdate converts the optional settings of create_topic and
// update_topic; durations are Go duration strings (R-32).
func settingsUpdate(action string, in TopicSettingsInput) (SettingsUpdate, error) {
	var upd SettingsUpdate
	for _, f := range []struct {
		name string
		text string
		dst  **time.Duration
	}{{"max_age", in.MaxAge, &upd.MaxAge}, {"ack_wait", in.AckWait, &upd.AckWait}} {
		if f.text == "" {
			continue
		}
		d, err := time.ParseDuration(f.text)
		if err != nil {
			return SettingsUpdate{}, invalidArgf(action, "%s %q is not a Go duration such as 30s or 168h", f.name, f.text)
		}
		*f.dst = &d
	}
	upd.MaxMessages = in.MaxMessages
	upd.MaxDeliver = in.MaxDeliver
	return upd, nil
}

func (s *Server) createTopic(ctx context.Context, _ *mcp.CallToolRequest, in TopicSettingsInput) (*mcp.CallToolResult, TopicOutput, error) {
	upd, err := settingsUpdate("create topic", in)
	if err != nil {
		return nil, TopicOutput{}, err
	}
	t, err := s.backend.CreateTopic(ctx, in.Topic, upd)
	if err != nil {
		return nil, TopicOutput{}, toolError(err)
	}
	return nil, topicOutput(t), nil
}

func (s *Server) updateTopic(ctx context.Context, _ *mcp.CallToolRequest, in TopicSettingsInput) (*mcp.CallToolResult, TopicOutput, error) {
	upd, err := settingsUpdate("update topic", in)
	if err != nil {
		return nil, TopicOutput{}, err
	}
	t, err := s.backend.UpdateTopic(ctx, in.Topic, upd)
	if err != nil {
		return nil, TopicOutput{}, toolError(err)
	}
	return nil, topicOutput(t), nil
}

func (s *Server) deleteTopic(ctx context.Context, _ *mcp.CallToolRequest, in TopicInput) (*mcp.CallToolResult, DoneOutput, error) {
	if err := s.backend.DeleteTopic(ctx, in.Topic); err != nil {
		return nil, DoneOutput{}, toolError(err)
	}
	return nil, DoneOutput{Message: fmt.Sprintf("topic %q deleted", in.Topic)}, nil
}

func (s *Server) purgeTopic(ctx context.Context, _ *mcp.CallToolRequest, in TopicInput) (*mcp.CallToolResult, DoneOutput, error) {
	if err := s.backend.PurgeTopic(ctx, in.Topic); err != nil {
		return nil, DoneOutput{}, toolError(err)
	}
	return nil, DoneOutput{Message: fmt.Sprintf("topic %q purged", in.Topic)}, nil
}

// parseResetTarget reads reset_group's "to": earliest, latest, an offset,
// or an RFC 3339 time.
func parseResetTarget(to string) (ResetTarget, error) {
	switch to {
	case "earliest":
		return ResetTarget{Kind: ResetEarliest}, nil
	case "latest":
		return ResetTarget{Kind: ResetLatest}, nil
	}
	if off, err := strconv.ParseInt(to, 10, 64); err == nil && off >= 0 {
		return ResetTarget{Kind: ResetOffset, Offset: off}, nil
	}
	if t, err := time.Parse(time.RFC3339Nano, to); err == nil {
		return ResetTarget{Kind: ResetTime, Time: t}, nil
	}
	return ResetTarget{}, invalidArgf("reset group", "to %q: use earliest, latest, an offset, or an RFC 3339 time", to)
}

func (s *Server) resetGroup(ctx context.Context, _ *mcp.CallToolRequest, in ResetGroupInput) (*mcp.CallToolResult, GroupOutput, error) {
	target, err := parseResetTarget(in.To)
	if err != nil {
		return nil, GroupOutput{}, err
	}
	g, err := s.backend.ResetGroup(ctx, in.Topic, in.Group, target)
	if err != nil {
		return nil, GroupOutput{}, toolError(err)
	}
	return nil, groupOutput(g), nil
}

func (s *Server) deleteGroup(ctx context.Context, _ *mcp.CallToolRequest, in GroupInput) (*mcp.CallToolResult, DoneOutput, error) {
	if err := s.backend.DeleteGroup(ctx, in.Topic, in.Group); err != nil {
		return nil, DoneOutput{}, toolError(err)
	}
	return nil, DoneOutput{Message: fmt.Sprintf("group %q of topic %q deleted", in.Group, in.Topic)}, nil
}

func (s *Server) replayDLQ(ctx context.Context, _ *mcp.CallToolRequest, in ReplayDLQInput) (*mcp.CallToolResult, ReplayDLQOutput, error) {
	if in.Max < 0 || in.Max > MaxFetchMessages {
		return nil, ReplayDLQOutput{}, invalidArgf("replay dlq", "max %d must be 0-%d (0 means %d)", in.Max, MaxFetchMessages, MaxFetchMessages)
	}
	n, err := s.backend.ReplayDLQ(ctx, in.Topic, in.Max)
	if err != nil {
		return nil, ReplayDLQOutput{}, toolError(err)
	}
	return nil, ReplayDLQOutput{Replayed: n}, nil
}
