package client

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	goiv1 "github.com/hop-/goi/api/goi/v1"
	"github.com/hop-/goi/internal/config"
	"github.com/hop-/goi/internal/server"
	"github.com/hop-/goi/internal/testutil"
	"github.com/hop-/goi/internal/wire"
)

// AC-15: Dial works over quic://, tls:// and tcp://, runs the handshake,
// and the full publish → fetch → ack loop works on each.
func TestDialEveryScheme(t *testing.T) {
	for _, tr := range transports(t) {
		t.Run(tr.name, func(t *testing.T) {
			ctx := testCtx(t)
			c := dial(t, tr.url, append(tr.opts, WithName("worker-1"))...)
			if c.ServerVersion() != "v9.9.9-test" || c.SessionID() == "" || c.MaxMessageBytes() != 1<<20 {
				t.Fatalf("Welcome: version %q session %q max %d", c.ServerVersion(), c.SessionID(), c.MaxMessageBytes())
			}
			offs, err := c.Publish(ctx, "orders", Message{Payload: []byte("a"), Headers: map[string]string{"k": "v"}}, Message{Payload: []byte("b")})
			if err != nil || len(offs) != 2 || offs[1] != offs[0]+1 {
				t.Fatalf("Publish = %v, %v", offs, err)
			}
			ds, err := c.Fetch(ctx, "orders", "billing", FetchOptions{Max: 10})
			if err != nil || len(ds) != 2 {
				t.Fatalf("Fetch = %v, %v", ds, err)
			}
			d := ds[0]
			if d.Topic != "orders" || d.Group != "billing" || d.Offset != offs[0] || string(d.Payload) != "a" ||
				d.Headers["k"] != "v" || d.DeliveryCount != 1 || d.PublishedAt.IsZero() || !d.AckDeadline.After(d.PublishedAt) {
				t.Fatalf("delivery = %+v", d)
			}
			for _, d := range ds {
				if err := d.Ack(ctx); err != nil {
					t.Fatalf("Ack = %v", err)
				}
			}
			st, err := c.GroupStats(ctx, "orders", "billing")
			if err != nil || st.Pending != 0 || st.NextOffset != offs[1]+1 {
				t.Fatalf("GroupStats = %+v, %v", st, err)
			}
		})
	}
}

// AC-15: TLS verifies the server certificate by default; skipping needs
// WithInsecureSkipVerify, and WithTLSConfig / WithCAFile supply trust.
func TestTLSVerifiesByDefault(t *testing.T) {
	ts := startServer(t, true, nil)
	other := testutil.SelfSignedCert(t) // a CA that didn't sign the server cert
	for _, tr := range []string{server.TransportTLS, server.TransportQUIC} {
		t.Run(tr, func(t *testing.T) {
			url := ts.urls[tr]
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			for name, opts := range map[string][]Option{
				"system roots": nil,
				"wrong CA":     {WithCAFile(other.CertFile)},
			} {
				c, err := Dial(ctx, url, opts...)
				if err == nil {
					_ = c.Close()
					t.Fatalf("%s: Dial verified an untrusted certificate", name)
				}
				var cv *tls.CertificateVerificationError
				if !errors.As(err, &cv) || !errors.Is(err, ErrUnavailable) {
					t.Errorf("%s: Dial = %v, want a certificate verification error wrapping ErrUnavailable", name, err)
				}
			}
			for name, opts := range map[string][]Option{
				"insecure":   {WithInsecureSkipVerify()},
				"CA file":    {WithCAFile(ts.cert.CertFile)},
				"TLS config": {WithTLSConfig(ts.cert.ClientTLS())},
			} {
				c := dial(t, url, opts...)
				if _, err := c.ListTopics(ctx); err != nil {
					t.Errorf("%s: ListTopics = %v", name, err)
				}
			}
		})
	}
}

// AC-15: no fallback between transports. A quic:// URL to a server
// without QUIC fails (it doesn't try TCP), and tcp:// to a TLS listener
// doesn't downgrade or upgrade.
func TestNoFallback(t *testing.T) {
	ts := startServer(t, true, func(c *config.Config) { c.QUIC = false })
	tlsURL := ts.urls[server.TransportTLS]
	hostPort := strings.TrimPrefix(tlsURL, "tls://")

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if c, err := Dial(ctx, "quic://"+hostPort, WithInsecureSkipVerify()); err == nil {
		_ = c.Close()
		t.Fatal("quic:// to a TCP-only server connected")
	} else if !errors.Is(err, ErrUnavailable) {
		t.Errorf("quic:// Dial = %v, want ErrUnavailable", err)
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel2()
	if c, err := Dial(ctx2, "tcp://"+hostPort); err == nil {
		_ = c.Close()
		t.Fatal("tcp:// to a TLS listener connected")
	}
}

func TestParseURL(t *testing.T) {
	for _, tc := range []struct {
		in, scheme, addr string
		ok               bool
	}{
		{"quic://localhost:5000", "quic", "localhost:5000", true},
		{"tls://example.com", "tls", "example.com:4554", true},
		{"tcp://127.0.0.1:1/", "tcp", "127.0.0.1:1", true},
		{"tcp://[::1]", "tcp", "[::1]:4554", true},
		{"http://localhost:4554", "", "", false},
		{"localhost:4554", "", "", false},
		{"tcp://", "", "", false},
		{"tcp://:4554", "", "", false},
		{"tcp://h:1/path", "", "", false},
		{"tcp://h:1?x=1", "", "", false},
		{"tcp://u@h:1", "", "", false},
		{"tcp://h:1\x7f", "", "", false},
	} {
		got, err := parseURL(tc.in)
		if !tc.ok {
			if err == nil || !errors.Is(err, ErrInvalidArgument) {
				t.Errorf("parseURL(%q) = %+v, %v; want ErrInvalidArgument", tc.in, got, err)
			}
			continue
		}
		if err != nil || got.scheme != tc.scheme || got.addr != tc.addr {
			t.Errorf("parseURL(%q) = %+v, %v", tc.in, got, err)
		}
	}
	if _, err := Dial(context.Background(), "http://x"); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("Dial(http://x) = %v", err)
	}
}

