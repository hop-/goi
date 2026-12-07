// Package client is the Go client of goi, a QUIC and TCP message queue
// manager. It speaks wire protocol v1 (protobuf frames, spec §4) over one
// connection per Client: quic://, tls:// (TCP with TLS) or tcp://
// (plaintext).
//
//	c, err := client.Dial(ctx, "quic://localhost:4554", client.WithCAFile("ca.pem"))
//	if err != nil { ... }
//	defer c.Close()
//	offs, err := c.Publish(ctx, "orders", client.Message{Payload: b})
//	ds, err := c.Fetch(ctx, "orders", "billing", client.FetchOptions{Max: 10, Wait: 5 * time.Second})
//	for _, d := range ds { /* work */ _ = d.Ack(ctx) }
//
// A Client is safe for concurrent use. Requests are multiplexed: each gets
// a request ID, and responses arrive in any order (R-24). One reader and
// one writer goroutine own the connection, so frames never interleave;
// the writer also sends a keepalive Ping when the connection has been
// quiet for a third of the server's idle timeout (R-25).
//
// Delivery is at-least-once: a delivery that isn't acked before its
// deadline is delivered again. The Delivery methods send their delivery
// attempt (delivery_count), so a late ack of an attempt that was already
// redelivered is reported as ErrNotPending instead of acking the newer
// attempt (R-5).
package client

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	goiv1 "github.com/hop-/goi/api/goi/v1"
	"github.com/hop-/goi/internal/wire"
)

// Version is the client version sent in Hello.
const Version = "v1"

// DefaultCloseTimeout bounds Close: how long it waits for responses still
// in flight (R-26 gives servers the same 10 s).
const DefaultCloseTimeout = 10 * time.Second

// releaseGrace bounds how long Shutdown holds its half-close for answers
// to fetches whose callers gave up, so deliveries in them can be given
// back (R-38, F-006). A server that read the Cancel answers within it; one
// that ignores Cancel must not hold the half-close, which cuts long polls
// short, until ctx ends.
const releaseGrace = 500 * time.Millisecond

// abandonedGrace is how long past a given-up fetch's wait the client
// keeps waiting for its answer to give it back (R-38, F-010). An answer
// later than that is dropped, and its deliveries wait for their ack wait.
const abandonedGrace = 30 * time.Second

// Defaults used until the server's Welcome says otherwise.
const (
	defaultMaxMessageBytes = 1 << 20
	defaultIdleTimeout     = 60 * time.Second
)

// Client is a connection to a goi server. Create it with Dial; it is safe
// for concurrent use.
type Client struct {
	conn     stream
	maxFrame int64
	idle     time.Duration
	welcome  *goiv1.Welcome

	out  chan *goiv1.Frame // requests for the writer
	ctrl chan *goiv1.Frame // Pong answers for the writer

	mu         sync.Mutex
	nextID     uint64
	pending    map[uint64]chan result // nil once the connection has ended
	abandoned  map[uint64]*lateFetch  // fetches whose caller gave up; a late answer is released (R-38)
	cancelQ    []uint64               // Cancel frames for the writer (R-38)
	cancelSig  chan struct{}          // signals cancelQ to the writer
	closing    bool
	goAway     *goiv1.GoAway
	err        error         // why the connection ended
	drained    chan struct{} // closed during Shutdown when pending empties after the half-close
	sending    int           // registered requests not yet handed to the writer (or given up)
	receiving  int           // answers with deliveries not yet taken by their call (holdsDeliveries)
	handedOff  chan struct{} // closed during Shutdown once nothing more is to be sent (checkHandedOffLocked)
	halfClosed bool          // handedOff is closed: nothing more is sent
	graceOver  bool          // Shutdown stopped waiting for abandoned fetches' answers
	grace      *time.Timer   // ends Shutdown's wait for abandoned fetches (releaseGrace); nil until armed
	// lateGrace is abandonedGrace. It is a field, not the constant, only so
	// tests can shorten it on one client before any call; a package
	// variable would be shared by every client and test (020 F-009).
	lateGrace time.Duration
	log       *slog.Logger
	lastRead  atomic.Int64 // unix nanoseconds of the last frame read

	closeWrite chan struct{} // closed by Shutdown: half-close and stop writing
	readerDone chan struct{} // closed when the connection has ended
	writerDone chan struct{}
	closeOnce  sync.Once
	closeDone  chan struct{}
	closeErr   error
	// halfCloseErr is the writer's failed CloseWrite, set before
	// writerDone closes. A TLS close_notify that failed because the peer
	// had left is stored by the connection and returned again by Close;
	// it isn't Shutdown's error (F-020).
	halfCloseErr error
}

