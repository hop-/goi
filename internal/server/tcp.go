package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"
)

// TCPListener serves goi connections over TCP, with TLS when TLS is set.
// Call Listen, then Serve; Close releases a bound listener that is never
// served.
type TCPListener struct {
	addr    string
	tls     *tls.Config
	handler ConnHandler
	log     *slog.Logger

	mu     sync.Mutex // guards ln and closed
	ln     net.Listener
	closed bool
	conns  connSet
}

// NewTCPListener returns a listener for addr ("host:port"). tlsConf nil
// means plaintext. log nil means slog.Default().
func NewTCPListener(addr string, tlsConf *tls.Config, h ConnHandler, log *slog.Logger) *TCPListener {
	if log == nil {
		log = slog.Default()
	}
	return &TCPListener{addr: addr, tls: tlsConf, handler: h, log: log}
}

// Transport returns "tls" or "tcp".
func (l *TCPListener) Transport() string {
	if l.tls != nil {
		return TransportTLS
	}
	return TransportTCP
}

// Listen binds the address. It fails after Close, and when the listener
// is already bound.
func (l *TCPListener) Listen(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return fmt.Errorf("%s listener: %w", l.Transport(), net.ErrClosed)
	}
	if l.ln != nil {
		return fmt.Errorf("%s listener: %w", l.Transport(), errAlreadyListening)
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", l.addr)
	if err != nil {
		return fmt.Errorf("%s listener: %w", l.Transport(), err)
	}
	if l.tls != nil {
		ln = tls.NewListener(ln, l.tls)
	}
	l.ln = ln
	return nil
}

// Addr returns the bound address, or nil before Listen.
func (l *TCPListener) Addr() net.Addr {
	ln := l.listener()
	if ln == nil {
		return nil
	}
	return ln.Addr()
}

func (l *TCPListener) listener() net.Listener {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ln
}

func (l *TCPListener) isClosed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

// Close closes the bound listener and ends Serve cleanly; a later Listen
// fails. It is safe to call more than once, before Listen, and after
// Serve.
func (l *TCPListener) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	if l.ln == nil {
		return nil
	}
	return l.ln.Close()
}

// Serve accepts connections until ctx ends or Close is called, then closes
// the listener and every open connection and waits for their handlers. It
// returns nil after a cancelled ctx or Close, and an error if accepting
// fails for another reason.
func (l *TCPListener) Serve(ctx context.Context) error {
	ln := l.listener()
	if ln == nil {
		return errors.New("tcp listener: Serve before Listen")
	}
	ctx, cancel := context.WithCancel(ctx)
	// Accept doesn't take a context: closing the listener unblocks it.
	stop := context.AfterFunc(ctx, func() { _ = ln.Close() })
	defer stop()
	// Tear down synchronously, so Serve returns only after the listener
	// and every connection are closed and their handlers have returned.
	defer func() {
		cancel()
		l.conns.closeAll()
		// The listener may already be closed (by ctx or the caller), so
		// net.ErrClosed is expected; anything else is only worth a DEBUG
		// line, as Serve is already returning.
		logCloseError(l.log, l.Transport(), l.Close())
		l.conns.wg.Wait()
	}()

	transport := l.Transport()
	var backoff time.Duration
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || (l.isClosed() && errors.Is(err, net.ErrClosed)) {
				return nil
			}
			if isTemporary(err) {
				backoff = nextBackoff(backoff)
				l.log.Warn("accept failed; retrying", "transport", transport, "error", err, "retry_in", backoff)
				if !sleepCtx(ctx, backoff) {
					return nil
				}
				continue
			}
			return fmt.Errorf("%s listener: accept: %w", transport, err)
		}
		backoff = 0
		// The listener tracks the TCP connection under any TLS, so its
		// close on shutdown is a hard one (no close_notify write, no
		// linger) and cuts short a linger in progress; the handler gets
		// the lingering one.
		raw := rawConn(c)
		if !l.conns.add(raw) {
			_ = raw.Close() // shutting down
			continue
		}
		go func() {
			defer l.conns.remove(raw)
			serveConn(ctx, l.log, transport, l.handler, &tcpConn{Conn: c})
		}()
	}
}

// closeWriter is a connection whose sending side can be shut down alone:
// *net.TCPConn (FIN) and *tls.Conn (close_notify).
type closeWriter interface {
	CloseWrite() error
}

// tcpConn is a TCP or TLS connection as a Conn whose Close lingers: it
// shuts down the sending side, then reads and discards what the peer still
// sends for up to closeLinger before closing, as net/http's
// closeWriteAndWait does. Closing with unread bytes in the receive buffer
// makes the kernel send RST, which can discard the last frames written (an
// Error, a GoAway) before the client reads them.
type tcpConn struct {
	net.Conn
	once sync.Once
	err  error
}

// Close lingers once; later calls return the first call's error.
func (c *tcpConn) Close() error {
	c.once.Do(func() { c.err = closeWriteAndLinger(c.Conn) })
	return c.err
}

// closeWriteAndLinger half-closes conn, discards its input until the peer
// closes or an error, then closes it. The whole close is bounded by
// closeLinger: a timer then closes the TCP connection, which ends a
// close_notify write to a peer that doesn't read as well as the read. A
// connection that can't half-close, or whose CloseWrite fails (a TLS
// connection whose handshake never finished), is closed at once.
func closeWriteAndLinger(conn net.Conn) error {
	cw, ok := conn.(closeWriter)
	if !ok {
		return conn.Close()
	}
	raw := rawConn(conn)
	t := time.AfterFunc(closeLinger, func() { _ = raw.Close() })
	defer t.Stop()
	if err := cw.CloseWrite(); err == nil {
		if raw != conn {
			// tls.Conn.CloseWrite sends close_notify only; send the TCP
			// FIN too, so the peer sees EOF either way.
			if rcw, isTCP := raw.(closeWriter); isTCP {
				_ = rcw.CloseWrite()
			}
		}
		// Ends at EOF, or when the timer or a hard close (the listener
		// shutting down) closes the connection.
		_, _ = io.Copy(io.Discard, conn)
	}
	// After the timer or a hard close the connection is already closed;
	// that is the expected end of the linger, not an error.
	if err := conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		return err
	}
	return nil
}

// rawConn returns the TCP connection under c: the one a TLS connection
// wraps, or c itself.
func rawConn(c net.Conn) net.Conn {
	if tc, ok := c.(*tls.Conn); ok {
		return tc.NetConn()
	}
	return c
}
