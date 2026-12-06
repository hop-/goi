package mcpserver

import (
	"context"
	"encoding/base64"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hop-/goi/internal/broker"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var alwaysTools = []string{"list_topics", "topic_stats", "publish", "peek", "fetch", "ack", "nack", "extend", "list_groups", "group_stats"}
var adminTools = []string{"create_topic", "update_topic", "delete_topic", "purge_topic", "reset_group", "delete_group", "replay_dlq"}

func listTools(t *testing.T, cs *mcp.ClientSession) map[string]*mcp.Tool {
	t.Helper()
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*mcp.Tool{}
	for _, tool := range res.Tools {
		out[tool.Name] = tool
	}
	return out
}

// AC-20 / D6: the ten tools always; the seven admin tools only with
// MCP_ADMIN.
func TestToolsRegistered(t *testing.T) {
	for _, admin := range []bool{false, true} {
		cs, _ := session(t, Options{Admin: admin})
		got := listTools(t, cs)
		want := slices.Clone(alwaysTools)
		if admin {
			want = append(want, adminTools...)
		}
		if len(got) != len(want) {
			t.Errorf("admin=%v: %d tools, want %d", admin, len(got), len(want))
		}
		for _, n := range want {
			if got[n] == nil {
				t.Errorf("admin=%v: tool %s missing", admin, n)
			}
		}
		if !admin {
			// The SDK rejects an unregistered tool as a protocol error.
			res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "create_topic", Arguments: map[string]any{"topic": "x"}})
			if err == nil && !res.IsError {
				t.Error("create_topic callable without MCP_ADMIN")
			}
		}
	}
}

// AC-20: annotations as spec-interfaces §6.2 says.
func TestToolAnnotations(t *testing.T) {
	cs, _ := session(t, Options{Admin: true})
	tools := listTools(t, cs)
	readOnlyTools := []string{"list_topics", "topic_stats", "peek", "list_groups", "group_stats"}
	idempotent := []string{"ack", "extend", "update_topic"}
	destructive := []string{"delete_topic", "purge_topic", "reset_group", "delete_group"}
	for name, tool := range tools {
		a := tool.Annotations
		if a == nil {
			t.Errorf("%s: no annotations", name)
			continue
		}
		if a.ReadOnlyHint != slices.Contains(readOnlyTools, name) {
			t.Errorf("%s: readOnlyHint %v", name, a.ReadOnlyHint)
		}
		if a.ReadOnlyHint {
			continue
		}
		if a.IdempotentHint != slices.Contains(idempotent, name) {
			t.Errorf("%s: idempotentHint %v", name, a.IdempotentHint)
		}
		if a.DestructiveHint == nil || *a.DestructiveHint != slices.Contains(destructive, name) {
			t.Errorf("%s: destructiveHint %v", name, a.DestructiveHint)
		}
		if a.OpenWorldHint == nil || *a.OpenWorldHint {
			t.Errorf("%s: openWorldHint %v, want false", name, a.OpenWorldHint)
		}
		if tool.InputSchema == nil || tool.OutputSchema == nil {
			t.Errorf("%s: missing schema", name)
		}
	}
}