func TestDialErrors(t *testing.T) {
	ts := startServer(t, true, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Unreachable TCP port.
	if _, err := Dial(ctx, "tcp://127.0.0.1:1"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("unreachable = %v", err)
	}
	// Missing and empty CA files.
	if _, err := Dial(ctx, ts.urls[server.TransportTLS], WithCAFile(filepath.Join(t.TempDir(), "none.pem"))); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing CA file = %v", err)
	}
	empty := filepath.Join(t.TempDir(), "empty.pem")
	if err := os.WriteFile(empty, []byte("not a cert"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tr := range []string{server.TransportTLS, server.TransportQUIC} {
		if _, err := Dial(ctx, ts.urls[tr], WithCAFile(empty)); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("%s: empty CA file = %v", tr, err)
		}
	}
	// A cancelled context stops the dial.
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	if _, err := Dial(cctx, ts.urls[server.TransportTLS], WithCAFile(ts.cert.CertFile)); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled Dial = %v", err)
	}
}

// Dial's ctx ending during the handshake (a server that never answers
// Hello) ends the dial.
func TestDialHandshakeCancelled(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	begin := time.Now()
	_, err = Dial(ctx, "tcp://"+ln.Addr().String())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Dial = %v, want DeadlineExceeded", err)
	}
	if d := time.Since(begin); d > 3*time.Second {
		t.Errorf("Dial took %v", d)
	}
	select {
	case c := <-accepted:
		c.Close()
	case <-time.After(time.Second):
	}
}

// AC-13, R-28: a client offering an unsupported protocol version gets
// ErrUnsupportedProtocol with the server's supported versions.
func TestUnsupportedProtocol(t *testing.T) {
	ts := startServer(t, false, func(c *config.Config) { c.QUIC = false })
	_, err := Dial(testCtx(t), ts.urls[server.TransportTCP], func(o *options) { o.protocolVersion = 99 })
	if !errors.Is(err, ErrUnsupportedProtocol) {
		t.Fatalf("Dial = %v, want ErrUnsupportedProtocol", err)
	}
	var ce *Error
	if !errors.As(err, &ce) || ce.Code != "unsupported_protocol" || !slices.Equal(ce.SupportedVersions, []uint32{1}) {
		t.Fatalf("error = %#v", err)
	}
	if !strings.Contains(err.Error(), "[unsupported_protocol]") || !strings.Contains(err.Error(), "supported versions: [1]") {
		t.Errorf("Error() = %q", err.Error())
	}
}

// R-28: an answer to Hello that is neither Welcome nor Error fails Dial.
func TestDialBadHandshakeAnswer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		if _, err := wire.ReadFrame(c, fakeMaxFrame); err != nil {
			return
		}
		_ = wire.WriteFrame(c, &goiv1.Frame{Body: &goiv1.Frame_Pong{Pong: &goiv1.Pong{}}}, fakeMaxFrame)
	}()
	if _, err := Dial(testCtx(t), "tcp://"+ln.Addr().String()); !errors.Is(err, wire.ErrHandshake) {
		t.Errorf("Dial = %v, want ErrHandshake", err)
	}
}

// AC-15, R-24, R-25: many goroutines share one client; responses match
// their requests; with a short IDLE_TIMEOUT the keepalive keeps an idle
// connection open and never corrupts the stream.
func TestConcurrentUseAndKeepalive(t *testing.T) {
	ts := startServer(t, true, func(c *config.Config) { c.IdleTimeout = 300 * time.Millisecond })
	for _, tr := range []string{server.TransportTLS, server.TransportQUIC} {
		t.Run(tr, func(t *testing.T) {
			ctx := testCtx(t)
			c := dial(t, ts.urls[tr], WithInsecureSkipVerify())
			topic := "conc-" + tr
			const n = 64
			var wg sync.WaitGroup
			var got sync.Map
			for i := range n {
				wg.Go(func() {
					want := fmt.Sprintf("m%03d", i)
					offs, err := c.Publish(ctx, topic, Message{Payload: []byte(want)})
					if err != nil || len(offs) != 1 {
						t.Errorf("Publish %d = %v, %v", i, offs, err)
						return
					}
					// Each answer must belong to its own request: peek the
					// offset just returned and find this payload.
					ms, err := c.Peek(ctx, topic, PeekOptions{From: offs[0], Max: 1})
					if err != nil || len(ms) != 1 || string(ms[0].Payload) != want {
						t.Errorf("Peek(%d) = %v, %v; want %q", offs[0], ms, err, want)
					}
					got.Store(offs[0], true)
				})
			}
			wg.Wait()
			count := 0
			got.Range(func(_, _ any) bool { count++; return true })
			if count != n {
				t.Fatalf("%d distinct offsets, want %d", count, n)
			}

			// Idle for several idle timeouts: keepalive pings hold it open.
			time.Sleep(time.Second)
			if _, err := c.TopicStats(ctx, topic); err != nil {
				t.Fatalf("after idling: %v", err)
			}
			// A long poll longer than the idle timeout stays open too.
			if _, err := c.Publish(ctx, "lp-"+tr, Message{}); err != nil {
				t.Fatal(err)
			}
			begin := time.Now()
			ds, err := c.Fetch(ctx, "lp-"+tr, "g", FetchOptions{Wait: 900 * time.Millisecond, Start: StartLatest})
			if err != nil || len(ds) != 0 || time.Since(begin) < 800*time.Millisecond {
				t.Fatalf("long poll = %v, %v after %v", ds, err, time.Since(begin))
			}
		})
	}
}

