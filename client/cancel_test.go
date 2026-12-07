package client

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	goiv1 "github.com/hop-/goi/api/goi/v1"
)

// readUntil reads frames from the client until one matches, skipping
// keepalive pings and others; nil when the connection ends first. The
// client's writer picks among ready frames at random, so a Cancel may
// follow a request sent after it: a script that reads a Cancel and then
// another request must accept either order (020 F-014), or, as every
// script here does, wait for a request that only exists after the frame
// it read (a give-back Nack follows the answer the script wrote).
func readUntil(t *testing.T, conn net.Conn, match func(*goiv1.Frame) bool) *goiv1.Frame {
	t.Helper()
	for {
		f := readFrame(t, conn)
		if f == nil || match(f) {
			return f
		}
	}
}

// hourAckWait is an ack wait far beyond any test step, so a delivery left
// pending until its ack wait can't be fetched again within the test.
func hourAckWait(t *testing.T, c *Client, topic string) {
	t.Helper()
	ackWait := time.Hour
	if _, err := c.CreateTopic(testCtx(t), topic, TopicSettingsUpdate{AckWait: &ackWait}); err != nil {
		t.Fatal(err)
	}
}

// The scripted-server R-38 tests below (late release, the abandon race,
// request-0 errors, the Cancel flush) and the release tests in
// close_test.go and release_fixes_test.go run over TCP only. They are
// transport-independent: the client's R-38 bookkeeping (abandon, the
// abandoned map, releaseLocked, the writer's Cancel queue) sits above the
// stream interface in dial.go, which QUIC, TLS and TCP all implement with
// the same framing, so a scripted TLS or QUIC peer would exercise the same
// code. TestR38FetchCancelEndToEnd and TestR38LateReleaseEndToEnd run on
// every transport against a real server (019 F-014).

// R-38 end to end, over TCP, TLS and QUIC: a Fetch whose ctx ends during a
// long poll tells the server, so a message published afterwards is not
// stranded pending until its ack wait: another consumer gets it at once.
func TestR38FetchCancelEndToEnd(t *testing.T) {
	for _, tr := range transports(t) {
		t.Run(tr.name, func(t *testing.T) {
			c := dial(t, tr.url, tr.opts...)
			other := dial(t, tr.url, tr.opts...)
			topic := "t-" + tr.name // tls and quic share a server
			hourAckWait(t, c, topic)
			ctx, cancel := context.WithTimeout(testCtx(t), 300*time.Millisecond)
			defer cancel()
			start := time.Now()
			_, err := c.Fetch(ctx, topic, "g", FetchOptions{Wait: 20 * time.Second})
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Fetch = %v, want the deadline", err)
			}
			if d := time.Since(start); d > 10*time.Second {
				t.Fatalf("Fetch took %s", d)
			}
			if _, err := other.Publish(testCtx(t), topic, Message{Payload: []byte("x")}); err != nil {
				t.Fatal(err)
			}
			ds, err := other.Fetch(testCtx(t), topic, "g", FetchOptions{Wait: 10 * time.Second})
			if err != nil || len(ds) != 1 {
				t.Fatalf("other consumer: %+v %v (the message stayed pending)", ds, err)
			}
			if err := ds[0].Ack(testCtx(t)); err != nil {
				t.Errorf("ack: %v", err)
			}
		})
	}
}