// R-32: text and base64 payloads in; text when valid UTF-8, else base64,
// out (fetch and peek).
func TestPayloadEncoding(t *testing.T) {
	cs, _ := session(t, Options{})
	bin := []byte{0xff, 0x00, 0x01}
	var pub PublishOutput
	callOK(t, cs, "publish", map[string]any{"topic": "t", "messages": []any{
		msg("héllo"),
		map[string]any{"payload": base64.StdEncoding.EncodeToString(bin), "encoding": "base64", "headers": map[string]any{"k": "v"}},
		map[string]any{"payload": base64.StdEncoding.EncodeToString([]byte("plain")), "encoding": "base64"},
		map[string]any{"payload": "explicit", "encoding": "text"},
	}}, &pub)
	if !slices.Equal(pub.Offsets, []int64{1, 2, 3, 4}) {
		t.Fatalf("offsets %v", pub.Offsets)
	}
	want := []struct{ payload, enc string }{
		{"héllo", "text"}, {base64.StdEncoding.EncodeToString(bin), "base64"}, {"plain", "text"}, {"explicit", "text"},
	}
	var peek PeekOutput
	callOK(t, cs, "peek", map[string]any{"topic": "t"}, &peek)
	var fetch FetchOutput
	callOK(t, cs, "fetch", map[string]any{"topic": "t", "group": "g"}, &fetch)
	if len(peek.Messages) != 4 || len(fetch.Deliveries) != 4 {
		t.Fatalf("peek %d, fetch %d messages", len(peek.Messages), len(fetch.Deliveries))
	}
	for i, w := range want {
		if m := peek.Messages[i]; m.Payload != w.payload || string(m.Encoding) != w.enc {
			t.Errorf("peek %d: %q %q, want %q %q", i, m.Payload, m.Encoding, w.payload, w.enc)
		}
		d := fetch.Deliveries[i]
		if d.Payload != w.payload || string(d.Encoding) != w.enc || d.Offset != int64(i+1) || d.DeliveryCount != 1 ||
			d.Topic != "t" || d.Group != "g" || d.AckDeadline == "" || d.PublishedAt == "" {
			t.Errorf("delivery %d: %+v", i, d)
		}
	}
	if peek.Messages[1].Headers["k"] != "v" || peek.Messages[0].Headers == nil {
		t.Errorf("headers %v %v", peek.Messages[1].Headers, peek.Messages[0].Headers)
	}

	// Invalid base64 and an unknown encoding are argument errors.
	e := callErr(t, cs, "publish", map[string]any{"topic": "t", "messages": []any{map[string]any{"payload": "!!", "encoding": "base64"}}})
	wantCode(t, e, broker.CodeInvalidArgument)
	if !strings.Contains(e, "message 0") {
		t.Errorf("error %q doesn't name the message", e)
	}
	if res := call(t, cs, "publish", map[string]any{"topic": "t", "messages": []any{map[string]any{"payload": "x", "encoding": "hex"}}}); !res.IsError {
		t.Error("encoding hex accepted")
	}
}

// R-33: fetch and peek default max to 10.
func TestDefaultMax(t *testing.T) {
	cs, _ := session(t, Options{})
	var ms []any
	for range 15 {
		ms = append(ms, msg("m"))
	}
	callOK(t, cs, "publish", map[string]any{"topic": "t", "messages": ms}, nil)
	var peek PeekOutput
	callOK(t, cs, "peek", map[string]any{"topic": "t"}, &peek)
	var fetch FetchOutput
	callOK(t, cs, "fetch", map[string]any{"topic": "t", "group": "g"}, &fetch)
	if len(peek.Messages) != DefaultMax || len(fetch.Deliveries) != DefaultMax {
		t.Errorf("peek %d, fetch %d, want %d", len(peek.Messages), len(fetch.Deliveries), DefaultMax)
	}
	callOK(t, cs, "peek", map[string]any{"topic": "t", "from_offset": 14, "max": 5}, &peek)
	if len(peek.Messages) != 2 || peek.Messages[0].Offset != 14 {
		t.Errorf("peek from 14: %+v", peek.Messages)
	}
	callOK(t, cs, "fetch", map[string]any{"topic": "t", "group": "g", "max": 1000}, &fetch)
	if len(fetch.Deliveries) != 5 {
		t.Errorf("second fetch: %d deliveries", len(fetch.Deliveries))
	}
	for _, args := range []map[string]any{
		{"topic": "t", "group": "g", "max": 1001},
		{"topic": "t", "group": "g", "max": -1},
		{"topic": "t", "group": "g", "wait_seconds": -1},
	} {
		wantCode(t, callErr(t, cs, "fetch", args), broker.CodeInvalidArgument)
	}
	// Enum values are checked by the SDK against the input schema.
	if res := call(t, cs, "fetch", map[string]any{"topic": "t", "group": "g", "start": "middle"}); !res.IsError {
		t.Error("start middle accepted")
	}
	wantCode(t, callErr(t, cs, "peek", map[string]any{"topic": "t", "max": 1001}), broker.CodeInvalidArgument)
	wantCode(t, callErr(t, cs, "peek", map[string]any{"topic": "t", "from_offset": -1}), broker.CodeInvalidArgument)
}