// R-24: responses arrive in any order and go to their own requests.
func TestOutOfOrderResponses(t *testing.T) {
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		a := readRequest(t, conn)
		b := readRequest(t, conn)
		if a == nil || b == nil {
			return
		}
		if a.GetTopicStats().GetTopic() != "first" {
			t.Errorf("first request on the wire is %q; the test needs \"first\" first", a.GetTopicStats().GetTopic())
		}
		for _, req := range []*goiv1.Frame{b, a} {
			topic := req.GetTopicStats().GetTopic()
			writeFrame(t, conn, &goiv1.Frame{RequestId: req.GetRequestId(), Body: &goiv1.Frame_TopicStatsResult{
				TopicStatsResult: &goiv1.TopicStatsResult{Topic: &goiv1.TopicInfo{Name: topic}},
			}})
		}
		drain(conn)
	})
	c := dial(t, f.url)
	ctx := testCtx(t)
	var wg sync.WaitGroup
	for _, topic := range []string{"first", "second"} {
		wg.Go(func() {
			st, err := c.TopicStats(ctx, topic)
			if err != nil || st.Name != topic {
				t.Errorf("TopicStats(%s) = %+v, %v", topic, st, err)
			}
		})
		f.onWire(t) // send "first" before "second"
	}
	wg.Wait()
}

// F-026, R-25: the client answers a server Ping with Pong, and sends its
// own keepalive Ping when quiet, soon enough that a server with this
// IDLE_TIMEOUT never sees the connection idle. The writer checks every
// IDLE_TIMEOUT/3, so after its last frame (the Pong) the first Ping comes
// within 2/3 of IDLE_TIMEOUT; the test allows the whole IDLE_TIMEOUT. The
// keepalive interval is real time by nature, so the bound stays, with
// IDLE_TIMEOUT at 1.5 s: half a second of slack (AC-5's 1 s floor).
func TestPingPong(t *testing.T) {
	const idle = 1500 * time.Millisecond
	gap := make(chan time.Duration, 1)
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: idle.Milliseconds()}, func(t *testing.T, conn net.Conn) {
		writeFrame(t, conn, &goiv1.Frame{Body: &goiv1.Frame_Ping{Ping: &goiv1.Ping{Nonce: 77}}})
		var pongAt time.Time
		for {
			fr := readFrame(t, conn)
			if fr == nil {
				return
			}
			switch {
			case fr.GetPong() != nil:
				if fr.GetPong().GetNonce() != 77 {
					t.Errorf("Pong nonce = %d", fr.GetPong().GetNonce())
				}
				pongAt = time.Now()
			case fr.GetPing() != nil:
				if pongAt.IsZero() {
					t.Error("the client pinged before answering the server's Ping")
				}
				gap <- time.Since(pongAt)
				writeFrame(t, conn, &goiv1.Frame{Body: &goiv1.Frame_Pong{Pong: &goiv1.Pong{Nonce: fr.GetPing().GetNonce()}}})
				drain(conn)
				return
			default:
				t.Errorf("unexpected frame %v", fr)
			}
		}
	})
	c := dial(t, f.url)
	select {
	case d := <-gap:
		if d >= idle {
			t.Errorf("first keepalive Ping %v after the client's last frame; want under IDLE_TIMEOUT (%v)", d, idle)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no keepalive ping")
	}
	if err := c.Close(); err != nil {
		t.Error(err)
	}
}

// The client treats a server that sends nothing for IDLE_TIMEOUT as gone:
// outstanding calls fail with ErrUnavailable.
func TestSilentServerIsUnavailable(t *testing.T) {
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 300}, func(t *testing.T, conn net.Conn) {
		// Read and ignore everything (requests and pings) until the
		// client gives up and closes.
		for {
			if _, err := wire.ReadFrame(conn, fakeMaxFrame); err != nil {
				return
			}
		}
	})
	c := dial(t, f.url)
	begin := time.Now()
	_, err := c.ListTopics(testCtx(t))
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("ListTopics = %v, want ErrUnavailable", err)
	}
	if d := time.Since(begin); d > 3*time.Second {
		t.Errorf("gave up after %v", d)
	}
	if _, err := c.ListTopics(testCtx(t)); !errors.Is(err, ErrUnavailable) {
		t.Errorf("after the connection ended: %v", err)
	}
	if err := c.Close(); err != nil {
		t.Errorf("Close after the connection ended = %v", err)
	}
}

