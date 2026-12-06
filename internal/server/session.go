package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	goiv1 "github.com/hop-/goi/api/goi/v1"
	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/wire"
)

// DrainTimeout is how long Shutdown lets in-flight requests finish after
// GoAway by default (R-26 allows up to 10 s). It stays below the app's
// 10 s stop timeout, leaving time to close the connections.
const DrainTimeout = 8 * time.Second

// SessionHandler serves goi wire protocol v1 sessions (spec §4): the
// handshake, then requests dispatched to the broker concurrently, up to
// MaxInflight per connection, with one writer per connection, keepalive,
// an idle timeout, and GoAway on shutdown. It is a ConnHandler; its zero
// value is not usable — set Broker; unset limits take the spec defaults.
type SessionHandler struct {
	// Broker serves the requests.
	Broker Broker
	// MaxMessageBytes is MAX_MESSAGE_BYTES; frames are limited to
	// wire.MaxFrameBytes of it (R-23).
	MaxMessageBytes int64
	// IdleTimeout closes a connection with no frame received for this
	// long (R-25).
	IdleTimeout time.Duration
	// MaxInflight bounds concurrent requests per connection (R-24).
	MaxInflight int
	// ServerVersion is reported in Welcome.
	ServerVersion string
	// Log receives session logs; nil means slog.Default().
	Log *slog.Logger

	mu       sync.Mutex
	sessions map[*session]struct{}
	closing  bool
}

// Handle implements ConnHandler. ctx ending stops the session at once
// (GoAway, in-flight requests cancelled); Shutdown drains it gracefully
// first.
func (h *SessionHandler) Handle(ctx context.Context, conn Conn) {
	log := h.logger().With("remote", conn.RemoteAddr().String())
	maxFrame := wire.MaxFrameBytes(h.maxMessageBytes())

	// The handshake is bounded by wire.HandshakeTimeout; if ctx ends
	// meanwhile, the listener closes the connection, which ends it too.
	hello, err := wire.ServerHandshake(conn, maxFrame, h.welcome)
	if err != nil {
		log.Debug("handshake failed; closing the connection", "error", err)
		return
	}
	if ctx.Err() != nil {
		return
	}
	log = log.With("client", hello.GetClientName())

	s := &session{
		h:          h,
		conn:       conn,
		log:        log,
		maxFrame:   maxFrame,
		idle:       h.idleTimeout(),
		out:        make(chan *goiv1.Frame, h.maxInflight()+16),
		sem:        make(chan struct{}, h.maxInflight()),
		drainCh:    make(chan struct{}),
		writerStop: make(chan struct{}),
		quit:       make(chan struct{}),
		closed:     make(chan struct{}),
	}
	if !h.register(s) {
		writeBestEffort(conn, wire.GoAwayFrame(goiv1.GoAwayReason_GO_AWAY_REASON_SHUTTING_DOWN, "server shutting down"), maxFrame)
		return
	}
	defer h.unregister(s)
	// Close here, not only in the listener, so Shutdown can wait for the
	// close: a QUIC or TCP/TLS close lingers until the last frames
	// (GoAway) are delivered, and the listener's hard close after
	// Shutdown would cut that short. The listener's second Close is
	// harmless. Deferred, so a recovered panic still releases a waiting
	// Shutdown.
	defer close(s.closed)
	defer func() { _ = conn.Close() }()
	principal := broker.Principal{AuthToken: hello.GetAuthToken(), Name: hello.GetClientName() + "@" + conn.RemoteAddr().String()}
	s.run(broker.WithPrincipal(ctx, principal))
}

