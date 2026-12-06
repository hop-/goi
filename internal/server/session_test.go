package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	goiv1 "github.com/hop-/goi/api/goi/v1"
	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/store/memory"
	"github.com/hop-/goi/internal/wire"
)

const clientMaxFrame = 8 << 20

// newBroker returns a broker over a fresh memory store.
func newBroker(t *testing.T, mutate ...func(*broker.Options)) *broker.Broker {
	t.Helper()
	store := memory.New()
	t.Cleanup(func() { _ = store.Close() })
	opts := broker.DefaultOptions()
	opts.Logger = slog.New(slog.DiscardHandler)
	for _, m := range mutate {
		m(&opts)
	}
	b, err := broker.New(store, nil, nil, opts)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// parkClock is a minimal fake broker.Clock (internal/testutil imports this
// package, so its FakeClock can't be used here). Time stands still until
// Advance; Timers tells how many After timers are pending, so a test can
// wait until a long poll is parked instead of sleeping.
type parkClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []parkTimer
}

type parkTimer struct {
	at time.Time
	ch chan time.Time
}

func (c *parkClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *parkClock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	if d <= 0 {
		ch <- c.now
		return ch
	}
	c.timers = append(c.timers, parkTimer{at: c.now.Add(d), ch: ch})
	return ch
}

// Advance moves the clock by d and fires the timers that are due.
func (c *parkClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	rest := c.timers[:0]
	for _, tm := range c.timers {
		if tm.at.After(c.now) {
			rest = append(rest, tm)
			continue
		}
		tm.ch <- c.now // buffered
	}
	c.timers = rest
}

func (c *parkClock) pending() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.timers)
}

// newClockBroker returns a broker over a fresh memory store whose long
// polls wait on a parkClock: their wait never ends until the test advances
// the clock, and waitParked tells when they are waiting.
func newClockBroker(t *testing.T) (*broker.Broker, *parkClock) {
	t.Helper()
	store := memory.New()
	t.Cleanup(func() { _ = store.Close() })
	opts := broker.DefaultOptions()
	opts.Logger = slog.New(slog.DiscardHandler)
	clk := &parkClock{now: time.Unix(1_700_000_000, 0)}
	b, err := broker.New(store, clk, nil, opts)
	if err != nil {
		t.Fatal(err)
	}
	return b, clk
}

// waitParked polls until the clock has n pending timers: a fetch on a
// group with nothing pending parks with one, its wait timeout.
func waitParked(t *testing.T, clk *parkClock, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for clk.pending() < n {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d parked long polls (clock timers: %d)", n, clk.pending())
		}
		time.Sleep(time.Millisecond)
	}
}

func newHandler(b Broker) *SessionHandler {
	return &SessionHandler{Broker: b, ServerVersion: "v-test", Log: slog.New(slog.DiscardHandler)}
}

// wireClient is a minimal test client: frames it receives are queued on
// frames, which closes when the connection ends.
type wireClient struct {
	rw      io.ReadWriteCloser
	welcome *goiv1.Welcome
	frames  chan *goiv1.Frame
	wmu     sync.Mutex
}

// sessionServer serves h over one transport.
type sessionServer struct {
	addr string
	dial func(t *testing.T, addr string) io.ReadWriteCloser
	stop func() error
}

func startServer(t *testing.T, tc transportCase, h ConnHandler) sessionServer {
	t.Helper()
	l, dial := tc.make(t, h, slog.New(slog.DiscardHandler))
	stop := serve(t, l)
	return sessionServer{addr: l.Addr().String(), dial: dial, stop: stop}
}

func (s sessionServer) connect(t *testing.T, hello *goiv1.Hello) *wireClient {
	t.Helper()
	rw := s.dial(t, s.addr)
	t.Cleanup(func() { _ = rw.Close() })
	if hello == nil {
		hello = &goiv1.Hello{ClientName: "test"}
	}
	w, err := wire.ClientHandshake(rw.(wire.Stream), hello, clientMaxFrame)
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	return startClient(rw, w)
}

func startClient(rw io.ReadWriteCloser, w *goiv1.Welcome) *wireClient {
	c := &wireClient{rw: rw, welcome: w, frames: make(chan *goiv1.Frame, 4096)}
	go func() {
		defer close(c.frames)
		for {
			f, err := wire.ReadFrame(rw, clientMaxFrame)
			if err != nil {
				return
			}
			c.frames <- f
		}
	}()
	return c
}

func (c *wireClient) send(t *testing.T, f *goiv1.Frame) {
	t.Helper()
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if err := wire.WriteFrame(c.rw, f, clientMaxFrame); err != nil {
		t.Fatalf("send: %v", err)
	}
}

func (c *wireClient) sendRaw(t *testing.T, b []byte) {
	t.Helper()
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if _, err := c.rw.Write(b); err != nil {
		t.Fatalf("send: %v", err)
	}
}

// next returns the next frame, failing on timeout or a closed connection.
func (c *wireClient) next(t *testing.T) *goiv1.Frame {
	t.Helper()
	select {
	case f, ok := <-c.frames:
		if !ok {
			t.Fatal("connection closed")
		}
		return f
	case <-time.After(10 * time.Second):
		t.Fatal("no frame within 10s")
		return nil
	}
}

// call sends a request and returns the next frame, which must answer it.
func (c *wireClient) call(t *testing.T, id uint64, f *goiv1.Frame) *goiv1.Frame {
	t.Helper()
	f.RequestId = id
	c.send(t, f)
	got := c.next(t)
	if got.GetRequestId() != id {
		t.Fatalf("answer to %d has request_id %d: %v", id, got.GetRequestId(), got)
	}
	return got
}

// closed waits for the connection to end and returns the frames before it.
func (c *wireClient) closed(t *testing.T) []*goiv1.Frame {
	t.Helper()
	var out []*goiv1.Frame
	timeout := time.After(10 * time.Second)
	for {
		select {
		case f, ok := <-c.frames:
			if !ok {
				return out
			}
			out = append(out, f)
		case <-timeout:
			t.Fatalf("connection still open after 10s; got %v", out)
		}
	}
}

func wantErrCode(t *testing.T, f *goiv1.Frame, code goiv1.ErrorCode) {
	t.Helper()
	if f.GetError().GetCode() != code {
		t.Fatalf("answer = %v, want error %v", f, code)
	}
}

func ptr[T any](v T) *T { return &v }

