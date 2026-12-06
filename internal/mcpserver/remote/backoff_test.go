package remote

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/hop-/goi/client"
	"github.com/hop-/goi/internal/broker"
)

// F-062: a failed dial backs off 100 ms, doubling to 5 s; a call inside the
// backoff fails unavailable without dialing; a successful dial resets it.
func TestRedialBackoff(t *testing.T) {
	dials := 0
	fail := true
	b := NewRedialing(nil, func(context.Context) (*client.Client, error) {
		dials++
		if fail {
			return nil, fmt.Errorf("%w: refused", client.ErrUnavailable) // as client.Dial reports a network failure
		}
		return nil, nil // a nil client is enough for conn's bookkeeping
	})
	ctx := context.Background()
	want := []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond,
		800 * time.Millisecond, 1600 * time.Millisecond, 3200 * time.Millisecond, 5 * time.Second, 5 * time.Second}
	for i, w := range want {
		if _, err := b.conn(ctx); !errors.Is(err, broker.ErrUnavailable) {
			t.Fatalf("dial %d: %v, want unavailable", i, err)
		}
		if b.backoff != w || dials != i+1 {
			t.Fatalf("after failure %d: backoff %s, dials %d; want %s, %d", i+1, b.backoff, dials, w, i+1)
		}
		// Inside the backoff: no dial.
		b.next = time.Now().Add(time.Hour)
		if _, err := b.conn(ctx); !errors.Is(err, broker.ErrUnavailable) || dials != i+1 {
			t.Fatalf("inside backoff: %v, %d dials", err, dials)
		}
		b.next = time.Time{} // the backoff has passed
	}
	fail = false
	if _, err := b.conn(ctx); err != nil {
		t.Fatalf("dial after recovery: %v", err)
	}
	if b.backoff != 0 || !b.next.IsZero() {
		t.Errorf("backoff not reset: %s, %v", b.backoff, b.next)
	}
}