// Shutdown starts R-26's graceful stop: every session gets
// GoAway{shutting_down}, stops reading, cuts long polls short, and ends
// once its in-flight requests are answered. New sessions are refused with
// GoAway. Shutdown returns when every session has ended, or with ctx's
// error when ctx ends first; the caller then cancels the listeners, which
// stops the rest at once.
func (h *SessionHandler) Shutdown(ctx context.Context) error {
	h.mu.Lock()
	h.closing = true
	sessions := make([]*session, 0, len(h.sessions))
	for s := range h.sessions {
		sessions = append(sessions, s)
	}
	h.mu.Unlock()
	for _, s := range sessions {
		s.drain()
	}
	for _, s := range sessions {
		select {
		case <-s.closed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (h *SessionHandler) register(s *session) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closing {
		return false
	}
	if h.sessions == nil {
		h.sessions = make(map[*session]struct{})
	}
	h.sessions[s] = struct{}{}
	return true
}

func (h *SessionHandler) unregister(s *session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.sessions, s)
}

// Defaults for unset limits: the spec defaults of MAX_MESSAGE_BYTES,
// IDLE_TIMEOUT and MAX_INFLIGHT_REQUESTS.
const (
	defaultMaxMessageBytes = 1 << 20
	defaultIdleTimeout     = 60 * time.Second
	defaultMaxInflight     = 64
)

func (h *SessionHandler) maxMessageBytes() int64 {
	if h.MaxMessageBytes <= 0 {
		return defaultMaxMessageBytes
	}
	return h.MaxMessageBytes
}

func (h *SessionHandler) idleTimeout() time.Duration {
	if h.IdleTimeout <= 0 {
		return defaultIdleTimeout
	}
	return h.IdleTimeout
}

func (h *SessionHandler) maxInflight() int {
	if h.MaxInflight <= 0 {
		return defaultMaxInflight
	}
	return h.MaxInflight
}

func (h *SessionHandler) logger() *slog.Logger {
	if h.Log == nil {
		return slog.Default()
	}
	return h.Log
}

// welcome builds the Welcome for an accepted Hello (R-28).
func (h *SessionHandler) welcome(*goiv1.Hello) *goiv1.Welcome {
	return &goiv1.Welcome{
		ServerVersion:   h.ServerVersion,
		SessionId:       newSessionID(),
		MaxMessageBytes: h.maxMessageBytes(),
		MaxFrameBytes:   wire.MaxFrameBytes(h.maxMessageBytes()),
		IdleTimeoutMs:   h.idleTimeout().Milliseconds(),
	}
}

func newSessionID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails (Go 1.24+)
	return hex.EncodeToString(b[:])
}

// session is one connection after the handshake. The reader runs on the
// Handle goroutine, each request on its own goroutine (bounded by sem),
// and every frame goes out through one writer goroutine (R-24).
type session struct {
	h        *SessionHandler
	conn     Conn
	log      *slog.Logger
	maxFrame int64
	idle     time.Duration

	out  chan *goiv1.Frame // frames for the writer
	sem  chan struct{}     // in-flight request slots
	reqs sync.WaitGroup    // in-flight requests

	cmu     sync.Mutex
	cancels map[uint64]*inflight // running requests by request_id, for Cancel (R-38)

	draining   atomic.Bool
	drainOnce  sync.Once
	drainCh    chan struct{} // closed by drain
	writerStop chan struct{} // closed when no more frames will be sent
	quit       chan struct{} // closed when the session has ended
	closed     chan struct{} // closed when its connection is closed
}

// inflight is a running request that a Cancel frame can end (R-38).
type inflight struct {
	cancel context.CancelCauseFunc
}

// errCancelRequested is the cause of a request context ended by the
// client's Cancel frame (R-38). It wraps context.Canceled, so the answer's
// code is cancelled.
var errCancelRequested = fmt.Errorf("cancelled by the client: %w", context.Canceled)

// cancelRequested reports whether ctx, a request's context, was ended by
// the client's Cancel frame rather than by the session ending.
func cancelRequested(ctx context.Context) bool {
	return context.Cause(ctx) == errCancelRequested
}