// lateFetch is a Fetch whose caller stopped waiting: a FetchResult that
// still arrives for it is given back at once (R-38). expiry forgets it
// after the fetch's wait plus abandonedGrace (F-010).
type lateFetch struct {
	topic, group string
	expiry       *time.Timer
}

// result is a request's answer.
type result struct {
	f   *goiv1.Frame
	err error
}

// Dial connects to the server at rawURL (quic://host[:port],
// tls://host[:port] or tcp://host[:port]; the port defaults to 4554) and
// runs the handshake (R-28). There is no fallback between transports.
// TLS verifies the server certificate against the system roots unless
// WithCAFile, WithTLSConfig or WithInsecureSkipVerify say otherwise. A
// server that doesn't speak this client's protocol version fails with an
// error matching ErrUnsupportedProtocol. ctx bounds the dial and the
// handshake only.
func Dial(ctx context.Context, rawURL string, opts ...Option) (*Client, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	if o.name == "" {
		o.name = defaultName()
	}
	t, err := parseURL(rawURL)
	if err != nil {
		return nil, err
	}
	// The TLS configuration is built first: a bad CA file is a
	// configuration error, not an unavailable server (F-041).
	var tc *tls.Config
	if t.scheme != "tcp" {
		if tc, err = o.tls(t.host); err != nil {
			return nil, fmt.Errorf("dial %s: %w", rawURL, err)
		}
	}
	s, err := dialStream(ctx, t, tc)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w: %w", rawURL, ErrUnavailable, err)
	}
	// The handshake has its own 10 s bound; ctx ending closes the stream
	// to cut it short. That close's error adds nothing to ctx's. A failed
	// Dial waits for that close, so nothing it started outlives it (a
	// QUIC teardown, F-022).
	closed := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(closed)
		_ = s.Close()
	})
	w, err := wire.ClientHandshake(s, &goiv1.Hello{
		ProtocolVersion: o.protocolVersion,
		ClientName:      o.name,
		ClientVersion:   Version,
		AuthToken:       o.authToken,
		Compressions:    []string{wire.CompressionNone},
	}, wire.MaxFrameBytes(defaultMaxMessageBytes))
	if !stop() {
		<-closed
		return nil, fmt.Errorf("dial %s: %w", rawURL, ctx.Err())
	}
	if err != nil {
		var we *wire.Error
		if errors.As(err, &we) {
			err = fromWire(we)
		} else {
			err = fmt.Errorf("dial %s: %w", rawURL, err)
		}
		return nil, errors.Join(err, s.Close())
	}
	return newClient(s, w, o.logger), nil
}

// newClient starts the reader and writer of a connection after the
// handshake, logging to log (WithLogger; nil: slog.Default).
func newClient(s stream, w *goiv1.Welcome, log *slog.Logger) *Client {
	if log == nil {
		log = slog.Default()
	}
	c := &Client{
		conn:       s,
		maxFrame:   w.GetMaxFrameBytes(),
		idle:       time.Duration(w.GetIdleTimeoutMs()) * time.Millisecond,
		welcome:    w,
		out:        make(chan *goiv1.Frame),
		ctrl:       make(chan *goiv1.Frame, 8),
		pending:    make(map[uint64]chan result),
		abandoned:  make(map[uint64]*lateFetch),
		lateGrace:  abandonedGrace,
		log:        log,
		cancelSig:  make(chan struct{}, 1),
		closeWrite: make(chan struct{}),
		readerDone: make(chan struct{}),
		writerDone: make(chan struct{}),
		closeDone:  make(chan struct{}),
	}
	if c.maxFrame <= 0 {
		c.maxFrame = wire.MaxFrameBytes(defaultMaxMessageBytes)
	}
	if c.idle <= 0 {
		c.idle = defaultIdleTimeout
	}
	c.lastRead.Store(time.Now().UnixNano())
	go c.readLoop()
	go c.writeLoop()
	return c
}

