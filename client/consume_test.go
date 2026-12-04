package client

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	goiv1 "github.com/hop-/goi/api/goi/v1"
	"github.com/hop-/goi/internal/config"
	"github.com/hop-/goi/internal/server"
)

// AC-15: Consume runs the handler on every delivery, at most Concurrency
// at a time; nil acks, an error nacks (the delivery comes back with the
// next attempt); Consume returns nil when ctx ends.
func TestConsumeAcksAndNacks(t *testing.T) {
	ts := startServer(t, false, func(c *config.Config) { c.QUIC = false })
	c := dial(t, ts.urls[server.TransportTCP])
	ctx := testCtx(t)
	const n = 12
	msgs := make([]Message, n)
	for i := range msgs {
		msgs[i] = Message{Payload: []byte{byte(i)}}
	}
	offs, err := c.Publish(ctx, "work", msgs...)
	if err != nil {
		t.Fatal(err)
	}
	failOnce := offs[3]

	var (
		mu       sync.Mutex
		attempts = map[int64][]int{}
		running  atomic.Int32
		peak     atomic.Int32
		acked    atomic.Int32
	)
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	handler := func(hctx context.Context, d Delivery) error {
		if hctx == nil || d.Group != "g" || d.Topic != "work" {
			t.Errorf("handler got %+v", d)
		}
		cur := running.Add(1)
		defer running.Add(-1)
		for {
			p := peak.Load()
			if cur <= p || peak.CompareAndSwap(p, cur) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		attempts[d.Offset] = append(attempts[d.Offset], d.DeliveryCount)
		mu.Unlock()
		if d.Offset == failOnce && d.DeliveryCount == 1 {
			return errors.New("transient failure")
		}
		if acked.Add(1) == n {
			cancel() // every message handled successfully
		}
		return nil
	}
	errc := make(chan error, 1)
	go func() {
		errc <- c.Consume(cctx, "work", "g", handler, ConsumeOptions{Concurrency: 3, Wait: time.Second})
	}()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("Consume = %v, want nil when ctx ends", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("Consume didn't return after ctx ended")
	}
	if p := peak.Load(); p > 3 || p < 2 {
		t.Errorf("peak concurrency %d, want 2-3 (Concurrency 3)", p)
	}
	mu.Lock()
	defer mu.Unlock()
	if got := attempts[failOnce]; len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Errorf("failed delivery attempts = %v, want [1 2]", got)
	}
	if len(attempts) != n {
		t.Errorf("%d offsets handled, want %d", len(attempts), n)
	}
	st, err := c.GroupStats(ctx, "work", "g")
	if err != nil || st.Pending != 0 || st.Lag != 0 {
		t.Errorf("GroupStats after Consume = %+v, %v; want everything acked", st, err)
	}
}

// Consume settles a delivery after ctx ends: a handler that finishes its
// work after cancellation still acks; NackDelay delays the redelivery.
func TestConsumeSettlesAfterCancel(t *testing.T) {
	ts := startServer(t, false, func(c *config.Config) { c.QUIC = false })
	c := dial(t, ts.urls[server.TransportTCP])
	ctx := testCtx(t)
	if _, err := c.Publish(ctx, "slow", Message{Payload: []byte("a")}, Message{Payload: []byte("b")}); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(ctx)
	started := make(chan struct{}, 2)
	err := func() error {
		errc := make(chan error, 1)
		go func() {
			errc <- c.Consume(cctx, "slow", "g", func(hctx context.Context, d Delivery) error {
				started <- struct{}{}
				<-hctx.Done() // work until told to stop, then finish
				if string(d.Payload) == "a" {
					return nil
				}
				return errors.New("failed")
			}, ConsumeOptions{Concurrency: 2, NackDelay: time.Hour})
		}()
		<-started
		<-started
		cancel()
		return <-errc
	}()
	if err != nil {
		t.Fatalf("Consume = %v", err)
	}
	st, err := c.GroupStats(ctx, "slow", "g")
	if err != nil || st.Pending != 1 || st.AckFloor == 0 {
		t.Fatalf("GroupStats = %+v, %v; want a acked, b nacked with a delay (still pending)", st, err)
	}
	ds, err := c.Fetch(ctx, "slow", "g", FetchOptions{Max: 10})
	if err != nil || len(ds) != 0 {
		t.Errorf("Fetch = %v, %v; the nacked delivery is delayed an hour", ds, err)
	}
}

