package remote_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hop-/goi/client"
	"github.com/hop-/goi/internal/app"
	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/config"
	"github.com/hop-/goi/internal/mcpserver"
	"github.com/hop-/goi/internal/mcpserver/remote"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// server runs a goi app (memory storage, TCP and the MCP HTTP listener)
// and returns its URLs by transport.
func server(t *testing.T, mutate func(*config.Config)) map[string]string {
	t.Helper()
	c := config.Default(t.TempDir())
	c.Host = "127.0.0.1"
	c.TCPPort, c.MCPPort = 0, 0
	c.QUIC = false
	c.MCPHTTP = true
	c.Storage = config.StorageMemory
	if mutate != nil {
		mutate(&c)
	}
	a, err := app.New(c, nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	res := make(chan error, 1)
	go func() { res <- a.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-res:
			if err != nil {
				t.Errorf("server Run = %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Error("server didn't stop")
		}
	})
	select {
	case <-a.Ready():
	case err := <-res:
		t.Fatalf("server didn't start: %v", err)
	}
	urls := map[string]string{}
	for _, l := range a.Listeners() {
		urls[l.Transport()] = l.Transport() + "://" + l.Addr().String()
	}
	return urls
}

// dial connects a client to url and closes it with the test.
func dial(t *testing.T, url string, opts ...client.Option) *client.Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := client.Dial(ctx, url, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// bridge returns an MCP session to a server backed by remote over c, as
// "goi mcp" builds it.
func bridge(t *testing.T, c *client.Client, opts mcpserver.Options) *mcp.ClientSession {
	t.Helper()
	s, err := mcpserver.New(remote.New(c), opts)
	if err != nil {
		t.Fatal(err)
	}
	ct, st := mcp.NewInMemoryTransports()
	ss, err := s.MCP().Connect(context.Background(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	return session(t, ct)
}

func session(t *testing.T, tr mcp.Transport) *mcp.ClientSession {
	t.Helper()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil).Connect(context.Background(), tr, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// step is one tool call of a scenario and its outcome.
type step struct {
	Tool    string
	IsError bool
	Text    string // error text
	Output  any    // structured output without times
}

// scenario runs R-31's publish → fetch → nack → fetch → ack → stats
// sequence, plus error cases, and returns what each call gave.
func scenario(t *testing.T, cs *mcp.ClientSession) []step {
	t.Helper()
	calls := []struct {
		tool string
		args map[string]any
	}{
		{"publish", map[string]any{"topic": "orders", "messages": []any{
			map[string]any{"payload": "one", "headers": map[string]any{"k": "v"}},
			map[string]any{"payload": "/w==", "encoding": "base64"},
		}}},
		{"fetch", map[string]any{"topic": "orders", "group": "g", "max": 1}},
		{"nack", map[string]any{"topic": "orders", "group": "g", "items": []any{map[string]any{"offset": 1, "delivery_count": 1}}}},
		{"fetch", map[string]any{"topic": "orders", "group": "g"}},
		{"ack", map[string]any{"topic": "orders", "group": "g", "items": []any{
			map[string]any{"offset": 1, "delivery_count": 2}, map[string]any{"offset": 2, "delivery_count": 1}, map[string]any{"offset": 9},
		}}},
		{"extend", map[string]any{"topic": "orders", "group": "g", "items": []any{map[string]any{"offset": 1}}}},
		{"peek", map[string]any{"topic": "orders"}},
		{"list_topics", map[string]any{}},
		{"topic_stats", map[string]any{"topic": "orders"}},
		{"list_groups", map[string]any{"topic": "orders"}},
		{"group_stats", map[string]any{"topic": "orders", "group": "g"}},
		{"topic_stats", map[string]any{"topic": "nope"}},
		{"fetch", map[string]any{"topic": "nope", "group": "g"}},
		{"publish", map[string]any{"topic": "bad name", "messages": []any{map[string]any{"payload": "x"}}}},
		{"group_stats", map[string]any{"topic": "orders", "group": "nope"}},
		{"ack", map[string]any{"topic": "orders", "group": "g", "items": []any{}}},
		{"create_topic", map[string]any{"topic": "admin", "ack_wait": "1m"}},
		{"create_topic", map[string]any{"topic": "admin"}},
		{"reset_group", map[string]any{"topic": "orders", "group": "g", "to": "earliest"}},
		{"replay_dlq", map[string]any{"topic": "orders"}},
		{"delete_group", map[string]any{"topic": "orders", "group": "g"}},
		{"delete_topic", map[string]any{"topic": "nope"}},
	}
	var out []step
	for _, c := range calls {
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: c.tool, Arguments: c.args})
		if err != nil {
			t.Fatalf("%s: %v", c.tool, err)
		}
		s := step{Tool: c.tool, IsError: res.IsError}
		if res.IsError {
			for _, ct := range res.Content {
				if tc, ok := ct.(*mcp.TextContent); ok {
					s.Text += tc.Text
				}
			}
		} else {
			s.Output = withoutTimes(res.StructuredContent)
		}
		out = append(out, s)
	}
	return out
}

// withoutTimes drops time fields, which differ between runs.
func withoutTimes(v any) any {
	data, _ := json.Marshal(v)
	var m any
	_ = json.Unmarshal(data, &m)
	var strip func(any)
	strip = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, val := range x {
				if strings.HasSuffix(k, "_at") || k == "ack_deadline" {
					delete(x, k)
					continue
				}
				strip(val)
			}
		case []any:
			for _, e := range x {
				strip(e)
			}
		}
	}
	strip(m)
	return m
}

// R-31 / AC-21: the same scenario gives the same results and the same
// error texts through MCP HTTP (in-process broker) and through the stdio
// bridge's remote backend (client library over TCP).
func TestBackendsAgree(t *testing.T) {
	opts := func(c *config.Config) { c.MCPAdmin = true }
	urls := server(t, opts)
	viaHTTP := scenario(t, session(t, &mcp.StreamableClientTransport{Endpoint: strings.Replace(urls[mcpserver.TransportHTTP], "mcp-http://", "http://", 1) + "/mcp", MaxRetries: -1}))

	urls2 := server(t, opts)
	viaBridge := scenario(t, bridge(t, dial(t, urls2["tcp"]), mcpserver.Options{Admin: true}))

	if len(viaHTTP) != len(viaBridge) {
		t.Fatalf("%d vs %d steps", len(viaHTTP), len(viaBridge))
	}
	for i := range viaHTTP {
		if !reflect.DeepEqual(viaHTTP[i], viaBridge[i]) {
			h, _ := json.Marshal(viaHTTP[i])
			b, _ := json.Marshal(viaBridge[i])
			t.Errorf("step %d (%s) differs:\n http:   %s\n bridge: %s", i, viaHTTP[i].Tool, h, b)
		}
		if viaBridge[i].IsError {
			if _, rest, ok := strings.Cut(viaBridge[i].Text, "] "); ok {
				if _, twice := mcpserver.ErrorCodeOf(rest); twice {
					t.Errorf("step %d: code repeated: %q", i, viaBridge[i].Text)
				}
			}
			if _, ok := mcpserver.ErrorCodeOf(viaBridge[i].Text); !ok {
				t.Errorf("step %d: no code: %q", i, viaBridge[i].Text)
			}
		}
	}
	// The scenario hits successes and errors of each kind it means to.
	wantErr := map[int]string{11: "not_found", 12: "not_found", 13: "invalid_name", 14: "not_found", 15: "invalid_argument", 17: "already_exists", 19: "not_found", 21: "not_found"}
	for i, s := range viaBridge {
		code, want := wantErr[i]
		if s.IsError != want {
			t.Errorf("step %d (%s): error %v %q", i, s.Tool, s.IsError, s.Text)
		}
		if want {
			if got, _ := mcpserver.ErrorCodeOf(s.Text); got != code {
				t.Errorf("step %d: code %q, want %s", i, got, code)
			}
		}
	}
}

// R-33 over the bridge: a fetch stops at MCP_MAX_RESULT_BYTES (the wire
// max_bytes, R-39); the message past the bound is never handed out and
// leads the next fetch, so no message is dead-lettered unseen however
// small the bound.
func TestBridgeFetchBound(t *testing.T) {
	urls := server(t, nil)
	c := dial(t, urls["tcp"])
	cs := bridge(t, c, mcpserver.Options{MaxResultBytes: 10})
	ctx := context.Background()
	maxDeliver := 2
	if _, err := c.CreateTopic(ctx, "t", client.TopicSettingsUpdate{MaxDeliver: &maxDeliver}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"aaaaaa", "bbbb", "cccccc", "dd", "ee"} {
		if _, err := c.Publish(ctx, "t", client.Message{Payload: []byte(p)}); err != nil {
			t.Fatal(err)
		}
	}
	var seen []string
	for range 10 {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "fetch", Arguments: map[string]any{"topic": "t", "group": "g"}})
		if err != nil || res.IsError {
			t.Fatalf("fetch: %v %+v", err, res)
		}
		var out mcpserver.FetchOutput
		data, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Deliveries) == 0 {
			break
		}
		var size int
		var its []any
		for _, d := range out.Deliveries {
			size += len(d.Payload)
			seen = append(seen, d.Payload)
			its = append(its, map[string]any{"offset": d.Offset, "delivery_count": d.DeliveryCount})
		}
		if size > 10 && len(out.Deliveries) > 1 {
			t.Errorf("fetch returned %d bytes in %d deliveries", size, len(out.Deliveries))
		}
		if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "ack", Arguments: map[string]any{"topic": "t", "group": "g", "items": its}}); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Join(seen, ",") != "aaaaaa,bbbb,cccccc,dd,ee" {
		t.Errorf("seen %v", seen)
	}
	st, err := c.TopicStats(ctx, "t.dlq")
	if err == nil && st.Count != 0 {
		t.Errorf("%d messages dead-lettered", st.Count)
	}
	gs, err := c.GroupStats(ctx, "t", "g")
	if err != nil || gs.Pending != 0 || gs.Lag != 0 {
		t.Errorf("group: %+v %v", gs, err)
	}
}

