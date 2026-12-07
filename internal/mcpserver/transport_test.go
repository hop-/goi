package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hop-/goi/internal/testutil"
	"github.com/hop-/goi/internal/wire"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func wireUnsupported() error { return wire.ErrUnsupportedProtocol }

// httpSession connects an MCP client to url over streamable HTTP.
func httpSession(t *testing.T, url string, hc *http.Client) *mcp.ClientSession {
	t.Helper()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil).Connect(context.Background(),
		&mcp.StreamableClientTransport{Endpoint: url, HTTPClient: hc, MaxRetries: -1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// R-26 for MCP: Drain ends a waiting fetch with an empty result; a fetch
// without a wait is unaffected.
func TestDrainEndsLongPoll(t *testing.T) {
	b, clk := newClockBroker(t)
	s := newServer(t, BrokerBackend{Broker: b}, Options{})
	cs := connect(t, s)
	callOK(t, cs, "publish", map[string]any{"topic": "t", "messages": []any{msg("x")}}, nil)
	callOK(t, cs, "fetch", map[string]any{"topic": "t", "group": "g"}, nil)
	done := make(chan FetchOutput, 1)
	go func() {
		var out FetchOutput
		callOK(t, cs, "fetch", map[string]any{"topic": "t", "group": "g", "wait_seconds": 30}, &out)
		done <- out
	}()
	clk.WaitTimers(t, 1) // the fetch is waiting
	if s.Draining() {
		t.Fatal("draining before Drain")
	}
	begin := time.Now()
	s.Drain()
	s.Drain() // idempotent
	select {
	case out := <-done:
		if len(out.Deliveries) != 0 {
			t.Errorf("drained fetch: %+v", out)
		}
		if d := time.Since(begin); d > 5*time.Second {
			t.Errorf("drained fetch took %v", d)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("long poll not ended by Drain")
	}
	if !s.Draining() {
		t.Error("not draining after Drain")
	}
	var out FetchOutput
	callOK(t, cs, "fetch", map[string]any{"topic": "t", "group": "g"}, &out)
}

// A long poll that a new message wakes returns it.
func TestLongPollWakes(t *testing.T) {
	b, clk := newClockBroker(t)
	cs := connect(t, newServer(t, BrokerBackend{Broker: b}, Options{}))
	callOK(t, cs, "publish", map[string]any{"topic": "t", "messages": []any{msg("x")}}, nil)
	callOK(t, cs, "fetch", map[string]any{"topic": "t", "group": "g"}, nil)
	go func() {
		clk.BlockUntil(1) // the fetch below is waiting (no t.Fatal off the test goroutine)
		_, _ = b.Publish(context.Background(), "t", []NewMessage{{Payload: []byte("y")}})
	}()
	var out FetchOutput
	callOK(t, cs, "fetch", map[string]any{"topic": "t", "group": "g", "wait_seconds": 10}, &out)
	if len(out.Deliveries) != 1 || out.Deliveries[0].Payload != "y" {
		t.Errorf("woken fetch: %+v", out)
	}
}

// AC-20: /mcp serves the tools over streamable HTTP; /healthz answers 200,
// then 503 once draining; other methods get 405.
func TestHTTPHandler(t *testing.T) {
	s := newServer(t, BrokerBackend{Broker: newBroker(t, nil)}, Options{Version: "v9"})
	ts := httptest.NewServer(s.HTTPHandler(HTTPOptions{}))
	defer ts.Close()

	cs := httpSession(t, ts.URL+"/mcp", nil)
	var pub PublishOutput
	callOK(t, cs, "publish", map[string]any{"topic": "t", "messages": []any{msg("x")}}, &pub)
	if len(pub.Offsets) != 1 {
		t.Errorf("publish over HTTP: %+v", pub)
	}
	if got := cs.InitializeResult().Instructions; got != Instructions() {
		t.Errorf("instructions over HTTP: %q", got)
	}

	health := func(method string) (int, string) {
		req, _ := http.NewRequest(method, ts.URL+"/healthz", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	if code, body := health(http.MethodGet); code != 200 || !strings.Contains(body, `"status":"ok"`) || !strings.Contains(body, `"version":"v9"`) {
		t.Errorf("healthz: %d %s", code, body)
	}
	if code, _ := health(http.MethodHead); code != 200 {
		t.Errorf("HEAD healthz: %d", code)
	}
	if code, _ := health(http.MethodPost); code != http.StatusMethodNotAllowed {
		t.Errorf("POST healthz: %d", code)
	}
	s.Drain()
	if code, body := health(http.MethodGet); code != http.StatusServiceUnavailable || !strings.Contains(body, "unavailable") {
		t.Errorf("draining healthz: %d %s", code, body)
	}
}

// The auth hook wraps /mcp only; the default Auth passes every request on.
func TestAuthHook(t *testing.T) {
	var hits atomic.Int32
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusTeapot)
	})
	rec := httptest.NewRecorder()
	Auth(next).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	if rec.Code != http.StatusTeapot || hits.Load() != 1 {
		t.Errorf("Auth: code %d, next called %d times", rec.Code, hits.Load())
	}

	var authed atomic.Int32
	deny := func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authed.Add(1)
			http.Error(w, "no", http.StatusUnauthorized)
		})
	}
	s := newServer(t, BrokerBackend{Broker: newBroker(t, nil)}, Options{})
	h := s.HTTPHandler(HTTPOptions{Auth: deny})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{}")))
	if rec.Code != http.StatusUnauthorized || authed.Load() != 1 {
		t.Errorf("/mcp through the hook: %d, hook ran %d", rec.Code, authed.Load())
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK || authed.Load() != 1 {
		t.Errorf("/healthz went through the hook: %d, hook ran %d", rec.Code, authed.Load())
	}
}