// AC-12: every §4.4 request works over QUIC, TCP and TCP+TLS, against the
// broker.
func TestAC12EveryRequestOnEveryTransport(t *testing.T) {
	for _, tc := range transports() {
		t.Run(tc.name, func(t *testing.T) {
			srv := startServer(t, tc, newHandler(newBroker(t)))
			c := srv.connect(t, nil)
			id := uint64(0)
			call := func(f *goiv1.Frame) *goiv1.Frame { id++; return c.call(t, id, f) }

			f := call(&goiv1.Frame{Body: &goiv1.Frame_CreateTopic{CreateTopic: &goiv1.CreateTopic{Topic: "t",
				Settings: &goiv1.TopicSettingsUpdate{AckWaitMs: ptr(int64(5000)), MaxDeliver: ptr(uint32(2))}}}})
			if s := f.GetTopicInfo().GetSettings(); f.GetTopicInfo().GetName() != "t" || s.GetAckWaitMs() != 5000 || s.GetMaxDeliver() != 2 || f.GetTopicInfo().GetCreatedAtMs() == 0 {
				t.Fatalf("CreateTopic = %v", f)
			}
			f = call(&goiv1.Frame{Body: &goiv1.Frame_UpdateTopic{UpdateTopic: &goiv1.UpdateTopic{Topic: "t",
				Settings: &goiv1.TopicSettingsUpdate{MaxMessages: ptr(int64(100)), MaxAgeMs: ptr(int64(3600000))}}}})
			if s := f.GetTopicInfo().GetSettings(); s.GetMaxMessages() != 100 || s.GetMaxAgeMs() != 3600000 || s.GetAckWaitMs() != 5000 {
				t.Fatalf("UpdateTopic = %v", f)
			}
			f = call(&goiv1.Frame{Body: &goiv1.Frame_Publish{Publish: &goiv1.Publish{Topic: "t", Messages: []*goiv1.NewMessage{
				{Headers: map[string]string{"k": "v"}, Payload: []byte("one")}, {Payload: []byte("two")}}}}})
			if !slices.Equal(f.GetPublishResult().GetOffsets(), []int64{1, 2}) {
				t.Fatalf("Publish = %v", f)
			}
			f = call(&goiv1.Frame{Body: &goiv1.Frame_Fetch{Fetch: &goiv1.Fetch{Topic: "t", Group: "g", Max: 1}}})
			ds := f.GetFetchResult().GetDeliveries()
			if len(ds) != 1 || ds[0].GetOffset() != 1 || ds[0].GetTopic() != "t" || string(ds[0].GetPayload()) != "one" ||
				ds[0].GetHeaders()["k"] != "v" || ds[0].GetDeliveryCount() != 1 || ds[0].GetAckDeadlineMs()-ds[0].GetPublishedAtMs() < 4000 {
				t.Fatalf("Fetch = %v", f)
			}
			f = call(&goiv1.Frame{Body: &goiv1.Frame_Extend{Extend: &goiv1.Extend{Topic: "t", Group: "g", Items: []*goiv1.AckItem{{Offset: 1, DeliveryCount: 1}}}}})
			if !slices.Equal(f.GetExtendResult().GetExtended(), []int64{1}) {
				t.Fatalf("Extend = %v", f)
			}
			f = call(&goiv1.Frame{Body: &goiv1.Frame_Ack{Ack: &goiv1.Ack{Topic: "t", Group: "g",
				Items: []*goiv1.AckItem{{Offset: 1, DeliveryCount: 1}, {Offset: 2}}}}})
			if !slices.Equal(f.GetAckResult().GetAcked(), []int64{1}) || !slices.Equal(f.GetAckResult().GetNotPending(), []int64{2}) {
				t.Fatalf("Ack = %v", f)
			}
			call(&goiv1.Frame{Body: &goiv1.Frame_Fetch{Fetch: &goiv1.Fetch{Topic: "t", Group: "g", Max: 1}}})
			f = call(&goiv1.Frame{Body: &goiv1.Frame_Nack{Nack: &goiv1.Nack{Topic: "t", Group: "g", Items: []*goiv1.AckItem{{Offset: 2, DeliveryCount: 1}}}}})
			if !slices.Equal(f.GetNackResult().GetNacked(), []int64{2}) {
				t.Fatalf("Nack = %v", f)
			}
			f = call(&goiv1.Frame{Body: &goiv1.Frame_Fetch{Fetch: &goiv1.Fetch{Topic: "t", Group: "g", Max: 5}}})
			if ds := f.GetFetchResult().GetDeliveries(); len(ds) != 1 || ds[0].GetOffset() != 2 || ds[0].GetDeliveryCount() != 2 {
				t.Fatalf("Fetch after nack = %v", f)
			}
			// F-033: the attempt travels over the wire; a stale
			// delivery_count (attempt 1 of offset 2, now at attempt 2) is
			// not_pending for Ack, Nack and Extend.
			stale := []*goiv1.AckItem{{Offset: 2, DeliveryCount: 1}}
			f = call(&goiv1.Frame{Body: &goiv1.Frame_Ack{Ack: &goiv1.Ack{Topic: "t", Group: "g", Items: stale}}})
			if len(f.GetAckResult().GetAcked()) != 0 || !slices.Equal(f.GetAckResult().GetNotPending(), []int64{2}) {
				t.Fatalf("stale Ack = %v", f)
			}
			f = call(&goiv1.Frame{Body: &goiv1.Frame_Nack{Nack: &goiv1.Nack{Topic: "t", Group: "g", Items: stale}}})
			if len(f.GetNackResult().GetNacked()) != 0 || !slices.Equal(f.GetNackResult().GetNotPending(), []int64{2}) {
				t.Fatalf("stale Nack = %v", f)
			}
			f = call(&goiv1.Frame{Body: &goiv1.Frame_Extend{Extend: &goiv1.Extend{Topic: "t", Group: "g", Items: stale}}})
			if len(f.GetExtendResult().GetExtended()) != 0 || !slices.Equal(f.GetExtendResult().GetNotPending(), []int64{2}) {
				t.Fatalf("stale Extend = %v", f)
			}
			f = call(&goiv1.Frame{Body: &goiv1.Frame_Nack{Nack: &goiv1.Nack{Topic: "t", Group: "g", Items: []*goiv1.AckItem{{Offset: 2, DeliveryCount: 2}}, DeadLetter: true}}})
			if !slices.Equal(f.GetNackResult().GetNacked(), []int64{2}) {
				t.Fatalf("Nack dead_letter = %v", f)
			}
			f = call(&goiv1.Frame{Body: &goiv1.Frame_Peek{Peek: &goiv1.Peek{Topic: "t", Max: 10}}})
			if ms := f.GetPeekResult().GetMessages(); len(ms) != 2 || ms[1].GetOffset() != 2 || ms[0].GetPublishedAtMs() == 0 {
				t.Fatalf("Peek = %v", f)
			}
			f = call(&goiv1.Frame{Body: &goiv1.Frame_ListTopics{ListTopics: &goiv1.ListTopics{}}})
			var names []string
			for _, ti := range f.GetTopicList().GetTopics() {
				names = append(names, ti.GetName())
			}
			if !slices.Equal(names, []string{"t", "t.dlq"}) {
				t.Fatalf("ListTopics = %v", f)
			}
			f = call(&goiv1.Frame{Body: &goiv1.Frame_TopicStats{TopicStats: &goiv1.TopicStats{Topic: "t"}}})
			if st := f.GetTopicStatsResult(); st.GetTopic().GetName() != "t" || st.GetCount() != 2 || st.GetFirstOffset() != 1 ||
				st.GetNextOffset() != 3 || st.GetBytes() == 0 || !slices.Equal(st.GetGroups(), []string{"g"}) {
				t.Fatalf("TopicStats = %v", f)
			}
			f = call(&goiv1.Frame{Body: &goiv1.Frame_ListGroups{ListGroups: &goiv1.ListGroups{Topic: "t"}}})
			if gs := f.GetGroupList().GetGroups(); len(gs) != 1 || gs[0].GetName() != "g" || gs[0].GetNextOffset() != 3 {
				t.Fatalf("ListGroups = %v", f)
			}
			f = call(&goiv1.Frame{Body: &goiv1.Frame_GroupStats{GroupStats: &goiv1.GroupStats{Topic: "t", Group: "g"}}})
			if st := f.GetGroupStatsResult(); st.GetGroup().GetName() != "g" || st.GetAckFloor() != 2 || st.GetPending() != 0 || st.GetLag() != 0 {
				t.Fatalf("GroupStats = %v", f)
			}
			f = call(&goiv1.Frame{Body: &goiv1.Frame_ReplayDlq{ReplayDlq: &goiv1.ReplayDLQ{Topic: "t"}}})
			if f.GetReplayResult().GetCount() != 1 {
				t.Fatalf("ReplayDLQ = %v", f)
			}
			for kind, want := range map[goiv1.ResetKind]int64{
				goiv1.ResetKind_RESET_KIND_EARLIEST: 1,
				goiv1.ResetKind_RESET_KIND_LATEST:   4,
				goiv1.ResetKind_RESET_KIND_OFFSET:   2,
				goiv1.ResetKind_RESET_KIND_TIME:     1,
			} {
				f = call(&goiv1.Frame{Body: &goiv1.Frame_ResetGroup{ResetGroup: &goiv1.ResetGroup{Topic: "t", Group: "g", Kind: kind, Offset: 2, TimestampMs: 1}}})
				if gi := f.GetGroupInfo(); gi.GetName() != "g" || gi.GetNextOffset() != want {
					t.Fatalf("ResetGroup(%v) = %v, want next_offset %d", kind, f, want)
				}
			}
			for _, fr := range []*goiv1.Frame{
				{Body: &goiv1.Frame_DeleteGroup{DeleteGroup: &goiv1.DeleteGroup{Topic: "t", Group: "g"}}},
				{Body: &goiv1.Frame_PurgeTopic{PurgeTopic: &goiv1.PurgeTopic{Topic: "t"}}},
				{Body: &goiv1.Frame_DeleteTopic{DeleteTopic: &goiv1.DeleteTopic{Topic: "t"}}},
			} {
				if f = call(fr); f.GetEmpty() == nil {
					t.Fatalf("%s = %v", wire.BodyName(fr), f)
				}
			}
			f = call(&goiv1.Frame{Body: &goiv1.Frame_TopicStats{TopicStats: &goiv1.TopicStats{Topic: "t"}}})
			wantErrCode(t, f, goiv1.ErrorCode_ERROR_CODE_NOT_FOUND)
			if !strings.Contains(f.GetError().GetMessage(), `topic "t"`) {
				t.Errorf("error message = %q", f.GetError().GetMessage())
			}
		})
	}
}

