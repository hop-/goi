package sqlite_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/store/sqlite"
)

// F-056: publishers, consumers and peekers run in parallel through the
// broker on SQLite (run it with -race). Every published message is
// delivered to the group exactly once (ack_wait is long, so nothing is
// redelivered), each peek sees offsets in order without gaps from the
// first one it sees, and the final counts match.
func TestParallelPublishFetchPeek(t *testing.T) {
	const (
		publishers = 4
		perPub     = 50
		consumers  = 4
		peekers    = 2
		total      = publishers * perPub
	)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := sqlite.Open(ctx, t.TempDir(), sqlite.Options{Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	opts := broker.DefaultOptions()
	opts.Logger = log
	opts.Defaults.AckWait = 10 * time.Minute
	b, err := broker.New(s, nil, nil, opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.CreateTopic(ctx, "t", broker.SettingsUpdate{}); err != nil {
		t.Fatal(err)
	}

	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		delivered = map[int64]int{}
		acked     atomic.Int64
		published atomic.Int64
	)
	for p := range publishers {
		wg.Go(func() {
			for i := range perPub {
				msg := []broker.NewMessage{{Payload: fmt.Appendf(nil, "%d-%d", p, i)}}
				if _, err := b.Publish(ctx, "t", msg); err != nil {
					t.Errorf("publish: %v", err)
					return
				}
				published.Add(1)
			}
		})
	}
	for range consumers {
		wg.Go(func() {
			for acked.Load() < total && ctx.Err() == nil {
				ds, err := b.Fetch(ctx, broker.FetchRequest{Topic: "t", Group: "g", Max: 7, Wait: 50 * time.Millisecond})
				if err != nil {
					t.Errorf("fetch: %v", err)
					return
				}
				items := make([]broker.AckItem, len(ds))
				mu.Lock()
				for i, d := range ds {
					delivered[d.Offset]++
					items[i] = broker.AckItem{Offset: d.Offset, DeliveryCount: d.DeliveryCount}
				}
				mu.Unlock()
				if len(items) == 0 {
					continue
				}
				res, err := b.Ack(ctx, "t", "g", items)
				if err != nil {
					t.Errorf("ack: %v", err)
					return
				}
				if len(res.NotPending) != 0 {
					t.Errorf("ack: not pending %v", res.NotPending)
				}
				acked.Add(int64(len(res.Acked)))
			}
		})
	}
	for range peekers {
		wg.Go(func() {
			for acked.Load() < total && ctx.Err() == nil {
				msgs, err := b.Peek(ctx, "t", 0, 100, 0)
				if err != nil {
					t.Errorf("peek: %v", err)
					return
				}
				for i := 1; i < len(msgs); i++ {
					if msgs[i].Offset != msgs[i-1].Offset+1 {
						t.Errorf("peek: offset %d after %d", msgs[i].Offset, msgs[i-1].Offset)
						return
					}
				}
				// The group doesn't exist before the first fetch.
				if _, err := b.GroupStats(ctx, "t", "g"); err != nil && !errors.Is(err, broker.ErrNotFound) {
					t.Errorf("group stats: %v", err)
					return
				}
			}
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		t.Fatalf("timed out: published %d, acked %d", published.Load(), acked.Load())
	}
	if len(delivered) != total {
		t.Fatalf("delivered %d distinct offsets, want %d", len(delivered), total)
	}
	for off := int64(1); off <= total; off++ {
		if n := delivered[off]; n != 1 {
			t.Errorf("offset %d delivered %d times, want 1", off, n)
		}
	}
	st, err := b.GroupStats(ctx, "t", "g")
	if err != nil || st.Pending != 0 || st.Lag != 0 || st.NextOffset != total+1 {
		t.Fatalf("group stats = %+v, %v; want nothing pending, no lag, next %d", st, err, total+1)
	}
	ts, err := b.TopicStats(ctx, "t")
	if err != nil || ts.Count != total || ts.FirstOffset != 1 || ts.NextOffset != total+1 {
		t.Fatalf("topic stats = %+v, %v", ts, err)
	}
}
