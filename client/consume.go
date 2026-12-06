package client

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/hop-/goi/internal/broker"
)

// Handler processes one delivery for Consume. Returning nil acks it;
// returning an error nacks it for redelivery. ctx ends when Consume's
// context does.
type Handler func(ctx context.Context, d Delivery) error

// ConsumeOptions are the options of Consume.
type ConsumeOptions struct {
	// Concurrency is how many handlers run at once; 0 means 1.
	Concurrency int
	// Wait is each fetch's long-poll wait; 0 means 30 s, the server's
	// cap.
	Wait time.Duration
	// NackDelay delays the redelivery of a delivery whose handler failed.
	NackDelay time.Duration
	// Start applies only when Consume creates the group.
	Start Start
	// MaxBytes bounds each fetch's result in bytes, like
	// FetchOptions.MaxBytes; 0 means the server's MAX_FETCH_BYTES.
	MaxBytes int64
}

// settleTimeout bounds the ack or nack after a handler returns, which
// runs even when Consume's context has ended.
const settleTimeout = 10 * time.Second

// Consume fetches deliveries of topic for group and runs handler on each,
// up to opts.Concurrency at a time: a nil result acks the delivery, an
// error nacks it after opts.NackDelay. It returns nil when ctx ends,
// after the running handlers have returned and their deliveries are
// settled, or the first fetch error otherwise (a closed client, a lost
// connection, an unknown topic …), or an error matching ErrProtocol when
// the server returns more deliveries than asked for (the excess is nacked
// at once). A delivery whose ack or nack fails
// (ErrNotPending after its deadline passed, say) is left to the server's
// redelivery.
func (c *Client) Consume(ctx context.Context, topic, group string, handler Handler, opts ConsumeOptions) error {
	if handler == nil {
		return fmt.Errorf("consume: %w: handler is nil", ErrInvalidArgument)
	}
	n := max(opts.Concurrency, 1)
	wait := opts.Wait
	if wait <= 0 {
		wait = broker.MaxWait // the server's cap (R-11)
	}
	slots := make(chan struct{}, n)
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		// Wait for a free handler slot, then fetch as many deliveries as
		// there are free slots, so none waits unprocessed past its
		// deadline.
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return nil
		}
		free := 1
	fill:
		for free < n {
			select {
			case slots <- struct{}{}:
				free++
			default:
				break fill
			}
		}
		// One fetch asks for at most MaxFetchMessages (R-21), however many
		// slots are free.
		limit := min(free, broker.MaxFetchMessages)
		ds, err := c.Fetch(ctx, topic, group, FetchOptions{Max: limit, Wait: wait, Start: opts.Start, MaxBytes: opts.MaxBytes})
		if err != nil {
			for range free {
				<-slots
			}
			if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
				return nil
			}
			return fmt.Errorf("consume %s/%s: %w", topic, group, err)
		}
		var excess []Delivery
		if len(ds) > limit {
			// A server that returns more than asked for breaks R-21; the
			// extra deliveries are given back.
			ds, excess = ds[:limit], ds[limit:]
		}
		for i := len(ds); i < free; i++ {
			<-slots // fewer deliveries than slots
		}
		for _, d := range ds {
			wg.Go(func() {
				defer func() { <-slots }()
				c.handle(ctx, handler, d, opts.NackDelay)
			})
		}
		if excess != nil {
			c.giveBack(ctx, topic, group, excess)
			return fmt.Errorf("consume %s/%s: %w: the server returned %d deliveries for max %d", topic, group, ErrProtocol, limit+len(excess), limit)
		}
	}
}

// giveBack nacks deliveries Consume can't run, without delay, so they are
// redelivered at once, in batches no larger than a Nack takes
// (MaxFetchMessages items). It runs even when ctx has ended.
func (c *Client) giveBack(ctx context.Context, topic, group string, ds []Delivery) {
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
	defer cancel()
	for batch := range slices.Chunk(ds, broker.MaxFetchMessages) {
		items := make([]AckItem, len(batch))
		for i, d := range batch {
			items[i] = AckItem{Offset: d.Offset, DeliveryCount: d.DeliveryCount}
		}
		// A failure leaves them to the server's redelivery after their
		// ack wait; Consume reports the protocol error either way.
		_, _ = c.Nack(sctx, topic, group, items, NackOptions{})
	}
}

// handle runs the handler on d and settles d. A panicking handler counts
// as a failure (the delivery is nacked) and the panic is re-raised.
func (c *Client) handle(ctx context.Context, handler Handler, d Delivery, nackDelay time.Duration) {
	herr := errors.New("handler panicked")
	defer func() {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleTimeout)
		defer cancel()
		// A settle error (not pending, connection gone) leaves the
		// delivery to the server's redelivery; there is no one to report
		// it to.
		if herr == nil {
			_ = d.Ack(sctx)
		} else {
			_ = d.Nack(sctx, nackDelay)
		}
	}()
	herr = handler(ctx, d)
}