// R-33: results stop at MCP_MAX_RESULT_BYTES of message bytes, holding at
// least one message.
func TestResultBytes(t *testing.T) {
	cs, b := session(t, Options{MaxResultBytes: 10})
	callOK(t, cs, "publish", map[string]any{"topic": "t", "messages": []any{msg("aaaa"), msg("bbbbbb"), msg("cc"), msg(strings.Repeat("x", 50))}}, nil)
	var peek PeekOutput
	callOK(t, cs, "peek", map[string]any{"topic": "t"}, &peek)
	if len(peek.Messages) != 2 {
		t.Errorf("peek: %d messages, want 2 (4+6 bytes)", len(peek.Messages))
	}
	callOK(t, cs, "peek", map[string]any{"topic": "t", "from_offset": 4}, &peek)
	if len(peek.Messages) != 1 {
		t.Errorf("peek of one oversized message: %d, want 1", len(peek.Messages))
	}
	var fetch FetchOutput
	callOK(t, cs, "fetch", map[string]any{"topic": "t", "group": "g"}, &fetch)
	if len(fetch.Deliveries) != 2 {
		t.Fatalf("fetch: %d deliveries, want 2", len(fetch.Deliveries))
	}
	// The in-process backend bounds the fetch itself: nothing beyond the
	// result was delivered.
	st, err := b.GroupStats(context.Background(), "t", "g")
	if err != nil {
		t.Fatal(err)
	}
	if st.Pending != 2 || st.NextOffset != 3 {
		t.Errorf("group after fetch: pending %d next %d, want 2 and 3", st.Pending, st.NextOffset)
	}
	callOK(t, cs, "fetch", map[string]any{"topic": "t", "group": "g"}, &fetch)
	callOK(t, cs, "fetch", map[string]any{"topic": "t", "group": "g"}, &fetch)
	if len(fetch.Deliveries) != 1 || fetch.Deliveries[0].Offset != 4 {
		t.Errorf("oversized message: %+v", fetch.Deliveries)
	}
}

// overfetch is a backend that ignores the fetch byte bound, like a backend
// without one.
type overfetch struct {
	BrokerBackend
	nacks []NackRequest
}

func (o *overfetch) Fetch(ctx context.Context, req FetchRequest) ([]Delivery, error) {
	req.MaxBytes = 0
	return o.BrokerBackend.Fetch(ctx, req)
}

func (o *overfetch) Nack(ctx context.Context, req NackRequest) (NackResult, error) {
	o.nacks = append(o.nacks, req)
	return o.BrokerBackend.Nack(ctx, req)
}

// R-33 fallback: deliveries a backend returned beyond the bound are given
// back at once, with their delivery count, and come back first.
func TestFetchGivesBackOverflow(t *testing.T) {
	b := newBroker(t, nil)
	be := &overfetch{BrokerBackend: BrokerBackend{Broker: b}}
	cs := connect(t, newServer(t, be, Options{MaxResultBytes: 5}))
	callOK(t, cs, "publish", map[string]any{"topic": "t", "messages": []any{msg("aaaa"), msg("bbbb"), msg("cccc")}}, nil)
	var fetch FetchOutput
	callOK(t, cs, "fetch", map[string]any{"topic": "t", "group": "g"}, &fetch)
	if len(fetch.Deliveries) != 1 || fetch.Deliveries[0].Offset != 1 {
		t.Fatalf("fetch: %+v", fetch.Deliveries)
	}
	if len(be.nacks) != 1 || len(be.nacks[0].Items) != 2 || be.nacks[0].Items[0] != (AckItem{Offset: 2, DeliveryCount: 1}) || be.nacks[0].Delay != 0 {
		t.Fatalf("give-back nacks: %+v", be.nacks)
	}
	callOK(t, cs, "fetch", map[string]any{"topic": "t", "group": "g"}, &fetch)
	if len(fetch.Deliveries) != 1 || fetch.Deliveries[0].Offset != 2 || fetch.Deliveries[0].DeliveryCount != 2 {
		t.Errorf("after give-back: %+v", fetch.Deliveries)
	}
}

