package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	goiv1 "github.com/hop-/goi/api/goi/v1"
	"github.com/hop-/goi/internal/server"
)

// waitFor polls cond every 5 ms for up to 10 s, and fails the test if it
// never holds. It calls t.Fatalf, so call it only from the test's
// goroutine; other goroutines use eventually.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	if !eventually(cond) {
		t.Fatalf("timed out waiting for %s", what)
	}
}

// eventually polls cond every 5 ms for up to 10 s and reports whether it
// came to hold. Safe on any goroutine.
func eventually(cond func() bool) bool {
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
	return true
}

// locked runs f under c.mu.
func (c *Client) locked(f func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f()
}

// stallStream is a client stream over net.Pipe whose peer never reads, so
// the writer's first Write blocks until the stream is closed. writing is
// closed when that Write starts: the test then knows the writer is stuck,
// with no sleep (019 F-023).
type stallStream struct {
	net.Conn
	once    sync.Once
	writing chan struct{}
}

func (s *stallStream) Write(p []byte) (int, error) {
	s.once.Do(func() { close(s.writing) })
	return s.Conn.Write(p)
}

func (s *stallStream) CloseWrite() error { return nil }

// F-038 (AC-4): Shutdown is bounded by its ctx even when the server stops
// reading and the writer is stuck in a write: with the stuck request
// already handed to the writer ("writer"), and with another request still
// waiting to be handed off ("hand-off").
func TestShutdownStalledWriterHonoursCtx(t *testing.T) {
	for _, tc := range []struct {
		name     string
		requests int
	}{
		{"writer", 1},
		{"hand-off", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, ss := net.Pipe()
			defer ss.Close() // never read
			st := &stallStream{Conn: cs, writing: make(chan struct{})}
			c := newClient(st, &goiv1.Welcome{IdleTimeoutMs: 60000}, nil)
			var wg sync.WaitGroup
			defer wg.Wait()
			for range tc.requests {
				wg.Go(func() {
					_, _ = c.Publish(context.Background(), "t", Message{Payload: []byte("x")})
				})
			}
			select {
			case <-st.writing:
			case <-time.After(10 * time.Second):
				t.Fatal("the writer never started a write")
			}
			waitFor(t, "the requests to register", func() bool {
				n := 0
				c.locked(func() { n = len(c.pending) })
				return n == tc.requests
			})
			if tc.requests == 2 {
				waitFor(t, "the second request to wait for its hand-off", func() bool {
					n := -1
					c.locked(func() { n = c.sending })
					return n == 1
				})
			}
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			start := time.Now()
			err := c.Shutdown(ctx)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("Shutdown = %v, want the ctx deadline", err)
			}
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("Shutdown took %s with a 300ms ctx", d)
			}
			select {
			case <-c.Done():
			default:
				t.Error("connection still open after Shutdown")
			}
		})
	}
}

// F-040 (AC-4): after the server went away (GoAway, then close) over TLS,
// QUIC and TCP, Close returns nil: the reader's close of a dead
// connection is not Close's error. A smoke test over real transports: the
// ownership of the close error depends on timing here, so the regression
// guard is the deterministic TestF040CloseErrorOwnershipAndOrder
// (019 F-023).
func TestCloseAfterServerLeftIsNil(t *testing.T) {
	for _, tr := range []struct {
		name string
		tls  bool
	}{
		{server.TransportTLS, true},
		{server.TransportQUIC, true},
		{server.TransportTCP, false},
	} {
		t.Run(tr.name, func(t *testing.T) {
			srv := startServer(t, tr.tls, nil)
			var opts []Option
			if tr.tls {
				opts = append(opts, WithCAFile(srv.cert.CertFile))
			}
			c := dial(t, srv.urls[tr.name], opts...)
			if _, err := c.ListTopics(testCtx(t)); err != nil {
				t.Fatal(err)
			}
			srv.stop()
			select {
			case <-c.Done():
			case <-time.After(10 * time.Second):
				t.Fatal("connection didn't end after the server stopped")
			}
			if err := c.Close(); err != nil {
				t.Errorf("Close after the server left = %v, want nil", err)
			}
		})
	}
}