// ServerVersion returns the server version from the handshake.
func (c *Client) ServerVersion() string { return c.welcome.GetServerVersion() }

// SessionID returns the session ID the server assigned.
func (c *Client) SessionID() string { return c.welcome.GetSessionId() }

// Done returns a channel that is closed when the connection has ended:
// lost, closed by Close or Shutdown, or closed after the server's GoAway.
// Calls then fail; a new connection needs a new Dial.
func (c *Client) Done() <-chan struct{} { return c.readerDone }

// MaxMessageBytes returns the server's MAX_MESSAGE_BYTES.
func (c *Client) MaxMessageBytes() int64 { return c.welcome.GetMaxMessageBytes() }

// Close closes the client gracefully within DefaultCloseTimeout; see
// Shutdown.
func (c *Client) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), DefaultCloseTimeout)
	defer cancel()
	return c.Shutdown(ctx)
}

// Shutdown closes the client gracefully. New calls fail with ErrClosed at
// once. Fetches whose callers gave up are answered first, for up to 500 ms
// (releaseGrace), so deliveries that still arrive for them are given back
// (R-38); an abandoned fetch the server never answers holds the half-close
// for those 500 ms at most. The client then half-closes the connection, so
// the server finishes the requests in flight; long polls (Fetch with Wait)
// end early with no deliveries. An abandoned fetch answered after the
// half-close can't be given back: it is logged at Warn (WithLogger), and
// its deliveries wait for their ack wait. Shutdown waits for every
// outstanding response, or for ctx to end, then closes the connection
// (and, for QUIC, the QUIC connection). Calls still waiting then fail with
// ErrClosed, and Shutdown returns ctx's error; a writer stalled on a peer
// that doesn't read can't hold it past ctx. Otherwise Shutdown returns only
// the error of its own close of the connection: none when the connection
// had already ended. Calling it again waits for the first call.
func (c *Client) Shutdown(ctx context.Context) error {
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		select {
		case <-c.closeDone:
			return c.closeErr
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	c.closing = true
	c.drained = make(chan struct{})
	c.handedOff = make(chan struct{})
	c.armGraceLocked()
	c.checkDrainedLocked()
	c.checkHandedOffLocked()
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if c.grace != nil {
			c.grace.Stop()
		}
		c.mu.Unlock()
	}()

	var closeErr error
	select {
	case <-c.handedOff:
		// Every request registered before closing reached the writer (or
		// failed), so the half-close comes after it on the wire.
		close(c.closeWrite)
		select {
		case <-c.writerDone:
			select {
			case <-c.drained:
			case <-c.readerDone:
			case <-ctx.Done():
				closeErr = ctx.Err()
			}
		case <-ctx.Done(): // a write is stuck; closing the connection ends it
			closeErr = ctx.Err()
		}
	case <-c.readerDone: // the connection is gone
	case <-ctx.Done(): // a hand-off waits on a stuck write (F-038)
		closeErr = ctx.Err()
	}
	err := c.closeConnection()
	<-c.readerDone
	<-c.writerDone
	if err != nil && closeErr == nil && !errors.Is(err, net.ErrClosed) &&
		(c.halfCloseErr == nil || !errors.Is(err, c.halfCloseErr)) {
		closeErr = err
	}
	c.closeErr = closeErr
	close(c.closeDone)
	return closeErr
}

// armGraceLocked starts Shutdown's releaseGrace timer once an abandoned
// fetch makes the half-close wait (F-021): at Shutdown, or when a fetch is
// abandoned during it. c.mu must be held.
func (c *Client) armGraceLocked() {
	if !c.closing || c.grace != nil || c.halfClosed || len(c.abandoned) == 0 {
		return
	}
	c.grace = time.AfterFunc(releaseGrace, func() {
		c.mu.Lock()
		c.graceOver = true
		c.checkHandedOffLocked()
		c.mu.Unlock()
	})
}

