package server

import (
	"bytes"
	"context"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	goiv1 "github.com/hop-/goi/api/goi/v1"
	"github.com/hop-/goi/internal/broker"
)

func cancelFrame(id uint64) *goiv1.Frame {
	return &goiv1.Frame{Body: &goiv1.Frame_Cancel{Cancel: &goiv1.Cancel{RequestId: id}}}
}

func fetchFrame(id uint64, r *goiv1.Fetch) *goiv1.Frame {
	return &goiv1.Frame{RequestId: id, Body: &goiv1.Frame_Fetch{Fetch: r}}
}

// R-38: a Cancel frame ends a waiting Fetch, which answers cancelled and
// records no delivery; the message published afterwards goes to the next
// fetch as attempt 1. Over QUIC, TCP and TLS.
func TestR38CancelWaitingFetch(t *testing.T) {
	for _, tc := range transports() {
		t.Run(tc.name, func(t *testing.T) {
			b, clk := newClockBroker(t)
			srv := startServer(t, tc, newHandler(b))
			c := srv.connect(t, nil)
			ctx := context.Background()
			if _, err := b.CreateTopic(ctx, "t", broker.SettingsUpdate{}); err != nil {
				t.Fatal(err)
			}
			c.send(t, fetchFrame(1, &goiv1.Fetch{Topic: "t", Group: "g", WaitMs: 30000}))
			clk.WaitTimers(t, 1) // the broker has parked the fetch (019 F-014)
			c.send(t, cancelFrame(1))
			f := c.next(t) // the fake clock never moves: only the Cancel ends the wait
			if f.GetRequestId() != 1 {
				t.Fatalf("answer = %v", f)
			}
			wantErrCode(t, f, goiv1.ErrorCode_ERROR_CODE_CANCELLED)

			if _, err := b.Publish(ctx, "t", []broker.NewMessage{{Payload: []byte("x")}}); err != nil {
				t.Fatal(err)
			}
			f = c.call(t, 2, &goiv1.Frame{Body: &goiv1.Frame_Fetch{Fetch: &goiv1.Fetch{Topic: "t", Group: "g"}}})
			if ds := f.GetFetchResult().GetDeliveries(); len(ds) != 1 || ds[0].GetDeliveryCount() != 1 {
				t.Fatalf("fetch after cancel = %v", f)
			}
		})
	}
}

// R-38: Cancel is a control frame. Unknown, finished and zero request IDs
// are ignored and never answered; the session carries on.
func TestR38CancelUnknownIgnored(t *testing.T) {
	for _, tc := range transports() {
		t.Run(tc.name, func(t *testing.T) {
			srv := startServer(t, tc, newHandler(newBroker(t)))
			c := srv.connect(t, nil)
			c.call(t, 1, &goiv1.Frame{Body: &goiv1.Frame_ListTopics{ListTopics: &goiv1.ListTopics{}}})
			c.send(t, cancelFrame(1))  // finished
			c.send(t, cancelFrame(99)) // unknown
			c.send(t, cancelFrame(0))
			f := cancelFrame(2)
			f.RequestId = 7 // a non-zero frame request_id is not answered either
			c.send(t, f)
			c.send(t, &goiv1.Frame{Body: &goiv1.Frame_Ping{Ping: &goiv1.Ping{Nonce: 5}}})
			if got := c.next(t); got.GetPong().GetNonce() != 5 {
				t.Fatalf("first frame after the Cancels = %v, want the Pong", got)
			}
			c.call(t, 2, &goiv1.Frame{Body: &goiv1.Frame_ListTopics{ListTopics: &goiv1.ListTopics{}}})
		})
	}
}

// commitThenWait is a broker whose Fetch records its deliveries at once and
// then waits for the request's context to end before returning them: the
// store commit happened before the server saw the Cancel.
type commitThenWait struct {
	*broker.Broker
	fetched    chan struct{}
	releaseErr error
	mu         sync.Mutex
	released   [][]broker.AckItem
}