// The /mcp body limit: larger bodies get 413.
func TestRequestBodyLimit(t *testing.T) {
	if got := RequestBodyBytes(1 << 20); got != 8<<20 {
		t.Errorf("RequestBodyBytes(1MiB) = %d", got)
	}
	if got := RequestBodyBytes(1000); got != MinRequestBodyBytes {
		t.Errorf("RequestBodyBytes(1000) = %d", got)
	}
	s := newServer(t, BrokerBackend{Broker: newBroker(t, nil)}, Options{})
	h := s.HTTPHandler(HTTPOptions{MaxRequestBodyBytes: 1024})
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"x":"` + strings.Repeat("a", 2048) + `"}}`
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: %d %s", rec.Code, rec.Body)
	}
}

// HTTPListener: the app's Listener and Drainer.
func TestHTTPListener(t *testing.T) {
	s := newServer(t, BrokerBackend{Broker: newBroker(t, nil)}, Options{})
	l := NewHTTPListener("127.0.0.1:0", nil, s, HTTPOptions{}, nil)
	if l.Transport() != TransportHTTP || l.Addr() != nil {
		t.Fatalf("before Listen: %s %v", l.Transport(), l.Addr())
	}
	if err := l.Serve(context.Background()); err == nil {
		t.Error("Serve before Listen succeeded")
	}
	if err := l.Listen(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	res := make(chan error, 1)
	go func() { res <- l.Serve(ctx) }()
	url := "http://" + l.Addr().String()
	cs := httpSession(t, url+"/mcp", nil)
	callOK(t, cs, "list_topics", map[string]any{}, nil)

	// A long poll in flight ends at Shutdown; Serve returns nil.
	done := make(chan *mcp.CallToolResult, 1)
	go func() {
		res, _ := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "fetch",
			Arguments: map[string]any{"topic": "t", "group": "g", "wait_seconds": 30}})
		done <- res
	}()
	callOK(t, cs, "publish", map[string]any{"topic": "t", "messages": []any{msg("x")}}, nil)
	callOK(t, cs, "fetch", map[string]any{"topic": "t", "group": "h"}, nil)
	time.Sleep(100 * time.Millisecond)
	sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer scancel()
	begin := time.Now()
	if err := l.Shutdown(sctx); err != nil {
		t.Errorf("Shutdown = %v", err)
	}
	if d := time.Since(begin); d > 4*time.Second {
		t.Errorf("Shutdown took %v", d)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("in-flight fetch not finished by Shutdown")
	}
	cancel()
	if err := <-res; err != nil {
		t.Errorf("Serve = %v", err)
	}
	if err := l.Close(); err != nil {
		t.Errorf("Close = %v", err)
	}
	if err := l.Listen(context.Background()); err == nil {
		t.Error("Listen after Close succeeded")
	}
}

// Shutdown past its deadline cancels the requests left and closes their
// connections.
func TestHTTPListenerShutdownTimeout(t *testing.T) {
	entered := make(chan struct{}, 1)
	s := newServer(t, slowBackend{BrokerBackend{Broker: newBroker(t, nil)}, entered}, Options{})
	l := NewHTTPListener("127.0.0.1:0", nil, s, HTTPOptions{}, slog.New(slog.DiscardHandler))
	if err := l.Listen(context.Background()); err != nil {
		t.Fatal(err)
	}
	res := make(chan error, 1)
	go func() { res <- l.Serve(context.Background()) }()
	cs := httpSession(t, "http://"+l.Addr().String()+"/mcp", nil)
	go func() {
		_, _ = cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_topics", Arguments: map[string]any{}})
	}()
	select { // the request is in the backend: Shutdown can't finish it
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("list_topics never reached the backend")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := l.Shutdown(ctx); err == nil {
		t.Error("Shutdown with a stuck request returned nil")
	}
	select {
	case err := <-res:
		if err != nil {
			t.Errorf("Serve = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve didn't return")
	}
}

// slowBackend blocks list_topics until its context ends, and signals
// entered (when not nil) as a call starts.
type slowBackend struct {
	BrokerBackend
	entered chan struct{}
}

func (b slowBackend) ListTopics(ctx context.Context) ([]TopicInfo, error) {
	select {
	case b.entered <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestHTTPListenerTLSAndBindFailure(t *testing.T) {
	cert := testutil.SelfSignedCert(t)
	s := newServer(t, BrokerBackend{Broker: newBroker(t, nil)}, Options{})
	l := NewHTTPListener("127.0.0.1:0", cert.ServerTLS(), s, HTTPOptions{}, nil)
	if l.Transport() != TransportHTTPS {
		t.Errorf("transport %s", l.Transport())
	}
	if err := l.Listen(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	res := make(chan error, 1)
	go func() { res <- l.Serve(ctx) }()
	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: cert.ClientTLS()}}
	cs := httpSession(t, "https://"+l.Addr().String()+"/mcp", hc)
	callOK(t, cs, "list_topics", map[string]any{}, nil)

	// A second listener on the same address fails to bind.
	l2 := NewHTTPListener(l.Addr().String(), nil, s, HTTPOptions{}, nil)
	if err := l2.Listen(context.Background()); err == nil {
		t.Error("second Listen on a bound port succeeded")
	}
	if err := l2.Close(); err != nil {
		t.Errorf("Close of an unbound listener = %v", err)
	}
	cancel()
	if err := <-res; err != nil {
		t.Errorf("Serve = %v", err)
	}
}

// stdio (R-31 transport): ServeIO serves MCP over a reader and writer and
// ends cleanly at end of input.
func TestServeIO(t *testing.T) {
	s := newServer(t, BrokerBackend{Broker: newBroker(t, nil)}, Options{})
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"publish","arguments":{"topic":"t","messages":[{"payload":"hi"}]}}}`,
	}, "\n") + "\n"
	pr, pw := io.Pipe()
	var out syncBuf
	res := make(chan error, 1)
	go func() { res <- s.ServeIO(context.Background(), pr, &out) }()
	if _, err := pw.Write([]byte(in)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(out.String(), `"id":2`) {
		if time.Now().After(deadline) {
			t.Fatalf("no tools/call response: %s", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	pw.Close()
	select {
	case err := <-res:
		if err != nil {
			t.Errorf("ServeIO at EOF = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ServeIO didn't end at EOF")
	}
	sc := bufio.NewScanner(strings.NewReader(out.String()))
	for sc.Scan() {
		if !json.Valid(sc.Bytes()) {
			t.Errorf("non-JSON line on the MCP stream: %q", sc.Text())
		}
	}
	if !strings.Contains(out.String(), `\"offsets\":[1]`) {
		t.Errorf("publish result missing: %s", out.String())
	}

	// Cancelling ctx is a clean end too.
	pr2, pw2 := io.Pipe()
	defer pw2.Close()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { res <- s.ServeIO(ctx, pr2, io.Discard) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-res:
		if err != nil {
			t.Errorf("ServeIO after cancel = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("ServeIO didn't end on cancel")
	}
}

func TestIsEndOfInput(t *testing.T) {
	for _, err := range []error{io.EOF, io.ErrClosedPipe, mcp.ErrConnectionClosed, net.ErrClosed} {
		want := !errors.Is(err, net.ErrClosed)
		if got := isEndOfInput(err); got != want {
			t.Errorf("isEndOfInput(%v) = %v", err, got)
		}
	}
}

// syncBuf is a goroutine-safe bytes.Buffer.
type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// F-063: the MCP HTTP server closes idle keep-alive connections and has no
// WriteTimeout, which would cut streamed long polls.
func TestHTTPListenerTimeouts(t *testing.T) {
	s := newServer(t, BrokerBackend{Broker: newBroker(t, nil)}, Options{})
	l := NewHTTPListener("127.0.0.1:0", nil, s, HTTPOptions{}, nil)
	if l.http.IdleTimeout != 2*time.Minute {
		t.Errorf("IdleTimeout = %v, want 2m", l.http.IdleTimeout)
	}
	if l.http.ReadHeaderTimeout != readHeaderTimeout {
		t.Errorf("ReadHeaderTimeout = %v", l.http.ReadHeaderTimeout)
	}
	if l.http.WriteTimeout != 0 {
		t.Errorf("WriteTimeout = %v, want none", l.http.WriteTimeout)
	}
}

// F-064: a Shutdown that finishes in time still cancels the base context
// every request derives from.
func TestHTTPListenerShutdownCancelsBase(t *testing.T) {
	s := newServer(t, BrokerBackend{Broker: newBroker(t, nil)}, Options{})
	l := NewHTTPListener("127.0.0.1:0", nil, s, HTTPOptions{}, slog.New(slog.DiscardHandler))
	base := l.http.BaseContext(nil)
	if err := l.Listen(context.Background()); err != nil {
		t.Fatal(err)
	}
	res := make(chan error, 1)
	go func() { res <- l.Serve(context.Background()) }()
	cs := httpSession(t, "http://"+l.Addr().String()+"/mcp", nil)
	callOK(t, cs, "list_topics", map[string]any{}, nil)
	if base.Err() != nil {
		t.Fatalf("base context ended before Shutdown: %v", base.Err())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := l.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown = %v", err)
	}
	if !errors.Is(base.Err(), context.Canceled) {
		t.Errorf("base context after a clean Shutdown: %v, want canceled", base.Err())
	}
	select {
	case err := <-res:
		if err != nil {
			t.Errorf("Serve = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve didn't return")
	}
}

// cancelledOnDrain is a backend whose waiting fetch ends with an error
// that maps to the cancelled code without being context.Canceled, as a
// remote server's answer to a cancelled fetch can.
type cancelledOnDrain struct {
	BrokerBackend
	waiting chan struct{}
}

func (c *cancelledOnDrain) Fetch(ctx context.Context, req FetchRequest) ([]Delivery, error) {
	if req.Wait <= 0 {
		return c.BrokerBackend.Fetch(ctx, req)
	}
	close(c.waiting)
	<-ctx.Done()
	return nil, fmt.Errorf("fetch: %w", context.DeadlineExceeded)
}

// F-065: a fetch cut short by Drain counts as drained (an empty result)
// whenever its error's code is cancelled.
func TestDrainAcceptsCancelledCode(t *testing.T) {
	be := &cancelledOnDrain{BrokerBackend: BrokerBackend{Broker: newBroker(t, nil)}, waiting: make(chan struct{})}
	s := newServer(t, be, Options{})
	cs := connect(t, s)
	done := make(chan FetchOutput, 1)
	go func() {
		var out FetchOutput
		callOK(t, cs, "fetch", map[string]any{"topic": "t", "group": "g", "wait_seconds": 30}, &out)
		done <- out
	}()
	<-be.waiting
	s.Drain()
	select {
	case out := <-done:
		if len(out.Deliveries) != 0 {
			t.Errorf("drained fetch: %+v", out)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("long poll not ended by Drain")
	}
}
