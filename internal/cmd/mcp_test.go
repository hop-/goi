package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	goiv1 "github.com/hop-/goi/api/goi/v1"
	"github.com/hop-/goi/client"
	"github.com/hop-/goi/internal/config"
	"github.com/hop-/goi/internal/wire"
)

// mcpBridge runs "goi mcp" with the given extra args, writes stdin, waits
// until stdout holds a response to every id in wait, then closes stdin
// (requests in flight at end of input are cancelled, so the test keeps it
// open until then) and returns its stdout, stderr and error.
func mcpBridge(t *testing.T, url, stdin string, wait []int, args ...string) (string, string, error) {
	t.Helper()
	cfg := config.Default(t.TempDir())
	cfg.URL = url
	root := newRootCmd(&cfg, defaultSeams())
	var out, errOut lockedBuf
	pr, pw := io.Pipe()
	root.SetArgs(append([]string{"mcp"}, args...))
	root.SetIn(pr)
	root.SetOut(&out)
	root.SetErr(&errOut)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res := make(chan error, 1)
	go func() { res <- root.ExecuteContext(ctx) }()
	go func() { _, _ = pw.Write([]byte(stdin)) }()
	deadline := time.Now().Add(20 * time.Second)
	for _, id := range wait {
		for !strings.Contains(out.String(), fmt.Sprintf(`"id":%d,`, id)) {
			select {
			case err := <-res:
				_ = pw.Close()
				return out.String(), errOut.String(), err
			case <-time.After(10 * time.Millisecond):
			}
			if time.Now().After(deadline) {
				t.Fatalf("no response %d: stdout %s stderr %s", id, out.String(), errOut.String())
			}
		}
	}
	_ = pw.Close()
	select {
	case err := <-res:
		return out.String(), errOut.String(), err
	case <-time.After(15 * time.Second):
		t.Fatal("goi mcp didn't end at end of input")
		return "", "", nil
	}
}

// lockedBuf is a goroutine-safe bytes.Buffer.
type lockedBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

const mcpInit = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
`

// mcpResponses decodes the JSON-RPC responses on stdout by id; every line
// must be JSON (stdout carries only MCP messages).
func mcpResponses(t *testing.T, out string) map[float64]map[string]any {
	t.Helper()
	got := map[float64]map[string]any{}
	sc := bufio.NewScanner(strings.NewReader(out))
	sc.Buffer(nil, 1<<22)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("non-JSON line on stdout: %q", sc.Text())
		}
		if id, ok := m["id"].(float64); ok {
			got[id] = m
		}
	}
	return got
}

// AC-21: "goi mcp" serves the tools over stdio against a running server
// and ends with status 0 when stdin closes, over TCP and TLS.
func TestMCPBridge(t *testing.T) {
	plain, _ := clientServer(t, false)
	secure, cert := clientServer(t, true)
	for _, tc := range []struct {
		url   string
		extra []string
	}{
		{plain["tcp"], nil},
		{secure["tls"], []string{"--ca-file", cert.CertFile}},
		{secure["quic"], []string{"--ca-file", cert.CertFile}},
	} {
		url, extra := tc.url, tc.extra
		in := mcpInit +
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"publish","arguments":{"topic":"t","messages":[{"payload":"hi"}]}}}` + "\n" +
			`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"topic_stats","arguments":{"topic":"nope"}}}` + "\n" +
			`{"jsonrpc":"2.0","id":4,"method":"tools/list"}` + "\n"
		out, errOut, err := mcpBridge(t, url, in, []int{2, 3, 4}, extra...)
		if err != nil {
			t.Fatalf("url=%v: goi mcp = %v; stderr %s", url, err, errOut)
		}
		resp := mcpResponses(t, out)
		pub, _ := json.Marshal(resp[2])
		if !strings.Contains(string(pub), `\"offsets\":[`) {
			t.Errorf("url=%v: publish response %s", url, pub)
		}
		stats, _ := json.Marshal(resp[3])
		if !strings.Contains(string(stats), `"isError":true`) || !strings.Contains(string(stats), `[not_found] topic stats: `) ||
			strings.Contains(string(stats), `[not_found] [not_found]`) {
			t.Errorf("url=%v: error response %s", url, stats)
		}
		list, _ := json.Marshal(resp[4])
		if strings.Contains(string(list), `"create_topic"`) || !strings.Contains(string(list), `"fetch"`) {
			t.Errorf("url=%v: tools without --mcp-admin: %s", url, list)
		}
		if !strings.Contains(errOut, "serving MCP over stdio") {
			t.Errorf("url=%v: stderr %q", url, errOut)
		}
	}
}

