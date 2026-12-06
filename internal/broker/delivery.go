package broker

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"
)

// Publish appends msgs to topic as one batch and returns their offsets
// (R-18, R-20). A missing topic is created with the default settings when
// AutoCreateTopics is on; dead-letter topics are never auto-created.
func (b *Broker) Publish(ctx context.Context, topic string, msgs []NewMessage) ([]int64, error) {
	const op = "publish"
	if err := b.authorize(ctx, op, ActionPublish, Resource{Topic: topic}); err != nil {
		return nil, err
	}
	if err := ValidateName("topic", topic); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if err := b.checkBatch(msgs); err != nil {
		return nil, fmt.Errorf("%s: topic %q: %w", op, topic, err)
	}
	if err := b.ensureTopic(ctx, topic); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	offsets, err := b.store.Append(ctx, topic, msgs, b.now())
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	b.signal(topic)
	return offsets, nil
}

// checkBatch applies the R-20 limits to a publish batch.
func (b *Broker) checkBatch(msgs []NewMessage) error {
	if len(msgs) == 0 {
		return fmt.Errorf("%w: a batch needs at least one message", ErrInvalidArgument)
	}
	if len(msgs) > MaxBatchSize {
		return fmt.Errorf("%w: batch of %d messages; the limit is %d", ErrLimitExceeded, len(msgs), MaxBatchSize)
	}
	var total int64
	for i, m := range msgs {
		size := m.Size()
		if size > b.opts.MaxMessageBytes {
			return fmt.Errorf("%w: message %d is %d bytes; the limit is %d (MAX_MESSAGE_BYTES)", ErrLimitExceeded, i, size, b.opts.MaxMessageBytes)
		}
		total += size
	}
	if limit := 4 * b.opts.MaxMessageBytes; total > limit {
		return fmt.Errorf("%w: batch is %d bytes; the limit is %d (4 × MAX_MESSAGE_BYTES)", ErrLimitExceeded, total, limit)
	}
	return nil
}

// ensureTopic makes sure a topic exists for a publish (R-18).
func (b *Broker) ensureTopic(ctx context.Context, topic string) error {
	_, err := b.store.GetTopic(ctx, topic)
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	if !b.opts.AutoCreateTopics {
		return fmt.Errorf("%w; hint: create it first (AUTO_CREATE_TOPICS is off)", err)
	}
	if IsDLQ(topic) {
		return fmt.Errorf("%w; hint: dead-letter topics are created by dead-lettering, not by publishing", err)
	}
	if _, err := b.store.CreateTopic(ctx, topic, b.opts.Defaults, b.now()); err != nil && !errors.Is(err, ErrAlreadyExists) {
		return err
	}
	return nil
}

// Fetch hands out up to req.Max messages to the consumers of req.Group:
// expired in-flight messages first, lowest offset first, then new ones
// from the group's next offset (R-3), each with a fresh deadline and an
// incremented delivery count (R-4). Expired messages that reached
// max_deliver are dead-lettered instead (R-8). The group is created on
// first fetch (R-9). With req.Wait > 0, Fetch waits up to req.Wait
// (capped at MaxWait) for a message (R-11).
func (b *Broker) Fetch(ctx context.Context, req FetchRequest) ([]Delivery, error) {
	const op = "fetch"
	if err := b.authorize(ctx, op, ActionConsume, Resource{Topic: req.Topic, Group: req.Group}); err != nil {
		return nil, err
	}
	limit, err := checkFetch(req)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	out, err := b.fetchWait(ctx, req, limit, min(req.Wait, MaxWait))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	return out, nil
}