// do sends a request and waits for its answer. The answer is a response
// frame; an Error frame becomes an *Error. When ctx ends first, do
// returns ctx's error; if the request was already sent, the client tells
// the server with a Cancel frame (best effort) and forgets the request,
// and a FetchResult that arrives for it anyway is given back (R-38).
func (c *Client) do(ctx context.Context, f *goiv1.Frame) (*goiv1.Frame, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	switch {
	case c.err != nil:
		err := c.err
		c.mu.Unlock()
		return nil, err
	case c.closing:
		c.mu.Unlock()
		return nil, ErrClosed
	case c.goAway != nil:
		err := goAwayError(c.goAway)
		c.mu.Unlock()
		return nil, err
	}
	ch := c.registerLocked(f)
	c.mu.Unlock()
	return c.exchange(ctx, f, ch)
}

// registerLocked gives f a request ID, registers it as pending and counts
// it as on its way to the writer; exchange then hands it over. c.mu must
// be held, and the connection must not have ended.
func (c *Client) registerLocked(f *goiv1.Frame) chan result {
	ch := make(chan result, 1)
	c.nextID++
	f.RequestId = c.nextID
	c.pending[f.RequestId] = ch
	c.sending++
	return ch
}

// exchange hands a registered request to the writer and waits for its
// answer; see do.
func (c *Client) exchange(ctx context.Context, f *goiv1.Frame, ch chan result) (*goiv1.Frame, error) {
	id := f.GetRequestId()
	select {
	case c.out <- f:
		c.handOffDone()
	case <-ctx.Done():
		c.handOffDone()
		c.forget(id)
		return nil, ctx.Err()
	case <-c.readerDone:
		// The connection ended; its failure was delivered to ch.
		c.handOffDone()
	}
	select {
	case r := <-ch:
		c.took(r)
		if r.err != nil {
			return nil, r.err
		}
		if e := r.f.GetError(); e != nil {
			return nil, fromProto(e)
		}
		return r.f, nil
	case <-ctx.Done():
		c.abandon(id, f, ch)
		return nil, ctx.Err()
	}
}

// abandon forgets a sent request whose caller stopped waiting (R-38): it
// queues a Cancel frame for the writer, never blocking, and remembers a
// Fetch so a late FetchResult is released. If the answer already arrived,
// a FetchResult in it is released now.
func (c *Client) abandon(id uint64, f *goiv1.Frame, ch chan result) {
	fetch := f.GetFetch()
	c.mu.Lock()
	_, outstanding, last := c.endLocked(id)
	if outstanding {
		if fetch != nil {
			c.abandonLocked(id, fetch)
		}
		c.cancelQ = append(c.cancelQ, id)
	}
	c.mu.Unlock()
	if last {
		// After GoAway the server reads nothing more (R-26), so the
		// Cancel can't help; nothing is outstanding, so the connection
		// closes now.
		_ = c.closeConnection() // the reader reports the end; this close has no caller to report to
		return
	}
	if outstanding {
		select {
		case c.cancelSig <- struct{}{}:
		default: // already signalled; the writer takes the whole queue
		}
		return
	}
	// The answer raced with ctx. Whoever removed the request from pending
	// (answer, or fail when the connection ended) sends exactly one result
	// on the buffered ch, possibly just after unlocking, so this receive
	// doesn't block for long and never misses it. An answer with
	// deliveries holds Shutdown's half-close (receiving) until it is
	// released here, so the give-back goes out first (F-021).
	r := <-ch
	release := func() {}
	c.mu.Lock()
	if fetch != nil && r.err == nil {
		release = c.releaseLocked(fetch.GetTopic(), fetch.GetGroup(), r.f.GetFetchResult())
	}
	c.tookLocked(r)
	c.mu.Unlock()
	release()
}

// abandonLocked remembers a sent Fetch whose caller gave up, so a late
// answer is given back, until its wait plus lateGrace has passed (F-010):
// by then the server has answered or the answer is lost, and the entry
// would only hold Shutdown and memory. c.mu must be held.
func (c *Client) abandonLocked(id uint64, fetch *goiv1.Fetch) {
	lf := &lateFetch{topic: fetch.GetTopic(), group: fetch.GetGroup()}
	wait := time.Duration(fetch.GetWaitMs()) * time.Millisecond
	lf.expiry = time.AfterFunc(wait+c.lateGrace, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.abandoned[id] == lf {
			delete(c.abandoned, id)
			c.checkHandedOffLocked()
		}
	})
	c.abandoned[id] = lf
	c.armGraceLocked()
}

