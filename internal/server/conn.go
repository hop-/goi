// Package server holds goi's network listeners: QUIC and TCP (plain or
// TLS). A listener accepts connections in a context-bound loop and runs a
// ConnHandler for each one in its own goroutine, under recover(), and closes
// every open connection when its context ends.
package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"runtime/debug"
	"sync"
	"time"
)

// Transport names, used in logs as the "transport" attribute.
const (
	TransportTCP  = "tcp"
	TransportTLS  = "tls"
	TransportQUIC = "quic"
)

// Conn is one client connection: a single bidirectional byte stream (a TCP
// connection, or the one QUIC stream of a QUIC connection).
type Conn interface {
	io.ReadWriteCloser
	RemoteAddr() net.Addr
	SetReadDeadline(t time.Time) error
	SetWriteDeadline(t time.Time) error
}

// ConnHandler serves one connection until it ends or ctx is done. The
// listener closes the connection after Handle returns, and when ctx ends.
type ConnHandler interface {
	Handle(ctx context.Context, conn Conn)
}

// errAlreadyListening is Listen's error on a listener that is already
// bound; binding again would leak the first socket.
var errAlreadyListening = errors.New("already listening")

// connSet tracks the open connections of a listener, so shutdown can close
// them, and waits for their goroutines.
type connSet struct {
	mu     sync.Mutex
	conns  map[io.Closer]struct{}
	closed bool
	wg     sync.WaitGroup
}

// add registers c and reports false when the set is already closed (the
// caller must then close c itself).
func (s *connSet) add(c io.Closer) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	if s.conns == nil {
		s.conns = make(map[io.Closer]struct{})
	}
	s.conns[c] = struct{}{}
	s.wg.Add(1)
	return true
}

func (s *connSet) remove(c io.Closer) {
	s.mu.Lock()
	delete(s.conns, c)
	s.mu.Unlock()
	s.wg.Done()
}

// closeAll closes every open connection and refuses new ones.
func (s *connSet) closeAll() {
	s.mu.Lock()
	s.closed = true
	conns := make([]io.Closer, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	for _, c := range conns {
		// The connection is being torn down; a close error has no one to
		// report to.
		_ = c.Close()
	}
}

// serveConn runs h for conn under recover(), then closes conn. A panic is
// logged with the remote address and transport and ends only this
// connection.
func serveConn(ctx context.Context, log *slog.Logger, transport string, h ConnHandler, conn Conn) {
	defer func() {
		if r := recover(); r != nil {
			log.Error("connection handler panicked; closing the connection",
				"remote", conn.RemoteAddr().String(), "transport", transport,
				"panic", r, "stack", string(debug.Stack()))
		}
		// Closing twice (here and in closeAll) is harmless; the error of a
		// connection that is going away is not actionable.
		_ = conn.Close()
	}()
	h.Handle(ctx, conn)
}

// acceptBackoff is the delay after a temporary accept error, doubling from
// minAcceptBackoff up to maxAcceptBackoff, as net/http does.
const (
	minAcceptBackoff = 5 * time.Millisecond
	maxAcceptBackoff = time.Second
)

func nextBackoff(d time.Duration) time.Duration {
	if d == 0 {
		return minAcceptBackoff
	}
	return min(2*d, maxAcceptBackoff)
}

// sleepCtx waits for d or until ctx ends, and reports whether ctx is still
// live.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// logCloseError logs a listener close error from Serve's teardown at
// DEBUG; net.ErrClosed (already closed by ctx or the caller) is expected
// and not logged.
func logCloseError(log *slog.Logger, transport string, err error) {
	if err != nil && !errors.Is(err, net.ErrClosed) {
		log.Debug("closing the listener failed", "transport", transport, "error", err)
	}
}

// isTemporary reports whether an accept error is worth retrying: timeouts
// and resource exhaustion (too many open files), not a closed listener.
func isTemporary(err error) bool {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return errors.Is(err, os.ErrDeadlineExceeded) || isResourceExhausted(err)
}