func TestMCPBridgeAdmin(t *testing.T) {
	urls, _ := clientServer(t, false)
	out, _, err := mcpBridge(t, urls["tcp"], mcpInit+`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`+"\n", []int{2}, "--mcp-admin")
	if err != nil {
		t.Fatal(err)
	}
	list, _ := json.Marshal(mcpResponses(t, out)[2])
	if !strings.Contains(string(list), `"create_topic"`) || !strings.Contains(string(list), `"replay_dlq"`) {
		t.Errorf("admin tools missing: %s", list)
	}
}

// A server that can't be reached is an error (exit 1) with a hint, and
// nothing on stdout.
func TestMCPBridgeDialFailure(t *testing.T) {
	out, _, err := mcpBridge(t, "tcp://127.0.0.1:1", mcpInit, nil)
	if err == nil || !strings.Contains(err.Error(), "connecting to the goi server") {
		t.Errorf("err = %v", err)
	}
	if out != "" {
		t.Errorf("stdout %q", out)
	}
	code, _, _ := run(t, context.Background(), map[string]string{"GOI_URL": "tcp://127.0.0.1:1"}, "mcp")
	if code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
}

// F-067, R-33, R-39: --mcp-max-result-bytes bounds a fetch through
// "goi mcp" in one call; the message past the bound is not handed out, so
// the next fetch gets it as attempt 1.
func TestMCPBridgeMaxResultBytes(t *testing.T) {
	urls, _ := clientServer(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := client.Dial(ctx, urls["tcp"])
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Publish(ctx, "t", client.Message{Payload: []byte("aaaa")}, client.Message{Payload: []byte("bbbb")}); err != nil {
		t.Fatal(err)
	}
	in := mcpInit + `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"fetch","arguments":{"topic":"t","group":"g"}}}` + "\n"
	out, errOut, err := mcpBridge(t, urls["tcp"], in, []int{2}, "--mcp-max-result-bytes", "5")
	if err != nil {
		t.Fatalf("goi mcp = %v; stderr %s", err, errOut)
	}
	// Decode the tool result's structured content and count the
	// deliveries, rather than matching text in the response.
	raw, _ := json.Marshal(mcpResponses(t, out)[2])
	var resp struct {
		Result struct {
			IsError           bool `json:"isError"`
			StructuredContent struct {
				Deliveries []struct {
					Offset        int64 `json:"offset"`
					DeliveryCount int   `json:"delivery_count"`
				} `json:"deliveries"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("fetch response %s: %v", raw, err)
	}
	ds := resp.Result.StructuredContent.Deliveries
	if resp.Result.IsError || len(ds) != 1 || ds[0].Offset != 1 {
		t.Errorf("fetch response %s, want one delivery, offset 1", raw)
	}
	gs, err := c.GroupStats(ctx, "t", "g")
	if err != nil || gs.Pending != 1 || gs.NextOffset != 2 {
		t.Errorf("group after the bridge's fetch: %+v %v", gs, err)
	}
	next, err := c.Fetch(ctx, "t", "g", client.FetchOptions{Max: 10})
	if err != nil || len(next) != 1 || next[0].Offset != 2 || next[0].DeliveryCount != 1 {
		t.Errorf("next fetch: %+v %v", next, err)
	}
}

// F-067: a server that doesn't speak protocol version 1 makes "goi mcp"
// fail with unsupported_protocol, naming the versions it supports.
func TestMCPBridgeUnsupportedProtocol(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err := wire.ReadFrame(conn, 1<<20); err != nil {
			return
		}
		_ = wire.WriteFrame(conn, &goiv1.Frame{Body: &goiv1.Frame_Error{Error: &goiv1.Error{
			Code: goiv1.ErrorCode_ERROR_CODE_UNSUPPORTED_PROTOCOL, Message: "handshake: protocol version 1 is not supported", SupportedVersions: []uint32{2},
		}}}, 1<<20)
	}()
	out, _, err := mcpBridge(t, "tcp://"+ln.Addr().String(), mcpInit, nil)
	if !errors.Is(err, client.ErrUnsupportedProtocol) || !strings.Contains(err.Error(), "connecting to the goi server") {
		t.Errorf("err = %v, want unsupported_protocol", err)
	}
	if out != "" {
		t.Errorf("stdout %q", out)
	}
	<-done
}