// R-38 end to end, over TCP, TLS and QUIC: a fetch whose caller gives up
// after the server answered it with a delivery (the late answer) has the
// delivery given back by the client: another consumer gets it at once,
// despite an hour's ack wait (019 F-014).
func TestR38LateReleaseEndToEnd(t *testing.T) {
	for _, tr := range transports(t) {
		t.Run(tr.name, func(t *testing.T) {
			c := dial(t, tr.url, tr.opts...)
			other := dial(t, tr.url, tr.opts...)
			topic := "late-" + tr.name // tls and quic share a server
			hourAckWait(t, c, topic)
			if _, err := c.Publish(testCtx(t), topic, Message{Payload: []byte("x")}); err != nil {
				t.Fatal(err)
			}
			// Send the fetch as Fetch does, and give up on it only once its
			// answer has arrived but before the call took it: the server
			// is done with the request (no Cancel can release it there), so
			// only the client's give-back can make the delivery available.
			fetch := &goiv1.Frame{Body: &goiv1.Frame_Fetch{Fetch: &goiv1.Fetch{Topic: topic, Group: "g", Max: 1}}}
			var ch chan result
			c.locked(func() { ch = c.registerLocked(fetch) })
			c.out <- fetch
			c.handOffDone()
			waitFor(t, "the fetch's answer", func() bool {
				var answered bool
				c.locked(func() { _, pending := c.pending[fetch.GetRequestId()]; answered = !pending })
				return answered
			})
			c.abandon(fetch.GetRequestId(), fetch, ch)

			ds, err := other.Fetch(testCtx(t), topic, "g", FetchOptions{Wait: 10 * time.Second})
			if err != nil || len(ds) != 1 {
				t.Fatalf("other consumer: %+v %v (the delivery wasn't given back)", ds, err)
			}
			// The client's give-back is a Nack naming attempt 1, so this is
			// attempt 2; a server-side release (R-38's Cancel) would have
			// restored attempt 1 instead.
			if ds[0].DeliveryCount != 2 {
				t.Errorf("delivery_count after the give-back = %d, want 2 (the client's Nack)", ds[0].DeliveryCount)
			}
			if err := ds[0].Ack(testCtx(t)); err != nil {
				t.Errorf("ack: %v", err)
			}
		})
	}
}

// R-38: Consume stopping during a long poll leaves nothing pending until
// the ack wait.
func TestR38ConsumeStopDuringLongPoll(t *testing.T) {
	srv := startServer(t, false, nil)
	c := dial(t, srv.urls["tcp"])
	hourAckWait(t, c, "t")
	ctx, cancel := context.WithTimeout(testCtx(t), 300*time.Millisecond)
	defer cancel()
	handled := atomic.Int32{}
	if err := c.Consume(ctx, "t", "g", func(context.Context, Delivery) error { handled.Add(1); return nil }, ConsumeOptions{Wait: 20 * time.Second}); err != nil {
		t.Fatalf("Consume = %v", err)
	}
	other := dial(t, srv.urls["tcp"])
	if _, err := other.Publish(testCtx(t), "t", Message{Payload: []byte("x")}); err != nil {
		t.Fatal(err)
	}
	ds, err := other.Fetch(testCtx(t), "t", "g", FetchOptions{Wait: 10 * time.Second})
	if err != nil || len(ds) != 1 {
		t.Fatalf("after Consume stopped: %+v %v", ds, err)
	}
	if handled.Load() != 0 {
		t.Errorf("handler ran %d times", handled.Load())
	}
}

// R-38: the client sends Cancel{request_id} for an abandoned request, and
// gives back a FetchResult that arrives anyway with a Nack (delay 0)
// naming each delivery's attempt.
func TestR38LateFetchResultReleased(t *testing.T) {
	fetched := make(chan struct{})
	nack := make(chan *goiv1.Nack, 1)
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		req := readRequest(t, conn)
		if req.GetFetch() == nil {
			t.Errorf("first request = %v", req)
			return
		}
		close(fetched)
		cf := readUntil(t, conn, func(f *goiv1.Frame) bool { return f.GetCancel() != nil })
		if cf == nil {
			return
		}
		if cf.GetRequestId() != 0 || cf.GetCancel().GetRequestId() != req.GetRequestId() {
			t.Errorf("Cancel frame = %v, want request_id 0 naming %d", cf, req.GetRequestId())
		}
		// The answer was already on its way.
		writeFrame(t, conn, &goiv1.Frame{RequestId: req.GetRequestId(), Body: &goiv1.Frame_FetchResult{FetchResult: &goiv1.FetchResult{
			Deliveries: []*goiv1.Delivery{{Topic: "t", Offset: 5, DeliveryCount: 3}, {Topic: "t", Offset: 6, DeliveryCount: 1}},
		}}})
		nr := readUntil(t, conn, func(f *goiv1.Frame) bool { return f.GetNack() != nil })
		if nr == nil {
			return
		}
		nack <- nr.GetNack()
		writeFrame(t, conn, &goiv1.Frame{RequestId: nr.GetRequestId(), Body: &goiv1.Frame_NackResult{NackResult: &goiv1.NackResult{Nacked: []int64{5, 6}}}})
		drain(conn)
	})
	c := dial(t, f.url)
	ctx, cancel := context.WithCancel(testCtx(t))
	go func() {
		<-fetched
		cancel()
	}()
	if _, err := c.Fetch(ctx, "t", "g", FetchOptions{Max: 2, Wait: 20 * time.Second}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Fetch = %v", err)
	}
	select {
	case n := <-nack:
		want := []*goiv1.AckItem{{Offset: 5, DeliveryCount: 3}, {Offset: 6, DeliveryCount: 1}}
		if n.GetTopic() != "t" || n.GetGroup() != "g" || n.GetDelayMs() != 0 || n.GetDeadLetter() ||
			!slices.EqualFunc(n.GetItems(), want, func(a, b *goiv1.AckItem) bool {
				return a.GetOffset() == b.GetOffset() && a.GetDeliveryCount() == b.GetDeliveryCount()
			}) {
			t.Errorf("release Nack = %v", n)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no release Nack")
	}
}