// R-28, AC-13: the server's Welcome and its version check, end to end.
func TestR28HandshakeOverTheWire(t *testing.T) {
	h := newHandler(newBroker(t))
	h.MaxMessageBytes, h.IdleTimeout = 2048, 30*time.Second
	srv := startServer(t, transports()[0], h)
	c := srv.connect(t, &goiv1.Hello{ClientName: "c", Compressions: []string{"zstd"}})
	w := c.welcome
	if w.GetProtocolVersion() != 1 || w.GetServerVersion() != "v-test" || len(w.GetSessionId()) != 32 || w.GetCompression() != "none" ||
		w.GetMaxMessageBytes() != 2048 || w.GetMaxFrameBytes() != wire.MaxFrameBytes(2048) || w.GetIdleTimeoutMs() != 30000 {
		t.Fatalf("Welcome = %v", w)
	}
	if other := srv.connect(t, nil); other.welcome.GetSessionId() == w.GetSessionId() {
		t.Error("two sessions share an id")
	}

	t.Run("unsupported version", func(t *testing.T) {
		rw := srv.dial(t, srv.addr)
		defer rw.Close()
		_, err := wire.ClientHandshake(rw.(wire.Stream), &goiv1.Hello{ProtocolVersion: 2}, clientMaxFrame)
		var we *wire.Error
		if !errors.Is(err, wire.ErrUnsupportedProtocol) || !errors.As(err, &we) || !slices.Equal(we.SupportedVersions, []uint32{1}) {
			t.Fatalf("handshake = %v", err)
		}
		if _, err := wire.ReadFrame(rw, clientMaxFrame); err == nil {
			t.Fatal("connection open after a version mismatch")
		}
	})
	t.Run("request before the handshake", func(t *testing.T) {
		rw := srv.dial(t, srv.addr)
		defer rw.Close()
		if err := wire.WriteFrame(rw, &goiv1.Frame{RequestId: 1, Body: &goiv1.Frame_ListTopics{ListTopics: &goiv1.ListTopics{}}}, clientMaxFrame); err != nil {
			t.Fatal(err)
		}
		f, err := wire.ReadFrame(rw, clientMaxFrame)
		if err != nil {
			t.Fatal(err)
		}
		wantErrCode(t, f, goiv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT)
		if _, err := wire.ReadFrame(rw, clientMaxFrame); err == nil {
			t.Fatal("connection open after a request before the handshake")
		}
	})
}