// A connection that drops fails outstanding and later calls with
// ErrUnavailable.
func TestConnectionLost(t *testing.T) {
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		readRequest(t, conn)
		// Return without answering: the deferred Close drops the
		// connection.
	})
	c := dial(t, f.url)
	if _, err := c.ListGroups(testCtx(t), "t"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("ListGroups = %v, want ErrUnavailable", err)
	}
	if _, err := c.Publish(testCtx(t), "t"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("later call = %v", err)
	}
}

// Error frames: a request's Error becomes an *Error matching its
// sentinel; a connection-level Error (request_id 0) ends the connection;
// an answer of the wrong type is ErrProtocol.
func TestErrorFramesAndProtocolErrors(t *testing.T) {
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		req := readRequest(t, conn)
		writeFrame(t, conn, wire.ErrorFrame(req.GetRequestId(), &wire.Error{
			Code: goiv1.ErrorCode_ERROR_CODE_PERMISSION_DENIED, Message: "publish: denied", Details: map[string]string{"k": "v"},
		}))
		req = readRequest(t, conn)
		writeFrame(t, conn, emptyAnswer(req)) // wrong type for TopicStats
		req = readRequest(t, conn)
		// An unknown request ID is ignored; then the real answer.
		writeFrame(t, conn, &goiv1.Frame{RequestId: 9999, Body: &goiv1.Frame_Empty{Empty: &goiv1.Empty{}}})
		writeFrame(t, conn, emptyAnswer(req))
		readRequest(t, conn)
		writeFrame(t, conn, wire.ErrorFrame(0, &wire.Error{Code: goiv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT, Message: "bad frame"}))
	})
	c := dial(t, f.url)
	ctx := testCtx(t)

	_, err := c.Publish(ctx, "t", Message{})
	var ce *Error
	if !errors.Is(err, ErrPermissionDenied) || !errors.As(err, &ce) || ce.Code != "permission_denied" || ce.Details["k"] != "v" {
		t.Fatalf("Publish = %#v", err)
	}
	if ce.Error() != "[permission_denied] publish: denied" {
		t.Errorf("Error() = %q", ce.Error())
	}
	if _, err := c.TopicStats(ctx, "t"); !errors.Is(err, ErrProtocol) {
		t.Errorf("wrong answer type = %v", err)
	}
	if err := c.DeleteTopic(ctx, "t"); err != nil {
		t.Errorf("DeleteTopic = %v", err)
	}
	_, err = c.ListTopics(ctx)
	if !errors.Is(err, ErrUnavailable) || !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("after a connection-level Error: %v, want ErrUnavailable wrapping invalid_argument", err)
	}
}

// A request larger than the server's frame limit fails alone with
// ErrLimitExceeded; the connection keeps working.
func TestRequestTooLarge(t *testing.T) {
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000, MaxFrameBytes: 1024}, func(t *testing.T, conn net.Conn) {
		req := readRequest(t, conn)
		if req.GetListTopics() == nil {
			t.Errorf("first request on the wire = %v; the oversized one must not be sent", req)
		}
		writeFrame(t, conn, &goiv1.Frame{RequestId: req.GetRequestId(), Body: &goiv1.Frame_TopicList{TopicList: &goiv1.TopicList{}}})
		drain(conn)
	})
	c := dial(t, f.url)
	ctx := testCtx(t)
	if _, err := c.Publish(ctx, "t", Message{Payload: make([]byte, 4096)}); !errors.Is(err, ErrLimitExceeded) {
		t.Errorf("oversized Publish = %v", err)
	}
	if ts, err := c.ListTopics(ctx); err != nil || len(ts) != 0 {
		t.Errorf("ListTopics = %v, %v", ts, err)
	}
}

// A request whose ctx ends returns ctx's error; the late answer is
// dropped and the connection keeps working.
func TestRequestContextCancelled(t *testing.T) {
	ts := startServer(t, false, func(c *config.Config) { c.QUIC = false })
	c := dial(t, ts.urls[server.TransportTCP])
	ctx := testCtx(t)
	if _, err := c.Publish(ctx, "t", Message{}); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, err := c.Fetch(cctx, "t", "g", FetchOptions{Wait: 2 * time.Second, Start: StartLatest}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Fetch = %v, want DeadlineExceeded", err)
	}
	done, cancelled := context.WithCancel(ctx)
	cancelled()
	if _, err := c.ListTopics(done); !errors.Is(err, context.Canceled) {
		t.Errorf("ListTopics with a done ctx = %v", err)
	}
	if _, err := c.ListTopics(ctx); err != nil {
		t.Errorf("ListTopics after = %v", err)
	}
}