// failingNack makes the give-back fail; the fetch still succeeds.
type failingNack struct{ overfetch }

func (f *failingNack) Nack(context.Context, NackRequest) (NackResult, error) {
	return NackResult{}, broker.ErrUnavailable
}

func TestFetchGiveBackFailureLogged(t *testing.T) {
	be := &failingNack{overfetch{BrokerBackend: BrokerBackend{Broker: newBroker(t, nil)}}}
	cs := connect(t, newServer(t, be, Options{MaxResultBytes: 1}))
	callOK(t, cs, "publish", map[string]any{"topic": "t", "messages": []any{msg("a"), msg("b")}}, nil)
	var fetch FetchOutput
	callOK(t, cs, "fetch", map[string]any{"topic": "t", "group": "g"}, &fetch)
	if len(fetch.Deliveries) != 1 {
		t.Errorf("fetch: %d deliveries", len(fetch.Deliveries))
	}
}

// R-5–R-7 through MCP: ack, nack and extend items name the attempt;
// stale attempts are not_pending.
func TestSettle(t *testing.T) {
	cs, b := session(t, Options{})
	callOK(t, cs, "publish", map[string]any{"topic": "t", "messages": []any{msg("1"), msg("2"), msg("3")}}, nil)
	var fetch FetchOutput
	callOK(t, cs, "fetch", map[string]any{"topic": "t", "group": "g"}, &fetch)

	var ext ExtendOutput
	callOK(t, cs, "extend", map[string]any{"topic": "t", "group": "g", "items": items(1, 1, 2, 5)}, &ext)
	if !slices.Equal(ext.Extended, []int64{1}) || !slices.Equal(ext.NotPending, []int64{2}) {
		t.Errorf("extend: %+v", ext)
	}
	var nack NackOutput
	callOK(t, cs, "nack", map[string]any{"topic": "t", "group": "g", "items": items(2, 1)}, &nack)
	if !slices.Equal(nack.Nacked, []int64{2}) || len(nack.NotPending) != 0 || nack.NotPending == nil {
		t.Errorf("nack: %+v", nack)
	}
	callOK(t, cs, "fetch", map[string]any{"topic": "t", "group": "g"}, &fetch)
	if len(fetch.Deliveries) != 1 || fetch.Deliveries[0].Offset != 2 || fetch.Deliveries[0].DeliveryCount != 2 {
		t.Fatalf("redelivery: %+v", fetch.Deliveries)
	}
	var ack AckOutput
	callOK(t, cs, "ack", map[string]any{"topic": "t", "group": "g", "items": items(2, 1)}, &ack)
	if len(ack.Acked) != 0 || !slices.Equal(ack.NotPending, []int64{2}) {
		t.Errorf("late ack: %+v", ack)
	}
	callOK(t, cs, "ack", map[string]any{"topic": "t", "group": "g", "items": []any{
		map[string]any{"offset": 1}, map[string]any{"offset": 2, "delivery_count": 2},
	}}, &ack)
	if !slices.Equal(ack.Acked, []int64{1, 2}) {
		t.Errorf("ack: %+v", ack)
	}
	// Delay and dead letter.
	callOK(t, cs, "nack", map[string]any{"topic": "t", "group": "g", "items": items(3, 1), "delay_seconds": 3600}, &nack)
	callOK(t, cs, "fetch", map[string]any{"topic": "t", "group": "g"}, &fetch)
	if len(fetch.Deliveries) != 0 {
		t.Errorf("delayed nack redelivered at once: %+v", fetch.Deliveries)
	}
	callOK(t, cs, "nack", map[string]any{"topic": "t", "group": "g", "items": items(3, 0), "dead_letter": true}, &nack)
	if !slices.Equal(nack.Nacked, []int64{3}) {
		t.Errorf("dead-letter nack: %+v", nack)
	}
	st, err := b.TopicStats(context.Background(), "t.dlq")
	if err != nil || st.Count != 1 {
		t.Errorf("dlq: %+v %v", st, err)
	}

	for _, tool := range []string{"ack", "nack", "extend"} {
		wantCode(t, callErr(t, cs, tool, map[string]any{"topic": "t", "group": "g", "items": []any{}}), broker.CodeInvalidArgument)
		wantCode(t, callErr(t, cs, tool, map[string]any{"topic": "t", "group": "g", "items": items(1, -1)}), broker.CodeInvalidArgument)
		wantCode(t, callErr(t, cs, tool, map[string]any{"topic": "nope", "group": "g", "items": items(1, 0)}), broker.CodeNotFound)
	}
	wantCode(t, callErr(t, cs, "nack", map[string]any{"topic": "t", "group": "g", "items": items(1, 0), "delay_seconds": -1}), broker.CodeInvalidArgument)
}

