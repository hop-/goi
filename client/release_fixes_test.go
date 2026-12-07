package client

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	goiv1 "github.com/hop-/goi/api/goi/v1"
	"github.com/hop-/goi/internal/wire"
)

// Plan 020 set 2: the client's R-38 bookkeeping is bounded (F-010), a
// late answer is given back whenever the connection can still write and
// logged otherwise (F-021), and Shutdown reports only its own close errors
// (F-020).
//
// Not covered by a test here, with the reason:
//   - F-010's readLoop formatting with a nil cause: every path that ends
//     the reader sets a cause, so the nil case can't be reached.
//   - F-022 (Dial waits for the stream close it started when ctx ends in
//     the handshake): the stream is made inside Dial (dialStream) with no
//     seam, and a TCP close is immediate; a QUIC teardown that outlives
//     Dial ends shortly after anyway, so nothing a test can observe tells
//     the old order from the new one. TestDialHandshakeCtxEnds covers the
//     error Dial returns on that path.

// F-010: an abandoned fetch's entry is forgotten once the fetch's wait plus
// the grace has passed, even when the server never answers it; Close then
// isn't held by it.
func TestF010AbandonedEntryExpires(t *testing.T) {
	fetched := make(chan struct{})
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		if readRequest(t, conn) == nil {
			return
		}
		close(fetched)
		drain(conn) // never answers the fetch; ends on the half-close
	})
	c := dial(t, f.url)
	c.locked(func() { c.lateGrace = 50 * time.Millisecond })
	ctx, cancel := context.WithCancel(testCtx(t))
	go func() {
		<-fetched
		cancel()
	}()
	// The entry lives for the wait plus the 50 ms grace: a 3 s wait leaves
	// the check below seconds of headroom (020 F-012).
	if _, err := c.Fetch(ctx, "t", "g", FetchOptions{Wait: 3 * time.Second}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Fetch = %v", err)
	}
	var n int
	c.locked(func() { n = len(c.abandoned) })
	if n != 1 {
		t.Fatalf("abandoned entries right after the give-up = %d, want 1", n)
	}
	waitFor(t, "the abandoned entry to expire", func() bool {
		c.locked(func() { n = len(c.abandoned) })
		return n == 0
	})
	if err := c.Close(); err != nil {
		t.Errorf("Close = %v", err)
	}
}

// F-010: an answer that arrives before the expiry stops the entry's
// timer and is given back as before; the timer firing later finds nothing.
func TestF010AnswerBeforeExpiryStopsTimer(t *testing.T) {
	nack := make(chan *goiv1.Nack, 1)
	answerNow := make(chan struct{})
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		req := readRequest(t, conn)
		if req == nil {
			return
		}
		if readUntil(t, conn, func(f *goiv1.Frame) bool { return f.GetCancel() != nil }) == nil {
			return
		}
		<-answerNow // the test has the entry's timer in hand
		writeFrame(t, conn, &goiv1.Frame{RequestId: req.GetRequestId(), Body: &goiv1.Frame_FetchResult{FetchResult: &goiv1.FetchResult{
			Deliveries: []*goiv1.Delivery{{Topic: "t", Offset: 3, DeliveryCount: 1}},
		}}})
		nr := readUntil(t, conn, func(f *goiv1.Frame) bool { return f.GetNack() != nil })
		if nr == nil {
			return
		}
		nack <- nr.GetNack()
		writeFrame(t, conn, &goiv1.Frame{RequestId: nr.GetRequestId(), Body: &goiv1.Frame_NackResult{NackResult: &goiv1.NackResult{Nacked: []int64{3}}}})
		drain(conn)
	})
	c := dial(t, f.url)
	ctx2, cancel2 := context.WithCancel(testCtx(t))
	defer cancel2()
	go func() {
		// Give up once the request is on the wire.
		defer cancel2()
		if f.nextOnWire() == nil {
			t.Error("the fetch never reached the server")
		}
	}()
	if _, err := c.Fetch(ctx2, "t", "g", FetchOptions{Wait: 10 * time.Second}); !errors.Is(err, context.Canceled) {
		close(answerNow)
		t.Fatalf("Fetch = %v", err)
	}
	expiry := abandonedTimer(t, c)
	close(answerNow)
	select {
	case n := <-nack:
		if len(n.GetItems()) != 1 || n.GetItems()[0].GetOffset() != 3 {
			t.Errorf("release Nack = %v", n)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the late answer was not given back")
	}
	var n int
	c.locked(func() { n = len(c.abandoned) })
	if n != 0 {
		t.Errorf("abandoned entries after the answer = %d, want 0", n)
	}
	// The timer is 10 s + 30 s from firing, so a false Stop means the
	// answer stopped it (020 F-013).
	if expiry.Stop() {
		t.Error("the entry's expiry timer was still running after the answer")
	}
}