// F-040: a call failed because the connection ended gets the reason, and
// pending calls fail before the connection is closed.
func TestReaderFailsPendingBeforeClose(t *testing.T) {
	got := make(chan struct{})
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		if readRequest(t, conn) == nil {
			return
		}
		close(got)
		writeFrame(t, conn, &goiv1.Frame{Body: &goiv1.Frame_GoAway{GoAway: &goiv1.GoAway{
			Reason: goiv1.GoAwayReason_GO_AWAY_REASON_SHUTTING_DOWN, Message: "bye",
		}}})
	})
	c := dial(t, f.url)
	_, err := c.ListTopics(testCtx(t))
	if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "going away") {
		t.Errorf("pending call = %v, want unavailable naming the GoAway", err)
	}
	<-got
	if err := c.Close(); err != nil {
		t.Errorf("Close = %v, want nil", err)
	}
}

// F-042: after GoAway, a call that gives up as the last outstanding one
// closes the connection at once (abandon), without waiting for the server.
func TestGoAwayLastAbandonClosesConnection(t *testing.T) {
	release := make(chan struct{})
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		if readRequest(t, conn) == nil {
			return
		}
		writeFrame(t, conn, &goiv1.Frame{Body: &goiv1.Frame_GoAway{GoAway: &goiv1.GoAway{
			Reason: goiv1.GoAwayReason_GO_AWAY_REASON_SHUTTING_DOWN,
		}}})
		<-release // never answers and never closes
	})
	defer close(release)
	c := dial(t, f.url)
	ctx, cancel := context.WithCancel(testCtx(t))
	go func() {
		defer cancel()
		if !eventually(func() bool {
			var g bool
			c.locked(func() { g = c.goAway != nil })
			return g
		}) {
			t.Error("timed out waiting for the GoAway")
		}
	}()
	if _, err := c.Fetch(ctx, "t", "g", FetchOptions{Wait: 20 * time.Second}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Fetch = %v", err)
	}
	select {
	case <-c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("connection still open after the last request ended after GoAway")
	}
}

// F-042: forget, for a request that was never sent, also closes the
// connection when it ends the last request after GoAway.
func TestGoAwayLastForgetClosesConnection(t *testing.T) {
	release := make(chan struct{})
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		<-release
	})
	defer close(release)
	c := dial(t, f.url)
	var id uint64
	c.locked(func() {
		fr := &goiv1.Frame{}
		c.registerLocked(fr)
		c.sending-- // never handed to the writer
		id = fr.GetRequestId()
		c.goAway = &goiv1.GoAway{Reason: goiv1.GoAwayReason_GO_AWAY_REASON_SHUTTING_DOWN}
	})
	c.forget(id)
	select {
	case <-c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("forget of the last request after GoAway left the connection open")
	}
	// A forget that leaves another request outstanding doesn't close.
	f2 := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		<-release
	})
	c2 := dial(t, f2.url)
	var a, b uint64
	c2.locked(func() {
		fa, fb := &goiv1.Frame{}, &goiv1.Frame{}
		c2.registerLocked(fa)
		c2.registerLocked(fb)
		c2.sending -= 2
		a, b = fa.GetRequestId(), fb.GetRequestId()
		c2.goAway = &goiv1.GoAway{}
	})
	c2.forget(a)
	select {
	case <-c2.Done():
		t.Fatal("connection closed with a request still outstanding")
	case <-time.After(200 * time.Millisecond):
	}
	c2.forget(b)
	select {
	case <-c2.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("connection open after the last forget")
	}
}