// Stats and lists.
func TestInspect(t *testing.T) {
	cs, _ := session(t, Options{})
	var topics ListTopicsOutput
	callOK(t, cs, "list_topics", map[string]any{}, &topics)
	if topics.Topics == nil || len(topics.Topics) != 0 {
		t.Errorf("empty list_topics: %+v", topics)
	}
	callOK(t, cs, "publish", map[string]any{"topic": "t", "messages": []any{msg("abc"), msg("de")}}, nil)
	callOK(t, cs, "fetch", map[string]any{"topic": "t", "group": "g1", "max": 1}, nil)
	callOK(t, cs, "fetch", map[string]any{"topic": "t", "group": "g2", "start": "latest"}, nil)
	callOK(t, cs, "list_topics", map[string]any{}, &topics)
	if len(topics.Topics) != 1 || topics.Topics[0] != (TopicSummary{Name: "t", Messages: 2, FirstOffset: 1, NextOffset: 3, Groups: 2}) {
		t.Errorf("list_topics: %+v", topics)
	}
	var ts TopicStatsOutput
	callOK(t, cs, "topic_stats", map[string]any{"topic": "t"}, &ts)
	if ts.Name != "t" || ts.Messages != 2 || ts.Bytes != 5 || ts.NextOffset != 3 || !slices.Equal(ts.Groups, []string{"g1", "g2"}) ||
		ts.Settings.AckWait != "30s" || ts.Settings.MaxDeliver != 5 || ts.CreatedAt == "" {
		t.Errorf("topic_stats: %+v", ts)
	}
	var groups ListGroupsOutput
	callOK(t, cs, "list_groups", map[string]any{"topic": "t"}, &groups)
	want := []GroupSummary{
		{Name: "g1", NextOffset: 2, AckFloor: 0, Pending: 1, Lag: 1},
		{Name: "g2", NextOffset: 3, AckFloor: 2, Pending: 0, Lag: 0},
	}
	if !slices.Equal(groups.Groups, want) {
		t.Errorf("list_groups: %+v, want %+v", groups.Groups, want)
	}
	var gs GroupStatsOutput
	callOK(t, cs, "group_stats", map[string]any{"topic": "t", "group": "g1"}, &gs)
	if gs.Topic != "t" || gs.Name != "g1" || gs.Pending != 1 || gs.Lag != 1 || gs.Expired != 0 || gs.NextOffset != 2 {
		t.Errorf("group_stats: %+v", gs)
	}
	wantCode(t, callErr(t, cs, "topic_stats", map[string]any{"topic": "nope"}), broker.CodeNotFound)
	wantCode(t, callErr(t, cs, "list_groups", map[string]any{"topic": "bad name"}), broker.CodeInvalidName)
	wantCode(t, callErr(t, cs, "group_stats", map[string]any{"topic": "t", "group": "nope"}), broker.CodeNotFound)
}

// raceBackend reports a topic or group that disappears between a list and
// its stats call.
type raceBackend struct{ BrokerBackend }

func (r raceBackend) TopicStats(ctx context.Context, topic string) (TopicStats, error) {
	if topic == "gone" {
		return TopicStats{}, broker.ErrNotFound
	}
	return r.BrokerBackend.TopicStats(ctx, topic)
}

