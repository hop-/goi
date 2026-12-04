package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hop-/goi/internal/mcpserver"
	"github.com/hop-/goi/internal/testutil"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// F-002 / AC-20: with MCP_HTTP on, the app binds the MCP HTTP listener
// (HTTPS with the server's TLS files), serves /healthz with its version,
// and stops it with the others.
func TestMCPHTTPListener(t *testing.T) {
	for _, tlsOn := range []bool{false, true} {
		c := testConfig(t)
		c.Host = "127.0.0.1"
		c.QUIC = false
		c.MCPHTTP, c.MCPPort = true, 0
		hc := http.DefaultClient
		scheme, transport := "http", mcpserver.TransportHTTP
		if tlsOn {
			cert := testutil.SelfSignedCert(t)
			c.TLSCert, c.TLSKey = cert.CertFile, cert.KeyFile
			hc = &http.Client{Transport: &http.Transport{TLSClientConfig: cert.ClientTLS()}}
			scheme, transport = "https", mcpserver.TransportHTTPS
		}
		a, err := New(c, nil, nil, WithVersion("v1.2.3-test"))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		res := make(chan error, 1)
		go func() { res <- a.Run(ctx) }()
		select {
		case <-a.Ready():
		case err := <-res:
			t.Fatalf("Run = %v", err)
		}
		var addr string
		for _, l := range a.Listeners() {
			if l.Transport() == transport {
				addr = l.Addr().String()
			}
		}
		if addr == "" {
			t.Fatalf("tls=%v: no %s listener", tlsOn, transport)
		}
		resp, err := hc.Get(scheme + "://" + addr + "/healthz")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		var h map[string]string
		if resp.StatusCode != 200 || json.Unmarshal(body, &h) != nil || h["status"] != "ok" || h["version"] != "v1.2.3-test" {
			t.Errorf("tls=%v: healthz %d %s", tlsOn, resp.StatusCode, body)
		}
		cancel()
		select {
		case err := <-res:
			if err != nil {
				t.Errorf("Run = %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("Run didn't stop")
		}
	}
}

// MCP_HTTP needs the app's own broker.
func TestMCPHTTPNeedsBroker(t *testing.T) {
	c := testConfig(t)
	c.MCPHTTP = true
	if _, err := New(c, panicOnP{}, nil); err == nil || !strings.Contains(err.Error(), "MCP_HTTP") {
		t.Errorf("New with a handler and MCP_HTTP = %v", err)
	}
}

// The app passes MCP_ADMIN and MCP_MAX_RESULT_BYTES to the MCP server on
// its own /mcp.
func TestMCPHTTPSettings(t *testing.T) {
	c := testConfig(t)
	c.Host = "127.0.0.1"
	c.QUIC, c.TCP = false, false
	c.MCPHTTP, c.MCPPort = true, 0
	c.MCPAdmin = false
	c.MCPMaxResultBytes = 8
	a, err := New(c, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	res := make(chan error, 1)
	go func() { res <- a.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-res; err != nil {
			t.Errorf("Run = %v", err)
		}
	}()
	<-a.Ready()
	url := "http://" + a.Listeners()[0].Addr().String() + "/mcp"
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "v0"}, nil).Connect(ctx,
		&mcp.StreamableClientTransport{Endpoint: url, MaxRetries: -1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range tools.Tools {
		if tool.Name == "create_topic" {
			t.Error("admin tools listed without MCP_ADMIN")
		}
	}
	call := func(name string, args map[string]any) map[string]any {
		r, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil || r.IsError {
			t.Fatalf("%s: %v %+v", name, err, r)
		}
		m, _ := r.StructuredContent.(map[string]any)
		return m
	}
	call("publish", map[string]any{"topic": "t", "messages": []any{
		map[string]any{"payload": "aaaa"}, map[string]any{"payload": "bbbb"}, map[string]any{"payload": "c"},
	}})
	if ds, _ := call("fetch", map[string]any{"topic": "t", "group": "g"})["deliveries"].([]any); len(ds) != 2 {
		t.Errorf("fetch with MCP_MAX_RESULT_BYTES 8: %d deliveries, want 2", len(ds))
	}
}