// abandonedTimer returns the expiry timer of the client's one abandoned
// fetch entry.
func abandonedTimer(t *testing.T, c *Client) *time.Timer {
	t.Helper()
	var timers []*time.Timer
	c.locked(func() {
		for _, lf := range c.abandoned {
			timers = append(timers, lf.expiry)
		}
	})
	if len(timers) != 1 {
		t.Fatalf("abandoned entries = %d, want 1", len(timers))
	}
	return timers[0]
}

// F-010 (020 F-013): a connection that ends stops every abandoned entry's
// expiry timer and drops the entries.
func TestF010FailStopsExpiryTimers(t *testing.T) {
	dropNow := make(chan struct{})
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		if readRequest(t, conn) == nil {
			return
		}
		<-dropNow // never answers; returning closes the connection
	})
	c := dial(t, f.url)
	ctx, cancel := context.WithCancel(testCtx(t))
	go func() {
		defer cancel()
		if f.nextOnWire() == nil {
			t.Error("the fetch never reached the server")
		}
	}()
	if _, err := c.Fetch(ctx, "t", "g", FetchOptions{Wait: 10 * time.Second}); !errors.Is(err, context.Canceled) {
		close(dropNow)
		t.Fatalf("Fetch = %v", err)
	}
	expiry := abandonedTimer(t, c)
	close(dropNow)
	select {
	case <-c.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the connection didn't end after the server dropped it")
	}
	if expiry.Stop() { // 10 s + 30 s from firing: false means fail stopped it
		t.Error("the expiry timer was still running after the connection ended")
	}
	c.locked(func() {
		if len(c.abandoned) != 0 {
			t.Errorf("abandoned entries after the connection ended = %d, want 0", len(c.abandoned))
		}
	})
}

// F-010 (020 F-013): an entry that expires while Shutdown waits for it
// releases the half-close itself. The releaseGrace timer is stopped once
// armed, so only the expiry can end the wait; the expiry is then fired at
// once (Reset(0)) instead of after the fetch's wait. The grace is real
// time (500 ms): the poll stops it within milliseconds, so only a stall of
// half a second between Shutdown arming it and the poll could let it fire
// first, and the graceOver check would then report that.
func TestF010ExpiryDuringShutdownReleasesHalfClose(t *testing.T) {
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		if readRequest(t, conn) == nil {
			return
		}
		drain(conn) // never answers; ends on the half-close
	})
	c := dial(t, f.url)
	ctx, cancel := context.WithCancel(testCtx(t))
	go func() {
		defer cancel()
		if f.nextOnWire() == nil {
			t.Error("the fetch never reached the server")
		}
	}()
	if _, err := c.Fetch(ctx, "t", "g", FetchOptions{Wait: 10 * time.Second}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Fetch = %v", err)
	}
	expiry := abandonedTimer(t, c)
	sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer scancel()
	res := make(chan error, 1)
	go func() { res <- c.Shutdown(sctx) }()
	waitFor(t, "Shutdown to arm its grace", func() bool {
		var armed bool
		c.locked(func() {
			if c.grace != nil {
				armed = true
				c.grace.Stop()
			}
		})
		return armed
	})
	c.locked(func() {
		if c.halfClosed {
			t.Error("Shutdown half-closed while an abandoned entry was waiting")
		}
	})
	expiry.Reset(0)
	if err := <-res; err != nil {
		t.Errorf("Shutdown = %v, want nil: the expiry should release the half-close", err)
	}
	c.locked(func() {
		if c.graceOver {
			t.Error("the grace ended the wait, not the expiry")
		}
	})
}