// F-041 (AC-1): local TLS configuration errors are invalid_argument, not
// unavailable, and carry "dial <url>".
func TestDialConfigErrors(t *testing.T) {
	ctx := testCtx(t)
	dir := t.TempDir() // a directory: os.ReadFile fails
	empty := dir + "/empty.pem"
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, url := range []string{"tls://127.0.0.1:1", "quic://127.0.0.1:1"} {
		for name, ca := range map[string]string{"unreadable": dir, "empty": empty} {
			_, err := Dial(ctx, url, WithCAFile(ca))
			if !errors.Is(err, ErrInvalidArgument) || errors.Is(err, ErrUnavailable) {
				t.Errorf("%s %s CA file: %v, want invalid_argument and not unavailable", url, name, err)
			}
			if err != nil && !strings.HasPrefix(err.Error(), "dial "+url+": ") {
				t.Errorf("%s %s CA file: %q lacks the dial prefix", url, name, err)
			}
		}
	}
	// tcp:// builds no TLS configuration, so the CA file is not read.
	if _, err := Dial(ctx, "tcp://127.0.0.1:1", WithCAFile(dir)); !errors.Is(err, ErrUnavailable) {
		t.Errorf("tcp with a bad CA file = %v, want unavailable (the dial fails)", err)
	}
}

// F-041: a ctx that ends during the handshake returns one error, wrapped
// with "dial <url>", not a join with the stream's close error.
func TestDialHandshakeCtxEnds(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			accepted <- conn // never answers the Hello
		}
	}()
	url := "tcp://" + ln.Addr().String()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, err = Dial(ctx, url)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Dial = %v, want the ctx deadline", err)
	}
	if !strings.HasPrefix(err.Error(), "dial "+url+": ") || strings.Contains(err.Error(), "\n") {
		t.Errorf("Dial error = %q, want one error with the dial prefix", err)
	}
	select {
	case conn := <-accepted:
		_ = conn.Close()
	case <-time.After(5 * time.Second):
	}
}

// F-039 (AC-1): a fetch answered with more deliveries than asked for is a
// protocol error for Consume; the excess is nacked at once and the rest
// still runs and is acked.
func TestConsumeOversizeResult(t *testing.T) {
	type settle struct {
		nack bool
		m    *goiv1.Frame
	}
	settled := make(chan settle, 2)
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		req := readRequest(t, conn)
		if req.GetFetch().GetMax() != 1 {
			t.Errorf("fetch = %v, want max 1", req)
			return
		}
		writeFrame(t, conn, &goiv1.Frame{RequestId: req.GetRequestId(), Body: &goiv1.Frame_FetchResult{FetchResult: &goiv1.FetchResult{
			Deliveries: []*goiv1.Delivery{
				{Topic: "t", Offset: 1, DeliveryCount: 1},
				{Topic: "t", Offset: 2, DeliveryCount: 1},
				{Topic: "t", Offset: 3, DeliveryCount: 4},
			},
		}}})
		for range 2 {
			r := readUntil(t, conn, func(f *goiv1.Frame) bool { return f.GetAck() != nil || f.GetNack() != nil })
			if r == nil {
				return
			}
			settled <- settle{nack: r.GetNack() != nil, m: r}
			if r.GetAck() != nil {
				writeFrame(t, conn, &goiv1.Frame{RequestId: r.GetRequestId(), Body: &goiv1.Frame_AckResult{AckResult: &goiv1.AckResult{Acked: []int64{1}}}})
			} else {
				writeFrame(t, conn, &goiv1.Frame{RequestId: r.GetRequestId(), Body: &goiv1.Frame_NackResult{NackResult: &goiv1.NackResult{Nacked: []int64{2, 3}}}})
			}
		}
		drain(conn)
	})
	c := dial(t, f.url)
	var handled []int64
	var mu sync.Mutex
	err := c.Consume(testCtx(t), "t", "g", func(_ context.Context, d Delivery) error {
		mu.Lock()
		defer mu.Unlock()
		handled = append(handled, d.Offset)
		return nil
	}, ConsumeOptions{Concurrency: 1, Wait: time.Second})
	if !errors.Is(err, ErrProtocol) {
		t.Fatalf("Consume = %v, want ErrProtocol", err)
	}
	if !slices.Equal(handled, []int64{1}) {
		t.Errorf("handled %v, want [1]", handled)
	}
	for range 2 {
		select {
		case s := <-settled:
			if s.nack {
				n := s.m.GetNack()
				if n.GetDelayMs() != 0 || len(n.GetItems()) != 2 || n.GetItems()[0].GetOffset() != 2 || n.GetItems()[1].GetOffset() != 3 ||
					n.GetItems()[1].GetDeliveryCount() != 4 {
					t.Errorf("excess Nack = %v", n)
				}
			} else if a := s.m.GetAck(); len(a.GetItems()) != 1 || a.GetItems()[0].GetOffset() != 1 {
				t.Errorf("Ack = %v", a)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("missing ack or excess nack")
		}
	}
}

