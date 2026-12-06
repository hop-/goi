package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hop-/goi/internal/wire"
	"github.com/quic-go/quic-go"
)

// drainHandler is the listener tests' handler: it reads and discards
// everything until EOF, an error, or ctx ending.
type drainHandler struct{}

func (drainHandler) Handle(ctx context.Context, conn Conn) {
	buf := make([]byte, 4096)
	for ctx.Err() == nil {
		if _, err := conn.Read(buf); err != nil {
			return
		}
	}
}

// syncBuffer is a goroutine-safe log sink.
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

func testLogger() (*slog.Logger, *syncBuffer) {
	buf := &syncBuffer{}
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})), buf
}

// echoHandler echoes every byte; a connection whose first byte is 'p'
// panics instead.
type echoHandler struct{}

func (echoHandler) Handle(ctx context.Context, c Conn) {
	buf := make([]byte, 1024)
	for {
		n, err := c.Read(buf)
		if n > 0 && buf[0] == 'p' {
			panic("boom")
		}
		if n > 0 {
			if _, werr := c.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

type listener interface {
	Listen(ctx context.Context) error
	Serve(ctx context.Context) error
	Addr() net.Addr
	Close() error
	Transport() string
}

func testCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	certPEM, keyPEM, err := SelfSignedPEM(nil, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(certPEM)
	return cert, pool
}

// transportCase builds a listener and a dialer for one transport.
type transportCase struct {
	name string
	make func(t *testing.T, h ConnHandler, log *slog.Logger) (listener, func(t *testing.T, addr string) io.ReadWriteCloser)
}

func transports() []transportCase {
	return []transportCase{
		{TransportTCP, func(t *testing.T, h ConnHandler, log *slog.Logger) (listener, func(*testing.T, string) io.ReadWriteCloser) {
			return NewTCPListener("127.0.0.1:0", nil, h, log), func(t *testing.T, addr string) io.ReadWriteCloser {
				c, err := net.Dial("tcp", addr)
				if err != nil {
					t.Fatal(err)
				}
				return c
			}
		}},
		{TransportTLS, func(t *testing.T, h ConnHandler, log *slog.Logger) (listener, func(*testing.T, string) io.ReadWriteCloser) {
			cert, pool := testCert(t)
			l := NewTCPListener("127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}}, h, log)
			return l, func(t *testing.T, addr string) io.ReadWriteCloser {
				c, err := tls.Dial("tcp", addr, &tls.Config{RootCAs: pool, ServerName: "localhost"})
				if err != nil {
					t.Fatal(err)
				}
				return c
			}
		}},
		{TransportQUIC, func(t *testing.T, h ConnHandler, log *slog.Logger) (listener, func(*testing.T, string) io.ReadWriteCloser) {
			cert, pool := testCert(t)
			l := NewQUICListener("127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}}, time.Minute, h, log)
			return l, func(t *testing.T, addr string) io.ReadWriteCloser {
				return dialQUIC(t, addr, pool)
			}
		}},
	}
}

type quicClient struct {
	*quic.Stream
	conn *quic.Conn
}

func (q quicClient) Close() error { return q.conn.CloseWithError(0, "") }

func dialQUIC(t *testing.T, addr string, pool *x509.CertPool) quicClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := quic.DialAddr(ctx, addr, &tls.Config{RootCAs: pool, ServerName: "localhost", NextProtos: []string{wire.ALPN}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return quicClient{Stream: st, conn: conn}
}

// serve starts l and returns a stop func that cancels and waits for Serve.
func serve(t *testing.T, l listener) (stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	if err := l.Listen(ctx); err != nil {
		t.Fatal(err)
	}
	res := make(chan error, 1)
	go func() { res <- l.Serve(ctx) }()
	var once sync.Once
	var err error
	stop = func() error {
		once.Do(func() {
			cancel()
			select {
			case err = <-res:
			case <-time.After(10 * time.Second):
				err = errors.New("Serve didn't return within 10s")
			}
		})
		return err
	}
	t.Cleanup(func() { _ = stop() })
	return stop
}

func roundTrip(t *testing.T, c io.ReadWriter, msg string) {
	t.Helper()
	if _, err := c.Write([]byte(msg)); err != nil {
		t.Fatalf("write: %v", err)
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != msg {
		t.Fatalf("echo = %q, want %q", got, msg)
	}
}

func TestServeEchoAndShutdown(t *testing.T) {
	for _, tc := range transports() {
		t.Run(tc.name, func(t *testing.T) {
			log, _ := testLogger()
			l, dial := tc.make(t, echoHandler{}, log)
			if l.Transport() != tc.name {
				t.Errorf("Transport = %q", l.Transport())
			}
			if l.Addr() != nil {
				t.Error("Addr before Listen is not nil")
			}
			stop := serve(t, l)
			c := dial(t, l.Addr().String())
			defer c.Close()
			roundTrip(t, c, "hello")

			// AC-6: cancelling closes open connections and Serve returns nil.
			start := time.Now()
			if err := stop(); err != nil {
				t.Fatalf("Serve: %v", err)
			}
			if d := time.Since(start); d > 10*time.Second {
				t.Errorf("shutdown took %v", d)
			}
			buf := make([]byte, 1)
			if rd, ok := c.(interface{ SetReadDeadline(time.Time) error }); ok {
				_ = rd.SetReadDeadline(time.Now().Add(5 * time.Second))
			}
			if _, err := c.Read(buf); err == nil {
				t.Error("connection still open after shutdown")
			}
		})
	}
}

// TestPanicIsolated: a panicking handler closes only its connection and
// logs remote and transport (AC-6, R-27).
func TestPanicIsolated(t *testing.T) {
	for _, tc := range transports() {
		t.Run(tc.name, func(t *testing.T) {
			log, logs := testLogger()
			l, dial := tc.make(t, echoHandler{}, log)
			serve(t, l)
			good := dial(t, l.Addr().String())
			defer good.Close()
			roundTrip(t, good, "before")

			bad := dial(t, l.Addr().String())
			defer bad.Close()
			if _, err := bad.Write([]byte("panic")); err != nil {
				t.Fatal(err)
			}
			if rd, ok := bad.(interface{ SetReadDeadline(time.Time) error }); ok {
				_ = rd.SetReadDeadline(time.Now().Add(5 * time.Second))
			}
			if _, err := bad.Read(make([]byte, 1)); err == nil {
				t.Error("panicking connection not closed")
			}

			roundTrip(t, good, "after")
			fresh := dial(t, l.Addr().String())
			defer fresh.Close()
			roundTrip(t, fresh, "new")

			out := logs.String()
			for _, want := range []string{"panicked", "remote=", "transport=" + tc.name, "panic=boom"} {
				if !strings.Contains(out, want) {
					t.Errorf("log lacks %q:\n%s", want, out)
				}
			}
		})
	}
}

func TestServeBeforeListen(t *testing.T) {
	for _, l := range []listener{
		NewTCPListener("127.0.0.1:0", nil, drainHandler{}, nil),
		NewQUICListener("127.0.0.1:0", &tls.Config{}, 0, drainHandler{}, nil),
	} {
		if err := l.Serve(context.Background()); err == nil {
			t.Errorf("%s: Serve before Listen: no error", l.Transport())
		}
		if err := l.Close(); err != nil {
			t.Errorf("%s: Close before Listen: %v", l.Transport(), err)
		}
	}
}

func TestBindFailure(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	l := NewTCPListener(busy.Addr().String(), nil, drainHandler{}, nil)
	if err := l.Listen(context.Background()); err == nil {
		t.Error("TCP bind on a busy port: no error")
	}

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	cert, _ := testCert(t)
	q := NewQUICListener(pc.LocalAddr().String(), &tls.Config{Certificates: []tls.Certificate{cert}}, 0, drainHandler{}, nil)
	if err := q.Listen(context.Background()); err == nil {
		q.Close()
		t.Error("QUIC bind on a busy port: no error")
	}
}

// TestListenerClosedUnderServe: Close while serving (instead of cancelling
// ctx) ends Serve cleanly, with nil, instead of spinning (F-011).
func TestListenerClosedUnderServe(t *testing.T) {
	for _, tc := range transports() {
		t.Run(tc.name, func(t *testing.T) {
			l, _ := tc.make(t, drainHandler{}, nil)
			if err := l.Listen(context.Background()); err != nil {
				t.Fatal(err)
			}
			res := make(chan error, 1)
			go func() { res <- l.Serve(context.Background()) }()
			time.Sleep(20 * time.Millisecond)
			if err := l.Close(); err != nil {
				t.Fatal(err)
			}
			if err := l.Close(); err != nil {
				t.Errorf("second Close: %v", err)
			}
			select {
			case err := <-res:
				if err != nil {
					t.Errorf("Serve after Close = %v, want nil", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Serve didn't return after the listener closed")
			}
		})
	}
}

// TestListenTwice: a second Listen fails with "already listening" and
// leaves the first socket bound and serving (F-010).
func TestListenTwice(t *testing.T) {
	for _, tc := range transports() {
		t.Run(tc.name, func(t *testing.T) {
			l, dial := tc.make(t, echoHandler{}, nil)
			stop := serve(t, l)
			addr := l.Addr().String()
			err := l.Listen(context.Background())
			if !errors.Is(err, errAlreadyListening) {
				t.Fatalf("second Listen = %v, want %v", err, errAlreadyListening)
			}
			if !strings.Contains(err.Error(), "already listening") {
				t.Errorf("error %q lacks \"already listening\"", err)
			}
			if got := l.Addr().String(); got != addr {
				t.Errorf("Addr after second Listen = %s, want %s", got, addr)
			}
			c := dial(t, addr)
			defer c.Close()
			roundTrip(t, c, "still served")
			if err := stop(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// failingCloseListener is a net.Listener whose Close fails with err.
type failingCloseListener struct {
	net.Listener
	err error
}

func (f failingCloseListener) Close() error {
	_ = f.Listener.Close()
	return f.err
}

// TestServeLogsCloseErrorsAtDebug: a listener close error in Serve's
// teardown other than net.ErrClosed is logged at DEBUG (F-012); the
// expected net.ErrClosed is not.
func TestServeLogsCloseErrorsAtDebug(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		wantLog bool
	}{
		{"unexpected", errors.New("disk on fire"), true},
		{"already closed", fmt.Errorf("close: %w", net.ErrClosed), false},
		{"nil", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log, logs := testLogger()
			l := NewTCPListener("127.0.0.1:0", nil, drainHandler{}, log)
			if err := l.Listen(context.Background()); err != nil {
				t.Fatal(err)
			}
			l.mu.Lock()
			l.ln = failingCloseListener{Listener: l.ln, err: tc.err}
			l.mu.Unlock()
			ctx, cancel := context.WithCancel(context.Background())
			res := make(chan error, 1)
			go func() { res <- l.Serve(ctx) }()
			cancel()
			if err := <-res; err != nil {
				t.Fatalf("Serve = %v", err)
			}
			out := logs.String()
			logged := strings.Contains(out, "closing the listener failed")
			if logged != tc.wantLog {
				t.Fatalf("close error logged = %v, want %v:\n%s", logged, tc.wantLog, out)
			}
			if tc.wantLog && (!strings.Contains(out, "level=DEBUG") || !strings.Contains(out, "disk on fire")) {
				t.Errorf("log is not a DEBUG line with the error:\n%s", out)
			}
		})
	}
}

// TestServeLogsCloseErrorsAtDebugQUIC: QUICListener.Serve's teardown logs
// a close error other than net.ErrClosed at DEBUG too (F-003), and a clean
// teardown logs nothing. The failing close comes from a zero *net.UDPConn
// put in place of the socket: its Close returns EINVAL.
func TestServeLogsCloseErrorsAtDebugQUIC(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fail    bool
		wantLog bool
	}{
		{"unexpected", true, true},
		{"clean", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log, logs := testLogger()
			cert, _ := testCert(t)
			l := NewQUICListener("127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}}, 0, drainHandler{}, log)
			if err := l.Listen(context.Background()); err != nil {
				t.Fatal(err)
			}
			if tc.fail {
				l.mu.Lock()
				sock := l.udp
				l.udp = &net.UDPConn{}
				l.mu.Unlock()
				t.Cleanup(func() { _ = sock.Close() }) // its error is expected: the transport may have closed it
			}
			ctx, cancel := context.WithCancel(context.Background())
			res := make(chan error, 1)
			go func() { res <- l.Serve(ctx) }()
			cancel()
			if err := <-res; err != nil {
				t.Fatalf("Serve = %v", err)
			}
			out := logs.String()
			logged := strings.Contains(out, "closing the listener failed")
			if logged != tc.wantLog {
				t.Fatalf("close error logged = %v, want %v:\n%s", logged, tc.wantLog, out)
			}
			if tc.wantLog && (!strings.Contains(out, "level=DEBUG") || !strings.Contains(out, "transport=quic")) {
				t.Errorf("log is not a DEBUG line for the QUIC listener:\n%s", out)
			}
		})
	}
}

// TestLogCloseError covers the filter directly, including a joined error
// as QUICListener.Close returns.
func TestLogCloseError(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		wantLog bool
	}{
		{"nil", nil, false},
		{"ErrClosed", net.ErrClosed, false},
		{"wrapped ErrClosed", fmt.Errorf("x: %w", net.ErrClosed), false},
		{"other", errors.New("boom"), true},
		{"joined other", errors.Join(errors.New("boom"), nil), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log, logs := testLogger()
			logCloseError(log, TransportQUIC, tc.err)
			out := logs.String()
			if got := out != ""; got != tc.wantLog {
				t.Fatalf("logged = %v, want %v: %s", got, tc.wantLog, out)
			}
			if tc.wantLog && (!strings.Contains(out, "level=DEBUG") || !strings.Contains(out, "transport=quic")) {
				t.Errorf("log line = %s", out)
			}
		})
	}
}

// TestALPNConstant: the shared wire.ALPN is goi/1, and the QUIC listener
// offers exactly it (F-043).
func TestALPNConstant(t *testing.T) {
	if wire.ALPN != "goi/1" {
		t.Fatalf("wire.ALPN = %q", wire.ALPN)
	}
	cert, _ := testCert(t)
	l := NewQUICListener("127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"h3"}}, 0, drainHandler{}, nil)
	if got := l.tls.NextProtos; len(got) != 1 || got[0] != wire.ALPN {
		t.Errorf("QUIC NextProtos = %v, want [%s]", got, wire.ALPN)
	}
}

// TestQUICNoStream: a QUIC client that never opens a stream is closed
// after the handshake timeout; here the server shuts down first and must
// still return.
func TestQUICNoStream(t *testing.T) {
	cert, pool := testCert(t)
	log, _ := testLogger()
	l := NewQUICListener("127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}}, time.Minute, drainHandler{}, log)
	stop := serve(t, l)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := quic.DialAddr(ctx, l.Addr().String(), &tls.Config{RootCAs: pool, ServerName: "localhost", NextProtos: []string{wire.ALPN}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseWithError(0, "")
	time.Sleep(20 * time.Millisecond)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-conn.Context().Done():
	case <-time.After(5 * time.Second):
		t.Error("QUIC connection without a stream not closed on shutdown")
	}
}

func TestQUICWrongALPN(t *testing.T) {
	cert, pool := testCert(t)
	l := NewQUICListener("127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}}, 0, drainHandler{}, nil)
	serve(t, l)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := quic.DialAddr(ctx, l.Addr().String(), &tls.Config{RootCAs: pool, ServerName: "localhost", NextProtos: []string{"h3"}}, nil)
	if err == nil {
		conn.CloseWithError(0, "")
		t.Fatal("QUIC handshake with ALPN h3 succeeded")
	}
}

func TestBackoff(t *testing.T) {
	d := nextBackoff(0)
	if d != minAcceptBackoff {
		t.Errorf("first backoff %v", d)
	}
	for range 20 {
		d = nextBackoff(d)
	}
	if d != maxAcceptBackoff {
		t.Errorf("backoff caps at %v, want %v", d, maxAcceptBackoff)
	}
}

func TestSleepCtx(t *testing.T) {
	if !sleepCtx(context.Background(), time.Millisecond) {
		t.Error("sleepCtx with a live ctx returned false")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if sleepCtx(ctx, time.Hour) {
		t.Error("sleepCtx with a done ctx returned true")
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestIsTemporary(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{timeoutErr{}, true},
		{os.ErrDeadlineExceeded, true},
		{&net.OpError{Op: "accept", Err: os.NewSyscallError("accept", syscall.EMFILE)}, true},
		{syscall.ENFILE, true},
		{syscall.ECONNABORTED, true},
		{net.ErrClosed, false},
		{errors.New("other"), false},
	}
	for _, tt := range tests {
		if got := isTemporary(tt.err); got != tt.want {
			t.Errorf("isTemporary(%v) = %v, want %v", tt.err, got, tt.want)
		}
	}
}

// TestConnSetClosed: once closed, the set refuses new connections.
func TestConnSetClosed(t *testing.T) {
	var s connSet
	a, b := net.Pipe()
	defer b.Close()
	if !s.add(a) {
		t.Fatal("add to an open set failed")
	}
	s.closeAll()
	if _, err := a.Write([]byte("x")); err == nil {
		t.Error("closeAll didn't close the connection")
	}
	s.remove(a)
	s.wg.Wait()
	c, d := net.Pipe()
	defer c.Close()
	defer d.Close()
	if s.add(c) {
		t.Error("add after closeAll succeeded")
	}
}

func TestSelfSignedHosts(t *testing.T) {
	c, err := SelfSignedCert([]string{"", "localhost", "goi.test", "192.0.2.7", "0.0.0.0", "127.0.0.1"}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	leaf := c.Leaf
	for _, h := range []string{"localhost", "127.0.0.1", "::1", "goi.test", "192.0.2.7"} {
		if err := leaf.VerifyHostname(h); err != nil {
			t.Errorf("certificate doesn't cover %s", h)
		}
	}
	if err := leaf.VerifyHostname("0.0.0.0"); err == nil {
		t.Error("certificate covers the unspecified address")
	}
	if len(leaf.DNSNames) != 2 {
		t.Errorf("DNSNames = %v, want localhost and goi.test once each", leaf.DNSNames)
	}
	if leaf.NotAfter.Before(time.Now().Add(59 * time.Minute)) {
		t.Errorf("NotAfter %v too early", leaf.NotAfter)
	}
}

// TestListenAfterClose: Close before Listen sticks; Listen then fails and
// binds nothing.
func TestListenAfterClose(t *testing.T) {
	cert, _ := testCert(t)
	for _, l := range []listener{
		NewTCPListener("127.0.0.1:0", nil, drainHandler{}, nil),
		NewQUICListener("127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}}, 0, drainHandler{}, nil),
	} {
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
		if err := l.Listen(context.Background()); !errors.Is(err, net.ErrClosed) {
			t.Errorf("%s: Listen after Close = %v, want net.ErrClosed", l.Transport(), err)
		}
		if l.Addr() != nil {
			t.Errorf("%s: bound after Close", l.Transport())
		}
	}
}

// TestQUICPortReleasedOnShutdown: after Serve returns, the UDP port is
// free again (R-36 relies on this for the bind-failure path).
func TestQUICPortReleasedOnShutdown(t *testing.T) {
	cert, _ := testCert(t)
	l := NewQUICListener("127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}}, 0, drainHandler{}, nil)
	stop := serve(t, l)
	addr := l.Addr().String()
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	pc, err := net.ListenPacket("udp", addr)
	if err != nil {
		t.Fatalf("UDP port still bound after Serve returned: %v", err)
	}
	pc.Close()
}
