package remote_test

import (
	"context"
	"testing"
	"time"

	"github.com/hop-/goi/client"
	"github.com/hop-/goi/internal/mcpserver/remote"
)

// F-007: a dial that ignores Close's cancel and still connects after
// Close has returned leaves nothing open: the backend closes that
// connection itself.
func TestF007ConnectionDialedAfterCloseIsClosed(t *testing.T) {
	urls := server(t, nil)
	started := make(chan struct{})
	release := make(chan struct{})
	dialed := make(chan *client.Client, 1)
	b := remote.NewRedialing(nil, func(context.Context) (*client.Client, error) {
		close(started)
		<-release // ignores its ctx, as a Dialer that bounds only itself may
		c, err := client.Dial(context.Background(), urls["tcp"])
		if err == nil {
			dialed <- c
		}
		return c, err
	})
	go func() { _, _ = b.ListTopics(context.Background()) }()
	<-started
	if err := b.Close(); err != nil {
		t.Fatalf("Close = %v", err)
	}
	close(release)
	var c *client.Client
	select {
	case c = <-dialed:
	case <-time.After(15 * time.Second):
		t.Fatal("the dial didn't connect")
	}
	waitDone(t, c)
}
