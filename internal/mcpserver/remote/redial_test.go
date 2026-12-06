package remote_test

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hop-/goi/client"
	"github.com/hop-/goi/internal/app"
	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/config"
	"github.com/hop-/goi/internal/mcpserver"
	"github.com/hop-/goi/internal/mcpserver/remote"
)

// F-061 / R-39: the bridge fetches and peeks in one bounded call: the
// message past the bound is never handed out, so the next fetch gets it
// as attempt 1 (no give-back nack spending an attempt).
func TestBridgeOneBoundedCall(t *testing.T) {
	urls := server(t, nil)
	c := dial(t, urls["tcp"])
	b := remote.New(c)
	ctx := context.Background()
	if _, err := c.Publish(ctx, "t", client.Message{Payload: []byte("aaaa")}, client.Message{Payload: []byte("bbbb")}, client.Message{Payload: []byte("cccc")}); err != nil {
		t.Fatal(err)
	}
	ms, err := b.Peek(ctx, "t", 0, 10, 9)
	if err != nil || len(ms) != 2 {
		t.Fatalf("Peek(9 bytes) = %d messages, %v", len(ms), err)
	}
	ds, err := b.Fetch(ctx, mcpserver.FetchRequest{Topic: "t", Group: "g", Max: 10, MaxBytes: 5})
	if err != nil || len(ds) != 1 || ds[0].Offset != 1 {
		t.Fatalf("Fetch(5 bytes) = %+v, %v", ds, err)
	}
	gs, err := c.GroupStats(ctx, "t", "g")
	if err != nil || gs.Pending != 1 || gs.NextOffset != 2 {
		t.Fatalf("group after the bounded fetch: %+v %v (more than the result was handed out)", gs, err)
	}
	ds, err = b.Fetch(ctx, mcpserver.FetchRequest{Topic: "t", Group: "g", Max: 10, MaxBytes: 9})
	if err != nil || len(ds) != 2 || ds[0].Offset != 2 || ds[0].DeliveryCount != 1 || ds[1].DeliveryCount != 1 {
		t.Fatalf("next Fetch = %+v, %v", ds, err)
	}
}

// restartable runs a goi server on a fixed TCP port that the test can stop
// and start again.
type restartable struct {
	t    *testing.T
	port int
	stop func()
}

func (r *restartable) start() {
	r.t.Helper()
	c := config.Default(r.t.TempDir())
	c.Host = "127.0.0.1"
	c.TCPPort = r.port
	c.QUIC, c.MCPHTTP = false, false
	c.Storage = config.StorageMemory
	a, err := app.New(c, nil, slog.New(slog.DiscardHandler))
	if err != nil {
		r.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	res := make(chan error, 1)
	go func() { res <- a.Run(ctx) }()
	select {
	case <-a.Ready():
	case err := <-res:
		cancel()
		r.t.Fatalf("server didn't start: %v", err)
	}
	stopped := false
	r.stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case <-res:
		case <-time.After(15 * time.Second):
			r.t.Error("server didn't stop")
		}
	}
	r.t.Cleanup(r.stop)
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// waitDone waits for a client connection to end.
func waitDone(t *testing.T, c *client.Client) {
	t.Helper()
	select {
	case <-c.Done():
	case <-time.After(15 * time.Second):
		t.Fatal("the connection didn't end")
	}
}

// F-062: after a server restart, the next call redials once and works;
// while the server is down a call fails unavailable and is not retried.
func TestBridgeRedialsAfterRestart(t *testing.T) {
	srv := &restartable{t: t, port: freePort(t)}
	srv.start()
	url := "tcp://127.0.0.1:" + strconv.Itoa(srv.port)
	var dials atomic.Int32
	dial := func(ctx context.Context) (*client.Client, error) {
		dials.Add(1)
		return client.Dial(ctx, url)
	}
	first, err := client.Dial(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	b := remote.NewRedialing(first, dial)
	t.Cleanup(func() { _ = b.Close() })
	ctx := context.Background()
	if _, err := b.ListTopics(ctx); err != nil {
		t.Fatal(err)
	}

	srv.stop()
	waitDone(t, first)
	if _, err := b.Publish(ctx, "t", []mcpserver.NewMessage{{Payload: []byte("x")}}); !errors.Is(err, broker.ErrUnavailable) {
		t.Fatalf("Publish with the server down = %v, want unavailable", err)
	}
	if n := dials.Load(); n != 1 {
		t.Fatalf("%d dials for one call, want 1", n)
	}

	srv.start()
	// The failed dial set a 100 ms backoff; a call inside it fails at once
	// without dialing, so poll until a call gets through.
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, err := b.ListTopics(ctx)
		if err == nil {
			break
		}
		if !errors.Is(err, broker.ErrUnavailable) || time.Now().After(deadline) {
			t.Fatalf("ListTopics after restart = %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// The failed publish was not retried behind the caller's back.
	if topics, err := b.ListTopics(ctx); err != nil || len(topics) != 0 {
		t.Errorf("topics after restart = %+v, %v; want none (the failed publish must not be retried)", topics, err)
	}
	if n := dials.Load(); n != 2 {
		t.Errorf("%d dials in total, want 2 (one failed, one after the restart)", n)
	}
}

// A redialing backend owns its connection: Close closes it, and calls
// after Close fail unavailable without dialing. A backend from New leaves
// the caller's connection open.
func TestBackendClose(t *testing.T) {
	urls := server(t, nil)
	ctx := context.Background()
	c, err := client.Dial(ctx, urls["tcp"])
	if err != nil {
		t.Fatal(err)
	}
	var dials atomic.Int32
	b := remote.NewRedialing(c, func(context.Context) (*client.Client, error) {
		dials.Add(1)
		return nil, errors.New("must not dial")
	})
	if err := b.Close(); err != nil {
		t.Fatalf("Close = %v", err)
	}
	waitDone(t, c)
	if _, err := b.ListTopics(ctx); !errors.Is(err, broker.ErrUnavailable) || dials.Load() != 0 {
		t.Errorf("after Close: %v, %d dials", err, dials.Load())
	}

	own := dial(t, urls["tcp"])
	fixed := remote.New(own)
	if err := fixed.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := own.ListTopics(ctx); err != nil {
		t.Errorf("caller's connection after New's Close: %v", err)
	}
	if _, err := fixed.ListTopics(ctx); !errors.Is(err, broker.ErrUnavailable) {
		t.Errorf("calls after Close: %v", err)
	}
}

// Without a Dialer, a lost connection stays lost: calls fail unavailable.
func TestBackendWithoutDialerAfterLoss(t *testing.T) {
	urls := server(t, nil)
	c := dial(t, urls["tcp"])
	b := remote.New(c)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	waitDone(t, c)
	if _, err := b.Peek(context.Background(), "t", 0, 1, 0); !errors.Is(err, broker.ErrUnavailable) {
		t.Errorf("Peek after loss = %v", err)
	}
}