// F-021: in abandon's race path (the answer left pending just as the
// caller gave up), the answer holds Shutdown's half-close until abandon
// has registered its give-back, so the Nack reaches the server before the
// half-close. Deterministic: the answer is delivered, Shutdown starts, and
// only then does the caller give up.
func TestF021RaceAnswerHoldsHalfClose(t *testing.T) {
	nack := make(chan *goiv1.Nack, 1)
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		// The Nack must come before the half-close (EOF).
		nr := readUntil(t, conn, func(f *goiv1.Frame) bool { return f.GetNack() != nil })
		if nr == nil {
			t.Error("the half-close came before the give-back Nack")
			return
		}
		nack <- nr.GetNack()
		writeFrame(t, conn, &goiv1.Frame{RequestId: nr.GetRequestId(), Body: &goiv1.Frame_NackResult{NackResult: &goiv1.NackResult{Nacked: []int64{5}}}})
		drain(conn)
	})
	c := dial(t, f.url)
	fetch := &goiv1.Frame{Body: &goiv1.Frame_Fetch{Fetch: &goiv1.Fetch{Topic: "t", Group: "g"}}}
	var ch chan result
	c.locked(func() { ch = c.registerLocked(fetch) })
	c.handOffDone() // as if the writer took it
	id := fetch.GetRequestId()
	c.answer(id, result{f: &goiv1.Frame{RequestId: id, Body: &goiv1.Frame_FetchResult{FetchResult: &goiv1.FetchResult{
		Deliveries: []*goiv1.Delivery{{Topic: "t", Offset: 5, DeliveryCount: 1}},
	}}}})

	res := make(chan error, 1)
	go func() { res <- c.Shutdown(testCtx(t)) }()
	waitFor(t, "Shutdown to start", func() bool {
		var closing bool
		c.locked(func() { closing = c.closing })
		return closing
	})
	var halfClosed bool
	c.locked(func() { halfClosed = c.halfClosed })
	if halfClosed {
		t.Fatal("Shutdown half-closed while an answer with deliveries was not yet taken")
	}
	c.abandon(id, fetch, ch) // the caller gives up: the answer is already here
	if err := <-res; err != nil {
		t.Errorf("Shutdown = %v", err)
	}
	select {
	case n := <-nack:
		if n.GetTopic() != "t" || n.GetGroup() != "g" || len(n.GetItems()) != 1 || n.GetItems()[0].GetOffset() != 5 {
			t.Errorf("release Nack = %v", n)
		}
	default:
		t.Fatal("no give-back Nack before Shutdown returned")
	}
	c.locked(func() {
		if c.receiving != 0 {
			t.Errorf("receiving = %d after the answer was taken, want 0", c.receiving)
		}
	})
}

// F-021: an answer taken by its own call (the usual case) releases the
// hold, so Shutdown isn't held by a fetch that completed normally.
func TestF021TakenAnswerReleasesHold(t *testing.T) {
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		req := readRequest(t, conn)
		if req == nil {
			return
		}
		writeFrame(t, conn, &goiv1.Frame{RequestId: req.GetRequestId(), Body: &goiv1.Frame_FetchResult{FetchResult: &goiv1.FetchResult{
			Deliveries: []*goiv1.Delivery{{Topic: "t", Offset: 1, DeliveryCount: 1}},
		}}})
		drain(conn)
	})
	c := dial(t, f.url)
	ds, err := c.Fetch(testCtx(t), "t", "g", FetchOptions{})
	if err != nil || len(ds) != 1 {
		t.Fatalf("Fetch = %v, %v", ds, err)
	}
	c.locked(func() {
		if c.receiving != 0 {
			t.Errorf("receiving = %d after Fetch returned, want 0", c.receiving)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Shutdown(ctx); err != nil {
		t.Errorf("Shutdown = %v, want nil (nothing should hold the half-close)", err)
	}
}

// logRecorder is a slog.Handler that keeps every record.
type logRecorder struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *logRecorder) Enabled(context.Context, slog.Level) bool { return true }

func (h *logRecorder) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, r.Clone())
	return nil
}

func (h *logRecorder) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *logRecorder) WithGroup(string) slog.Handler      { return h }

func (h *logRecorder) take() []slog.Record {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.records
}

