package broker

import (
	"context"
	"time"
)

// wait returns a channel that is closed at the topic's next signal. A
// waiter takes it before checking for messages, so a publish between the
// check and the wait is never missed.
func (ts *topicState) wait() <-chan struct{} {
	ts.nmu.Lock()
	defer ts.nmu.Unlock()
	return ts.notify
}

// fetchWait is a long poll (R-11): it repeats fetchOnce whenever the topic
// is signalled (a publish, a nack, a group reset) or the group's earliest
// pending deadline passes, until a fetch returns messages, wait elapses
// (an empty result) or ctx ends. It never polls the store on a timer.
func (b *Broker) fetchWait(ctx context.Context, req FetchRequest, limit int, wait time.Duration) ([]Delivery, error) {
	// Hold the topic's state for the whole wait, so a publish's signal
	// finds the notifier this fetch waits on.
	ts, read, err := b.acquireExisting(ctx, req.Topic)
	if err != nil {
		return nil, err
	}
	defer b.release(req.Topic, ts)
	var timeout <-chan time.Time
	for {
		woken := ts.wait()
		out, wake, err := b.fetchOnce(ctx, req, limit, read)
		read = topicRead{} // only the first attempt can reuse it
		if err != nil || len(out) > 0 || wait <= 0 {
			return out, err
		}
		if timeout == nil {
			timeout = b.clock.After(wait)
		}
		var expiry <-chan time.Time
		if !wake.IsZero() {
			expiry = b.clock.After(wake.Sub(b.clock.Now()))
		}
		select {
		case <-woken:
		case <-expiry:
		case <-timeout:
			// One last look, so a wake-up that raced with the timeout
			// isn't lost.
			out, _, err := b.fetchOnce(ctx, req, limit, topicRead{})
			if err != nil && ctx.Err() != nil {
				return nil, nil // the wait is over anyway: an empty result
			}
			return out, err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}
