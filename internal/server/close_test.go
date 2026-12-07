package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

// tcpPair returns the two ends of a loopback TCP connection.
func tcpPair(t *testing.T) (server, client *net.TCPConn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	type res struct {
		c   net.Conn
		err error
	}
	accepted := make(chan res, 1)
	go func() {
		c, err := ln.Accept()
		accepted <- res{c, err}
	}()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	r := <-accepted
	if r.err != nil {
		t.Fatal(r.err)
	}
	t.Cleanup(func() { _ = c.Close(); _ = r.c.Close() })
	return r.c.(*net.TCPConn), c.(*net.TCPConn)
}

// tlsPair returns the two ends of a loopback TLS connection, handshake
// done.
func tlsPair(t *testing.T) (server, client *tls.Conn) {
	t.Helper()
	cert, pool := testCert(t)
	rs, rc := tcpPair(t)
	server = tls.Server(rs, &tls.Config{Certificates: []tls.Certificate{cert}})
	client = tls.Client(rc, &tls.Config{RootCAs: pool, ServerName: "localhost"})
	errc := make(chan error, 1)
	go func() { errc <- server.Handshake() }()
	if err := client.Handshake(); err != nil {
		t.Fatal(err)
	}
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	return server, client
}

// byeHandler writes "bye" without reading anything and returns, so the
// listener closes a connection that still has unread client bytes.
type byeHandler struct{}

func (byeHandler) Handle(_ context.Context, c Conn) { _, _ = c.Write([]byte("bye")) }

// F-029, AC-4: a client whose bytes the server never read still receives
// the last bytes the server wrote, then EOF, instead of a reset.
func TestTCPCloseDeliversFinalBytes(t *testing.T) {
	for _, tc := range transports()[:2] { // tcp, tls
		t.Run(tc.name, func(t *testing.T) {
			l, dial := tc.make(t, byeHandler{}, nil)
			serve(t, l)
			for i := range 5 { // RST loss is a race; try a few connections
				c := dial(t, l.Addr().String())
				// Unread by the server: without the linger, its close
				// with these in the receive buffer sends RST.
				if _, err := c.Write(bytes.Repeat([]byte("x"), 64<<10)); err != nil {
					t.Fatalf("conn %d: write: %v", i, err)
				}
				time.Sleep(50 * time.Millisecond)
				got, err := io.ReadAll(c)
				if err != nil {
					t.Fatalf("conn %d: read after the server closed: %v (got %q)", i, err, got)
				}
				if string(got) != "bye" {
					t.Fatalf("conn %d: got %q, want \"bye\" then EOF", i, got)
				}
				_ = c.Close()
			}
		})
	}
}

// The linger ends as soon as the peer closes its side.
func TestCloseWriteAndLingerPeerCloses(t *testing.T) {
	server, client := tcpPair(t)
	go func() {
		_, _ = io.Copy(io.Discard, client) // until the server's FIN
		_ = client.Close()
	}()
	begin := time.Now()
	if err := closeWriteAndLinger(server); err != nil {
		t.Fatalf("close = %v", err)
	}
	if d := time.Since(begin); d >= closeLinger {
		t.Errorf("close took %v though the peer closed at once", d)
	}
}

// A peer that never closes holds the close for closeLinger, no longer, and
// the close still reports success.
func TestCloseWriteAndLingerBounded(t *testing.T) {
	for _, tc := range []struct {
		name string
		pair func(t *testing.T) (net.Conn, net.Conn)
	}{
		{"tcp", func(t *testing.T) (net.Conn, net.Conn) { s, c := tcpPair(t); return s, c }},
		{"tls", func(t *testing.T) (net.Conn, net.Conn) { s, c := tlsPair(t); return s, c }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, client := tc.pair(t)
			// The peer keeps sending and never closes.
			stop := make(chan struct{})
			defer close(stop)
			go func() {
				for {
					select {
					case <-stop:
						return
					default:
					}
					if _, err := client.Write([]byte("noise")); err != nil {
						return
					}
					time.Sleep(10 * time.Millisecond)
				}
			}()
			begin := time.Now()
			if err := closeWriteAndLinger(server); err != nil {
				t.Errorf("close = %v, want nil after the linger", err)
			}
			d := time.Since(begin)
			if d < closeLinger*8/10 {
				t.Errorf("close took %v, want a linger of about %v", d, closeLinger)
			}
			if d > closeLinger+time.Second {
				t.Errorf("close took %v, want at most about %v", d, closeLinger)
			}
		})
	}
}