// F-006 (AC-2): a fetch abandoned just before Shutdown whose FetchResult
// arrives while the client closes is still given back with a Nack before
// the half-close.
func TestR38LateReleaseWhileClosing(t *testing.T) {
	fetched := make(chan struct{})
	closing := make(chan struct{})
	nack := make(chan *goiv1.Nack, 1)
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		req := readRequest(t, conn)
		if req == nil {
			return
		}
		close(fetched)
		if readUntil(t, conn, func(f *goiv1.Frame) bool { return f.GetCancel() != nil }) == nil {
			return
		}
		<-closing
		writeFrame(t, conn, &goiv1.Frame{RequestId: req.GetRequestId(), Body: &goiv1.Frame_FetchResult{FetchResult: &goiv1.FetchResult{
			Deliveries: []*goiv1.Delivery{{Topic: "t", Offset: 9, DeliveryCount: 2}},
		}}})
		// The Nack must come before the half-close (EOF).
		nr := readUntil(t, conn, func(f *goiv1.Frame) bool { return f.GetNack() != nil })
		if nr == nil {
			return
		}
		nack <- nr.GetNack()
		writeFrame(t, conn, &goiv1.Frame{RequestId: nr.GetRequestId(), Body: &goiv1.Frame_NackResult{NackResult: &goiv1.NackResult{Nacked: []int64{9}}}})
		drain(conn)
	})
	c := dial(t, f.url)
	ctx, cancel := context.WithCancel(testCtx(t))
	go func() {
		<-fetched
		cancel()
	}()
	if _, err := c.Fetch(ctx, "t", "g", FetchOptions{Wait: 20 * time.Second}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Fetch = %v", err)
	}
	go func() {
		defer close(closing)
		if !eventually(func() bool {
			var closingNow bool
			c.locked(func() { closingNow = c.closing })
			return closingNow
		}) {
			t.Error("timed out waiting for Shutdown to start")
		}
	}()
	if err := c.Shutdown(testCtx(t)); err != nil {
		t.Errorf("Shutdown = %v", err)
	}
	select {
	case n := <-nack:
		if len(n.GetItems()) != 1 || n.GetItems()[0].GetOffset() != 9 || n.GetItems()[0].GetDeliveryCount() != 2 || n.GetDelayMs() != 0 {
			t.Errorf("release Nack = %v", n)
		}
	default:
		t.Fatal("no release Nack before Shutdown returned")
	}
}