// track registers a request so a Cancel frame can end it, and returns its
// contexts: ctx for the request and poll for a long poll's wait, both
// ending on Cancel; done unregisters it and releases the contexts. Only a
// Fetch waits, so only a Fetch (isFetch) gets its own poll context; for
// other requests poll is ctx, which they never use for a wait. A
// request_id reused while still running replaces the older entry, which
// done then leaves alone.
func (s *session) track(id uint64, reqCtx, pollCtx context.Context, isFetch bool) (ctx, poll context.Context, done func()) {
	ctx, cancel := context.WithCancelCause(reqCtx)
	poll = ctx
	release := func() {}
	if isFetch {
		var cancelPoll context.CancelFunc
		poll, cancelPoll = context.WithCancel(pollCtx)
		stop := context.AfterFunc(ctx, cancelPoll)
		release = func() {
			stop()
			cancelPoll()
		}
	}
	e := &inflight{cancel: cancel}
	s.cmu.Lock()
	if s.cancels == nil {
		s.cancels = make(map[uint64]*inflight)
	}
	s.cancels[id] = e
	s.cmu.Unlock()
	return ctx, poll, func() {
		s.cmu.Lock()
		if s.cancels[id] == e {
			delete(s.cancels, id)
		}
		s.cmu.Unlock()
		release()
		cancel(nil)
	}
}

// cancelRequest ends a running request's context on the client's Cancel
// frame (R-38); an unknown or finished request_id is ignored.
func (s *session) cancelRequest(id uint64) {
	s.cmu.Lock()
	e := s.cancels[id]
	s.cmu.Unlock()
	if e != nil {
		e.cancel(errCancelRequested)
	}
}

// endReason is why the read loop stopped.
type endReason int

const (
	endClosed   endReason = iota // a read error, or the client's GoAway
	endEOF                       // the client closed its sending side
	endDrain                     // the server is shutting down
	endIdle                      // no frame for IdleTimeout (R-25)
	endTooLarge                  // a frame over MAX_FRAME_BYTES (R-23)
	endBadFrame                  // an empty or undecodable frame (R-27)
)

// run serves the session until the client leaves, the connection breaks,
// or the server shuts down.
func (s *session) run(ctx context.Context) {
	defer close(s.quit)
	reqCtx, cancelReqs := context.WithCancel(ctx)
	defer cancelReqs()
	pollCtx, cancelPolls := context.WithCancel(reqCtx)
	defer cancelPolls()
	// ctx ending (the listener stopping) ends the read loop like a drain;
	// drain also cuts long polls short.
	stopDrainOnCtx := context.AfterFunc(ctx, s.drain)
	defer stopDrainOnCtx()
	go func() {
		select {
		case <-s.drainCh:
			cancelPolls()
		case <-s.quit:
		}
	}()

	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		s.writeLoop(cancelReqs)
	}()
	// Teardown, deferred so a recovered reader panic still stops the
	// writer: after a drain or EOF requests in flight finish (Shutdown
	// bounds the wait; the listener's ctx cancels them after that), then
	// the writer sends what is queued and exits. Every write is bounded
	// by a deadline, so this can't hang on a peer that doesn't read.
	ended := false // set when run returns without a panic
	defer func() {
		if !ended {
			// A panic skipped the end handling below: cancel requests and
			// polls first, so a long poll doesn't hold the teardown.
			cancelPolls()
			cancelReqs()
		}
		s.reqs.Wait()
		close(s.writerStop)
		<-writerDone
	}()

	reason, err := s.readLoop(reqCtx, pollCtx)
	switch reason {
	case endDrain:
		s.log.Debug("draining the session")
		s.send(wire.GoAwayFrame(goiv1.GoAwayReason_GO_AWAY_REASON_SHUTTING_DOWN, "server shutting down"))
	case endIdle:
		s.log.Debug("idle timeout; closing the connection", "idle_timeout", s.idle)
		s.send(wire.GoAwayFrame(goiv1.GoAwayReason_GO_AWAY_REASON_IDLE_TIMEOUT, "no frame received within the idle timeout"))
		cancelReqs()
	case endTooLarge:
		s.log.Debug("frame too large; closing the connection", "error", err)
		s.send(wire.GoAwayFrame(goiv1.GoAwayReason_GO_AWAY_REASON_FRAME_TOO_LARGE, err.Error()))
		cancelReqs()
	case endBadFrame:
		s.log.Debug("bad frame; closing the connection", "error", err)
		s.send(wire.ErrorFrame(0, &wire.Error{Code: goiv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT, Message: err.Error()}))
		cancelReqs()
	case endEOF:
		// The client closed its sending side; it may still be reading,
		// so requests in flight finish, but long polls end now.
		cancelPolls()
	default:
		if err != nil {
			s.log.Debug("connection ended", "error", err)
		}
		cancelReqs()
	}
	ended = true
}

