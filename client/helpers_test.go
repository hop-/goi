package client

import (
	"context"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	goiv1 "github.com/hop-/goi/api/goi/v1"
	"github.com/hop-/goi/internal/app"
	"github.com/hop-/goi/internal/config"
	"github.com/hop-/goi/internal/server"
	"github.com/hop-/goi/internal/testutil"
	"github.com/hop-/goi/internal/wire"
)

// testServer is an in-process goi server (memory storage) and its URLs by
// transport: "tcp" or "tls" for the TCP listener, "quic" for QUIC.
type testServer struct {
	urls map[string]string
	cert testutil.Cert
	stop func() // stops the server and waits for Run to return
}

// startServer runs a goi server for the test. With tlsOn the TCP listener
// serves TLS and QUIC uses the same test certificate. mutate adjusts the
// configuration.
func startServer(t *testing.T, tlsOn bool, mutate func(*config.Config)) *testServer {
	t.Helper()
	c := config.Default(t.TempDir())
	c.Host = "127.0.0.1"
	c.TCPPort, c.QUICPort = 0, 0
	c.MCPHTTP = false
	c.Storage = config.StorageMemory
	ts := &testServer{urls: map[string]string{}}
	if tlsOn {
		ts.cert = testutil.SelfSignedCert(t)
		c.TLSCert, c.TLSKey = ts.cert.CertFile, ts.cert.KeyFile
	}
	if mutate != nil {
		mutate(&c)
	}
	a, err := app.New(c, nil, slog.New(slog.DiscardHandler), app.WithVersion("v9.9.9-test"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	res := make(chan error, 1)
	go func() { res <- a.Run(ctx) }()
	select {
	case <-a.Ready():
	case err := <-res:
		cancel()
		t.Fatalf("server didn't start: %v", err)
	}
	for _, l := range a.Listeners() {
		ts.urls[l.Transport()] = l.Transport() + "://" + l.Addr().String()
	}
	var once sync.Once
	ts.stop = func() { once.Do(func() { stopServer(t, cancel, res) }) }
	t.Cleanup(ts.stop)
	return ts
}

// stopServer cancels a server's Run and waits for it to return.
func stopServer(t *testing.T, cancel context.CancelFunc, res <-chan error) {
	cancel()
	select {
	case err := <-res:
		if err != nil {
			t.Errorf("server Run = %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Error("server didn't stop within 15s")
	}
}

// dial connects to url and closes the client with the test.
func dial(t *testing.T, url string, opts ...Option) *Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := Dial(ctx, url, opts...)
	if err != nil {
		t.Fatalf("Dial(%s) = %v", url, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// testCtx returns a context bounded for one test step.
func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// fakeServer is a scripted wire-protocol peer: it accepts one TCP
// connection, runs the server handshake with the given Welcome, and hands
// the connection to script.
type fakeServer struct {
	url  string
	done chan struct{}
	seen chan *goiv1.Frame // frames the script read with readFrame or readRequest; see onWire
}

// fakeConn is the connection a fake server's script gets: readFrame
// reports each frame it reads, other than a keepalive Ping, on seen.
type fakeConn struct {
	net.Conn
	seen chan<- *goiv1.Frame
}

// onWire waits until the fake server's script has read the next frame
// (a Ping aside) and returns it: the hook that tells a test its request
// is on the wire, instead of sleeping. Frames read by drain or
// wire.ReadFrame aren't reported; beyond 64 unclaimed frames, later ones
// are dropped.
// It calls t.Fatal, so call it only from the test's goroutine; other
// goroutines use nextOnWire.
func (f *fakeServer) onWire(t *testing.T) *goiv1.Frame {
	t.Helper()
	fr := f.nextOnWire()
	if fr == nil {
		t.Fatal("the fake server read no frame within 10s")
	}
	return fr
}

// nextOnWire is onWire without the test: nil when no frame was read
// within 10 s. Safe on any goroutine.
func (f *fakeServer) nextOnWire() *goiv1.Frame {
	select {
	case fr := <-f.seen:
		return fr
	case <-time.After(10 * time.Second):
		return nil
	}
}

const fakeMaxFrame = 8 << 20

func startFake(t *testing.T, welcome *goiv1.Welcome, script func(t *testing.T, conn net.Conn)) *fakeServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeServer{url: "tcp://" + ln.Addr().String(), done: make(chan struct{}), seen: make(chan *goiv1.Frame, 64)}
	go func() {
		defer close(f.done)
		defer ln.Close()
		conn, err := ln.Accept()
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		defer conn.Close()
		if _, err := wire.ServerHandshake(conn, fakeMaxFrame, func(*goiv1.Hello) *goiv1.Welcome { return welcome }); err != nil {
			t.Errorf("server handshake: %v", err)
			return
		}
		script(t, &fakeConn{Conn: conn, seen: f.seen})
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		select {
		case <-f.done:
		case <-time.After(15 * time.Second):
			t.Error("fake server script didn't finish")
		}
	})
	return f
}

// readFrame reads one frame from the client, failing the test on error.
func readFrame(t *testing.T, conn net.Conn) *goiv1.Frame {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Errorf("deadline: %v", err)
		return nil
	}
	f, err := wire.ReadFrame(conn, fakeMaxFrame)
	if err != nil {
		t.Errorf("fake server read: %v", err)
		return nil
	}
	if fc, ok := conn.(*fakeConn); ok && f.GetPing() == nil {
		select {
		case fc.seen <- f:
		default: // nobody is collecting them
		}
	}
	return f
}

// readRequest reads frames until a request (skipping keepalive pings).
func readRequest(t *testing.T, conn net.Conn) *goiv1.Frame {
	t.Helper()
	for {
		f := readFrame(t, conn)
		if f == nil || f.GetPing() == nil {
			return f
		}
	}
}

// drain reads and discards frames until the connection ends (EOF on the
// client's half-close, or an error).
func drain(conn net.Conn) {
	for {
		if _, err := wire.ReadFrame(conn, fakeMaxFrame); err != nil {
			return
		}
	}
}

func writeFrame(t *testing.T, conn net.Conn, f *goiv1.Frame) {
	t.Helper()
	if err := wire.WriteFrame(conn, f, fakeMaxFrame); err != nil {
		t.Errorf("fake server write: %v", err)
	}
}

// emptyAnswer answers request req with Empty.
func emptyAnswer(req *goiv1.Frame) *goiv1.Frame {
	return &goiv1.Frame{RequestId: req.GetRequestId(), Body: &goiv1.Frame_Empty{Empty: &goiv1.Empty{}}}
}

// transports lists the server transports and how to dial each.
func transports(t *testing.T) []struct {
	name string
	url  string
	opts []Option
} {
	t.Helper()
	plain := startServer(t, false, func(c *config.Config) { c.QUIC = false })
	secure := startServer(t, true, nil)
	return []struct {
		name string
		url  string
		opts []Option
	}{
		{"tcp", plain.urls[server.TransportTCP], nil},
		{"tls", secure.urls[server.TransportTLS], []Option{WithCAFile(secure.cert.CertFile)}},
		{"quic", secure.urls[server.TransportQUIC], []Option{WithCAFile(secure.cert.CertFile)}},
	}
}