// F-006: new calls fail with ErrClosed while a Shutdown is held by an
// outstanding call (019 F-023), and after it returned, while the
// outstanding call still gets its answer.
func TestR38ClosingRefusesOtherCalls(t *testing.T) {
	answer := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(answer) }) }
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		req := readRequest(t, conn)
		if req == nil {
			return
		}
		<-answer
		writeFrame(t, conn, emptyAnswer(req))
		drain(conn)
	})
	t.Cleanup(release) // runs before startFake's wait, so a failed step can't hang the script
	c := dial(t, f.url)
	held := make(chan error, 1)
	go func() { held <- c.PurgeTopic(context.Background(), "t") }()
	f.onWire(t)
	shut := make(chan error, 1)
	go func() { shut <- c.Shutdown(testCtx(t)) }()
	waitFor(t, "Shutdown to start", func() bool {
		var closing bool
		c.locked(func() { closing = c.closing })
		return closing
	})
	if _, err := c.ListTopics(testCtx(t)); !errors.Is(err, ErrClosed) {
		t.Errorf("call during a held Shutdown = %v, want ErrClosed", err)
	}
	select {
	case err := <-shut:
		t.Fatalf("Shutdown returned (%v) with a call outstanding", err)
	default:
	}
	release()
	if err := <-held; err != nil {
		t.Errorf("outstanding call = %v, want its answer", err)
	}
	if err := <-shut; err != nil {
		t.Errorf("Shutdown = %v", err)
	}
	if _, err := c.ListTopics(testCtx(t)); !errors.Is(err, ErrClosed) {
		t.Errorf("call after Close = %v, want ErrClosed", err)
	}
}

// F-006 trade-off: Shutdown waits for an abandoned fetch's answer only
// briefly. A server that never answers it (an older server that ignores
// Cancel, say) doesn't hold the half-close until ctx ends.
func TestShutdownAbandonedFetchUnanswered(t *testing.T) {
	fetched := make(chan struct{})
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		if readRequest(t, conn) == nil {
			return
		}
		close(fetched)
		drain(conn) // ignores the Cancel, never answers, ends on the half-close
	})
	c := dial(t, f.url)
	ctx, cancel := context.WithCancel(testCtx(t))
	go func() {
		<-fetched
		cancel()
	}()
	if _, err := c.Fetch(ctx, "t", "g", FetchOptions{Wait: 20 * time.Second}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Fetch = %v", err)
	}
	start := time.Now()
	if err := c.Close(); err != nil {
		t.Errorf("Close = %v, want nil", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("Close took %s waiting for an answer that never comes", d)
	}
}

// closeErrStream is a client stream over net.Pipe whose Close always
// fails, and runs onClose first.
type closeErrStream struct {
	net.Conn
	onClose func()
}

func (s *closeErrStream) CloseWrite() error { return nil }

func (s *closeErrStream) Close() error {
	if s.onClose != nil {
		s.onClose()
	}
	_ = s.Conn.Close()
	return errors.New("close_notify failed")
}

// F-040 (AC-4), deterministic: when the reader closed the connection
// after the server left, that close's error is not Close's; and the
// reader fails pending calls before it closes the connection.
func TestF040CloseErrorOwnershipAndOrder(t *testing.T) {
	cs, ss := net.Pipe()
	s := &closeErrStream{Conn: cs}
	c := newClient(s, &goiv1.Welcome{IdleTimeoutMs: 60000}, nil)
	failedFirst := make(chan bool, 1)
	s.onClose = func() {
		var failed bool
		c.locked(func() { failed = c.pending == nil })
		select {
		case failedFirst <- failed:
		default:
		}
	}
	res := make(chan error, 1)
	go func() {
		_, err := c.ListTopics(context.Background())
		res <- err
	}()
	if f := readRequest(t, ss); f.GetListTopics() == nil {
		t.Fatalf("request = %v", f)
	}
	_ = ss.Close() // the server leaves with the call pending
	select {
	case <-c.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("connection didn't end")
	}
	if err := <-res; !errors.Is(err, ErrUnavailable) {
		t.Errorf("pending call = %v, want unavailable", err)
	}
	if !<-failedFirst {
		t.Error("the reader closed the connection before failing the pending call")
	}
	if err := c.Close(); err != nil {
		t.Errorf("Close = %v, want nil (the reader's close error isn't Close's)", err)
	}
}