// R-24: a long poll doesn't block other requests on the same connection,
// and responses come back out of order.
func TestR24OutOfOrderResponses(t *testing.T) {
	for _, tc := range transports() {
		t.Run(tc.name, func(t *testing.T) {
			b, clk := newClockBroker(t)
			srv := startServer(t, tc, newHandler(b))
			c := srv.connect(t, nil)
			c.call(t, 1, &goiv1.Frame{Body: &goiv1.Frame_CreateTopic{CreateTopic: &goiv1.CreateTopic{Topic: "t"}}})
			c.send(t, &goiv1.Frame{RequestId: 2, Body: &goiv1.Frame_Fetch{Fetch: &goiv1.Fetch{Topic: "t", Group: "g", WaitMs: 10000}}})
			waitParked(t, clk, 1) // the fetch is waiting
			c.send(t, &goiv1.Frame{RequestId: 3, Body: &goiv1.Frame_Publish{Publish: &goiv1.Publish{Topic: "t", Messages: []*goiv1.NewMessage{{Payload: []byte("x")}}}}})
			first, second := c.next(t), c.next(t)
			if first.GetRequestId() != 3 || first.GetPublishResult() == nil {
				t.Fatalf("first answer = %v, want the publish", first)
			}
			if second.GetRequestId() != 2 || len(second.GetFetchResult().GetDeliveries()) != 1 {
				t.Fatalf("second answer = %v, want the woken fetch", second)
			}
		})
	}
}

// R-24: many concurrent requests on one connection: every one is answered
// exactly once, in intact frames.
func TestR24ConcurrentRequests(t *testing.T) {
	h := newHandler(newBroker(t))
	h.MaxInflight = 8
	srv := startServer(t, transports()[0], h)
	c := srv.connect(t, nil)
	const n = 200
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Go(func() {
			for i := w; i < n; i += 8 {
				c.send(t, &goiv1.Frame{RequestId: uint64(i + 1), Body: &goiv1.Frame_Publish{Publish: &goiv1.Publish{
					Topic: "t", Messages: []*goiv1.NewMessage{{Payload: []byte(strings.Repeat("p", i))}}}}})
			}
		})
	}
	wg.Wait()
	seen := map[uint64]bool{}
	for range n {
		f := c.next(t)
		if f.GetPublishResult() == nil || seen[f.GetRequestId()] {
			t.Fatalf("answer %v (seen before: %v)", f, seen[f.GetRequestId()])
		}
		seen[f.GetRequestId()] = true
	}
	f := c.call(t, n+1, &goiv1.Frame{Body: &goiv1.Frame_TopicStats{TopicStats: &goiv1.TopicStats{Topic: "t"}}})
	if f.GetTopicStatsResult().GetCount() != n {
		t.Fatalf("TopicStats = %v", f)
	}
}

// R-24: beyond MAX_INFLIGHT_REQUESTS the server stops reading until a
// request finishes.
func TestR24InflightLimitStopsReading(t *testing.T) {
	b, clk := newClockBroker(t)
	if _, err := b.CreateTopic(context.Background(), "t", broker.SettingsUpdate{}); err != nil {
		t.Fatal(err)
	}
	h := newHandler(b)
	h.MaxInflight = 1
	srv := startServer(t, transports()[0], h)
	c := srv.connect(t, nil)
	c.send(t, &goiv1.Frame{RequestId: 1, Body: &goiv1.Frame_Fetch{Fetch: &goiv1.Fetch{Topic: "t", Group: "g", WaitMs: 1500}}})
	c.send(t, &goiv1.Frame{RequestId: 2, Body: &goiv1.Frame_ListTopics{ListTopics: &goiv1.ListTopics{}}})
	c.send(t, &goiv1.Frame{Body: &goiv1.Frame_Ping{Ping: &goiv1.Ping{Nonce: 9}}})
	// F-005: the Ping behind the request waiting for a slot is still
	// read and answered while the fetch waits (its fake-clock wait ends
	// only when the test advances it); the request itself waits for the
	// fetch (R-24).
	if f := c.next(t); f.GetPong().GetNonce() != 9 {
		t.Fatalf("first answer = %v, want the pong (control frames are read while a request waits for a slot)", f)
	}
	waitParked(t, clk, 1)
	clk.Advance(1500 * time.Millisecond)
	if f := c.next(t); f.GetRequestId() != 1 || f.GetFetchResult() == nil {
		t.Fatalf("second answer = %v, want the fetch (the list waits for a free slot)", f)
	}
	if f := c.next(t); f.GetRequestId() != 2 || f.GetTopicList() == nil {
		t.Fatalf("third answer = %v, want the topic list", f)
	}
}

// R-24: with one request already waiting for a slot, the next request
// waits for it to start and the reader stops reading: a Ping behind that
// second request is answered only once a slot frees.
func TestR24SecondWaitingRequestStopsReading(t *testing.T) {
	b, clk := newClockBroker(t)
	if _, err := b.CreateTopic(context.Background(), "t", broker.SettingsUpdate{}); err != nil {
		t.Fatal(err)
	}
	h := newHandler(b)
	h.MaxInflight = 1
	srv := startServer(t, transports()[0], h)
	c := srv.connect(t, nil)
	c.send(t, &goiv1.Frame{RequestId: 1, Body: &goiv1.Frame_Fetch{Fetch: &goiv1.Fetch{Topic: "t", Group: "g", WaitMs: 300}}})
	c.send(t, &goiv1.Frame{RequestId: 2, Body: &goiv1.Frame_ListTopics{ListTopics: &goiv1.ListTopics{}}})
	c.send(t, &goiv1.Frame{RequestId: 3, Body: &goiv1.Frame_ListTopics{ListTopics: &goiv1.ListTopics{}}})
	c.send(t, &goiv1.Frame{Body: &goiv1.Frame_Ping{Ping: &goiv1.Ping{Nonce: 9}}})
	waitParked(t, clk, 1)
	// The fetch waits until the clock moves, so nothing may be answered
	// yet; a wrongly read Ping would show up here.
	select {
	case f := <-c.frames:
		t.Fatalf("answer %v while the fetch holds the only slot", f)
	case <-time.After(100 * time.Millisecond):
	}
	clk.Advance(300 * time.Millisecond)
	if f := c.next(t); f.GetRequestId() != 1 || f.GetFetchResult() == nil {
		t.Fatalf("first answer = %v, want the fetch (nothing behind the second waiting request is read)", f)
	}
	got := map[string]bool{}
	for range 3 {
		got[wire.BodyName(c.next(t))] = true
	}
	if !got["topic_list"] || !got["pong"] {
		t.Fatalf("answers after the fetch = %v", got)
	}
}