// holdsDeliveries reports whether r is an answer with deliveries, which
// answer counts in receiving until its call takes it (took, tookLocked).
func holdsDeliveries(r result) bool {
	return r.err == nil && len(r.f.GetFetchResult().GetDeliveries()) > 0
}

// took notes that a call took its answer r from its channel.
func (c *Client) took(r result) {
	if !holdsDeliveries(r) {
		return
	}
	c.mu.Lock()
	c.tookLocked(r)
	c.mu.Unlock()
}

// tookLocked is took with c.mu held.
func (c *Client) tookLocked(r result) {
	if holdsDeliveries(r) {
		c.receiving--
		c.checkHandedOffLocked()
	}
}

// releaseLocked registers the give-back of a FetchResult whose caller had
// stopped waiting (R-38): a Nack without delay naming each delivery's
// attempt. The returned func sends it on its own goroutine, bounded by
// settleTimeout; call it after unlocking. A failure leaves the deliveries
// to the server's redelivery after their ack wait.
//
// Unlike other calls it is accepted while the client closes (F-006).
// For an abandoned fetch answered from the reader, it is registered under
// the lock that took the fetch off the abandoned list; in abandon's race
// path (the answer came as the caller gave up), the answer holds the
// half-close until abandon registers it (receiving). Shutdown waits for
// both, and for registered requests, before its half-close, so it sends
// the give-back first. An answer after the half-close (releaseGrace
// passed, or the fetch was abandoned after it) can't be sent: it is
// logged, and the deliveries wait for their ack wait (F-021). After the
// server's GoAway it isn't sent either: the server reads nothing more
// (R-26). c.mu must be held.
func (c *Client) releaseLocked(topic, group string, r *goiv1.FetchResult) func() {
	n := len(r.GetDeliveries())
	if n == 0 || c.err != nil || c.pending == nil || c.goAway != nil {
		return func() {}
	}
	if c.halfClosed {
		return func() {
			c.log.Warn("goi client: a given-up fetch was answered after Shutdown's half-close; its deliveries wait for their ack wait",
				slog.String("topic", topic), slog.String("group", group), slog.Int("deliveries", n))
		}
	}
	items := make([]*goiv1.AckItem, n)
	for i, d := range r.GetDeliveries() {
		items[i] = &goiv1.AckItem{Offset: d.GetOffset(), DeliveryCount: d.GetDeliveryCount()}
	}
	f := &goiv1.Frame{Body: &goiv1.Frame_Nack{Nack: &goiv1.Nack{Topic: topic, Group: group, Items: items}}}
	ch := c.registerLocked(f)
	return func() {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), settleTimeout)
			defer cancel()
			// Best effort (see above); there is no caller to report to.
			_, _ = c.exchange(ctx, f, ch)
		}()
	}
}

// forget drops a request that was never sent.
func (c *Client) forget(id uint64) {
	c.mu.Lock()
	_, _, last := c.endLocked(id)
	c.mu.Unlock()
	if last {
		_ = c.closeConnection() // the reader reports the end; this close has no caller to report to
	}
}

// endLocked removes request id from pending and reports its channel,
// whether it was there, and whether it was the last request outstanding
// after the server's GoAway (R-26, F-027): the caller then closes the
// connection, as nothing more will be answered or sent. Every path that
// ends a request uses it (F-042). c.mu must be held.
func (c *Client) endLocked(id uint64) (ch chan result, ok, last bool) {
	ch, ok = c.pending[id]
	if !ok {
		return nil, false, false
	}
	delete(c.pending, id)
	c.checkDrainedLocked()
	return ch, true, c.goAway != nil && len(c.pending) == 0
}

// answer delivers a response to its request and reports whether the
// connection should now close (after GoAway, once nothing is
// outstanding). A late FetchResult for an abandoned fetch is given back.
func (c *Client) answer(id uint64, r result) bool {
	c.mu.Lock()
	ch, ok, done := c.endLocked(id)
	if ok && holdsDeliveries(r) {
		c.receiving++ // until the call takes it (took, tookLocked)
	}
	release := func() {}
	if lf, late := c.abandoned[id]; late {
		delete(c.abandoned, id)
		lf.expiry.Stop()
		if r.err == nil {
			release = c.releaseLocked(lf.topic, lf.group, r.f.GetFetchResult())
		}
		c.checkHandedOffLocked()
	}
	c.mu.Unlock()
	if ok {
		ch <- r // buffered; never blocks
	}
	release()
	return done
}

