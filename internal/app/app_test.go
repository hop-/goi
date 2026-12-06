package app

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hop-/goi/internal/config"
	"github.com/hop-/goi/internal/server"
	"github.com/hop-/goi/internal/testutil"
	"github.com/hop-/goi/internal/wire"
	"github.com/quic-go/quic-go"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func testConfig(t *testing.T) config.Config {
	c := config.Default(t.TempDir())
	c.TCPPort, c.QUICPort = 0, 0
	c.MCPHTTP = false
	c.Storage = config.StorageMemory // tests of the SQLite default set it explicitly
	return c
}

// panicOnP echoes, and panics when a connection's first byte is 'p'.
type panicOnP struct{}

func (panicOnP) Handle(_ context.Context, c server.Conn) {
	buf := make([]byte, 512)
	for {
		n, err := c.Read(buf)
		if n > 0 && buf[0] == 'p' {
			panic("boom")
		}
		if n > 0 {
			if _, err := c.Write(buf[:n]); err != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// start runs a in the background and waits until it is listening.
func start(t *testing.T, a *App) (cancel context.CancelFunc, result <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	res := make(chan error, 1)
	go func() { res <- a.Run(ctx) }()
	select {
	case <-a.Ready():
	case err := <-res:
		cancel()
		t.Fatalf("Run returned before ready: %v", err)
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("not ready within 10s")
	}
	t.Cleanup(cancel)
	return cancel, res
}

func addrOf(t *testing.T, a *App, transport string) string {
	t.Helper()
	for _, l := range a.Listeners() {
		if l.Transport() == transport {
			return l.Addr().String()
		}
	}
	t.Fatalf("no %s listener", transport)
	return ""
}

func echo(t *testing.T, c io.ReadWriter, msg string) {
	t.Helper()
	if _, err := c.Write([]byte(msg)); err != nil {
		t.Fatalf("write: %v", err)
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != msg {
		t.Fatalf("echo %q, want %q", got, msg)
	}
}

type quicStream struct {
	*quic.Stream
	conn *quic.Conn
}

func dialQUIC(t *testing.T, addr string, tc *tls.Config) quicStream {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tc = tc.Clone()
	tc.NextProtos = []string{wire.ALPN}
	conn, err := quic.DialAddr(ctx, addr, tc, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.CloseWithError(0, "") })
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return quicStream{st, conn}
}

// TestShutdownClosesEverything: cancelling the run context stops every
// listener, closes open connections, and Run returns nil within 10 s (AC-6).
func TestShutdownClosesEverything(t *testing.T) {
	a, err := New(testConfig(t), panicOnP{}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	cancel, res := start(t, a)

	tcp, err := net.Dial("tcp", addrOf(t, a, server.TransportTCP))
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	echo(t, tcp, "tcp")
	q := dialQUIC(t, addrOf(t, a, server.TransportQUIC), &tls.Config{InsecureSkipVerify: true})
	echo(t, q, "quic")

	begin := time.Now()
	cancel()
	select {
	case err := <-res:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(StopTimeout):
		t.Fatal("Run didn't return within 10s")
	}
	if d := time.Since(begin); d > StopTimeout {
		t.Errorf("shutdown took %v", d)
	}
	_ = tcp.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := tcp.Read(make([]byte, 1)); err == nil {
		t.Error("TCP connection open after shutdown")
	}
	select {
	case <-q.conn.Context().Done():
	case <-time.After(5 * time.Second):
		t.Error("QUIC connection open after shutdown")
	}
	for _, l := range a.Listeners() {
		if _, err := net.Dial("tcp", l.Addr().String()); err == nil && l.Transport() == server.TransportTCP {
			t.Error("TCP listener still accepting after shutdown")
		}
	}
}

// TestBindFailureStopsOthers: R-36 — any listener failing to bind closes
// the bound ones and Run returns an error.
func TestBindFailureStopsOthers(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	c := testConfig(t)
	c.TCPPort = busy.Addr().(*net.TCPAddr).Port
	c.QUICPort = testutil.FreeUDPPort(t)

	a, err := New(c, nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- a.Run(context.Background()) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "tcp listener") {
			t.Fatalf("Run = %v, want the TCP bind error", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run didn't return after a bind failure")
	}
	select {
	case <-a.Ready():
		t.Error("Ready closed although a bind failed")
	default:
	}
	// The QUIC listener bound first; its UDP port must be free again.
	pc, err := net.ListenPacket("udp", net.JoinHostPort("127.0.0.1", strconv.Itoa(c.QUICPort)))
	if err != nil {
		t.Fatalf("QUIC port still held after the bind failure: %v", err)
	}
	pc.Close()
}

// TestPanicDoesNotSpread: a panic in one connection's handler is logged with
// remote and transport and closes only that connection (AC-6).
func TestPanicDoesNotSpread(t *testing.T) {
	logs := &syncBuffer{}
	a, err := New(testConfig(t), panicOnP{}, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	start(t, a)
	addr := addrOf(t, a, server.TransportTCP)
	good, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer good.Close()
	bad, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer bad.Close()
	if _, err := bad.Write([]byte("p")); err != nil {
		t.Fatal(err)
	}
	_ = bad.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := bad.Read(make([]byte, 1)); err == nil {
		t.Error("panicking connection not closed")
	}
	echo(t, good, "still here")
	out := logs.String()
	for _, want := range []string{"panicked", "remote=", "transport=tcp"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q", want)
		}
	}
}

func TestSelfSignedQUICWarns(t *testing.T) {
	logs := &syncBuffer{}
	c := testConfig(t)
	c.TCP = false
	if _, err := New(c, nil, slog.New(slog.NewTextHandler(logs, nil))); err != nil {
		t.Fatal(err)
	}
	if out := logs.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, "self-signed") {
		t.Errorf("no self-signed WARN:\n%s", out)
	}
}

// TestTLSFiles: with TLS_CERT/TLS_KEY, TCP is TLS and QUIC uses the files'
// certificate (no WARN).
func TestTLSFiles(t *testing.T) {
	cert := testutil.SelfSignedCert(t)
	logs := &syncBuffer{}
	c := testConfig(t)
	c.TLSCert, c.TLSKey = cert.CertFile, cert.KeyFile
	a, err := New(c, panicOnP{}, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), "self-signed") {
		t.Error("self-signed WARN logged although TLS files are set")
	}
	start(t, a)
	conn, err := tls.Dial("tcp", addrOf(t, a, server.TransportTLS), cert.ClientTLS())
	if err != nil {
		t.Fatalf("TLS dial: %v", err)
	}
	defer conn.Close()
	echo(t, conn, "tls")
	q := dialQUIC(t, addrOf(t, a, server.TransportQUIC), cert.ClientTLS())
	echo(t, q, "quic")
}

func TestPlainTCPWithoutTLSFiles(t *testing.T) {
	c := testConfig(t)
	c.QUIC = false
	a, err := New(c, nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Listeners()) != 1 || a.Listeners()[0].Transport() != server.TransportTCP {
		t.Fatalf("listeners: %v", a.Listeners())
	}
}

func TestNewErrors(t *testing.T) {
	dir := t.TempDir()
	junk := filepath.Join(dir, "junk.pem")
	if err := os.WriteFile(junk, []byte("not a pem"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		change func(*config.Config)
		want   string
	}{
		{"invalid config", func(c *config.Config) { c.TCP, c.QUIC = false, false }, "every listener is off"},
		{"tls cert only", func(c *config.Config) { c.TLSCert = junk }, "TLS_CERT and TLS_KEY"},
		{"bad tls files", func(c *config.Config) { c.TLSCert, c.TLSKey = junk, junk }, "loading TLS_CERT/TLS_KEY"},
		{"missing tls files", func(c *config.Config) {
			c.TLSCert, c.TLSKey = filepath.Join(dir, "no"), filepath.Join(dir, "no")
		}, "loading TLS_CERT/TLS_KEY"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := testConfig(t)
			tt.change(&c)
			if _, err := New(c, nil, nil); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("New = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestNewDefaults(t *testing.T) {
	c := testConfig(t)
	c.MCPHTTP = true
	a, err := New(c, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if a.log == nil || a.stopTimeout != StopTimeout {
		t.Error("nil logger or wrong stop timeout")
	}
}

// fakeListener lets a test control Serve.
type fakeListener struct {
	serve     func(ctx context.Context) error
	listenErr error
	closed    bool
	mu        sync.Mutex
}

func (f *fakeListener) Transport() string               { return "fake" }
func (f *fakeListener) Listen(context.Context) error    { return f.listenErr }
func (f *fakeListener) Serve(ctx context.Context) error { return f.serve(ctx) }
func (f *fakeListener) Addr() net.Addr                  { return &net.TCPAddr{} }
func (f *fakeListener) Close() error                    { f.mu.Lock(); f.closed = true; f.mu.Unlock(); return nil }
func (f *fakeListener) isClosed() bool                  { f.mu.Lock(); defer f.mu.Unlock(); return f.closed }

func waitCtx(ctx context.Context) error { <-ctx.Done(); return nil }

// TestListenerFailureStopsServer: one listener failing while serving stops
// the others and Run returns its error.
func TestListenerFailureStopsServer(t *testing.T) {
	boom := errors.New("boom")
	other := &fakeListener{serve: waitCtx}
	a := &App{log: slog.New(slog.DiscardHandler), stopTimeout: time.Second, ready: make(chan struct{}),
		listeners: []Listener{other, &fakeListener{serve: func(context.Context) error { return boom }}}}
	done := make(chan error, 1)
	go func() { done <- a.Run(context.Background()) }()
	select {
	case err := <-done:
		if !errors.Is(err, boom) {
			t.Errorf("Run = %v, want boom", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run didn't stop after a listener failed")
	}
}

func TestBindFailureClosesBound(t *testing.T) {
	first := &fakeListener{serve: waitCtx}
	bindErr := errors.New("address in use")
	a := &App{log: slog.New(slog.DiscardHandler), stopTimeout: time.Second, ready: make(chan struct{}),
		listeners: []Listener{first, &fakeListener{listenErr: bindErr}}}
	if err := a.Run(context.Background()); !errors.Is(err, bindErr) {
		t.Fatalf("Run = %v", err)
	}
	if !first.isClosed() {
		t.Error("bound listener not closed after a bind failure")
	}
}

// TestStopTimeout: a listener that doesn't stop makes Run return an error
// after the stop timeout instead of hanging.
func TestStopTimeout(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	stuck := &fakeListener{serve: func(context.Context) error { <-release; return nil }}
	a := &App{log: slog.New(slog.DiscardHandler), stopTimeout: 50 * time.Millisecond, ready: make(chan struct{}),
		listeners: []Listener{stuck}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	begin := time.Now()
	err := a.Run(ctx)
	if err == nil || !strings.Contains(err.Error(), "did not finish") {
		t.Fatalf("Run = %v, want a shutdown timeout", err)
	}
	if d := time.Since(begin); d > 5*time.Second {
		t.Errorf("Run took %v", d)
	}
}

func TestNewLogger(t *testing.T) {
	tests := []struct {
		level, format string
		debugShown    bool
		infoShown     bool
		json          bool
	}{
		{"debug", "text", true, true, false},
		{"info", "text", false, true, false},
		{"warn", "json", false, false, true},
		{"error", "json", false, false, true},
		{"bogus", "text", false, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.level+"-"+tt.format, func(t *testing.T) {
			var buf bytes.Buffer
			log := NewLogger(&buf, tt.level, tt.format)
			log.Debug("dbg")
			log.Info("inf", "topic", "t")
			log.Error("err")
			out := buf.String()
			if strings.Contains(out, "dbg") != tt.debugShown || strings.Contains(out, "inf") != tt.infoShown {
				t.Errorf("level %s output:\n%s", tt.level, out)
			}
			if !strings.Contains(out, "err") {
				t.Error("error not logged")
			}
			first := strings.SplitN(out, "\n", 2)[0]
			if isJSON := json.Valid([]byte(first)); isJSON != tt.json {
				t.Errorf("format %s: JSON=%v: %q", tt.format, isJSON, first)
			}
		})
	}
}