// drain starts a graceful stop of the session: the read loop ends and
// long polls are cut short. It is safe to call more than once and from
// any goroutine.
func (s *session) drain() {
	s.drainOnce.Do(func() {
		s.draining.Store(true)
		close(s.drainCh)
		// Unblock a read in progress; the deadline error ends the loop.
		_ = s.conn.SetReadDeadline(time.Now())
	})
}

// readLoop reads frames until the connection ends or the session drains,
// answering pings and starting a goroutine per request.
func (s *session) readLoop(reqCtx, pollCtx context.Context) (endReason, error) {
	var parked chan struct{} // closed when the request waiting for a slot starts or ends
	for {
		if err := s.conn.SetReadDeadline(time.Now().Add(s.idle)); err != nil {
			return endClosed, err
		}
		if s.draining.Load() { // checked after the deadline: drain's own deadline can't be lost
			return endDrain, nil
		}
		f, err := wire.ReadFrame(s.conn, s.maxFrame)
		if err != nil {
			switch {
			case s.draining.Load():
				return endDrain, nil
			case isTimeout(err):
				return endIdle, err
			case errors.Is(err, wire.ErrFrameTooLarge):
				return endTooLarge, err
			case errors.Is(err, wire.ErrEmptyFrame), errors.Is(err, wire.ErrMalformedFrame):
				return endBadFrame, err
			case errors.Is(err, io.EOF):
				return endEOF, nil
			default:
				return endClosed, err
			}
		}
		switch body := f.GetBody().(type) {
		case *goiv1.Frame_Ping:
			s.send(&goiv1.Frame{Body: &goiv1.Frame_Pong{Pong: &goiv1.Pong{Nonce: body.Ping.GetNonce()}}})
			continue
		case *goiv1.Frame_Pong:
			continue
		case *goiv1.Frame_Cancel:
			// R-38: a control frame, never answered.
			s.cancelRequest(body.Cancel.GetRequestId())
			continue
		case *goiv1.Frame_GoAway:
			return endClosed, nil
		}
		if !isRequest(f) {
			s.send(wire.ErrorFrame(f.GetRequestId(), &wire.Error{
				Code:    goiv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT,
				Message: fmt.Sprintf("session: frame body %q is not a request; hint: send one of the spec §4.4 requests", wire.BodyName(f)),
			}))
			continue
		}
		// R-24: beyond MaxInflight a request waits for a slot. One request
		// waits on its own goroutine while the reader goes on reading, so
		// control frames behind it (Ping, Cancel) are still handled
		// (F-005); the next request waits for that one to start, and the
		// reader stops reading until then. At most one request read
		// beyond the limit is held, and every control frame is handled
		// inline, so reading on can't grow memory.
		if parked != nil {
			select {
			case <-parked:
				parked = nil
			case <-s.drainCh:
				return endDrain, nil
			}
		}
		s.reqs.Add(1)
		// Tracked before the next frame is read, so a Cancel right after
		// the request finds it, even while it waits for a slot.
		ctx, poll, done := s.track(f.GetRequestId(), reqCtx, pollCtx, f.GetFetch() != nil)
		select {
		case s.sem <- struct{}{}:
			go s.serveRequest(ctx, poll, f, done)
		default:
			parked = make(chan struct{})
			go s.waitForSlot(ctx, poll, f, done, parked)
		}
	}
}