// checkFetch validates a fetch request and returns its effective max.
func checkFetch(req FetchRequest) (int, error) {
	if err := ValidateName("topic", req.Topic); err != nil {
		return 0, err
	}
	if err := ValidateName("group", req.Group); err != nil {
		return 0, err
	}
	limit := req.Max
	if limit == 0 {
		limit = 1
	}
	if limit < 1 || limit > MaxFetchMessages {
		return 0, fmt.Errorf("%w: max %d must be 1-%d", ErrInvalidArgument, req.Max, MaxFetchMessages)
	}
	if req.Wait < 0 {
		return 0, fmt.Errorf("%w: wait %s must not be negative", ErrInvalidArgument, req.Wait)
	}
	if req.MaxBytes < 0 {
		return 0, fmt.Errorf("%w: max bytes %d must not be negative", ErrInvalidArgument, req.MaxBytes)
	}
	if req.Start != StartEarliest && req.Start != StartLatest {
		return 0, fmt.Errorf("%w: unknown start %d", ErrInvalidArgument, req.Start)
	}
	return limit, nil
}

// fetchOnce runs one fetch attempt for req (at most limit deliveries)
// under the topic lock and persists its changes in one store call. It also returns the group's earliest pending
// deadline after the fetch (zero when nothing is pending), the next time
// an expiry could make a message available.
func (b *Broker) fetchOnce(ctx context.Context, req FetchRequest, limit int) ([]Delivery, time.Time, error) {
	topic, group := req.Topic, req.Group
	unlock := b.lockTopic(topic)
	defer unlock()

	info, err := b.store.GetTopic(ctx, topic)
	if err != nil {
		return nil, time.Time{}, err
	}
	now := b.now()
	g, err := b.store.GetOrCreateGroup(ctx, topic, group, req.Start, now)
	if err != nil {
		return nil, time.Time{}, err
	}
	deadline := now.Add(info.Settings.AckWait)
	maxDeliver := info.Settings.MaxDeliver
	if IsDLQ(topic) {
		maxDeliver = 0 // R-8: a .dlq topic has no DLQ of its own
	}
	change := b.newChange(topic, group, now)
	var out []Delivery
	var bytes int64
	budget := b.byteBound(req.MaxBytes)
	full := func(size int64) bool { return len(out) > 0 && bytes+size > budget }
	expiredLeft := false // the byte budget stopped the expired pass

	// Expired in-flight messages first, lowest offset first (R-3).
	var expired []int64
	for off, p := range g.Pending {
		if !p.Deadline.After(now) {
			expired = append(expired, off)
		}
	}
	slices.Sort(expired)
	if len(expired) > 0 {
		msgs, err := b.store.ReadMessages(ctx, topic, expired)
		if err != nil {
			return nil, time.Time{}, err
		}
		byOffset := make(map[int64]Message, len(msgs))
		for _, m := range msgs {
			byOffset[m.Offset] = m
		}
	expiredLoop:
		for _, off := range expired {
			if len(out) >= limit {
				break
			}
			m, ok := byOffset[off]
			if !ok { // removed by retention since; nothing to deliver
				change.Remove = append(change.Remove, off)
				continue
			}
			p := g.Pending[off]
			switch {
			case maxDeliver > 0 && p.DeliveryCount >= maxDeliver:
				b.deadLetter(&change, m, group, ReasonMaxDeliver)
			case full(m.Size()):
				expiredLeft = true
				break expiredLoop
			default:
				p.DeliveryCount++
				p.Deadline = deadline
				change.Set[off] = p
				bytes += m.Size()
				out = append(out, delivery(topic, m, p))
			}
		}
	}

	// Then new messages from the group's cursor, only once no expired
	// message is left behind (R-3).
	if !expiredLeft && len(out) < limit && (len(out) == 0 || bytes < budget) {
		msgs, err := b.store.ReadRange(ctx, topic, g.NextOffset, limit-len(out), budget-bytes)
		if err != nil {
			return nil, time.Time{}, err
		}
		for _, m := range msgs {
			if full(m.Size()) {
				break
			}
			p := PendingEntry{DeliveryCount: 1, Deadline: deadline}
			change.Set[m.Offset] = p
			change.NextOffset = m.Offset + 1
			bytes += m.Size()
			out = append(out, delivery(topic, m, p))
		}
	}

	if err := b.apply(ctx, change); err != nil {
		return nil, time.Time{}, err
	}
	return out, earliestDeadline(g.Pending, change), nil
}