// R-5–R-7, D12: Delivery methods name their attempt; a late ack is
// ErrNotPending and leaves the newer attempt pending. The low-level calls
// take AckItems with 0 = any attempt.
func TestDeliveryAttempts(t *testing.T) {
	ts := startServer(t, false, func(c *config.Config) { c.QUIC = false })
	c := dial(t, ts.urls[server.TransportTCP])
	ctx := testCtx(t)
	if _, err := c.Publish(ctx, "jobs", Message{Payload: []byte("1")}, Message{Payload: []byte("2")}, Message{Payload: []byte("3")}); err != nil {
		t.Fatal(err)
	}
	ds, err := c.Fetch(ctx, "jobs", "w", FetchOptions{Max: 3})
	if err != nil || len(ds) != 3 {
		t.Fatalf("Fetch = %v, %v", ds, err)
	}
	first := ds[0]

	// Nack now: redelivered as attempt 2.
	if err := first.Nack(ctx, 0); err != nil {
		t.Fatalf("Nack = %v", err)
	}
	again, err := c.Fetch(ctx, "jobs", "w", FetchOptions{Max: 1})
	if err != nil || len(again) != 1 || again[0].Offset != first.Offset || again[0].DeliveryCount != 2 {
		t.Fatalf("redelivery = %+v, %v", again, err)
	}
	// The stale attempt 1 can't ack, extend or dead-letter attempt 2.
	for name, fn := range map[string]func(context.Context) error{
		"ack": first.Ack, "extend": first.Extend, "dead-letter": first.DeadLetter,
		"nack": func(ctx context.Context) error { return first.Nack(ctx, time.Second) },
	} {
		if err := fn(ctx); !errors.Is(err, ErrNotPending) {
			t.Errorf("stale %s = %v, want ErrNotPending", name, err)
		}
	}
	if st, _ := c.GroupStats(ctx, "jobs", "w"); st.Pending != 3 {
		t.Errorf("pending = %d, want 3 (the stale calls changed nothing)", st.Pending)
	}
	if err := again[0].Extend(ctx); err != nil {
		t.Errorf("Extend = %v", err)
	}
	if err := again[0].Ack(ctx); err != nil {
		t.Errorf("Ack attempt 2 = %v", err)
	}
	if err := again[0].Ack(ctx); !errors.Is(err, ErrNotPending) {
		t.Errorf("second Ack = %v", err)
	}

	// DeadLetter moves the delivery to jobs.dlq.
	if err := ds[1].DeadLetter(ctx); err != nil {
		t.Fatalf("DeadLetter = %v", err)
	}
	dlq, err := c.Peek(ctx, "jobs.dlq", PeekOptions{Max: 10})
	if err != nil || len(dlq) != 1 || string(dlq[0].Payload) != "2" {
		t.Fatalf("dlq = %+v, %v", dlq, err)
	}

	// Low-level: DeliveryCount 0 acks any attempt; a wrong count is not
	// pending.
	r, err := c.Ack(ctx, "jobs", "w", []AckItem{{Offset: ds[2].Offset, DeliveryCount: 5}})
	if err != nil || len(r.Acked) != 0 || !slices.Equal(r.NotPending, []int64{ds[2].Offset}) {
		t.Errorf("Ack wrong count = %+v, %v", r, err)
	}
	e, err := c.Extend(ctx, "jobs", "w", []AckItem{{Offset: ds[2].Offset}})
	if err != nil || !slices.Equal(e.Extended, []int64{ds[2].Offset}) {
		t.Errorf("Extend any = %+v, %v", e, err)
	}
	n, err := c.Nack(ctx, "jobs", "w", []AckItem{{Offset: ds[2].Offset}}, NackOptions{Delay: time.Hour})
	if err != nil || !slices.Equal(n.Nacked, []int64{ds[2].Offset}) {
		t.Errorf("Nack any = %+v, %v", n, err)
	}
	r, err = c.Ack(ctx, "jobs", "w", []AckItem{{Offset: ds[2].Offset}})
	if err != nil || !slices.Equal(r.Acked, []int64{ds[2].Offset}) {
		t.Errorf("Ack any = %+v, %v", r, err)
	}

	// Client-side validation of counts.
	if _, err := c.Ack(ctx, "jobs", "w", []AckItem{{Offset: 1, DeliveryCount: -1}}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("negative count = %v", err)
	}
	if _, err := c.Nack(ctx, "jobs", "w", []AckItem{{Offset: 1, DeliveryCount: -1}}, NackOptions{}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("nack negative count = %v", err)
	}
	if _, err := c.Extend(ctx, "jobs", "w", []AckItem{{Offset: 1, DeliveryCount: -1}}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("extend negative count = %v", err)
	}
	if _, err := c.Fetch(ctx, "jobs", "w", FetchOptions{Max: -1}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("negative Max = %v", err)
	}
	if _, err := c.Peek(ctx, "jobs", PeekOptions{Max: -1}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("negative peek Max = %v", err)
	}
	if _, err := c.ReplayDLQ(ctx, "jobs", -1); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("negative replay max = %v", err)
	}
	// Server errors on the request calls are typed too.
	if _, err := c.Fetch(ctx, "nope", "w", FetchOptions{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("Fetch unknown topic = %v", err)
	}
	if _, err := c.Ack(ctx, "nope", "w", []AckItem{{Offset: 1}}); !errors.Is(err, ErrNotFound) {
		t.Errorf("Ack unknown topic = %v", err)
	}
	if _, err := c.Nack(ctx, "nope", "w", []AckItem{{Offset: 1}}, NackOptions{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("Nack unknown topic = %v", err)
	}
	if _, err := c.Extend(ctx, "nope", "w", []AckItem{{Offset: 1}}); !errors.Is(err, ErrNotFound) {
		t.Errorf("Extend unknown topic = %v", err)
	}
	if _, err := c.Peek(ctx, "nope", PeekOptions{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("Peek unknown topic = %v", err)
	}
	if _, err := c.Publish(ctx, "bad name!", Message{}); !errors.Is(err, ErrInvalidName) {
		t.Errorf("Publish bad name = %v", err)
	}
}

// AC-15: every admin and stats call, with typed errors.
func TestAdminCalls(t *testing.T) {
	ts := startServer(t, false, func(c *config.Config) { c.QUIC = false })
	c := dial(t, ts.urls[server.TransportTCP])
	ctx := testCtx(t)

	ackWait, maxDeliver, maxAge, maxMsgs := time.Minute, 2, 48*time.Hour, int64(100)
	info, err := c.CreateTopic(ctx, "orders", TopicSettingsUpdate{AckWait: &ackWait, MaxDeliver: &maxDeliver})
	if err != nil || info.Name != "orders" || info.Settings.AckWait != time.Minute || info.Settings.MaxDeliver != 2 || info.CreatedAt.IsZero() {
		t.Fatalf("CreateTopic = %+v, %v", info, err)
	}
	if _, err := c.CreateTopic(ctx, "orders", TopicSettingsUpdate{}); !errors.Is(err, ErrAlreadyExists) {
		t.Errorf("second CreateTopic = %v", err)
	}
	info, err = c.UpdateTopic(ctx, "orders", TopicSettingsUpdate{MaxAge: &maxAge, MaxMessages: &maxMsgs})
	if err != nil || info.Settings.MaxAge != maxAge || info.Settings.MaxMessages != 100 || info.Settings.AckWait != time.Minute {
		t.Fatalf("UpdateTopic = %+v, %v", info, err)
	}
	bad := -1
	if _, err := c.UpdateTopic(ctx, "orders", TopicSettingsUpdate{MaxDeliver: &bad}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("negative MaxDeliver = %v", err)
	}
	if _, err := c.CreateTopic(ctx, "x", TopicSettingsUpdate{MaxDeliver: &bad}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("create negative MaxDeliver = %v", err)
	}
	if _, err := c.UpdateTopic(ctx, "nope", TopicSettingsUpdate{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("UpdateTopic unknown = %v", err)
	}

	before := time.Now().Add(-time.Second)
	if _, err := c.Publish(ctx, "orders", Message{Payload: []byte("a")}, Message{Payload: []byte("b")}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Fetch(ctx, "orders", "billing", FetchOptions{Max: 1}); err != nil {
		t.Fatal(err)
	}

	topics, err := c.ListTopics(ctx)
	if err != nil || len(topics) != 1 || topics[0].Name != "orders" {
		t.Fatalf("ListTopics = %+v, %v", topics, err)
	}
	st, err := c.TopicStats(ctx, "orders")
	if err != nil || st.Count != 2 || st.NextOffset != st.FirstOffset+2 || st.Bytes == 0 || !slices.Equal(st.Groups, []string{"billing"}) || st.Name != "orders" {
		t.Fatalf("TopicStats = %+v, %v", st, err)
	}
	if _, err := c.TopicStats(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("TopicStats unknown = %v", err)
	}
	groups, err := c.ListGroups(ctx, "orders")
	if err != nil || len(groups) != 1 || groups[0].Name != "billing" || groups[0].Topic != "orders" {
		t.Fatalf("ListGroups = %+v, %v", groups, err)
	}
	if _, err := c.ListGroups(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("ListGroups unknown = %v", err)
	}
	gs, err := c.GroupStats(ctx, "orders", "billing")
	if err != nil || gs.Pending != 1 || gs.Lag != 1 || gs.Name != "billing" {
		t.Fatalf("GroupStats = %+v, %v", gs, err)
	}
	if _, err := c.GroupStats(ctx, "orders", "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("GroupStats unknown = %v", err)
	}

	for _, tc := range []struct {
		target ResetTarget
		next   int64
	}{
		{ResetTarget{Kind: ResetLatest}, st.NextOffset},
		{ResetTarget{Kind: ResetEarliest}, st.FirstOffset},
		{ResetTarget{Kind: ResetOffset, Offset: st.FirstOffset + 1}, st.FirstOffset + 1},
		{ResetTarget{Kind: ResetTime, Time: before}, st.FirstOffset},
	} {
		g, err := c.ResetGroup(ctx, "orders", "billing", tc.target)
		if err != nil || g.NextOffset != tc.next || g.Name != "billing" {
			t.Errorf("ResetGroup(%+v) = %+v, %v; want next %d", tc.target, g, err, tc.next)
		}
	}
	if _, err := c.ResetGroup(ctx, "orders", "billing", ResetTarget{}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("ResetGroup zero kind = %v", err)
	}
	if err := c.DeleteGroup(ctx, "orders", "billing"); err != nil {
		t.Errorf("DeleteGroup = %v", err)
	}
	if err := c.DeleteGroup(ctx, "orders", "billing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("second DeleteGroup = %v", err)
	}

	// Dead-letter one message, then replay it.
	ds, err := c.Fetch(ctx, "orders", "g2", FetchOptions{Max: 1})
	if err != nil || len(ds) != 1 {
		t.Fatalf("Fetch = %v, %v", ds, err)
	}
	if err := ds[0].DeadLetter(ctx); err != nil {
		t.Fatal(err)
	}
	n, err := c.ReplayDLQ(ctx, "orders", 0)
	if err != nil || n != 1 {
		t.Errorf("ReplayDLQ = %d, %v", n, err)
	}
	if err := c.PurgeTopic(ctx, "orders"); err != nil {
		t.Errorf("PurgeTopic = %v", err)
	}
	if st, err := c.TopicStats(ctx, "orders"); err != nil || st.Count != 0 {
		t.Errorf("after purge = %+v, %v", st, err)
	}
	if err := c.PurgeTopic(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Errorf("PurgeTopic unknown = %v", err)
	}
	if err := c.DeleteTopic(ctx, "orders"); err != nil {
		t.Errorf("DeleteTopic = %v", err)
	}
	if err := c.DeleteTopic(ctx, "orders"); !errors.Is(err, ErrNotFound) {
		t.Errorf("second DeleteTopic = %v", err)
	}
	if _, err := c.ReplayDLQ(ctx, "gone", 0); !errors.Is(err, ErrNotFound) {
		t.Errorf("ReplayDLQ of an unknown topic = %v, want ErrNotFound", err)
	}
}

// AC-15, F-028: Close during a long poll returns promptly with no sleep:
// the half-close ends the poll early (no deliveries), then the
// connection closes. Later calls fail with ErrClosed; Close is
// idempotent.
func TestCloseDuringLongPoll(t *testing.T) {
	for _, tr := range transports(t) {
		t.Run(tr.name, func(t *testing.T) {
			ctx := testCtx(t)
			c, err := Dial(ctx, tr.url, tr.opts...)
			if err != nil {
				t.Fatal(err)
			}
			topic := "lp-" + tr.name
			if _, err := c.Publish(ctx, topic, Message{}); err != nil {
				t.Fatal(err)
			}
			type res struct {
				ds  []Delivery
				err error
			}
			done := make(chan res, 1)
			go func() {
				ds, err := c.Fetch(ctx, topic, "g", FetchOptions{Wait: 20 * time.Second, Start: StartLatest})
				done <- res{ds, err}
			}()
			waitPending(t, c, 1)
			begin := time.Now()
			if err := c.Close(); err != nil {
				t.Fatalf("Close = %v", err)
			}
			if d := time.Since(begin); d > 2*time.Second {
				t.Errorf("Close took %v", d)
			}
			r := <-done
			if r.err != nil || len(r.ds) != 0 {
				t.Errorf("long poll after Close = %v, %v; want an early empty answer", r.ds, r.err)
			}
			if _, err := c.ListTopics(ctx); !errors.Is(err, ErrClosed) {
				t.Errorf("after Close = %v, want ErrClosed", err)
			}
			if err := c.Close(); err != nil {
				t.Errorf("second Close = %v", err)
			}
		})
	}
}

// waitPending waits until the client has n requests outstanding, all
// handed to the writer. Against a real server that is all a test can see;
// a fake server's onWire tells when a request was read.
func waitPending(t *testing.T, c *Client, n int) {
	t.Helper()
	waitFor(t, fmt.Sprintf("%d requests outstanding", n), func() bool {
		var ok bool
		c.locked(func() { ok = len(c.pending) >= n && c.sending == 0 })
		return ok
	})
}

// AC-15: Shutdown waits for outstanding answers only until its ctx ends,
// then closes; waiting calls fail with ErrClosed. Concurrent Shutdowns
// wait for the first.
func TestShutdownBoundedByContext(t *testing.T) {
	sawEOF := make(chan struct{})
	release := make(chan struct{})
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		readRequest(t, conn) // never answered
		// The half-close arrives as EOF; keep the connection open (the
		// request unanswered) until the test ends.
		drain(conn)
		close(sawEOF)
		<-release
	})
	defer close(release)
	c := dial(t, f.url)
	errc := make(chan error, 1)
	go func() {
		_, err := c.ListTopics(context.Background())
		errc <- err
	}()
	f.onWire(t)

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	first := make(chan error, 1)
	begin := time.Now()
	go func() { first <- c.Shutdown(ctx) }()
	waitFor(t, "the first Shutdown to start", func() bool {
		var closing bool
		c.locked(func() { closing = c.closing })
		return closing
	})
	second := make(chan error, 1)
	go func() { second <- c.Shutdown(context.Background()) }()
	if err := <-first; !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Shutdown = %v, want DeadlineExceeded", err)
	}
	if d := time.Since(begin); d > 2*time.Second {
		t.Errorf("Shutdown took %v", d)
	}
	if err := <-errc; !errors.Is(err, ErrClosed) {
		t.Errorf("outstanding call = %v, want ErrClosed", err)
	}
	if err := <-second; !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("concurrent Shutdown = %v, want the first one's result", err)
	}
	select {
	case <-sawEOF:
	case <-time.After(5 * time.Second):
		t.Error("server never saw the half-close")
	}
}