// R-25: pings are answered with their nonce; pongs are accepted silently.
func TestR25PingPong(t *testing.T) {
	for _, tc := range transports() {
		t.Run(tc.name, func(t *testing.T) {
			srv := startServer(t, tc, newHandler(newBroker(t)))
			c := srv.connect(t, nil)
			c.send(t, &goiv1.Frame{Body: &goiv1.Frame_Pong{Pong: &goiv1.Pong{Nonce: 1}}})
			c.send(t, &goiv1.Frame{Body: &goiv1.Frame_Ping{Ping: &goiv1.Ping{Nonce: 77}}})
			if f := c.next(t); f.GetPong().GetNonce() != 77 || f.GetRequestId() != 0 {
				t.Fatalf("answer = %v, want Pong{77}", f)
			}
		})
	}
}

// R-25: a connection with no frame for IDLE_TIMEOUT gets
// GoAway{idle_timeout} and is closed; frames keep it alive.
func TestR25IdleTimeout(t *testing.T) {
	for _, tc := range transports() {
		t.Run(tc.name, func(t *testing.T) {
			h := newHandler(newBroker(t))
			// Pings every 100 ms for 1.2 s keep a 1 s idle timeout from
			// firing with a wide margin, even on a loaded CI box.
			h.IdleTimeout = time.Second
			srv := startServer(t, tc, h)
			c := srv.connect(t, nil)
			for i := range 12 {
				time.Sleep(100 * time.Millisecond)
				c.send(t, &goiv1.Frame{Body: &goiv1.Frame_Ping{Ping: &goiv1.Ping{Nonce: uint64(i)}}})
				if f := c.next(t); f.GetPong() == nil {
					t.Fatalf("answer = %v", f)
				}
			}
			begin := time.Now()
			out := c.closed(t)
			if len(out) != 1 || out[0].GetGoAway().GetReason() != goiv1.GoAwayReason_GO_AWAY_REASON_IDLE_TIMEOUT {
				t.Fatalf("frames before close = %v", out)
			}
			if d := time.Since(begin); d > 3*time.Second {
				t.Errorf("idle close took %v", d)
			}
		})
	}
}

// R-25: a client that sends but never reads can't keep its session alive:
// writes time out after IDLE_TIMEOUT.
func TestR25ClientNeverReads(t *testing.T) {
	h := newHandler(newBroker(t))
	h.IdleTimeout, h.MaxInflight = 200*time.Millisecond, 2
	client, srv := net.Pipe()
	defer client.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		serveConn(context.Background(), slog.New(slog.DiscardHandler), "pipe", h, srv)
	}()
	if _, err := wire.ClientHandshake(client, &goiv1.Hello{}, clientMaxFrame); err != nil {
		t.Fatal(err)
	}
	go func() { // flood pings and requests, never read
		for i := 0; ; i++ {
			f := &goiv1.Frame{Body: &goiv1.Frame_Ping{Ping: &goiv1.Ping{Nonce: uint64(i)}}}
			if i%2 == 1 {
				f = &goiv1.Frame{RequestId: uint64(i), Body: &goiv1.Frame_ListTopics{ListTopics: &goiv1.ListTopics{}}}
			}
			if err := wire.WriteFrame(client, f, clientMaxFrame); err != nil {
				return
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a client that never reads kept the session alive")
	}
}

// R-23, R-27: oversized, empty and malformed frames after the handshake
// end the connection with GoAway or Error; other connections are fine.
func TestR27BadFramesCloseOnlyThatConnection(t *testing.T) {
	srv := startServer(t, transports()[0], newHandler(newBroker(t)))
	other := srv.connect(t, nil)
	tests := []struct {
		name  string
		bytes []byte
		check func(*goiv1.Frame) bool
	}{
		{"oversized", []byte{0x7f, 0xff, 0xff, 0xff}, func(f *goiv1.Frame) bool {
			return f.GetGoAway().GetReason() == goiv1.GoAwayReason_GO_AWAY_REASON_FRAME_TOO_LARGE
		}},
		{"zero length", []byte{0, 0, 0, 0}, func(f *goiv1.Frame) bool {
			return f.GetError().GetCode() == goiv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT
		}},
		{"malformed protobuf", []byte{0, 0, 0, 2, 0xff, 0xff}, func(f *goiv1.Frame) bool {
			return f.GetError().GetCode() == goiv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT
		}},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := srv.connect(t, nil)
			c.sendRaw(t, tc.bytes)
			out := c.closed(t)
			if len(out) != 1 || !tc.check(out[0]) {
				t.Fatalf("frames before close = %v", out)
			}
			f := other.call(t, uint64(i+1), &goiv1.Frame{Body: &goiv1.Frame_ListTopics{ListTopics: &goiv1.ListTopics{}}})
			if f.GetTopicList() == nil {
				t.Fatalf("other connection: %v", f)
			}
		})
	}
}