// byteBound returns a fetch or peek result's byte bound: maxBytes when it
// is positive and below MaxFetchBytes, else MaxFetchBytes (R-21, R-39).
func (b *Broker) byteBound(maxBytes int64) int64 {
	if maxBytes > 0 {
		return min(maxBytes, b.opts.MaxFetchBytes)
	}
	return b.opts.MaxFetchBytes
}

func delivery(topic string, m Message, p PendingEntry) Delivery {
	return Delivery{Topic: topic, Message: m, DeliveryCount: p.DeliveryCount, AckDeadline: p.Deadline}
}

// earliestDeadline returns the earliest deadline of pending after change,
// or the zero time when nothing is pending, in one pass over each.
func earliestDeadline(pending map[int64]PendingEntry, change GroupChange) time.Time {
	removed := make(map[int64]struct{}, len(change.Remove))
	for _, off := range change.Remove {
		removed[off] = struct{}{}
	}
	var earliest time.Time
	consider := func(off int64, d time.Time) {
		if _, gone := removed[off]; !gone && (earliest.IsZero() || d.Before(earliest)) {
			earliest = d
		}
	}
	for off, p := range pending {
		if _, replaced := change.Set[off]; !replaced {
			consider(off, p.Deadline)
		}
	}
	for off, p := range change.Set {
		consider(off, p.Deadline)
	}
	return earliest
}

// newChange returns an empty change set for a group.
func (b *Broker) newChange(topic, group string, now time.Time) GroupChange {
	return GroupChange{
		Topic:       topic,
		Group:       group,
		Set:         map[int64]PendingEntry{},
		DLQTopic:    DLQName(topic),
		DLQSettings: b.dlqSettings(),
		Now:         now,
	}
}

// dlqSettings are the settings of a new dead-letter topic: the defaults
// with max_deliver forced to 0 (R-8).
func (b *Broker) dlqSettings() TopicSettings {
	s := b.opts.Defaults
	s.MaxDeliver = 0
	return s
}

// apply persists a change set unless it is empty. Dead letters are
// appends to the DLQ topic, so they wake fetches waiting on it (R-11).
// The caller holds the source topic's lock; signalling takes only the
// DLQ's notifier lock.
func (b *Broker) apply(ctx context.Context, c GroupChange) error {
	if c.NextOffset == 0 && len(c.Set) == 0 && len(c.Remove) == 0 && len(c.DeadLetters) == 0 {
		return nil
	}
	if err := b.store.ApplyGroupChange(ctx, c); err != nil {
		return err
	}
	if len(c.DeadLetters) > 0 {
		b.signal(c.DLQTopic)
	}
	return nil
}

// deadLetter adds m's dead-lettering to the change set: a copy in the DLQ
// with the goi-dlq-* headers and its removal from pending (R-8).
func (b *Broker) deadLetter(c *GroupChange, m Message, group, reason string) {
	h := make(map[string]string, len(m.Headers)+4)
	maps.Copy(h, m.Headers)
	h[HeaderDLQTopic] = c.Topic
	h[HeaderDLQOffset] = strconv.FormatInt(m.Offset, 10)
	h[HeaderDLQGroup] = group
	h[HeaderDLQReason] = reason
	c.DeadLetters = append(c.DeadLetters, NewMessage{Headers: h, Payload: m.Payload})
	c.Remove = append(c.Remove, m.Offset)
}

// Ack removes the matching items from the group's in-flight messages
// (R-5). An item matches when its offset is in flight and its
// DeliveryCount is 0 (any attempt) or the offset's current attempt. Items
// that don't match, such as a late ack for an earlier attempt of a
// redelivered message, are reported in NotPending, not as an error, and
// leave the pending entry untouched.
func (b *Broker) Ack(ctx context.Context, topic, group string, items []AckItem) (AckResult, error) {
	const op = "ack"
	var res AckResult
	err := b.updatePending(ctx, op, topic, group, items, nil, func(c *GroupChange, off int64, _ PendingEntry, _ time.Duration) {
		c.Remove = append(c.Remove, off)
		res.Acked = append(res.Acked, off)
	}, &res.NotPending)
	if err != nil {
		return AckResult{}, err
	}
	return res, nil
}

