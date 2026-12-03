package broker

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

// Run runs the broker's background work, the retention loop (R-10), until
// ctx ends, then returns nil. It starts no goroutines: everything it does
// happens on the caller's goroutine, so nothing outlives it.
func (b *Broker) Run(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-b.clock.After(b.opts.RetentionInterval):
		}
		b.retain(ctx)
	}
}

// retain applies retention once to every topic with a max_age or
// max_messages limit (R-10). Errors are logged; a failure on one topic
// doesn't stop the others.
func (b *Broker) retain(ctx context.Context) {
	topics, err := b.store.ListTopics(ctx)
	if err != nil {
		if ctx.Err() == nil {
			b.log.Warn("retention: listing topics failed", slog.Any("error", err))
		}
		return
	}
	for _, info := range topics {
		if ctx.Err() != nil {
			return
		}
		if info.Settings.MaxAge <= 0 && info.Settings.MaxMessages <= 0 {
			continue
		}
		b.retainTopic(ctx, info)
	}
}

func (b *Broker) retainTopic(ctx context.Context, info TopicInfo) {
	ts := b.topic(info.Name)
	ts.mu.Lock()
	defer ts.mu.Unlock()
	var olderThan time.Time // zero: no age limit
	if info.Settings.MaxAge > 0 {
		olderThan = b.now().Add(-info.Settings.MaxAge)
	}
	res, err := b.store.ApplyRetention(ctx, info.Name, olderThan, info.Settings.MaxMessages)
	switch {
	case errors.Is(err, ErrNotFound): // deleted since the listing
		return
	case err != nil:
		if ctx.Err() == nil {
			b.log.Warn("retention failed", slog.String("topic", info.Name), slog.Any("error", err))
		}
		return
	}
	if res.DroppedPending > 0 {
		b.log.Warn("retention deleted in-flight messages",
			slog.String("topic", info.Name),
			slog.Int64("pending_dropped", res.DroppedPending),
			slog.Int64("deleted", res.DeletedMessages))
	} else if res.DeletedMessages > 0 {
		b.log.Debug("retention deleted messages", slog.String("topic", info.Name), slog.Int64("deleted", res.DeletedMessages))
	}
}
