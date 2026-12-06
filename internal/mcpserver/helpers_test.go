package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/store/memory"
	"github.com/hop-/goi/internal/testutil"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// newBroker returns a broker over a fresh memory store.
func newBroker(t *testing.T, mutate func(*broker.Options)) *broker.Broker {
	t.Helper()
	opts := broker.DefaultOptions()
	if mutate != nil {
		mutate(&opts)
	}
	b, err := broker.New(memory.New(), nil, nil, opts)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// newServer returns an MCP server over backend.
func newServer(t *testing.T, backend Backend, opts Options) *Server {
	t.Helper()
	s, err := New(backend, opts)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// connect connects an MCP client to s in memory and returns its session.
func connect(t *testing.T, s *Server) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()
	ss, err := s.MCP().Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// session returns a client session to a fresh broker-backed server.
// newClockBroker is newBroker on a fake clock: long polls never time out
// until the test advances it, and waitParked tells when one is waiting.
func newClockBroker(t *testing.T) (*broker.Broker, *testutil.FakeClock) {
	t.Helper()
	clk := testutil.NewFakeClock(time.Unix(1_700_000_000, 0))
	b, err := broker.New(memory.New(), clk, nil, broker.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	return b, clk
}

// waitParked waits until the fake clock has at least n timers: a waiting
// fetch arms its wait timeout before it parks.
func waitParked(t *testing.T, clk *testutil.FakeClock, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for clk.Waiters() < n {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for a parked long poll (clock timers: %d)", clk.Waiters())
		}
		time.Sleep(time.Millisecond)
	}
}

func session(t *testing.T, opts Options) (*mcp.ClientSession, *broker.Broker) {
	t.Helper()
	b := newBroker(t, nil)
	return connect(t, newServer(t, BrokerBackend{Broker: b}, opts)), b
}

// call calls a tool and returns its result; a protocol error fails the
// test.
func call(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return res
}

// callOK calls a tool that must succeed and decodes its structured
// output into out (unless out is nil).
func callOK(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any, out any) {
	t.Helper()
	res := call(t, cs, name, args)
	if res.IsError {
		t.Fatalf("%s %v: tool error %q", name, args, text(res))
	}
	if out == nil {
		return
	}
	data, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, out); err != nil {
		t.Fatalf("%s: decoding %s: %v", name, data, err)
	}
}

// callErr calls a tool that must fail and returns its error text.
func callErr(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	res := call(t, cs, name, args)
	if !res.IsError {
		t.Fatalf("%s %v: succeeded, want a tool error", name, args)
	}
	return text(res)
}

// wantCode checks that a tool error text starts with [code].
func wantCode(t *testing.T, msg, code string) {
	t.Helper()
	if got, ok := ErrorCodeOf(msg); !ok || got != code {
		t.Errorf("error %q: code %q (known %v), want %q", msg, got, ok, code)
	}
}

// text returns the concatenated text content of a result.
func text(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

// msg is a publish message argument.
func msg(payload string) map[string]any { return map[string]any{"payload": payload} }

// items builds settle items {offset, delivery_count}.
func items(pairs ...int64) []any {
	var out []any
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, map[string]any{"offset": pairs[i], "delivery_count": pairs[i+1]})
	}
	return out
}