// A TLS peer that stops reading can't hold the close past closeLinger,
// even with a write blocked on it (close_notify has its own 5 s deadline
// in crypto/tls).
func TestCloseWriteAndLingerTLSPeerNotReading(t *testing.T) {
	server, _ := tlsPair(t) // the client never reads
	writeDone := make(chan error, 1)
	go func() {
		_, err := server.Write(make([]byte, 64<<20)) // fills both buffers and blocks
		writeDone <- err
	}()
	time.Sleep(100 * time.Millisecond)
	begin := time.Now()
	_ = closeWriteAndLinger(server)
	if d := time.Since(begin); d > closeLinger+time.Second {
		t.Errorf("close took %v, want at most about %v", d, closeLinger)
	}
	select {
	case err := <-writeDone:
		if err == nil {
			t.Error("blocked write succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocked write not ended by the close")
	}
}

// A TLS connection whose handshake never finished can't half-close; it
// closes at once.
func TestCloseWriteAndLingerTLSNoHandshake(t *testing.T) {
	cert, _ := testCert(t)
	rs, _ := tcpPair(t)
	server := tls.Server(rs, &tls.Config{Certificates: []tls.Certificate{cert}})
	begin := time.Now()
	_ = closeWriteAndLinger(server)
	if d := time.Since(begin); d >= closeLinger {
		t.Errorf("close took %v", d)
	}
	if _, err := rs.Write([]byte("x")); !errors.Is(err, net.ErrClosed) {
		t.Errorf("TCP conn after close: write = %v, want net.ErrClosed", err)
	}
}

// tcpConn lingers on the first Close only; later calls return at once
// with the first result.
func TestTCPConnCloseOnce(t *testing.T) {
	server, client := tcpPair(t)
	c := &tcpConn{Conn: server}
	go func() {
		_, _ = io.Copy(io.Discard, client)
		_ = client.Close()
	}()
	if err := c.Close(); err != nil {
		t.Fatalf("first Close = %v", err)
	}
	begin := time.Now()
	if err := c.Close(); err != nil {
		t.Errorf("second Close = %v", err)
	}
	if d := time.Since(begin); d >= closeLinger {
		t.Errorf("second Close took %v: it lingered again", d)
	}
}

// lingerHandler writes one byte (which, over TLS, completes the handshake)
// and returns, so its connection starts lingering while the client stays
// open.
type lingerHandler struct{ started chan struct{} }

func (h lingerHandler) Handle(_ context.Context, c Conn) {
	_, _ = c.Write([]byte("x"))
	h.started <- struct{}{}
}

// Stopping the listener cuts a linger in progress short: its close of the
// TCP connection (under TLS too) is a hard one.
func TestShutdownCutsLingerShort(t *testing.T) {
	for _, tc := range transports()[:2] { // tcp, tls
		t.Run(tc.name, func(t *testing.T) {
			h := lingerHandler{started: make(chan struct{}, 4)}
			l, dial := tc.make(t, h, nil)
			stop := serve(t, l)
			var clients []io.ReadWriteCloser
			for range 3 {
				c := dial(t, l.Addr().String())
				defer c.Close()
				if _, err := io.ReadFull(c, make([]byte, 1)); err != nil {
					t.Fatal(err)
				}
				clients = append(clients, c)
			}
			for range clients {
				<-h.started
			}
			time.Sleep(50 * time.Millisecond) // the closes are lingering now
			begin := time.Now()
			if err := stop(); err != nil {
				t.Fatal(err)
			}
			if d := time.Since(begin); d >= closeLinger {
				t.Errorf("Serve's teardown took %v with lingering closes; want a hard close", d)
			}
		})
	}
}