// Nack makes the matching in-flight items (R-5's matching rule) eligible
// for redelivery after req.Delay (R-6), or dead-letters them at once with
// req.DeadLetter (R-8). Items that don't match are reported in NotPending.
func (b *Broker) Nack(ctx context.Context, req NackRequest) (NackResult, error) {
	const op = "nack"
	check := func() error {
		if req.Delay < 0 {
			return fmt.Errorf("%w: delay %s must not be negative", ErrInvalidArgument, req.Delay)
		}
		if req.DeadLetter && IsDLQ(req.Topic) {
			return fmt.Errorf("topic %q: %w: a dead-letter topic has no dead-letter topic of its own", req.Topic, ErrInvalidArgument)
		}
		return nil
	}
	var res NackResult
	var dead []int64
	err := b.updatePending(ctx, op, req.Topic, req.Group, req.Items, check, func(c *GroupChange, off int64, p PendingEntry, _ time.Duration) {
		if req.DeadLetter {
			dead = append(dead, off)
			return
		}
		p.Deadline = c.Now.Add(req.Delay)
		c.Set[off] = p
		res.Nacked = append(res.Nacked, off)
	}, &res.NotPending, func(ctx context.Context, c *GroupChange) error {
		if len(dead) == 0 {
			return nil
		}
		msgs, err := b.store.ReadMessages(ctx, req.Topic, dead)
		if err != nil {
			return err
		}
		found := make(map[int64]bool, len(msgs))
		for _, m := range msgs {
			found[m.Offset] = true
			b.deadLetter(c, m, req.Group, ReasonNack)
			res.Nacked = append(res.Nacked, m.Offset)
		}
		for _, off := range dead {
			if !found[off] { // removed by retention: nothing left to dead-letter
				c.Remove = append(c.Remove, off)
				res.NotPending = append(res.NotPending, off)
			}
		}
		return nil
	})
	if err != nil {
		return NackResult{}, err
	}
	slices.Sort(res.Nacked)
	slices.Sort(res.NotPending)
	if len(res.Nacked) > 0 && !req.DeadLetter {
		b.signal(req.Topic) // a nack may make messages available now
	}
	return res, nil
}

// Extend resets the deadline of the matching in-flight items (R-5's
// matching rule) to now + ack_wait without changing their delivery count
// (R-7). Items that don't match are reported in NotPending.
func (b *Broker) Extend(ctx context.Context, topic, group string, items []AckItem) (ExtendResult, error) {
	const op = "extend"
	var res ExtendResult
	earlier := false
	err := b.updatePending(ctx, op, topic, group, items, nil, func(c *GroupChange, off int64, p PendingEntry, ackWait time.Duration) {
		d := c.Now.Add(ackWait)
		earlier = earlier || d.Before(p.Deadline)
		p.Deadline = d
		c.Set[off] = p
		res.Extended = append(res.Extended, off)
	}, &res.NotPending)
	if err != nil {
		return ExtendResult{}, err
	}
	if earlier {
		// A lowered ack_wait moved a deadline earlier: waiting fetches
		// re-arm their expiry timers.
		b.signal(topic)
	}
	return res, nil
}

