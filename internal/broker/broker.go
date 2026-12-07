// Package broker implements goi's delivery semantics (spec §2, rules
// R-1–R-22) over a Store. It has no network code: transports and the MCP
// server call its methods, passing the caller's Principal in the context
// (WithPrincipal), and every public request method consults the
// Authorizer before doing anything else.
package broker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// Limits of R-11, R-20 and R-21.
const (
	MaxWait          = 30 * time.Second // longest Fetch wait (R-11)
	MaxBatchSize     = 1000             // messages per Publish (R-20)
	MaxFetchMessages = 1000             // Fetch and Peek max (R-21)
)

// Options are the broker's defaults and limits. The app maps them from
// config.Config (DEFAULT_*, AUTO_CREATE_TOPICS, RETENTION_INTERVAL,
// MAX_MESSAGE_BYTES, MAX_FETCH_BYTES).
type Options struct {
	// Defaults are the settings of new topics (R-19).
	Defaults TopicSettings
	// AutoCreateTopics lets Publish create a missing topic (R-18).
	AutoCreateTopics bool
	// RetentionInterval is how often Run applies retention (R-10).
	RetentionInterval time.Duration
	// MaxMessageBytes bounds one message; a batch holds at most four
	// times as much (R-20).
	MaxMessageBytes int64
	// MaxFetchBytes bounds a Fetch or Peek result (R-21).
	MaxFetchBytes int64
	// Logger receives the broker's logs; nil uses slog.Default().
	Logger *slog.Logger
}

// DefaultOptions returns the spec defaults (the values of an empty
// configuration).
func DefaultOptions() Options {
	return Options{
		Defaults: TopicSettings{
			MaxAge:     168 * time.Hour,
			AckWait:    30 * time.Second,
			MaxDeliver: 5,
		},
		AutoCreateTopics:  true,
		RetentionInterval: time.Minute,
		MaxMessageBytes:   1 << 20,
		MaxFetchBytes:     4 << 20,
	}
}

// Broker implements the delivery, topic and limit rules over a Store. It
// is safe for concurrent use. State changes of one topic's groups are
// serialized by a per-topic lock, and each is persisted by one Store call
// before the method returns (R-12).
type Broker struct {
	store Store
	clock Clock
	auth  Authorizer
	opts  Options
	log   *slog.Logger

	mu     sync.Mutex
	topics map[string]*topicState // only topics some call is using

	// topicWrites counts changes to topics' info (settings, deletion),
	// each made under its topic's lock. A topic read before the lock is
	// still current under it while the count hasn't moved (topicRead).
	topicWrites atomic.Uint64
}

// topicRead is a topic read before its lock was taken (acquireExisting),
// with the topicWrites count from before the read.
type topicRead struct {
	info TopicInfo
	gen  uint64
	ok   bool // a read was made
}

// topicInfo returns the topic's info under its lock: r's when no topic
// write happened since r was read, else a new read (F-026). The topic's
// lock must be held.
func (b *Broker) topicInfo(ctx context.Context, name string, r topicRead) (TopicInfo, error) {
	if r.ok && b.topicWrites.Load() == r.gen {
		return r.info, nil
	}
	return b.store.GetTopic(ctx, name)
}

// topicWritten counts a change to a topic's info. Call it under the
// topic's lock, after the change.
func (b *Broker) topicWritten() { b.topicWrites.Add(1) }

// topicState is the broker's in-memory companion of a topic: the lock
// that serializes its group-state changes and the notifier that wakes
// waiting fetches. It is reference-counted: it exists in Broker.topics
// only while a call holds it (a lock holder or a waiting fetch), so the
// map stays bounded by the calls in progress, whatever names clients
// send, and a deleted topic leaves nothing behind.
type topicState struct {
	refs int // guarded by Broker.mu

	mu sync.Mutex // serializes group-state changes of the topic

	nmu    sync.Mutex
	notify chan struct{} // closed and replaced by signal
}

// New returns a broker over store. A nil clock uses SystemClock and a nil
// authorizer AllowAll. It fails with ErrInvalidArgument when an option is
// out of range.
func New(store Store, clock Clock, auth Authorizer, opts Options) (*Broker, error) {
	if store == nil {
		return nil, fmt.Errorf("broker: %w: store is nil", ErrInvalidArgument)
	}
	if clock == nil {
		clock = SystemClock{}
	}
	if auth == nil {
		auth = AllowAll{}
	}
	if err := validateSettings(opts.Defaults); err != nil {
		return nil, fmt.Errorf("broker: default topic settings: %w", err)
	}
	var errs []error
	if opts.RetentionInterval <= 0 {
		errs = append(errs, errors.New("retention interval must be greater than 0"))
	}
	if opts.MaxMessageBytes <= 0 {
		errs = append(errs, errors.New("max message bytes must be greater than 0"))
	}
	if opts.MaxFetchBytes <= 0 {
		errs = append(errs, errors.New("max fetch bytes must be greater than 0"))
	}
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("broker: %w: %w", ErrInvalidArgument, err)
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Broker{
		store:  store,
		clock:  clock,
		auth:   auth,
		opts:   opts,
		log:    log,
		topics: make(map[string]*topicState),
	}, nil
}