// Consume returns the fetch error (wrapping its sentinel) when it can't
// go on, and rejects a nil handler.
func TestConsumeErrors(t *testing.T) {
	ts := startServer(t, false, func(c *config.Config) {
		c.QUIC = false
		c.AutoCreateTopics = false
	})
	c := dial(t, ts.urls[server.TransportTCP])
	ctx := testCtx(t)
	if err := c.Consume(ctx, "t", "g", nil, ConsumeOptions{}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("nil handler = %v", err)
	}
	err := c.Consume(ctx, "missing", "g", func(context.Context, Delivery) error { return nil }, ConsumeOptions{})
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("Consume of a missing topic = %v, want ErrNotFound", err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.Consume(ctx, "t", "g", func(context.Context, Delivery) error { return nil }, ConsumeOptions{}); !errors.Is(err, ErrClosed) {
		t.Errorf("Consume on a closed client = %v", err)
	}
	// A done context returns nil at once.
	done, cancel := context.WithCancel(ctx)
	cancel()
	c2 := dial(t, ts.urls[server.TransportTCP])
	if err := c2.Consume(done, "t", "g", func(context.Context, Delivery) error { return nil }, ConsumeOptions{}); err != nil {
		t.Errorf("Consume with a done ctx = %v", err)
	}
}

// A panicking handler nacks its delivery before the panic goes on.
func TestConsumeHandlerPanicNacks(t *testing.T) {
	ts := startServer(t, false, func(c *config.Config) { c.QUIC = false })
	c := dial(t, ts.urls[server.TransportTCP])
	ctx := testCtx(t)
	if _, err := c.Publish(ctx, "p", Message{}); err != nil {
		t.Fatal(err)
	}
	ds, err := c.Fetch(ctx, "p", "g", FetchOptions{})
	if err != nil || len(ds) != 1 {
		t.Fatal(ds, err)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic didn't propagate")
			}
		}()
		c.handle(ctx, func(context.Context, Delivery) error { panic("boom") }, ds[0], 0)
	}()
	again, err := c.Fetch(ctx, "p", "g", FetchOptions{})
	if err != nil || len(again) != 1 || again[0].DeliveryCount != 2 {
		t.Errorf("after the panic = %+v, %v; want the delivery nacked and redelivered", again, err)
	}
}

// Consume's Start applies to the group it creates: StartLatest skips
// messages published before Consume began.
func TestConsumeStartLatest(t *testing.T) {
	ts := startServer(t, false, func(c *config.Config) { c.QUIC = false })
	c := dial(t, ts.urls[server.TransportTCP])
	ctx := testCtx(t)
	if _, err := c.Publish(ctx, "news", Message{Payload: []byte("old")}); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	got := make(chan string, 4)
	errc := make(chan error, 1)
	go func() {
		errc <- c.Consume(cctx, "news", "late", func(_ context.Context, d Delivery) error {
			got <- string(d.Payload)
			return nil
		}, ConsumeOptions{Start: StartLatest, Wait: 200 * time.Millisecond})
	}()
	// Publish until the group exists and has seen the new message.
	deadline := time.After(10 * time.Second)
	for {
		if _, err := c.Publish(ctx, "news", Message{Payload: []byte("new")}); err != nil {
			t.Fatal(err)
		}
		select {
		case p := <-got:
			if p != "new" {
				t.Fatalf("Consume with StartLatest delivered %q", p)
			}
			cancel()
			if err := <-errc; err != nil {
				t.Fatalf("Consume = %v", err)
			}
			return
		case <-time.After(100 * time.Millisecond):
		case <-deadline:
			t.Fatal("nothing consumed")
		}
	}
}

// A lost connection ends Consume with an error matching ErrUnavailable.
func TestConsumeConnectionLost(t *testing.T) {
	f := startFake(t, &goiv1.Welcome{IdleTimeoutMs: 60000}, func(t *testing.T, conn net.Conn) {
		readRequest(t, conn) // the first fetch; then drop the connection
	})
	c := dial(t, f.url)
	err := c.Consume(testCtx(t), "t", "g", func(context.Context, Delivery) error { return nil }, ConsumeOptions{})
	if !errors.Is(err, ErrUnavailable) {
		t.Errorf("Consume = %v, want ErrUnavailable", err)
	}
}