// R-27: frames a client may not send after the handshake are answered
// invalid_argument with their request_id, and the session goes on.
func TestR27NonRequestFrames(t *testing.T) {
	srv := startServer(t, transports()[0], newHandler(newBroker(t)))
	c := srv.connect(t, nil)
	for i, f := range []*goiv1.Frame{
		{Body: &goiv1.Frame_Hello{Hello: &goiv1.Hello{ProtocolVersion: 1}}},
		{Body: &goiv1.Frame_Welcome{Welcome: &goiv1.Welcome{}}},
		{Body: &goiv1.Frame_Error{Error: &goiv1.Error{}}},
		{Body: &goiv1.Frame_PublishResult{PublishResult: &goiv1.PublishResult{}}},
		{Body: nil},
	} {
		got := c.call(t, uint64(i+1), f)
		wantErrCode(t, got, goiv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT)
	}
	// An unknown body case: request_id 50, field 200 (empty bytes).
	c.sendRaw(t, []byte{0, 0, 0, 5, 0x08, 50, 0xc2, 0x0c, 0x00})
	f := c.next(t)
	if f.GetRequestId() != 50 {
		t.Fatalf("answer = %v", f)
	}
	wantErrCode(t, f, goiv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT)
	if f := c.call(t, 51, &goiv1.Frame{Body: &goiv1.Frame_ListTopics{ListTopics: &goiv1.ListTopics{}}}); f.GetTopicList() == nil {
		t.Fatalf("session didn't go on: %v", f)
	}
}

// Request validation at the wire boundary: invalid enums and *_ms values
// are invalid_argument.
func TestRequestValidation(t *testing.T) {
	srv := startServer(t, transports()[0], newHandler(newBroker(t)))
	c := srv.connect(t, nil)
	huge := int64(1) << 62
	tests := []struct {
		name string
		f    *goiv1.Frame
	}{
		{"unknown start", &goiv1.Frame{Body: &goiv1.Frame_Fetch{Fetch: &goiv1.Fetch{Topic: "t", Group: "g", Start: goiv1.Start(9)}}}},
		{"wait_ms out of range", &goiv1.Frame{Body: &goiv1.Frame_Fetch{Fetch: &goiv1.Fetch{Topic: "t", Group: "g", WaitMs: huge}}}},
		{"negative wait_ms", &goiv1.Frame{Body: &goiv1.Frame_Fetch{Fetch: &goiv1.Fetch{Topic: "t", Group: "g", WaitMs: -1}}}},
		{"delay_ms out of range", &goiv1.Frame{Body: &goiv1.Frame_Nack{Nack: &goiv1.Nack{Topic: "t", Group: "g", DelayMs: huge}}}},
		{"reset kind unspecified", &goiv1.Frame{Body: &goiv1.Frame_ResetGroup{ResetGroup: &goiv1.ResetGroup{Topic: "t", Group: "g"}}}},
		{"ack_wait_ms out of range", &goiv1.Frame{Body: &goiv1.Frame_CreateTopic{CreateTopic: &goiv1.CreateTopic{Topic: "t",
			Settings: &goiv1.TopicSettingsUpdate{AckWaitMs: ptr(huge)}}}}},
		{"max_age_ms out of range", &goiv1.Frame{Body: &goiv1.Frame_UpdateTopic{UpdateTopic: &goiv1.UpdateTopic{Topic: "t",
			Settings: &goiv1.TopicSettingsUpdate{MaxAgeMs: ptr(huge)}}}}},
		{"ack_wait below 1s", &goiv1.Frame{Body: &goiv1.Frame_CreateTopic{CreateTopic: &goiv1.CreateTopic{Topic: "t",
			Settings: &goiv1.TopicSettingsUpdate{AckWaitMs: ptr(int64(10))}}}}},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			wantErrCode(t, c.call(t, uint64(i+1), tc.f), goiv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT)
		})
	}
	t.Run("broker errors keep their code", func(t *testing.T) {
		f := c.call(t, 100, &goiv1.Frame{Body: &goiv1.Frame_Publish{Publish: &goiv1.Publish{Topic: "bad name!"}}})
		wantErrCode(t, f, goiv1.ErrorCode_ERROR_CODE_INVALID_NAME)
		for id, fr := range map[uint64]*goiv1.Frame{
			101: {Body: &goiv1.Frame_Fetch{Fetch: &goiv1.Fetch{Topic: "missing", Group: "g"}}},
			102: {Body: &goiv1.Frame_Ack{Ack: &goiv1.Ack{Topic: "missing", Group: "g"}}},
			103: {Body: &goiv1.Frame_Nack{Nack: &goiv1.Nack{Topic: "missing", Group: "g"}}},
			104: {Body: &goiv1.Frame_Extend{Extend: &goiv1.Extend{Topic: "missing", Group: "g"}}},
			105: {Body: &goiv1.Frame_Peek{Peek: &goiv1.Peek{Topic: "missing"}}},
			106: {Body: &goiv1.Frame_ListGroups{ListGroups: &goiv1.ListGroups{Topic: "missing"}}},
			107: {Body: &goiv1.Frame_GroupStats{GroupStats: &goiv1.GroupStats{Topic: "missing", Group: "g"}}},
			108: {Body: &goiv1.Frame_UpdateTopic{UpdateTopic: &goiv1.UpdateTopic{Topic: "missing"}}},
			109: {Body: &goiv1.Frame_DeleteTopic{DeleteTopic: &goiv1.DeleteTopic{Topic: "missing"}}},
			110: {Body: &goiv1.Frame_PurgeTopic{PurgeTopic: &goiv1.PurgeTopic{Topic: "missing"}}},
			111: {Body: &goiv1.Frame_ResetGroup{ResetGroup: &goiv1.ResetGroup{Topic: "missing", Group: "g", Kind: goiv1.ResetKind_RESET_KIND_LATEST}}},
			112: {Body: &goiv1.Frame_DeleteGroup{DeleteGroup: &goiv1.DeleteGroup{Topic: "missing", Group: "g"}}},
			113: {Body: &goiv1.Frame_ReplayDlq{ReplayDlq: &goiv1.ReplayDLQ{Topic: "bad name!"}}},
		} {
			f := c.call(t, id, fr)
			if f.GetError() == nil {
				t.Errorf("%s on a missing topic = %v, want an error", wire.BodyName(fr), f)
			}
		}
	})
}

// recordingAuth records the principals the broker sees.
type recordingAuth struct {
	mu   sync.Mutex
	seen []broker.Principal
}

func (a *recordingAuth) Authorize(_ context.Context, p broker.Principal, _ broker.Action, _ broker.Resource) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seen = append(a.seen, p)
	return nil
}