// F-021: an abandoned fetch answered after Shutdown's half-close (the
// grace passed: the server ignored the Cancel) can't be given back; the
// client logs it (WithLogger), with the topic, group and count, and sends
// nothing more. This is also 019 F-023's answer after releaseGrace: once
// the grace ends, Shutdown half-closes, so a later answer always meets a
// half-closed connection.
func TestF021AnswerAfterHalfCloseLogged(t *testing.T) {
	listed := make(chan struct{})
	afterEOF := make(chan *goiv1.Frame, 1) // a frame between the ListTopics and the half-close
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		fetch := readRequest(t, conn)
		if fetch == nil {
			return
		}
		// The Cancel and the ListTopics come in either order: the writer
		// picks among ready frames at random.
		var list *goiv1.Frame
		for cancelled := false; !cancelled || list == nil; {
			fr := readRequest(t, conn)
			switch {
			case fr == nil:
				return
			case fr.GetCancel() != nil:
				cancelled = true
			case fr.GetListTopics() != nil:
				list = fr
			}
		}
		close(listed)
		// Ignore the Cancel: answer only after the client's half-close
		// (EOF). Nothing but keepalive pings may come before it.
		for {
			fr, err := wire.ReadFrame(conn, fakeMaxFrame)
			if err != nil {
				break
			}
			if fr.GetPing() == nil {
				select {
				case afterEOF <- fr:
				default:
				}
			}
		}
		writeFrame(t, conn, &goiv1.Frame{RequestId: fetch.GetRequestId(), Body: &goiv1.Frame_FetchResult{FetchResult: &goiv1.FetchResult{
			Deliveries: []*goiv1.Delivery{{Topic: "t", Offset: 7, DeliveryCount: 1}, {Topic: "t", Offset: 8, DeliveryCount: 1}},
		}}})
		writeFrame(t, conn, &goiv1.Frame{RequestId: list.GetRequestId(), Body: &goiv1.Frame_TopicList{TopicList: &goiv1.TopicList{}}})
	})
	logs := &logRecorder{}
	c := dial(t, f.url, WithLogger(slog.New(logs)))
	ctx, cancel := context.WithCancel(testCtx(t))
	go func() {
		defer cancel()
		if f.nextOnWire() == nil { // the fetch is on the wire
			t.Error("the fetch never reached the server")
		}
	}()
	if _, err := c.Fetch(ctx, "t", "g", FetchOptions{Wait: 20 * time.Second}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Fetch = %v", err)
	}
	listRes := make(chan error, 1)
	go func() {
		_, err := c.ListTopics(testCtx(t))
		listRes <- err
	}()
	select { // a call is outstanding, so Shutdown waits past its half-close
	case <-listed:
	case <-time.After(10 * time.Second):
		t.Fatal("the server didn't get the Cancel and the ListTopics")
	}
	if err := c.Shutdown(testCtx(t)); err != nil {
		t.Errorf("Shutdown = %v", err)
	}
	if err := <-listRes; err != nil {
		t.Errorf("ListTopics = %v", err)
	}
	select {
	case fr := <-afterEOF:
		t.Errorf("frame sent while the fetch was unanswered (before the half-close): %v", fr)
	default:
	}
	var warned []slog.Record
	for _, r := range logs.take() {
		if r.Level == slog.LevelWarn {
			warned = append(warned, r)
		}
	}
	if len(warned) != 1 {
		t.Fatalf("Warn records = %d, want 1: %v", len(warned), warned)
	}
	attrs := map[string]string{}
	warned[0].Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})
	if attrs["topic"] != "t" || attrs["group"] != "g" || attrs["deliveries"] != "2" {
		t.Errorf("Warn attrs = %v, want topic t, group g, deliveries 2", attrs)
	}
}

// halfCloseErrStream is a client stream over net.Pipe whose CloseWrite
// fails with cwErr, as a TLS close_notify to a peer that has left does,
// and whose Close returns closeErr.
type halfCloseErrStream struct {
	net.Conn
	cwErr, closeErr error
}

func (s *halfCloseErrStream) CloseWrite() error { return s.cwErr }

func (s *halfCloseErrStream) Close() error {
	_ = s.Conn.Close()
	return s.closeErr
}

// F-020: when the half-close's close_notify failed, Close returns that
// same failure again (crypto/tls keeps it); it isn't Shutdown's error. A
// different close error still is.
func TestF020CloseNotifyFailureAfterHalfClose(t *testing.T) {
	notify := errors.New("tls: close_notify: broken pipe")
	other := errors.New("close: bad file descriptor")
	for _, tc := range []struct {
		name     string
		closeErr error
		want     error
	}{
		{"same failure ignored", fmt.Errorf("tls: failed to send closeNotify alert (but connection was closed anyway): %w", notify), nil},
		{"other error reported", other, other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs, ss := net.Pipe()
			defer ss.Close()
			go drain(ss)
			c := newClient(&halfCloseErrStream{Conn: cs, cwErr: notify, closeErr: tc.closeErr}, &goiv1.Welcome{IdleTimeoutMs: 60000}, nil)
			err := c.Close()
			if tc.want == nil && err != nil {
				t.Errorf("Close = %v, want nil", err)
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Errorf("Close = %v, want %v", err, tc.want)
			}
		})
	}
}