// R-38: an answer that already left the pending map when the call gave up
// (the abandon/answer race) is still released once it lands.
func TestR38AbandonRacesAnswer(t *testing.T) {
	nack := make(chan *goiv1.Nack, 1)
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		nr := readUntil(t, conn, func(f *goiv1.Frame) bool { return f.GetNack() != nil || f.GetCancel() != nil })
		if nr == nil {
			return
		}
		if nr.GetCancel() != nil {
			t.Errorf("Cancel sent for a request already answered: %v", nr)
			return
		}
		nack <- nr.GetNack()
		writeFrame(t, conn, &goiv1.Frame{RequestId: nr.GetRequestId(), Body: &goiv1.Frame_NackResult{NackResult: &goiv1.NackResult{}}})
		drain(conn)
	})
	c := dial(t, f.url)
	// The answer removed the request from pending (as answer does, which
	// also counts an answer with deliveries in receiving until its call
	// takes it, F-021) and its send on the result channel is still to come.
	// The channel is unbuffered, so the send completes only when abandon
	// receives it: abandon must wait for the racing answer, with no sleep
	// to order the two (019 F-032).
	ch := make(chan result)
	c.locked(func() { c.receiving++ })
	go func() {
		ch <- result{f: &goiv1.Frame{Body: &goiv1.Frame_FetchResult{FetchResult: &goiv1.FetchResult{
			Deliveries: []*goiv1.Delivery{{Offset: 1, DeliveryCount: 2}},
		}}}}
	}()
	c.abandon(42, &goiv1.Frame{Body: &goiv1.Frame_Fetch{Fetch: &goiv1.Fetch{Topic: "t", Group: "g"}}}, ch)
	select {
	case n := <-nack:
		if n.GetTopic() != "t" || n.GetGroup() != "g" || len(n.GetItems()) != 1 || n.GetItems()[0].GetDeliveryCount() != 2 {
			t.Errorf("release Nack = %v", n)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the racing answer was not released")
	}
	// abandon took the answer, so nothing holds the half-close.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Shutdown(ctx); err != nil {
		t.Errorf("Shutdown = %v, want nil", err)
	}
}

// R-38: an older server rejects Cancel with an Error for request 0 and
// carries on; the client ignores it, and later calls work.
func TestR38RequestZeroErrorIgnored(t *testing.T) {
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		for range 2 {
			req := readRequest(t, conn)
			if req == nil {
				return
			}
			writeFrame(t, conn, &goiv1.Frame{Body: &goiv1.Frame_Error{Error: &goiv1.Error{
				Code: goiv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT, Message: `session: frame body "unknown" is not a request`,
			}}})
			writeFrame(t, conn, emptyAnswer(req))
		}
		drain(conn)
	})
	c := dial(t, f.url)
	for i := range 2 {
		if err := c.DeleteTopic(testCtx(t), "t"); err != nil {
			t.Fatalf("call %d after a request-0 error: %v", i, err)
		}
	}
}

// A request-0 Error that is the last frame before the server closes is
// part of the connection's end cause.
func TestRequestZeroErrorBeforeClose(t *testing.T) {
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		if readRequest(t, conn) == nil {
			return
		}
		writeFrame(t, conn, &goiv1.Frame{Body: &goiv1.Frame_Error{Error: &goiv1.Error{
			Code: goiv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT, Message: "bad frame",
		}}})
	})
	c := dial(t, f.url)
	err := c.DeleteTopic(testCtx(t), "t")
	if !errors.Is(err, ErrUnavailable) || !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("DeleteTopic = %v, want unavailable carrying the server's invalid_argument", err)
	}
	select {
	case <-c.Done():
	case <-time.After(10 * time.Second):
		t.Error("Done not closed after the connection ended")
	}
}