// D3: Hello.auth_token reaches the Authorizer as the session's principal.
func TestPrincipalFromHello(t *testing.T) {
	auth := &recordingAuth{}
	store := memory.New()
	defer store.Close()
	b, err := broker.New(store, nil, auth, broker.DefaultOptions())
	if err != nil {
		t.Fatal(err)
	}
	srv := startServer(t, transports()[0], newHandler(b))
	c := srv.connect(t, &goiv1.Hello{ClientName: "agent-7", AuthToken: "secret"})
	c.call(t, 1, &goiv1.Frame{Body: &goiv1.Frame_ListTopics{ListTopics: &goiv1.ListTopics{}}})
	auth.mu.Lock()
	defer auth.mu.Unlock()
	if len(auth.seen) != 1 || auth.seen[0].AuthToken != "secret" || !strings.HasPrefix(auth.seen[0].Name, "agent-7@") {
		t.Fatalf("principals = %+v", auth.seen)
	}
}

// A response larger than MAX_FRAME_BYTES becomes limit_exceeded and the
// session goes on.
func TestResponseTooLargeForAFrame(t *testing.T) {
	b := newBroker(t) // 1 MiB messages, 4 MiB fetches
	if _, err := b.Publish(context.Background(), "t", []broker.NewMessage{{Payload: make([]byte, 100<<10)}}); err != nil {
		t.Fatal(err)
	}
	h := newHandler(b)
	h.MaxMessageBytes = 1024 // frames up to 4 KiB + 64 KiB
	srv := startServer(t, transports()[0], h)
	c := srv.connect(t, nil)
	f := c.call(t, 1, &goiv1.Frame{Body: &goiv1.Frame_Peek{Peek: &goiv1.Peek{Topic: "t"}}})
	wantErrCode(t, f, goiv1.ErrorCode_ERROR_CODE_LIMIT_EXCEEDED)
	if f := c.call(t, 2, &goiv1.Frame{Body: &goiv1.Frame_ListTopics{ListTopics: &goiv1.ListTopics{}}}); f.GetTopicList() == nil {
		t.Fatalf("session didn't go on: %v", f)
	}
}

// panickyBroker panics in ListTopics and blocks Publish until its ctx
// ends.
type panickyBroker struct {
	*broker.Broker
	publishing chan struct{}
}

func (p *panickyBroker) ListTopics(context.Context) ([]broker.TopicInfo, error) { panic("boom") }

func (p *panickyBroker) Publish(ctx context.Context, _ string, _ []broker.NewMessage) ([]int64, error) {
	if p.publishing != nil {
		close(p.publishing)
	}
	<-ctx.Done()
	return nil, fmt.Errorf("publish: %w", ctx.Err())
}

// R-27, AC-14: a panic while handling a request answers internal and ends
// only that connection.
func TestR27RequestPanicIsolated(t *testing.T) {
	srv := startServer(t, transports()[0], newHandler(&panickyBroker{Broker: newBroker(t)}))
	bad, good := srv.connect(t, nil), srv.connect(t, nil)
	bad.send(t, &goiv1.Frame{RequestId: 1, Body: &goiv1.Frame_ListTopics{ListTopics: &goiv1.ListTopics{}}})
	out := bad.closed(t)
	var sawInternal bool
	for _, f := range out {
		if f.GetRequestId() == 1 && f.GetError().GetCode() == goiv1.ErrorCode_ERROR_CODE_INTERNAL {
			sawInternal = true
		}
	}
	if !sawInternal {
		t.Fatalf("frames before close = %v, want Error{internal} for request 1", out)
	}
	if f := good.call(t, 1, &goiv1.Frame{Body: &goiv1.Frame_TopicStats{TopicStats: &goiv1.TopicStats{Topic: "x"}}}); f.GetError().GetCode() != goiv1.ErrorCode_ERROR_CODE_NOT_FOUND {
		t.Fatalf("other connection: %v", f)
	}
}

// R-26, AC-12: Shutdown sends GoAway{shutting_down}, answers a waiting
// long poll with an empty result, closes, and refuses new sessions.
func TestR26ShutdownGoAway(t *testing.T) {
	for _, tc := range transports() {
		t.Run(tc.name, func(t *testing.T) {
			b, clk := newClockBroker(t)
			if _, err := b.CreateTopic(context.Background(), "t", broker.SettingsUpdate{}); err != nil {
				t.Fatal(err)
			}
			h := newHandler(b)
			srv := startServer(t, tc, h)
			c := srv.connect(t, nil)
			c.send(t, &goiv1.Frame{RequestId: 1, Body: &goiv1.Frame_Fetch{Fetch: &goiv1.Fetch{Topic: "t", Group: "g", WaitMs: 20000}}})
			waitParked(t, clk, 1)

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			res := make(chan error, 1)
			begin := time.Now()
			go func() { res <- h.Shutdown(ctx) }()

			var goAway, fetch bool
			for !goAway || !fetch {
				f := c.next(t)
				switch {
				case f.GetGoAway().GetReason() == goiv1.GoAwayReason_GO_AWAY_REASON_SHUTTING_DOWN:
					goAway = true
				case f.GetRequestId() == 1 && f.GetFetchResult() != nil && len(f.GetFetchResult().GetDeliveries()) == 0:
					fetch = true
				default:
					t.Fatalf("unexpected frame during shutdown: %v", f)
				}
			}
			_ = c.rw.Close() // R-26: the client closes after GoAway
			if err := <-res; err != nil {
				t.Fatalf("Shutdown = %v", err)
			}
			if d := time.Since(begin); d > 3*time.Second {
				t.Errorf("Shutdown took %v", d)
			}

			late := srv.connect(t, nil)
			out := late.closed(t)
			if len(out) != 1 || out[0].GetGoAway().GetReason() != goiv1.GoAwayReason_GO_AWAY_REASON_SHUTTING_DOWN {
				t.Fatalf("new session during shutdown got %v", out)
			}
		})
	}
}

// R-26: in-flight requests finish after GoAway; one still running at the
// drain deadline makes Shutdown return ctx's error, and stopping the
// listener then cancels it.
func TestR26ShutdownDeadline(t *testing.T) {
	pb := &panickyBroker{Broker: newBroker(t), publishing: make(chan struct{})}
	h := newHandler(pb)
	srv := startServer(t, transports()[0], h)
	c := srv.connect(t, nil)
	c.send(t, &goiv1.Frame{RequestId: 1, Body: &goiv1.Frame_Publish{Publish: &goiv1.Publish{Topic: "t"}}})
	<-pb.publishing
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := h.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown = %v, want the deadline", err)
	}
	if err := srv.stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}
	out := c.closed(t)
	var goAway bool
	for _, f := range out {
		goAway = goAway || f.GetGoAway() != nil
	}
	if !goAway {
		t.Fatalf("frames = %v, want a GoAway", out)
	}
}