// waitForSlot runs a request read beyond MaxInflight once a slot frees,
// closing started when it no longer waits. A request whose context ends
// first (the client's Cancel, or the session ending) never runs: it is
// answered cancelled without taking a slot.
func (s *session) waitForSlot(ctx, pollCtx context.Context, f *goiv1.Frame, done func(), started chan<- struct{}) {
	select {
	case s.sem <- struct{}{}:
		close(started)
		s.serveRequest(ctx, pollCtx, f, done)
	case <-ctx.Done():
		close(started)
		defer s.reqs.Done()
		defer done()
		s.send(wire.ErrorFrame(f.GetRequestId(), fmt.Errorf("%s: %w", wire.BodyName(f), context.Cause(ctx))))
	}
}

// serveRequest runs one request and queues its response, then calls
// done and frees its slot. A panic answers internal and ends only this
// connection (R-27).
func (s *session) serveRequest(ctx, pollCtx context.Context, f *goiv1.Frame, done func()) {
	defer s.reqs.Done()
	defer func() { <-s.sem }()
	defer done()
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("request handler panicked; closing the connection",
				"request", wire.BodyName(f), "panic", r, "stack", string(debug.Stack()))
			s.send(wire.ErrorFrame(f.GetRequestId(), fmt.Errorf("%s: %w", wire.BodyName(f), broker.ErrInternal)))
			s.drain()
		}
	}()
	resp, err := dispatch(ctx, pollCtx, s.h.Broker, f, s.log)
	if err != nil {
		resp = wire.ErrorFrame(0, err)
	}
	resp.RequestId = f.GetRequestId()
	s.send(resp)
}

// send queues a frame for the writer. The writer keeps receiving until
// every sender is done, so send never blocks forever.
func (s *session) send(f *goiv1.Frame) { s.out <- f }

// maxKeptWriteBuffer is the largest write buffer a session keeps between
// frames.
const maxKeptWriteBuffer = 64 << 10

// writeLoop writes queued frames until writerStop is closed and
// the queue is empty. After a write error it keeps receiving, discarding,
// so senders never block, and calls abort so the session ends.
func (s *session) writeLoop(abort func()) {
	var buf []byte
	failed := false
	write := func(f *goiv1.Frame) {
		if failed {
			return
		}
		var err error
		buf, err = wire.AppendFrame(buf[:0], f, s.maxFrame)
		if errors.Is(err, wire.ErrFrameTooLarge) && f.GetRequestId() != 0 {
			// A response too large for one frame (MAX_FETCH_BYTES set
			// above the frame limit, say) becomes an error.
			s.log.Warn("response exceeds MAX_FRAME_BYTES; answering limit_exceeded", "request_id", f.GetRequestId(), "error", err)
			buf, err = wire.AppendFrame(buf[:0], wire.ErrorFrame(f.GetRequestId(), fmt.Errorf("%w: %w", broker.ErrLimitExceeded, err)), s.maxFrame)
		}
		if err == nil {
			// A peer that stops reading must not pin the session (R-25):
			// a write that can't finish within the idle timeout fails.
			err = s.conn.SetWriteDeadline(time.Now().Add(s.idle))
		}
		if err == nil {
			_, err = s.conn.Write(buf)
		}
		if cap(buf) > maxKeptWriteBuffer {
			buf = nil // don't hold a large response's buffer while idle
		}
		if err != nil {
			failed = true
			s.log.Debug("write failed; closing the connection", "error", err)
			abort()
			s.drain()
		}
	}
	for {
		select {
		case f := <-s.out:
			write(f)
		case <-s.writerStop:
			for {
				select {
				case f := <-s.out:
					write(f)
				default:
					return
				}
			}
		}
	}
}

// isTimeout reports whether err is a read deadline passing.
func isTimeout(err error) bool {
	var ne net.Error
	return errors.Is(err, os.ErrDeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout())
}

// writeBestEffort writes a last frame before the connection closes; the
// peer may be gone, so the error is not reported.
func writeBestEffort(w io.Writer, f *goiv1.Frame, maxFrame int64) {
	_ = wire.WriteFrame(w, f, maxFrame)
}
