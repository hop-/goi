package remote

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hop-/goi/client"
	"github.com/hop-/goi/internal/broker"
)

// blockingDialer is a Dialer that blocks until released or its ctx ends.
type blockingDialer struct {
	dials   atomic.Int32
	started chan context.Context // each dial's ctx, as it starts
	release chan struct{}        // closed to let dials return result
	result  *client.Client
}

func newBlockingDialer(result *client.Client) *blockingDialer {
	return &blockingDialer{started: make(chan context.Context, 8), release: make(chan struct{}), result: result}
}

func (d *blockingDialer) dial(ctx context.Context) (*client.Client, error) {
	d.dials.Add(1)
	d.started <- ctx
	select {
	case <-d.release:
		return d.result, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (d *blockingDialer) waitStarted(t *testing.T) context.Context {
	t.Helper()
	select {
	case ctx := <-d.started:
		return ctx
	case <-time.After(10 * time.Second):
		t.Fatal("the dial didn't start")
		return nil
	}
}

type connResult struct {
	c   *client.Client
	err error
}

func goConn(b *Backend, ctx context.Context) <-chan connResult {
	res := make(chan connResult, 1)
	go func() {
		c, err := b.conn(ctx)
		res <- connResult{c, err}
	}()
	return res
}

func receive(t *testing.T, what string, res <-chan connResult) connResult {
	t.Helper()
	select {
	case r := <-res:
		return r
	case <-time.After(10 * time.Second):
		t.Fatalf("%s didn't return while the dial was in flight", what)
		return connResult{}
	}
}

// F-007: while a dial is in flight, other calls share it (one dial in
// all) and each returns when its own ctx ends; the dial isn't cancelled
// by a caller that gave up, and the callers still waiting get its result.
func TestF007CallsShareOneDialAndHonourCtx(t *testing.T) {
	sentinel := &client.Client{} // conn only compares it; never used
	d := newBlockingDialer(sentinel)
	b := NewRedialing(nil, d.dial)

	first := goConn(b, context.Background())
	dctx := d.waitStarted(t)

	ctx, cancel := context.WithCancel(context.Background())
	gaveUp := goConn(b, ctx)
	waiting := goConn(b, context.Background())
	cancel()
	r := receive(t, "a call whose ctx ended", gaveUp)
	if !errors.Is(r.err, context.Canceled) || r.c != nil {
		t.Errorf("call whose ctx ended = %v, %v; want context.Canceled", r.c, r.err)
	}
	if err := dctx.Err(); err != nil {
		t.Errorf("the shared dial's ctx ended with a waiter's: %v", err)
	}

	close(d.release)
	for name, res := range map[string]<-chan connResult{"the dialing call": first, "a waiting call": waiting} {
		if r := receive(t, name, res); r.err != nil || r.c != sentinel {
			t.Errorf("%s = %v, %v; want the dialed connection", name, r.c, r.err)
		}
	}
	if n := d.dials.Load(); n != 1 {
		t.Errorf("%d dials for concurrent calls, want 1", n)
	}
	b.mu.Lock()
	if b.c != sentinel || b.dialing != nil {
		t.Errorf("after the dial: c %v, dialing %v", b.c, b.dialing)
	}
	b.c = nil // the sentinel can't be closed
	b.mu.Unlock()
}

// F-007: a dial that fails is shared too: every waiter gets an
// unavailable error, and the backoff applies once.
func TestF007SharedDialFailure(t *testing.T) {
	release := make(chan struct{})
	var dials atomic.Int32
	started := make(chan struct{}, 1)
	b := NewRedialing(nil, func(context.Context) (*client.Client, error) {
		dials.Add(1)
		started <- struct{}{}
		<-release
		return nil, client.ErrUnavailable
	})
	a := goConn(b, context.Background())
	<-started
	c := goConn(b, context.Background())
	// c joins the dial in flight, or, if it comes after the failure, is
	// refused by the backoff: either way unavailable, with one dial.
	close(release)
	for name, res := range map[string]<-chan connResult{"first": a, "second": c} {
		if r := receive(t, name, res); !errors.Is(r.err, broker.ErrUnavailable) {
			t.Errorf("%s = %v, want unavailable", name, r.err)
		}
	}
	if b.backoff != minRedialBackoff {
		t.Errorf("backoff = %s, want %s (one failure)", b.backoff, minRedialBackoff)
	}
	if n := dials.Load(); n != 1 {
		t.Errorf("%d dials, want 1", n)
	}
}

// F-007: Close during a dial returns without waiting for it, cancels the
// dial, and a waiting call fails unavailable.
func TestF007CloseDuringDial(t *testing.T) {
	d := newBlockingDialer(nil)
	b := NewRedialing(nil, d.dial)
	waiting := goConn(b, context.Background())
	dctx := d.waitStarted(t)

	closed := make(chan error, 1)
	go func() { closed <- b.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Errorf("Close = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close waited for the dial")
	}
	select {
	case <-dctx.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("Close didn't cancel the dial")
	}
	if r := receive(t, "the waiting call", waiting); !errors.Is(r.err, broker.ErrUnavailable) {
		t.Errorf("waiting call = %v, want unavailable", r.err)
	}
	if _, err := b.conn(context.Background()); !errors.Is(err, broker.ErrUnavailable) || !errors.Is(err, client.ErrClosed) {
		t.Errorf("call after Close = %v, want unavailable (closed)", err)
	}
	if n := d.dials.Load(); n != 1 {
		t.Errorf("%d dials, want 1", n)
	}
}