// Shutdown with no sessions returns at once.
func TestShutdownIdle(t *testing.T) {
	if err := newHandler(newBroker(t)).Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// A client GoAway ends the session; a client half-close (TCP and TLS
// CloseWrite, a QUIC stream FIN) lets requests in flight finish and cuts
// long polls short.
func TestClientGoAwayAndHalfClose(t *testing.T) {
	t.Run("goaway", func(t *testing.T) {
		srv := startServer(t, transports()[0], newHandler(newBroker(t)))
		c := srv.connect(t, nil)
		c.send(t, &goiv1.Frame{Body: &goiv1.Frame_GoAway{GoAway: &goiv1.GoAway{}}})
		if out := c.closed(t); len(out) != 0 {
			t.Fatalf("frames = %v", out)
		}
	})
	for _, tc := range transports() {
		t.Run("half-close/"+tc.name, func(t *testing.T) {
			b, clk := newClockBroker(t)
			if _, err := b.CreateTopic(context.Background(), "t", broker.SettingsUpdate{}); err != nil {
				t.Fatal(err)
			}
			srv := startServer(t, tc, newHandler(b))
			c := srv.connect(t, nil)
			c.send(t, &goiv1.Frame{RequestId: 1, Body: &goiv1.Frame_Fetch{Fetch: &goiv1.Fetch{Topic: "t", Group: "h", WaitMs: 20000}}})
			c.send(t, &goiv1.Frame{RequestId: 2, Body: &goiv1.Frame_TopicStats{TopicStats: &goiv1.TopicStats{Topic: "t"}}})
			waitParked(t, clk, 1)
			if err := closeWrite(c.rw); err != nil {
				t.Fatal(err)
			}
			begin := time.Now()
			out := c.closed(t)
			ids := map[uint64]string{}
			for _, f := range out {
				ids[f.GetRequestId()] = wire.BodyName(f)
			}
			if ids[1] != "fetch_result" || ids[2] != "topic_stats_result" {
				t.Fatalf("answers after half-close = %v", ids)
			}
			if d := time.Since(begin); d > 3*time.Second {
				t.Errorf("long poll not cut short: %v", d)
			}
		})
	}
}

// closeWrite half-closes a test client's connection: CloseWrite for TCP
// and TLS (close_notify, then FIN), the stream's send side (FIN) for QUIC.
func closeWrite(rw io.ReadWriteCloser) error {
	switch c := rw.(type) {
	case interface{ CloseWrite() error }:
		return c.CloseWrite()
	case quicClient:
		return c.Stream.Close() // closes only the send direction
	default:
		return fmt.Errorf("can't half-close a %T", rw)
	}
}

// Conversion edge cases.
func TestConversions(t *testing.T) {
	if unixMilli(time.Time{}) != 0 || unixMilli(time.UnixMilli(5)) != 5 {
		t.Error("unixMilli")
	}
	if d, err := millis("op", "f", 1500); err != nil || d != 1500*time.Millisecond {
		t.Errorf("millis(1500) = %v, %v", d, err)
	}
	if _, err := millis("op", "f", maxMillis+1); !errors.Is(err, broker.ErrInvalidArgument) {
		t.Errorf("millis(max+1) = %v", err)
	}
	if upd, err := settingsUpdate("op", nil); err != nil || upd != (broker.SettingsUpdate{}) {
		t.Errorf("settingsUpdate(nil) = %+v, %v", upd, err)
	}
	if _, err := dispatch(context.Background(), context.Background(), nil, &goiv1.Frame{}, slog.Default()); !errors.Is(err, broker.ErrInvalidArgument) {
		t.Errorf("dispatch(no body) = %v", err)
	}
}

// Unset limits take the spec defaults.
func TestSessionDefaults(t *testing.T) {
	h := &SessionHandler{}
	if h.maxMessageBytes() != 1<<20 || h.idleTimeout() != 60*time.Second || h.maxInflight() != 64 || h.logger() == nil {
		t.Errorf("defaults = %d %v %d", h.maxMessageBytes(), h.idleTimeout(), h.maxInflight())
	}
}

// panicConn panics in Read once armed and data has arrived, standing in
// for a bug in the session read loop.
type panicConn struct {
	net.Conn
	armed atomic.Bool
}

func (c *panicConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.armed.Load() {
		panic("read loop bug")
	}
	return n, err
}

// F-030, AC-4: when the read loop panics, the teardown cancels requests
// and long polls before waiting for them, so the recovered panic doesn't
// wait out a long poll.
func TestReadLoopPanicCancelsLongPoll(t *testing.T) {
	b, clk := newClockBroker(t)
	if _, err := b.CreateTopic(context.Background(), "t", broker.SettingsUpdate{}); err != nil {
		t.Fatal(err)
	}
	h := newHandler(b)
	serverEnd, clientEnd := net.Pipe()
	defer clientEnd.Close()
	pc := &panicConn{Conn: serverEnd}
	done := make(chan any, 1)
	go func() {
		defer func() { done <- recover() }()
		h.Handle(context.Background(), pc)
	}()
	w, err := wire.ClientHandshake(clientEnd, &goiv1.Hello{ClientName: "test"}, clientMaxFrame)
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}
	c := startClient(clientEnd, w)
	c.send(t, &goiv1.Frame{RequestId: 1, Body: &goiv1.Frame_Fetch{Fetch: &goiv1.Fetch{Topic: "t", Group: "g", WaitMs: 30000}}})
	waitParked(t, clk, 1) // the fetch is waiting now
	pc.armed.Store(true)
	begin := time.Now()
	// The server panics mid-frame, so the rest of this write may fail.
	_ = wire.WriteFrame(clientEnd, &goiv1.Frame{Body: &goiv1.Frame_Ping{Ping: &goiv1.Ping{Nonce: 1}}}, clientMaxFrame)
	select {
	case r := <-done:
		if r == nil {
			t.Fatal("Handle returned without the panic")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("session teardown waited on the long poll after a read loop panic")
	}
	if d := time.Since(begin); d > 2*time.Second {
		t.Errorf("teardown took %v", d)
	}
	// The connection is closed and the session unregistered, so Shutdown
	// has nothing to wait for.
	c.closed(t)
	if err := h.Shutdown(context.Background()); err != nil {
		t.Errorf("Shutdown after the panic = %v", err)
	}
}