// authorize consults the authorizer for the principal in ctx. op names the
// method in the error.
func (b *Broker) authorize(ctx context.Context, op string, a Action, r Resource) error {
	if err := b.auth.Authorize(ctx, PrincipalFrom(ctx), a, r); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	return nil
}

// now returns the clock's time at millisecond precision, the precision
// the stores keep.
func (b *Broker) now() time.Time {
	return time.UnixMilli(b.clock.Now().UnixMilli())
}

// acquire returns the state of a topic, creating it when no call holds
// it, and takes a reference. Every acquire needs one release.
func (b *Broker) acquire(name string) *topicState {
	b.mu.Lock()
	defer b.mu.Unlock()
	ts, ok := b.topics[name]
	if !ok {
		ts = &topicState{notify: make(chan struct{})}
		b.topics[name] = ts
	}
	ts.refs++
	return ts
}

// release drops a reference taken by acquire and forgets the state when
// it was the last one.
func (b *Broker) release(name string, ts *topicState) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ts.refs--
	if ts.refs == 0 {
		delete(b.topics, name)
	}
}

// acquireExisting is acquire for a call that needs the topic to exist.
// When no call holds the topic's state, it first checks that the topic
// exists, so a call on an unknown name fails with the store's not_found
// error without allocating state. The topic can still change or be
// deleted after the check, so callers get the topic under its lock from
// topicInfo, which reuses this read when no topic write came between
// (F-026).
func (b *Broker) acquireExisting(ctx context.Context, name string) (*topicState, topicRead, error) {
	b.mu.Lock()
	if ts, ok := b.topics[name]; ok {
		ts.refs++
		b.mu.Unlock()
		return ts, topicRead{}, nil
	}
	b.mu.Unlock()
	gen := b.topicWrites.Load()
	info, err := b.store.GetTopic(ctx, name)
	if err != nil {
		return nil, topicRead{}, err
	}
	return b.acquire(name), topicRead{info: info, gen: gen, ok: true}, nil
}

// lockTopic takes a topic's lock, which serializes its group-state
// changes, and returns the function that unlocks it.
func (b *Broker) lockTopic(name string) (unlock func()) {
	return b.lockState(name, b.acquire(name))
}

// lockExisting is lockTopic for a call that needs the topic to exist
// (acquireExisting). It also returns acquireExisting's read, for
// topicInfo.
func (b *Broker) lockExisting(ctx context.Context, name string) (unlock func(), r topicRead, err error) {
	ts, r, err := b.acquireExisting(ctx, name)
	if err != nil {
		return nil, topicRead{}, err
	}
	return b.lockState(name, ts), r, nil
}

// lockState locks ts, the acquired state of topic name, and returns the
// function that unlocks and releases it.
func (b *Broker) lockState(name string, ts *topicState) (unlock func()) {
	ts.mu.Lock()
	return func() {
		ts.mu.Unlock()
		b.release(name, ts)
	}
}

// signal wakes every fetch waiting on a topic. A topic no call holds has
// no waiters, so there is nothing to wake and nothing is created.
func (b *Broker) signal(name string) {
	b.mu.Lock()
	ts := b.topics[name]
	b.mu.Unlock()
	if ts != nil {
		ts.signal()
	}
}

// signal wakes every fetch waiting on the topic.
func (ts *topicState) signal() {
	ts.nmu.Lock()
	defer ts.nmu.Unlock()
	close(ts.notify)
	ts.notify = make(chan struct{})
}

// validateSettings checks topic settings against the R-19 bounds.
func validateSettings(s TopicSettings) error {
	var errs []error
	if s.MaxAge < 0 {
		errs = append(errs, fmt.Errorf("max_age %s must not be negative", s.MaxAge))
	}
	if s.MaxMessages < 0 {
		errs = append(errs, fmt.Errorf("max_messages %d must not be negative", s.MaxMessages))
	}
	if s.AckWait < MinAckWait || s.AckWait > MaxAckWait {
		errs = append(errs, fmt.Errorf("ack_wait %s must be between %s and %s", s.AckWait, MinAckWait, MaxAckWait))
	}
	if s.MaxDeliver < 0 {
		errs = append(errs, fmt.Errorf("max_deliver %d must not be negative", s.MaxDeliver))
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidArgument, err)
	}
	return nil
}