// R-26, F-027: after GoAway the client keeps reading until outstanding
// requests are answered (a cut-short long poll answers empty), fails new
// requests with ErrUnavailable, then closes.
func TestGoAway(t *testing.T) {
	ts := startServer(t, false, func(c *config.Config) { c.QUIC = false })
	c := dial(t, ts.urls[server.TransportTCP])
	ctx := testCtx(t)
	if _, err := c.Publish(ctx, "e", Message{}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		ds, err := c.Fetch(ctx, "e", "g", FetchOptions{Wait: 20 * time.Second, Start: StartLatest})
		if err == nil && len(ds) != 0 {
			err = fmt.Errorf("got %d deliveries", len(ds))
		}
		done <- err
	}()
	waitPending(t, c, 1)
	// The long poll is registered once its fetch created the group.
	for deadline := time.Now().Add(5 * time.Second); ; {
		if _, err := c.GroupStats(ctx, "e", "g"); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("the long poll never reached the server: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	begin := time.Now()
	go ts.stop()
	if err := <-done; err != nil {
		t.Errorf("long poll during drain = %v, want an empty answer", err)
	}
	if d := time.Since(begin); d > 3*time.Second {
		t.Errorf("drain answer took %v", d)
	}
	deadline := time.Now().Add(5 * time.Second)
	var err error
	for time.Now().Before(deadline) {
		if _, err = c.ListTopics(ctx); err != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("after GoAway = %v, want ErrUnavailable", err)
	}
	select {
	case <-c.readerDone:
	case <-time.After(5 * time.Second):
		t.Error("the client didn't close the connection after GoAway")
	}
}

// F-027 with a scripted server: GoAway with nothing outstanding closes at
// once; GoAway with a request outstanding fails new calls but still
// delivers the outstanding answer.
func TestGoAwayScripted(t *testing.T) {
	answered := make(chan struct{})
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		req := readRequest(t, conn)
		writeFrame(t, conn, wire.GoAwayFrame(goiv1.GoAwayReason_GO_AWAY_REASON_SHUTTING_DOWN, "bye"))
		<-answered // the test checks that new calls fail meanwhile
		writeFrame(t, conn, emptyAnswer(req))
		// The client closes after the last answer.
		for {
			if _, err := wire.ReadFrame(conn, fakeMaxFrame); err != nil {
				return
			}
		}
	})
	c := dial(t, f.url)
	errc := make(chan error, 1)
	go func() { errc <- c.PurgeTopic(context.Background(), "t") }()
	f.onWire(t)
	deadline := time.Now().Add(5 * time.Second)
	var err error
	for time.Now().Before(deadline) {
		c.mu.Lock()
		g := c.goAway
		c.mu.Unlock()
		if g != nil {
			_, err = c.ListTopics(context.Background())
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !errors.Is(err, ErrUnavailable) || !strings.Contains(fmt.Sprint(err), "bye") {
		t.Errorf("new call after GoAway = %v", err)
	}
	close(answered)
	if err := <-errc; err != nil {
		t.Errorf("outstanding call = %v, want its answer", err)
	}
	select {
	case <-c.readerDone:
	case <-time.After(5 * time.Second):
		t.Error("connection not closed after the last answer")
	}

	g := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		writeFrame(t, conn, wire.GoAwayFrame(goiv1.GoAwayReason_GO_AWAY_REASON_IDLE_TIMEOUT, "idle"))
		for {
			if _, err := wire.ReadFrame(conn, fakeMaxFrame); err != nil {
				return
			}
		}
	})
	c2 := dial(t, g.url)
	select {
	case <-c2.readerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("connection not closed after GoAway with nothing outstanding")
	}
	if _, err := c2.ListTopics(context.Background()); !errors.Is(err, ErrUnavailable) {
		t.Errorf("after GoAway = %v", err)
	}
}