// ReleaseDeliveries gives back deliveries that a fetch recorded but whose
// caller is gone, such as a Fetch cancelled after the store commit (R-38):
// each matching item's deadline becomes now and its delivery count goes
// back down by one, so the release doesn't use up an attempt toward
// max_deliver. It is attempt-scoped (D12): an item matches only while the
// offset's current delivery count is the item's, so a redelivery since
// is left alone. Items must name an attempt (DeliveryCount >= 1). It is
// not a wire request; the server calls it for a cancelled fetch. Released
// offsets are returned sorted; the others are in notPending.
func (b *Broker) ReleaseDeliveries(ctx context.Context, topic, group string, items []AckItem) (released, notPending []int64, err error) {
	const op = "release"
	check := func() error {
		for _, it := range items {
			if it.DeliveryCount < 1 {
				return fmt.Errorf("%w: offset %d: a release names an attempt; delivery_count %d must be at least 1", ErrInvalidArgument, it.Offset, it.DeliveryCount)
			}
		}
		return nil
	}
	err = b.updatePending(ctx, op, topic, group, items, check, func(c *GroupChange, off int64, p PendingEntry, _ time.Duration) {
		p.DeliveryCount--
		p.Deadline = c.Now
		c.Set[off] = p
		released = append(released, off)
	}, &notPending)
	if err != nil {
		return nil, nil, err
	}
	if len(released) > 0 {
		b.signal(topic) // the released messages are available now
	}
	return released, notPending, nil
}

// updatePending is the shared body of Ack, Nack, Extend and
// ReleaseDeliveries: it checks
// the request (names, items, then the optional check), then, under the
// topic lock, calls each for every distinct offset whose items match its
// current attempt (R-5), in ascending order, collects the others in
// notPending, runs the optional finish step, and persists the change in
// one store call.
func (b *Broker) updatePending(
	ctx context.Context, op, topic, group string, items []AckItem,
	check func() error,
	each func(c *GroupChange, off int64, p PendingEntry, ackWait time.Duration),
	notPending *[]int64,
	finish ...func(ctx context.Context, c *GroupChange) error,
) error {
	if err := b.authorize(ctx, op, ActionConsume, Resource{Topic: topic, Group: group}); err != nil {
		return err
	}
	if err := ValidateName("topic", topic); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	if err := ValidateName("group", group); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	if check != nil {
		if err := check(); err != nil {
			return fmt.Errorf("%s: %w", op, err)
		}
	}
	if len(items) > MaxFetchMessages {
		return fmt.Errorf("%s: %w: %d items; the limit is %d", op, ErrLimitExceeded, len(items), MaxFetchMessages)
	}
	for _, it := range items {
		if it.DeliveryCount < 0 {
			return fmt.Errorf("%s: %w: offset %d: delivery_count %d must not be negative", op, ErrInvalidArgument, it.Offset, it.DeliveryCount)
		}
	}
	unlock := b.lockTopic(topic)
	defer unlock()

	info, err := b.store.GetTopic(ctx, topic)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	g, err := b.store.GetGroup(ctx, topic, group)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	change := b.newChange(topic, group, b.now())
	for _, off := range matchItems(items, g.Pending, notPending) {
		each(&change, off, g.Pending[off], info.Settings.AckWait)
	}
	for _, f := range finish {
		if err := f(ctx, &change); err != nil {
			return fmt.Errorf("%s: %w", op, err)
		}
	}
	if err := b.apply(ctx, change); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	return nil
}

// matchItems applies R-5's matching rule: it returns, in ascending order,
// the distinct offsets that are pending and named by at least one item
// whose DeliveryCount is 0 or the offset's current attempt, and appends
// every other distinct offset to notPending. Items naming the same offset
// collapse into one, so a matching item wins over a stale one.
func matchItems(items []AckItem, pending map[int64]PendingEntry, notPending *[]int64) []int64 {
	matched := make(map[int64]bool, len(items))
	for _, it := range items {
		p, ok := pending[it.Offset]
		m := ok && (it.DeliveryCount == 0 || it.DeliveryCount == p.DeliveryCount)
		matched[it.Offset] = matched[it.Offset] || m
	}
	var out []int64
	for _, off := range slices.Sorted(maps.Keys(matched)) {
		if matched[off] {
			out = append(out, off)
		} else {
			*notPending = append(*notPending, off)
		}
	}
	return out
}