// checkDrainedLocked closes drained when Shutdown waits and nothing is
// outstanding. c.mu must be held.
func (c *Client) checkDrainedLocked() {
	// Only after the half-close: until then a late release Nack may still
	// join pending, and Shutdown must wait for its answer too (F-006).
	if c.drained == nil || !c.halfClosed || len(c.pending) != 0 {
		return
	}
	select {
	case <-c.drained:
	default:
		close(c.drained)
	}
}

// handOffDone notes that a registered request reached the writer or gave
// up, so Shutdown's half-close can follow it.
func (c *Client) handOffDone() {
	c.mu.Lock()
	c.sending--
	c.checkHandedOffLocked()
	c.mu.Unlock()
}

// checkHandedOffLocked closes handedOff when Shutdown waits, no
// registered request is still on its way to the writer, no answer with
// deliveries waits to be taken by its call (it may be a give-up's, F-021),
// and no abandoned fetch still waits for its answer (whose give-back Nack
// must go out before the half-close, F-006) unless releaseGrace has
// passed. From then on nothing more is sent. c.mu must be held.
func (c *Client) checkHandedOffLocked() {
	if c.handedOff == nil || c.sending != 0 || c.receiving != 0 || (len(c.abandoned) != 0 && !c.graceOver) || c.halfClosed {
		return
	}
	c.halfClosed = true
	close(c.handedOff)
	c.checkDrainedLocked()
}

// closeConnection closes the connection once. Only the call that closed
// it gets the close error (F-040): a TLS close_notify that fails because
// the reader closed after the server left isn't Shutdown's error.
func (c *Client) closeConnection() error {
	var err error
	c.closeOnce.Do(func() { err = c.conn.Close() })
	return err
}

// fail ends the connection with cause: every outstanding request fails,
// and new ones fail with the same error.
func (c *Client) fail(cause error) {
	c.mu.Lock()
	if c.err == nil {
		switch {
		case c.closing:
			c.err = ErrClosed
		case c.goAway != nil:
			c.err = goAwayError(c.goAway)
		default:
			c.err = fmt.Errorf("%w: connection lost: %w", ErrUnavailable, cause)
		}
	}
	err := c.err
	pending := c.pending
	c.pending = nil
	for _, lf := range c.abandoned {
		lf.expiry.Stop()
	}
	c.abandoned = nil
	c.cancelQ = nil
	c.checkDrainedLocked()
	c.checkHandedOffLocked()
	c.mu.Unlock()
	for _, ch := range pending {
		ch <- result{err: err}
	}
}

// setErr records why the connection ends, if nothing has yet.
func (c *Client) setErr(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err == nil && !c.closing {
		c.err = err
	}
}

func goAwayError(g *goiv1.GoAway) error {
	return fmt.Errorf("%w: the server is going away (%s): %s", ErrUnavailable, g.GetReason(), g.GetMessage())
}