// F-040: Close's own close error is still reported.
func TestF040OwnCloseErrorReported(t *testing.T) {
	cs, ss := net.Pipe()
	defer ss.Close()
	go drain(ss)
	c := newClient(&closeErrStream{Conn: cs}, &goiv1.Welcome{IdleTimeoutMs: 60000}, nil)
	if err := c.Close(); err == nil || !strings.Contains(err.Error(), "close_notify failed") {
		t.Errorf("Close = %v, want its own close error", err)
	}
}

// F-019 (plan 019): with more free slots than MaxFetchMessages, Consume
// asks for at most MaxFetchMessages, flags a result above that (not above
// the free slots), names the max it sent in the error, and gives back the
// excess in Nacks no larger than the broker accepts.
func TestConsumeOversizeBeyondMaxFetch(t *testing.T) {
	// 1200 is above the max but within the 1500 free slots: before the fix
	// it was accepted; 2500 is above both.
	for _, sent := range []int{1200, 2500} {
		t.Run(fmt.Sprint(sent), func(t *testing.T) { consumeOversize(t, sent) })
	}
}

func consumeOversize(t *testing.T, sent int) {
	const maxFetch = 1000
	type summary struct {
		fetchMax uint32
		acks     int
		nacks    []int // items per Nack
	}
	got := make(chan summary, 1)
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		var s summary
		defer func() { got <- s; drain(conn) }()
		req := readRequest(t, conn)
		s.fetchMax = req.GetFetch().GetMax()
		ds := make([]*goiv1.Delivery, sent)
		for i := range ds {
			ds[i] = &goiv1.Delivery{Topic: "t", Offset: int64(i + 1), DeliveryCount: 1}
		}
		writeFrame(t, conn, &goiv1.Frame{RequestId: req.GetRequestId(), Body: &goiv1.Frame_FetchResult{FetchResult: &goiv1.FetchResult{Deliveries: ds}}})
		nacked := 0
		for s.acks < maxFetch || nacked < sent-maxFetch {
			r := readRequest(t, conn)
			switch {
			case r == nil:
				return
			case r.GetAck() != nil:
				s.acks += len(r.GetAck().GetItems())
				writeFrame(t, conn, &goiv1.Frame{RequestId: r.GetRequestId(), Body: &goiv1.Frame_AckResult{AckResult: &goiv1.AckResult{}}})
			case r.GetNack() != nil:
				n := len(r.GetNack().GetItems())
				s.nacks = append(s.nacks, n)
				nacked += n
				writeFrame(t, conn, &goiv1.Frame{RequestId: r.GetRequestId(), Body: &goiv1.Frame_NackResult{NackResult: &goiv1.NackResult{}}})
			case r.GetFetch() != nil:
				t.Errorf("a second fetch before the excess was given back: %v", r)
				return
			}
		}
	})
	c := dial(t, f.url)
	err := c.Consume(testCtx(t), "t", "g", func(context.Context, Delivery) error { return nil },
		ConsumeOptions{Concurrency: 1500, Wait: time.Second})
	if !errors.Is(err, ErrProtocol) || !strings.Contains(err.Error(), fmt.Sprintf("returned %d deliveries for max 1000", sent)) {
		t.Fatalf("Consume = %v, want ErrProtocol naming max 1000", err)
	}
	var s summary
	select {
	case s = <-got:
	case <-time.After(20 * time.Second):
		t.Fatal("the fake server didn't see every ack and nack")
	}
	if s.fetchMax != maxFetch {
		t.Errorf("fetch max = %d, want %d", s.fetchMax, maxFetch)
	}
	if s.acks != maxFetch {
		t.Errorf("acked %d deliveries, want %d (one per handler slot up to the max)", s.acks, maxFetch)
	}
	total := 0
	for _, n := range s.nacks {
		if n > maxFetch {
			t.Errorf("a give-back Nack carried %d items, above the limit %d", n, maxFetch)
		}
		total += n
	}
	if total != sent-maxFetch {
		t.Errorf("gave back %d deliveries in %v, want %d", total, s.nacks, sent-maxFetch)
	}
}