// A closed connection is unavailable; a wire error keeps its sentinel.
func TestBridgeErrors(t *testing.T) {
	urls := server(t, nil)
	c := dial(t, urls["tcp"])
	b := remote.New(c)
	ctx := context.Background()
	_, err := b.TopicStats(ctx, "nope")
	if !errors.Is(err, broker.ErrNotFound) || strings.HasPrefix(err.Error(), "[") {
		t.Errorf("TopicStats(nope) = %v", err)
	}
	var ce *client.Error
	if !errors.As(err, &ce) {
		t.Errorf("client error not wrapped: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ListTopics(ctx); !errors.Is(err, broker.ErrUnavailable) {
		t.Errorf("after Close: %v, want unavailable", err)
	}
	if _, err := b.Fetch(ctx, mcpserver.FetchRequest{Topic: "t", Group: "g", Max: 1, MaxBytes: 10}); !errors.Is(err, broker.ErrUnavailable) {
		t.Errorf("bounded fetch after Close: %v", err)
	}
}

// fetchAll fetches through the bridge until a fetch comes back empty,
// acking each batch, and returns the payloads seen in order.
func fetchAll(t *testing.T, cs *mcp.ClientSession, bound int) []string {
	t.Helper()
	ctx := context.Background()
	var seen []string
	for range 20 {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "fetch", Arguments: map[string]any{"topic": "t", "group": "g"}})
		if err != nil || res.IsError {
			t.Fatalf("fetch: %v %+v", err, res)
		}
		var out mcpserver.FetchOutput
		data, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Deliveries) == 0 {
			return seen
		}
		var size int
		var its []any
		for _, d := range out.Deliveries {
			size += len(d.Payload)
			seen = append(seen, d.Payload)
			its = append(its, map[string]any{"offset": d.Offset, "delivery_count": d.DeliveryCount})
		}
		if size > bound && len(out.Deliveries) > 1 {
			t.Errorf("fetch returned %d bytes in %d deliveries", size, len(out.Deliveries))
		}
		if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "ack", Arguments: map[string]any{"topic": "t", "group": "g", "items": its}}); err != nil {
			t.Fatal(err)
		}
	}
	t.Fatal("fetch never came back empty")
	return nil
}