func (r raceBackend) GroupStats(ctx context.Context, topic, group string) (GroupStats, error) {
	if group == "gone" {
		return GroupStats{}, broker.ErrNotFound
	}
	if group == "broken" {
		return GroupStats{}, broker.ErrInternal
	}
	return r.BrokerBackend.GroupStats(ctx, topic, group)
}

func TestListSkipsDeleted(t *testing.T) {
	b := newBroker(t, nil)
	cs := connect(t, newServer(t, raceBackend{BrokerBackend{Broker: b}}, Options{}))
	ctx := context.Background()
	for _, tp := range []string{"gone", "t"} {
		if _, err := b.Publish(ctx, tp, []broker.NewMessage{{Payload: []byte("x")}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, g := range []string{"gone", "ok"} {
		if _, err := b.Fetch(ctx, broker.FetchRequest{Topic: "t", Group: g}); err != nil {
			t.Fatal(err)
		}
	}
	var topics ListTopicsOutput
	callOK(t, cs, "list_topics", map[string]any{}, &topics)
	if len(topics.Topics) != 1 || topics.Topics[0].Name != "t" {
		t.Errorf("list_topics: %+v", topics)
	}
	var groups ListGroupsOutput
	callOK(t, cs, "list_groups", map[string]any{"topic": "t"}, &groups)
	if len(groups.Groups) != 1 || groups.Groups[0].Name != "ok" {
		t.Errorf("list_groups: %+v", groups)
	}
	if _, err := b.Fetch(ctx, broker.FetchRequest{Topic: "t", Group: "broken"}); err != nil {
		t.Fatal(err)
	}
	wantCode(t, callErr(t, cs, "list_groups", map[string]any{"topic": "t"}), broker.CodeInternal)
}

// Admin tools (MCP_ADMIN).
func TestAdminTools(t *testing.T) {
	cs, b := session(t, Options{Admin: true})
	var topic TopicOutput
	callOK(t, cs, "create_topic", map[string]any{"topic": "t", "max_age": "1h", "ack_wait": "1m", "max_messages": 100, "max_deliver": 2}, &topic)
	if topic.Name != "t" || topic.Settings != (SettingsOutput{MaxAge: "1h0m0s", MaxMessages: 100, AckWait: "1m0s", MaxDeliver: 2}) {
		t.Errorf("create_topic: %+v", topic)
	}
	wantCode(t, callErr(t, cs, "create_topic", map[string]any{"topic": "t"}), broker.CodeAlreadyExists)
	wantCode(t, callErr(t, cs, "create_topic", map[string]any{"topic": "u", "max_age": "soon"}), broker.CodeInvalidArgument)
	wantCode(t, callErr(t, cs, "create_topic", map[string]any{"topic": "u", "ack_wait": "1ms"}), broker.CodeInvalidArgument)
	wantCode(t, callErr(t, cs, "create_topic", map[string]any{"topic": "u.dlq"}), broker.CodeInvalidName)

	callOK(t, cs, "update_topic", map[string]any{"topic": "t", "max_deliver": 0, "max_age": "0"}, &topic)
	if topic.Settings != (SettingsOutput{MaxAge: "0s", MaxMessages: 100, AckWait: "1m0s", MaxDeliver: 0}) {
		t.Errorf("update_topic: %+v", topic)
	}
	wantCode(t, callErr(t, cs, "update_topic", map[string]any{"topic": "nope"}), broker.CodeNotFound)
	wantCode(t, callErr(t, cs, "update_topic", map[string]any{"topic": "t", "ack_wait": "x"}), broker.CodeInvalidArgument)

	callOK(t, cs, "publish", map[string]any{"topic": "t", "messages": []any{msg("1"), msg("2"), msg("3")}}, nil)
	callOK(t, cs, "fetch", map[string]any{"topic": "t", "group": "g"}, nil)
	var group GroupOutput
	for _, tc := range []struct {
		to   string
		next int64
	}{{"earliest", 1}, {"latest", 4}, {"2", 2}, {time.Now().Add(time.Hour).UTC().Format(time.RFC3339), 4}} {
		callOK(t, cs, "reset_group", map[string]any{"topic": "t", "group": "g", "to": tc.to}, &group)
		if group.NextOffset != tc.next || group.Name != "g" || group.Topic != "t" {
			t.Errorf("reset to %s: %+v, want next %d", tc.to, group, tc.next)
		}
	}
	wantCode(t, callErr(t, cs, "reset_group", map[string]any{"topic": "t", "group": "g", "to": "yesterday"}), broker.CodeInvalidArgument)
	wantCode(t, callErr(t, cs, "reset_group", map[string]any{"topic": "nope", "group": "g", "to": "earliest"}), broker.CodeNotFound)

	// Dead-letter one message and replay it.
	callOK(t, cs, "reset_group", map[string]any{"topic": "t", "group": "g", "to": "earliest"}, nil)
	callOK(t, cs, "fetch", map[string]any{"topic": "t", "group": "g", "max": 1}, nil)
	callOK(t, cs, "nack", map[string]any{"topic": "t", "group": "g", "items": items(1, 1), "dead_letter": true}, nil)
	var replay ReplayDLQOutput
	callOK(t, cs, "replay_dlq", map[string]any{"topic": "t"}, &replay)
	if replay.Replayed != 1 {
		t.Errorf("replay_dlq: %+v", replay)
	}
	callOK(t, cs, "replay_dlq", map[string]any{"topic": "t", "max": 5}, &replay)
	if replay.Replayed != 0 {
		t.Errorf("second replay_dlq: %+v", replay)
	}
	tooMany := callErr(t, cs, "replay_dlq", map[string]any{"topic": "t", "max": 1001})
	wantCode(t, tooMany, broker.CodeInvalidArgument)
	// F-066: 0 is accepted (the default), so the text names 0-1000.
	if !strings.Contains(tooMany, "max 1001 must be 0-1000 (0 means 1000)") {
		t.Errorf("replay_dlq max error = %q", tooMany)
	}
	wantCode(t, callErr(t, cs, "replay_dlq", map[string]any{"topic": "t", "max": -1}), broker.CodeInvalidArgument)
	wantCode(t, callErr(t, cs, "replay_dlq", map[string]any{"topic": "nope"}), broker.CodeNotFound)

	var done DoneOutput
	callOK(t, cs, "purge_topic", map[string]any{"topic": "t"}, &done)
	if !strings.Contains(done.Message, "purged") {
		t.Errorf("purge_topic: %+v", done)
	}
	st, err := b.TopicStats(context.Background(), "t")
	if err != nil || st.Count != 0 {
		t.Errorf("after purge: %+v %v", st, err)
	}
	callOK(t, cs, "delete_group", map[string]any{"topic": "t", "group": "g"}, &done)
	wantCode(t, callErr(t, cs, "delete_group", map[string]any{"topic": "t", "group": "g"}), broker.CodeNotFound)
	callOK(t, cs, "delete_topic", map[string]any{"topic": "t"}, &done)
	if !strings.Contains(done.Message, "deleted") {
		t.Errorf("delete_topic: %+v", done)
	}
	wantCode(t, callErr(t, cs, "delete_topic", map[string]any{"topic": "t"}), broker.CodeNotFound)
	wantCode(t, callErr(t, cs, "purge_topic", map[string]any{"topic": "t"}), broker.CodeNotFound)
}

// R-34: tool errors start with a [code] from ErrorCodes, then action and
// cause, plus a hint where one helps.
func TestToolErrors(t *testing.T) {
	cs, _ := session(t, Options{})
	e := callErr(t, cs, "fetch", map[string]any{"topic": "nope", "group": "g"})
	wantCode(t, e, broker.CodeNotFound)
	if !strings.HasPrefix(e, `[not_found] fetch: `) || !strings.Contains(e, `"nope"`) || !strings.Contains(e, "(hint: ") {
		t.Errorf("error text %q", e)
	}
	wantCode(t, callErr(t, cs, "publish", map[string]any{"topic": "bad name", "messages": []any{msg("x")}}), broker.CodeInvalidName)
	wantCode(t, callErr(t, cs, "publish", map[string]any{"topic": "t", "messages": []any{}}), broker.CodeInvalidArgument)
	wantCode(t, callErr(t, cs, "publish", map[string]any{"topic": "t", "messages": []any{msg(strings.Repeat("x", 2<<20))}}), broker.CodeLimitExceeded)
}

func TestErrorCodeHelpers(t *testing.T) {
	for _, c := range ErrorCodes {
		if ErrorCodeDescriptions[c] == "" {
			t.Errorf("code %s has no description", c)
		}
		if got, ok := ErrorCodeOf("[" + c + "] x: y"); !ok || got != c {
			t.Errorf("ErrorCodeOf(%s) = %q %v", c, got, ok)
		}
	}
	if len(ErrorCodeDescriptions) != len(ErrorCodes) {
		t.Errorf("%d descriptions for %d codes", len(ErrorCodeDescriptions), len(ErrorCodes))
	}
	for _, s := range []string{"no code", "[not_found]x", "[nope] x"} {
		if _, ok := ErrorCodeOf(s); ok {
			t.Errorf("ErrorCodeOf(%q) ok", s)
		}
	}
	tests := []struct {
		err  error
		code string
		hint bool
	}{
		{broker.ErrNotFound, "not_found", true},
		{broker.ErrUnavailable, "unavailable", true},
		{wireUnsupported(), "unsupported_protocol", true},
		{context.Canceled, "cancelled", false},
		{errors.New("boom"), "internal", false},
	}
	for _, tt := range tests {
		err := toolError(tt.err)
		if got, _ := ErrorCodeOf(err.Error()); got != tt.code {
			t.Errorf("toolError(%v) = %q, want code %s", tt.err, err, tt.code)
		}
		if strings.Contains(err.Error(), "(hint: ") != tt.hint {
			t.Errorf("toolError(%v) = %q, hint %v", tt.err, err, tt.hint)
		}
		if !errors.Is(err, tt.err) {
			t.Errorf("toolError(%v) doesn't wrap the cause", tt.err)
		}
	}
}

func TestSeconds(t *testing.T) {
	tests := []struct {
		n     int
		limit time.Duration
		want  time.Duration
		err   bool
	}{
		{0, MaxWait, 0, false},
		{5, MaxWait, 5 * time.Second, false},
		{30, MaxWait, MaxWait, false},
		{31, MaxWait, MaxWait, false},
		{1 << 62, MaxWait, MaxWait, false},
		{-1, MaxWait, 0, true},
		{3600, 0, time.Hour, false},
		{1 << 62, 0, 0, true},
	}
	for _, tt := range tests {
		got, err := seconds("x", "s", tt.n, tt.limit)
		if (err != nil) != tt.err || got != tt.want {
			t.Errorf("seconds(%d, %v) = %v, %v", tt.n, tt.limit, got, err)
		}
	}
}

func TestFitBytes(t *testing.T) {
	sizes := []int64{4, 6, 1, 100}
	size := func(i int) int64 { return sizes[i] }
	for _, tt := range []struct {
		n      int
		budget int64
		want   int
	}{{0, 10, 0}, {4, 10, 2}, {4, 11, 3}, {4, 1, 1}, {4, 1000, 4}} {
		if got := fitBytes(tt.n, tt.budget, size); got != tt.want {
			t.Errorf("fitBytes(%d, %d) = %d, want %d", tt.n, tt.budget, got, tt.want)
		}
	}
}

func TestNewDefaults(t *testing.T) {
	s := newServer(t, BrokerBackend{Broker: newBroker(t, nil)}, Options{Version: "v1.2.3"})
	if s.maxResultBytes != DefaultMaxResultBytes || s.log == nil || s.version != "v1.2.3" {
		t.Errorf("defaults: %d %v %q", s.maxResultBytes, s.log, s.version)
	}
	cs := connect(t, s)
	if info := cs.InitializeResult().ServerInfo; info.Name != "goi" || info.Version != "v1.2.3" {
		t.Errorf("implementation info %+v", info)
	}
}
