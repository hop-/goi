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

	"github.com/quic-go/quic-go"
)

// handshakeTimeout bounds the QUIC handshake and the wait for the client's
// stream.
const handshakeTimeout = 10 * time.Second

// QUICListener serves goi connections over QUIC (ALPN goi/1). Each QUIC
// connection carries one bidirectional stream, which the handler gets as
// its Conn. Call Listen, then Serve; Close releases a bound listener that
// is never served.
type QUICListener struct {
	addr    string
	tls     *tls.Config
	quic    *quic.Config
	handler ConnHandler
	log     *slog.Logger

	mu    sync.Mutex // guards ln
	ln    *quic.Listener
	conns connSet
	once  sync.Once
}

// NewQUICListener returns a listener for addr ("host:port", UDP). tlsConf
// must hold a certificate; its NextProtos are replaced with ALPN. A
// positive idleTimeout becomes QUIC's idle timeout. log nil means
// slog.Default().
func NewQUICListener(addr string, tlsConf *tls.Config, idleTimeout time.Duration, h ConnHandler, log *slog.Logger) *QUICListener {
	if log == nil {
		log = slog.Default()
	}
	tc := tlsConf.Clone()
	tc.NextProtos = []string{ALPN}
	tc.MinVersion = tls.VersionTLS13
	qc := &quic.Config{HandshakeIdleTimeout: handshakeTimeout}
	if idleTimeout > 0 {
		qc.MaxIdleTimeout = idleTimeout
	}
	return &QUICListener{addr: addr, tls: tc, quic: qc, handler: h, log: log}
}

// Transport returns "quic".
func (l *QUICListener) Transport() string { return TransportQUIC }

// Listen binds the UDP address.
func (l *QUICListener) Listen(context.Context) error {
	ln, err := quic.ListenAddr(l.addr, l.tls, l.quic)
	if err != nil {
		return fmt.Errorf("quic listener: %w", err)
	}
	l.mu.Lock()
	l.ln = ln
	l.mu.Unlock()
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

// Close closes the bound listener. It is safe to call more than once and
// after Serve.
func (l *QUICListener) Close() error {
	var err error
	l.once.Do(func() {
		if ln := l.listener(); ln != nil {
			err = ln.Close()
		}
	})
	return err
}

// Serve accepts connections until ctx ends, then closes the listener and
// every open connection and waits for their handlers. It returns nil after
// a cancelled ctx and an error if accepting fails for another reason.
func (l *QUICListener) Serve(ctx context.Context) error {
	ln := l.listener()
	if ln == nil {
		return errors.New("quic listener: Serve before Listen")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() {
		// Unblocks Accept; the listener is going away on purpose.
		_ = l.Close()
		l.conns.closeAll()
	})
	defer stop()
	defer l.conns.wg.Wait()
	defer cancel() // runs first: close everything before waiting

	var backoff time.Duration
	for {
		qc, err := ln.Accept(ctx)
		if err != nil {
			if ctx.Err() != nil {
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

// quicConn is a QUIC stream as a Conn; closing it closes the whole QUIC
// connection.
type quicConn struct {
	*quic.Stream
	conn *quic.Conn
}

func (c *quicConn) RemoteAddr() net.Addr { return c.conn.RemoteAddr() }

func (c *quicConn) Close() error {
	c.Stream.CancelRead(0)
	err := c.Stream.Close()
	return errors.Join(err, c.conn.CloseWithError(0, ""))
}

// quicCloser closes a tracked QUIC connection on shutdown.
type quicCloser struct{ conn *quic.Conn }

func (c quicCloser) Close() error { return c.conn.CloseWithError(0, "server shutting down") }