func (c *commitThenWait) Fetch(ctx context.Context, req broker.FetchRequest) ([]broker.Delivery, error) {
	ds, err := c.Broker.Fetch(context.WithoutCancel(ctx), req)
	close(c.fetched)
	<-ctx.Done()
	return ds, err
}

func (c *commitThenWait) ReleaseDeliveries(ctx context.Context, topic, group string, items []broker.AckItem) ([]int64, []int64, error) {
	c.mu.Lock()
	c.released = append(c.released, items)
	c.mu.Unlock()
	if c.releaseErr != nil {
		return nil, nil, c.releaseErr
	}
	return c.Broker.ReleaseDeliveries(ctx, topic, group, items)
}

// R-38: a Fetch cancelled after the broker recorded its deliveries releases
// them before answering cancelled, without using up an attempt.
func TestR38CancelAfterCommitReleases(t *testing.T) {
	for _, tc := range transports() {
		t.Run(tc.name, func(t *testing.T) {
			inner := newBroker(t)
			b := &commitThenWait{Broker: inner, fetched: make(chan struct{})}
			srv := startServer(t, tc, newHandler(b))
			c := srv.connect(t, nil)
			ctx := context.Background()
			if _, err := inner.Publish(ctx, "t", []broker.NewMessage{{Payload: []byte("a")}, {Payload: []byte("b")}}); err != nil {
				t.Fatal(err)
			}
			c.send(t, fetchFrame(1, &goiv1.Fetch{Topic: "t", Group: "g", Max: 2}))
			<-b.fetched
			if st, err := inner.GroupStats(ctx, "t", "g"); err != nil || st.Pending != 2 {
				t.Fatalf("before cancel: %+v %v", st, err)
			}
			c.send(t, cancelFrame(1))
			f := c.next(t)
			if f.GetRequestId() != 1 {
				t.Fatalf("answer = %v", f)
			}
			wantErrCode(t, f, goiv1.ErrorCode_ERROR_CODE_CANCELLED)
			b.mu.Lock()
			released := b.released
			b.mu.Unlock()
			if len(released) != 1 || !slices.Equal(released[0], []broker.AckItem{{Offset: 1, DeliveryCount: 1}, {Offset: 2, DeliveryCount: 1}}) {
				t.Fatalf("released = %v", released)
			}
			// Due now, and still attempt 1.
			ds, err := inner.Fetch(ctx, broker.FetchRequest{Topic: "t", Group: "g", Max: 10})
			if err != nil || len(ds) != 2 || ds[0].DeliveryCount != 1 || ds[1].DeliveryCount != 1 {
				t.Fatalf("refetch: %+v %v", ds, err)
			}
		})
	}
}

