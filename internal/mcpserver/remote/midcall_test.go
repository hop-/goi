package remote_test

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	goiv1 "github.com/hop-/goi/api/goi/v1"
	"github.com/hop-/goi/client"
	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/mcpserver/remote"
	"github.com/hop-/goi/internal/wire"
)

// 019 F-013: the bridge never retries a failed call. With an injected
// Dialer to a scripted server that drops the connection once the call's
// request is on the wire, the call fails unavailable, and nothing is sent
// a second time: one connection, one request.
func TestBridgeDropMidCallNotRetried(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var accepts, requests atomic.Int32
	served := make(chan struct{})
	go func() {
		defer close(served)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return // the listener closed
			}
			accepts.Add(1)
			if _, err := wire.ServerHandshake(conn, 1<<20, func(*goiv1.Hello) *goiv1.Welcome {
				return &goiv1.Welcome{IdleTimeoutMs: 60000}
			}); err != nil {
				t.Errorf("handshake: %v", err)
				_ = conn.Close()
				return
			}
			for {
				f, err := wire.ReadFrame(conn, 1<<20)
				if err != nil {
					break
				}
				if f.GetPing() == nil {
					requests.Add(1)
					break // drop the connection mid-call, never answering
				}
			}
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-served
	})

	var dials atomic.Int32
	url := "tcp://" + ln.Addr().String()
	b := remote.NewRedialing(nil, func(ctx context.Context) (*client.Client, error) {
		dials.Add(1)
		return client.Dial(ctx, url)
	})
	t.Cleanup(func() { _ = b.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := b.ListTopics(ctx); !errors.Is(err, broker.ErrUnavailable) {
		t.Fatalf("ListTopics over a dropped connection = %v, want unavailable", err)
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("the server read %d requests, want 1", n)
	}
	if a, d := accepts.Load(), dials.Load(); a != 1 || d != 1 {
		t.Errorf("%d dials, %d connections; want 1 each (no retry)", d, a)
	}
}