// The earlier blocking case (when the bridge gave a delivery back on every
// fetch): with max_deliver 2 and a bound below most batches, every message
// is still returned and none is dead-lettered.
func TestBridgeRepeatedGiveBack(t *testing.T) {
	urls := server(t, nil)
	c := dial(t, urls["tcp"])
	cs := bridge(t, c, mcpserver.Options{MaxResultBytes: 5})
	ctx := context.Background()
	maxDeliver := 2
	if _, err := c.CreateTopic(ctx, "t", client.TopicSettingsUpdate{MaxDeliver: &maxDeliver}); err != nil {
		t.Fatal(err)
	}
	want := []string{"aaa", "bbb", "ccc", "ddd", "eee", "fffff", "g"}
	for _, p := range want {
		if _, err := c.Publish(ctx, "t", client.Message{Payload: []byte(p)}); err != nil {
			t.Fatal(err)
		}
	}
	if seen := fetchAll(t, cs, 5); strings.Join(seen, ",") != strings.Join(want, ",") {
		t.Errorf("seen %v, want %v", seen, want)
	}
	if st, err := c.TopicStats(ctx, "t.dlq"); err == nil && st.Count != 0 {
		t.Errorf("%d messages dead-lettered", st.Count)
	}
}

// A long poll through the bridge returns a message published while it
// waits.
func TestBridgeLongPoll(t *testing.T) {
	urls := server(t, nil)
	c := dial(t, urls["tcp"])
	cs := bridge(t, c, mcpserver.Options{MaxResultBytes: 100})
	ctx := context.Background()
	if _, err := c.Publish(ctx, "t", client.Message{Payload: []byte("first")}); err != nil {
		t.Fatal(err)
	}
	fetchAll(t, cs, 100)
	go func() {
		time.Sleep(200 * time.Millisecond)
		_, _ = c.Publish(context.Background(), "t", client.Message{Payload: []byte("late")})
	}()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "fetch", Arguments: map[string]any{"topic": "t", "group": "g", "wait_seconds": 10}})
	if err != nil || res.IsError {
		t.Fatalf("fetch: %v %+v", err, res)
	}
	var out mcpserver.FetchOutput
	data, _ := json.Marshal(res.StructuredContent)
	if err := json.Unmarshal(data, &out); err != nil || len(out.Deliveries) != 1 || out.Deliveries[0].Payload != "late" {
		t.Errorf("long poll: %+v %v", out, err)
	}
}