// A failed release is logged; the fetch still answers cancelled. One
// transport is enough: the release and its log happen in the session's
// request handling (requests.go), above the transport, which the other
// R-38 tests here run on every transport (019 F-014).
func TestR38ReleaseFailureLogged(t *testing.T) {
	inner := newBroker(t)
	b := &commitThenWait{Broker: inner, fetched: make(chan struct{}), releaseErr: broker.ErrUnavailable}
	var logs bytes.Buffer
	var lmu sync.Mutex
	h := newHandler(b)
	h.Log = slog.New(slog.NewTextHandler(lockedWriter{&lmu, &logs}, nil))
	srv := startServer(t, transports()[0], h)
	c := srv.connect(t, nil)
	if _, err := inner.Publish(context.Background(), "t", []broker.NewMessage{{Payload: []byte("a")}}); err != nil {
		t.Fatal(err)
	}
	c.send(t, fetchFrame(1, &goiv1.Fetch{Topic: "t", Group: "g"}))
	<-b.fetched
	c.send(t, cancelFrame(1))
	wantErrCode(t, c.next(t), goiv1.ErrorCode_ERROR_CODE_CANCELLED)
	lmu.Lock()
	defer lmu.Unlock()
	if !strings.Contains(logs.String(), "releasing a cancelled fetch's deliveries failed") {
		t.Errorf("logs = %q", logs.String())
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  *bytes.Buffer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// R-38: a request_id reused while the first request runs: Cancel ends the
// newer one, and the first request's end leaves the newer entry alone.
func TestR38TrackReusedID(t *testing.T) {
	s := &session{}
	ctx1, _, done1 := s.track(1, context.Background(), context.Background(), true)
	ctx2, poll2, done2 := s.track(1, context.Background(), context.Background(), true)
	defer done2()
	done1()
	if ctx1.Err() == nil {
		t.Error("done did not end the first request's context")
	}
	s.cancelRequest(1)
	if !cancelRequested(ctx2) {
		t.Errorf("Cancel did not reach the newer request: %v", context.Cause(ctx2))
	}
	select { // the poll context follows on its own goroutine (AfterFunc)
	case <-poll2.Done():
	case <-time.After(10 * time.Second):
		t.Error("the newer request's poll context did not end")
	}
	if cancelRequested(ctx1) {
		t.Error("the first request counts as cancelled by the client")
	}
}

// R-39 over the wire: Fetch and Peek honour max_bytes (min with
// MAX_FETCH_BYTES, at least one message); a value beyond int64 is the
// server's bound.
func TestR39MaxBytesOverTheWire(t *testing.T) {
	for _, tc := range transports() {
		t.Run(tc.name, func(t *testing.T) {
			b := newBroker(t, func(o *broker.Options) { o.MaxFetchBytes = 10 })
			srv := startServer(t, tc, newHandler(b))
			c := srv.connect(t, nil)
			if _, err := b.Publish(context.Background(), "t", []broker.NewMessage{
				{Payload: []byte("aaaa")}, {Payload: []byte("bbbb")}, {Payload: []byte("cccc")},
			}); err != nil {
				t.Fatal(err)
			}
			peek := func(id uint64, maxBytes uint64) int {
				f := c.call(t, id, &goiv1.Frame{Body: &goiv1.Frame_Peek{Peek: &goiv1.Peek{Topic: "t", Max: 10, MaxBytes: maxBytes}}})
				return len(f.GetPeekResult().GetMessages())
			}
			for i, tt := range []struct {
				maxBytes uint64
				want     int
			}{{0, 2}, {5, 1}, {1, 1}, {8, 2}, {1000, 2}, {math.MaxUint64, 2}} {
				if got := peek(uint64(i+1), tt.maxBytes); got != tt.want {
					t.Errorf("peek max_bytes %d: %d messages, want %d", tt.maxBytes, got, tt.want)
				}
			}
			f := c.call(t, 100, &goiv1.Frame{Body: &goiv1.Frame_Fetch{Fetch: &goiv1.Fetch{Topic: "t", Group: "g", Max: 10, MaxBytes: 5}}})
			if ds := f.GetFetchResult().GetDeliveries(); len(ds) != 1 || ds[0].GetOffset() != 1 {
				t.Errorf("fetch max_bytes 5 = %v", f)
			}
			f = c.call(t, 101, &goiv1.Frame{Body: &goiv1.Frame_Fetch{Fetch: &goiv1.Fetch{Topic: "t", Group: "g", Max: 10, MaxBytes: math.MaxUint64}}})
			if ds := f.GetFetchResult().GetDeliveries(); len(ds) != 2 || ds[0].GetOffset() != 2 {
				t.Errorf("fetch max_bytes max = %v", f)
			}
		})
	}
}

// R-38 / F-005: at MAX_INFLIGHT_REQUESTS the session still reads a Cancel
// behind a request waiting for a slot: the cancelled long poll answers at
// once, and the waiting request then runs. Over QUIC, TCP and TLS.
func TestR38CancelAtInflightLimit(t *testing.T) {
	for _, tc := range transports() {
		t.Run(tc.name, func(t *testing.T) {
			b := newBroker(t)
			if _, err := b.CreateTopic(context.Background(), "t", broker.SettingsUpdate{}); err != nil {
				t.Fatal(err)
			}
			h := newHandler(b)
			h.MaxInflight = 1
			srv := startServer(t, tc, h)
			c := srv.connect(t, nil)
			c.send(t, fetchFrame(1, &goiv1.Fetch{Topic: "t", Group: "g", WaitMs: 30000}))
			c.send(t, &goiv1.Frame{RequestId: 2, Body: &goiv1.Frame_ListTopics{ListTopics: &goiv1.ListTopics{}}})
			c.send(t, cancelFrame(1))
			f := c.next(t) // within next's 10 s, far below the 30 s wait
			if f.GetRequestId() != 1 {
				t.Fatalf("first answer = %v, want the cancelled fetch", f)
			}
			wantErrCode(t, f, goiv1.ErrorCode_ERROR_CODE_CANCELLED)
			if f := c.next(t); f.GetRequestId() != 2 || f.GetTopicList() == nil {
				t.Fatalf("second answer = %v, want the topic list", f)
			}
		})
	}
}

// R-38 / F-005: a request cancelled while it waits for a slot is answered
// cancelled at once, without running, while the long poll holding the
// slot goes on.
func TestR38CancelRequestWaitingForSlot(t *testing.T) {
	b := newBroker(t)
	if _, err := b.CreateTopic(context.Background(), "t", broker.SettingsUpdate{}); err != nil {
		t.Fatal(err)
	}
	h := newHandler(b)
	h.MaxInflight = 1
	srv := startServer(t, transports()[0], h)
	c := srv.connect(t, nil)
	c.send(t, fetchFrame(1, &goiv1.Fetch{Topic: "t", Group: "g", WaitMs: 30000}))
	c.send(t, &goiv1.Frame{RequestId: 2, Body: &goiv1.Frame_DeleteTopic{DeleteTopic: &goiv1.DeleteTopic{Topic: "t"}}})
	c.send(t, cancelFrame(2))
	f := c.next(t)
	if f.GetRequestId() != 2 {
		t.Fatalf("first answer = %v, want the cancelled waiting request", f)
	}
	wantErrCode(t, f, goiv1.ErrorCode_ERROR_CODE_CANCELLED)
	if _, err := b.TopicStats(context.Background(), "t"); err != nil {
		t.Errorf("the cancelled DeleteTopic ran: %v", err)
	}
	c.send(t, cancelFrame(1))
	f = c.next(t)
	if f.GetRequestId() != 1 {
		t.Fatalf("second answer = %v, want the fetch", f)
	}
	wantErrCode(t, f, goiv1.ErrorCode_ERROR_CODE_CANCELLED)
}

// F-008 (plan 019): only a Fetch gets its own poll context; any other
// request's poll is its request context, so nothing extra is allocated,
// and Cancel still ends it.
func TestTrackPollContextOnlyForFetch(t *testing.T) {
	s := &session{}
	pollParent, cancelPolls := context.WithCancel(context.Background())
	defer cancelPolls()

	ctx, poll, done := s.track(1, context.Background(), pollParent, false)
	if poll != ctx {
		t.Error("a non-Fetch request got a poll context of its own")
	}
	s.cancelRequest(1)
	if !cancelRequested(ctx) || poll.Err() == nil {
		t.Errorf("Cancel didn't end the non-Fetch request: ctx %v, poll %v", context.Cause(ctx), poll.Err())
	}
	done()

	ctx, poll, done = s.track(2, context.Background(), pollParent, true)
	defer done()
	if poll == ctx {
		t.Fatal("a Fetch got no poll context of its own")
	}
	cancelPolls() // the session's polls end (a drain): the fetch's wait ends, the request doesn't
	select {
	case <-poll.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the Fetch's poll context didn't follow the session's")
	}
	if ctx.Err() != nil {
		t.Errorf("ending the polls ended the request context: %v", ctx.Err())
	}
}