// readLoop reads frames until the connection ends: it hands responses to
// their requests, answers Ping, and notes GoAway. A server that sends
// nothing (not even a Pong to the keepalive) for the idle timeout is
// gone.
func (c *Client) readLoop() {
	defer close(c.readerDone)
	var cause error
	var lastConnErr *goiv1.Error // a request-0 Error that was the last frame read
	defer func() {
		if lastConnErr != nil {
			err := fmt.Errorf("the server ended the connection: %w", fromProto(lastConnErr))
			if cause != nil { // not reachable today; never format a nil %w (F-010)
				err = fmt.Errorf("%w (after: %w)", err, cause)
			}
			cause = err
		}
		// Pending calls fail first, with the reason, then the connection
		// closes (F-040). The connection has already ended, so this
		// close's error (a TLS close_notify to a peer that left) is
		// nobody's to report.
		c.fail(cause)
		_ = c.closeConnection()
	}()
	for {
		if err := c.conn.SetReadDeadline(time.Now().Add(c.idle)); err != nil {
			cause = err
			return
		}
		f, err := wire.ReadFrame(c.conn, c.maxFrame)
		if err != nil {
			cause = err
			return
		}
		c.lastRead.Store(time.Now().UnixNano())
		if f.GetRequestId() != 0 || f.GetError() == nil {
			lastConnErr = nil // only an Error just before the end explains it
		}
		switch b := f.GetBody().(type) {
		case *goiv1.Frame_Ping:
			select {
			case c.ctrl <- &goiv1.Frame{Body: &goiv1.Frame_Pong{Pong: &goiv1.Pong{Nonce: b.Ping.GetNonce()}}}:
			default: // the writer is behind; the server pings again
			}
			continue
		case *goiv1.Frame_Pong:
			continue
		case *goiv1.Frame_GoAway:
			// R-26 (F-027): the server answers the requests already in
			// flight after GoAway; new ones fail, and the connection
			// closes once nothing is outstanding.
			c.mu.Lock()
			c.goAway = b.GoAway
			done := len(c.pending) == 0
			c.mu.Unlock()
			if done {
				cause = goAwayError(b.GoAway)
				return
			}
			continue
		}
		if f.GetRequestId() == 0 {
			// A connection-level error. It is ignored (R-38): an older
			// server answers a Cancel frame it doesn't know this way and
			// carries on. A server that can't read a frame closes the
			// connection right after the error; when the connection ends
			// with no frame after it, the error is part of the cause.
			if e := f.GetError(); e != nil {
				lastConnErr = e
			}
			continue
		}
		if c.answer(f.GetRequestId(), result{f: f}) {
			cause = goAwayError(c.goAway)
			return
		}
	}
}

// writeLoop writes requests and Pongs, one frame at a time, and sends a
// keepalive Ping when nothing was written, or nothing was read, for a
// third of the idle timeout (R-25): either direction being quiet is
// enough. It stops after Shutdown's half-close or when the
// connection ends.
func (c *Client) writeLoop() {
	defer close(c.writerDone)
	period := c.idle / 3
	ticker := time.NewTicker(period)
	defer ticker.Stop()
	lastWrite := time.Now()
	var nonce uint64
	var buf []byte
	write := func(f *goiv1.Frame) {
		var err error
		buf, err = wire.AppendFrame(buf[:0], f, c.maxFrame)
		if err != nil {
			// Only a request can fail to encode (too large); fail it
			// alone.
			if c.answer(f.GetRequestId(), result{err: fmt.Errorf("%s: %w: %w", wire.BodyName(f), ErrLimitExceeded, err)}) {
				_ = c.closeConnection() // after GoAway, nothing is outstanding now; the reader reports the end
			}
			return
		}
		if err = c.conn.SetWriteDeadline(time.Now().Add(c.idle)); err == nil {
			_, err = c.conn.Write(buf)
		}
		if cap(buf) > 64<<10 {
			buf = nil // don't keep a large request's buffer
		}
		if err != nil {
			c.setErr(fmt.Errorf("%w: connection lost: %w", ErrUnavailable, err))
			_ = c.closeConnection() // ends the reader, which fails what is outstanding
			return
		}
		lastWrite = time.Now()
	}
	// writeCancels writes the queued Cancel frames (R-38).
	writeCancels := func() {
		c.mu.Lock()
		ids := c.cancelQ
		c.cancelQ = nil
		c.mu.Unlock()
		for _, id := range ids {
			write(&goiv1.Frame{Body: &goiv1.Frame_Cancel{Cancel: &goiv1.Cancel{RequestId: id}}})
		}
	}
	for {
		select {
		case f := <-c.out:
			write(f)
		case f := <-c.ctrl:
			write(f)
		case <-c.cancelSig:
			writeCancels()
		case now := <-ticker.C:
			lastRead := time.Unix(0, c.lastRead.Load())
			if now.Sub(lastWrite) >= period || now.Sub(lastRead) >= period {
				nonce++
				write(&goiv1.Frame{Body: &goiv1.Frame_Ping{Ping: &goiv1.Ping{Nonce: nonce}}})
			}
		case <-c.closeWrite:
			writeCancels() // Cancels queued before Shutdown still go out
			// F-028: the server finishes in-flight requests after a
			// half-close and cuts long polls short. A failure means the
			// connection is already gone (a TLS close_notify to a peer
			// that left); it is kept so Shutdown doesn't report the same
			// failure again from Close (F-020).
			c.halfCloseErr = c.conn.CloseWrite()
			return
		case <-c.readerDone:
			return
		}
	}
}
