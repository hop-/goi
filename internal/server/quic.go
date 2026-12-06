package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/hop-/goi/internal/wire"
	"github.com/quic-go/quic-go"
)

// handshakeTimeout bounds the QUIC handshake and the wait for the client's
// stream.
const handshakeTimeout = 10 * time.Second

// QUICListener serves goi connections over QUIC (ALPN wire.ALPN). Each QUIC
// connection carries one bidirectional stream, which the handler gets as
// its Conn. Call Listen, then Serve; Close releases a bound listener that
// is never served.
type QUICListener struct {
	addr    string
	tls     *tls.Config
	quic    *quic.Config
	handler ConnHandler
	log     *slog.Logger

	mu     sync.Mutex // guards udp, tr, ln and closed
	udp    *net.UDPConn
	tr     *quic.Transport
	ln     *quic.Listener
	closed bool
	conns  connSet
}

// NewQUICListener returns a listener for addr ("host:port", UDP). tlsConf
// must hold a certificate; its NextProtos are replaced with wire.ALPN. A
// positive idleTimeout becomes QUIC's idle timeout. log nil means
// slog.Default().
func NewQUICListener(addr string, tlsConf *tls.Config, idleTimeout time.Duration, h ConnHandler, log *slog.Logger) *QUICListener {
	if log == nil {
		log = slog.Default()
	}
	tc := tlsConf.Clone()
	tc.NextProtos = []string{wire.ALPN}
	tc.MinVersion = tls.VersionTLS13
	qc := &quic.Config{HandshakeIdleTimeout: handshakeTimeout}
	if idleTimeout > 0 {
		qc.MaxIdleTimeout = idleTimeout
	}
	return &QUICListener{addr: addr, tls: tc, quic: qc, handler: h, log: log}
}

// Transport returns "quic".
func (l *QUICListener) Transport() string { return TransportQUIC }

// Listen binds the UDP address. It fails after Close, and when the
// listener is already bound. The listener owns
// the UDP socket and the QUIC transport, so Close releases the port
// before it returns.
func (l *QUICListener) Listen(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return fmt.Errorf("quic listener: %w", net.ErrClosed)
	}
	if l.ln != nil {
		return fmt.Errorf("quic listener: %w", errAlreadyListening)
	}
	var lc net.ListenConfig
	pc, err := lc.ListenPacket(ctx, "udp", l.addr)
	if err != nil {
		return fmt.Errorf("quic listener: %w", err)
	}
	udp := pc.(*net.UDPConn)
	tr := &quic.Transport{Conn: udp}
	ln, err := tr.Listen(l.tls, l.quic)
	if err != nil {
		return errors.Join(fmt.Errorf("quic listener: %w", err), tr.Close(), udp.Close())
	}
	l.udp, l.tr, l.ln = udp, tr, ln
	return nil
}

// Addr returns the bound address, or nil before Listen.
func (l *QUICListener) Addr() net.Addr {
	ln := l.listener()
	if ln == nil {
		return nil
	}
	return ln.Addr()
}

func (l *QUICListener) listener() *quic.Listener {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ln
}

func (l *QUICListener) isClosed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

// Close closes the listener, the QUIC transport (ending any connection
// still open without a CONNECTION_CLOSE) and the UDP socket; a later Listen
// fails, and Serve returns nil. It is safe to call more than once, before
// Listen, and after Serve.
func (l *QUICListener) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	if l.ln == nil {
		return nil
	}
	return errors.Join(l.ln.Close(), l.tr.Close(), l.udp.Close())
}

// Serve accepts connections until ctx ends or Close is called, then closes
// the listener and every open connection and waits for their handlers. It
// returns nil after a cancelled ctx or Close, and an error if accepting
// fails for another reason.
func (l *QUICListener) Serve(ctx context.Context) error {
	ln := l.listener()
	if ln == nil {
		return errors.New("quic listener: Serve before Listen")
	}
	ctx, cancel := context.WithCancel(ctx)
	// Tear down synchronously, so Serve returns only after every
	// connection is closed (with CONNECTION_CLOSE, before the transport
	// goes), the UDP socket is released, and the handlers have returned.
	defer func() {
		cancel()
		l.conns.closeAll()
		// The listener may already be closed by the caller; a close error
		// here is only worth a DEBUG line, as Serve is already returning.
		logCloseError(l.log, TransportQUIC, l.Close())
		l.conns.wg.Wait()
	}()

	var backoff time.Duration
	for {
		qc, err := ln.Accept(ctx)
		if err != nil {
			if ctx.Err() != nil || (l.isClosed() && isQUICClosed(err)) {
				return nil
			}
			if isTemporary(err) {
				backoff = nextBackoff(backoff)
				l.log.Warn("accept failed; retrying", "transport", TransportQUIC, "error", err, "retry_in", backoff)
				if !sleepCtx(ctx, backoff) {
					return nil
				}
				continue
			}
			return fmt.Errorf("quic listener: accept: %w", err)
		}
		backoff = 0
		closer := quicCloser{qc}
		if !l.conns.add(closer) {
			_ = closer.Close() // shutting down
			continue
		}
		go func() {
			defer l.conns.remove(closer)
			l.serveQUICConn(ctx, qc)
		}()
	}
}

// serveQUICConn waits for the client's stream and runs the handler on it.
func (l *QUICListener) serveQUICConn(ctx context.Context, qc *quic.Conn) {
	sctx, cancel := context.WithTimeout(ctx, handshakeTimeout)
	st, err := qc.AcceptStream(sctx)
	cancel()
	if err != nil {
		l.log.Debug("no stream from client; closing the connection",
			"remote", qc.RemoteAddr().String(), "transport", TransportQUIC, "error", err)
		_ = qc.CloseWithError(0, "no stream")
		return
	}
	serveConn(ctx, l.log, TransportQUIC, l.handler, &quicConn{Stream: st, conn: qc})
}

// closeLinger bounds how long closing a connection waits for the peer to
// close first, so the last frames written (an Error, a GoAway) are
// delivered before CONNECTION_CLOSE (QUIC) or an RST (TCP) discards them.
const closeLinger = time.Second

// quicConn is a QUIC stream as a Conn; closing it closes the whole QUIC
// connection.
type quicConn struct {
	*quic.Stream
	conn *quic.Conn
}

func (c *quicConn) RemoteAddr() net.Addr { return c.conn.RemoteAddr() }

// Close ends the stream (FIN after the data already written), then waits
// up to closeLinger for the peer to close the connection, which a client
// does after reading GoAway or EOF, before closing it from this side.
func (c *quicConn) Close() error {
	c.Stream.CancelRead(0)
	err := c.Stream.Close()
	t := time.NewTimer(closeLinger)
	defer t.Stop()
	select {
	case <-c.conn.Context().Done():
	case <-t.C:
	}
	return errors.Join(err, c.conn.CloseWithError(0, ""))
}

// isQUICClosed reports whether an accept error means the listener (or its
// transport or socket) was closed.
func isQUICClosed(err error) bool {
	return errors.Is(err, quic.ErrServerClosed) || errors.Is(err, net.ErrClosed) // net.ErrClosed covers quic.ErrTransportClosed
}

// quicCloser closes a tracked QUIC connection on shutdown.
type quicCloser struct{ conn *quic.Conn }

func (c quicCloser) Close() error { return c.conn.CloseWithError(0, "server shutting down") }