// WithName and WithAuthToken travel in Hello; the default name is
// hostname-pid.
func TestHelloOptions(t *testing.T) {
	got := make(chan *goiv1.Hello, 2)
	for _, opts := range [][]Option{{WithName("billing"), WithAuthToken("secret")}, nil} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		wg.Go(func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			h, err := wire.ServerHandshake(conn, fakeMaxFrame, func(*goiv1.Hello) *goiv1.Welcome { return &goiv1.Welcome{} })
			if err == nil {
				got <- h
			}
			for {
				if _, err := wire.ReadFrame(conn, fakeMaxFrame); err != nil {
					return
				}
			}
		})
		c := dial(t, "tcp://"+ln.Addr().String(), opts...)
		h := <-got
		if err := c.Close(); err != nil {
			t.Error(err)
		}
		wg.Wait()
		ln.Close()
		if opts != nil {
			if h.GetClientName() != "billing" || h.GetAuthToken() != "secret" {
				t.Errorf("Hello = %v", h)
			}
		} else {
			host, _ := os.Hostname()
			if !strings.HasPrefix(h.GetClientName(), host+"-") || h.GetAuthToken() != "" {
				t.Errorf("default Hello = %v", h)
			}
		}
		if h.GetProtocolVersion() != wire.ProtocolVersion || h.GetClientVersion() != Version ||
			!slices.Equal(h.GetCompressions(), []string{wire.CompressionNone}) {
			t.Errorf("Hello = %v", h)
		}
	}
}

// A Welcome without limits falls back to the defaults.
func TestWelcomeDefaults(t *testing.T) {
	f := startFake(t, &goiv1.Welcome{}, func(t *testing.T, conn net.Conn) { drain(conn) })
	c := dial(t, f.url)
	if c.idle != defaultIdleTimeout || c.maxFrame != wire.MaxFrameBytes(defaultMaxMessageBytes) {
		t.Errorf("idle %v maxFrame %d", c.idle, c.maxFrame)
	}
}

// The writer ends when its connection fails mid-write: outstanding calls
// fail with ErrUnavailable rather than hanging.
func TestWriteFailure(t *testing.T) {
	var closed atomic.Bool
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		closed.Store(true)
		_ = conn.(*fakeConn).Conn.(*net.TCPConn).SetLinger(0)
	})
	c := dial(t, f.url)
	<-f.done
	for range 20 {
		if _, err := c.Publish(testCtx(t), "t", Message{Payload: make([]byte, 64<<10)}); err != nil {
			if !errors.Is(err, ErrUnavailable) {
				t.Errorf("Publish = %v, want ErrUnavailable", err)
			}
			return
		}
	}
	t.Error("publishing to a closed connection never failed")
}