// R-38: a Cancel queued just before Shutdown still reaches the server
// before the half-close.
func TestR38CancelFlushedBeforeShutdown(t *testing.T) {
	fetched := make(chan struct{})
	sawCancel := make(chan bool, 1)
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		req := readRequest(t, conn)
		if req == nil {
			return
		}
		close(fetched)
		cf := readUntil(t, conn, func(f *goiv1.Frame) bool { return f.GetCancel() != nil })
		sawCancel <- cf != nil && cf.GetCancel().GetRequestId() == req.GetRequestId()
		drain(conn)
	})
	c := dial(t, f.url)
	ctx, cancel := context.WithCancel(testCtx(t))
	go func() {
		<-fetched
		cancel()
	}()
	_, _ = c.Fetch(ctx, "t", "g", FetchOptions{Wait: 20 * time.Second})
	if err := c.Shutdown(testCtx(t)); err != nil {
		t.Errorf("Shutdown = %v", err)
	}
	if !<-sawCancel {
		t.Error("the Cancel did not reach the server")
	}
}

// R-39: MaxBytes reaches the wire on Fetch, Peek and Consume; a negative
// value is invalid_argument before anything is sent.
func TestR39MaxBytesOptions(t *testing.T) {
	ctx := testCtx(t)
	got := make(chan uint64, 3)
	consumeFetched := make(chan struct{})
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		for i := range 3 {
			req := readRequest(t, conn)
			if req == nil {
				return
			}
			switch {
			case req.GetFetch() != nil:
				got <- req.GetFetch().GetMaxBytes()
				writeFrame(t, conn, &goiv1.Frame{RequestId: req.GetRequestId(), Body: &goiv1.Frame_FetchResult{FetchResult: &goiv1.FetchResult{}}})
			case req.GetPeek() != nil:
				got <- req.GetPeek().GetMaxBytes()
				writeFrame(t, conn, &goiv1.Frame{RequestId: req.GetRequestId(), Body: &goiv1.Frame_PeekResult{PeekResult: &goiv1.PeekResult{}}})
			}
			if i == 2 {
				close(consumeFetched)
			}
		}
		drain(conn)
	})
	c := dial(t, f.url)
	if _, err := c.Fetch(ctx, "t", "g", FetchOptions{MaxBytes: -1}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("Fetch(-1) = %v", err)
	}
	if _, err := c.Peek(ctx, "t", PeekOptions{MaxBytes: -1}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("Peek(-1) = %v", err)
	}
	if _, err := c.Fetch(ctx, "t", "g", FetchOptions{MaxBytes: 11}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Peek(ctx, "t", PeekOptions{MaxBytes: 12}); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(ctx)
	go func() {
		<-consumeFetched
		cancel()
	}()
	if err := c.Consume(cctx, "t", "g", func(context.Context, Delivery) error { return nil }, ConsumeOptions{MaxBytes: 13, Wait: time.Second}); err != nil {
		t.Errorf("Consume = %v", err)
	}
	for _, want := range []uint64{11, 12, 13} {
		if g := <-got; g != want {
			t.Errorf("max_bytes on the wire = %d, want %d", g, want)
		}
	}
}

// R-39 against a real server: the bound applies to Fetch and Peek.
func TestR39MaxBytesBoundsResults(t *testing.T) {
	srv := startServer(t, false, nil)
	c := dial(t, srv.urls["tcp"])
	ctx := testCtx(t)
	if _, err := c.Publish(ctx, "t", Message{Payload: []byte("aaaa")}, Message{Payload: []byte("bbbb")}, Message{Payload: []byte("cccc")}); err != nil {
		t.Fatal(err)
	}
	ms, err := c.Peek(ctx, "t", PeekOptions{Max: 10, MaxBytes: 9})
	if err != nil || len(ms) != 2 {
		t.Errorf("Peek MaxBytes 9 = %d messages, %v", len(ms), err)
	}
	ds, err := c.Fetch(ctx, "t", "g", FetchOptions{Max: 10, MaxBytes: 1})
	if err != nil || len(ds) != 1 {
		t.Errorf("Fetch MaxBytes 1 = %d deliveries, %v", len(ds), err)
	}
}
