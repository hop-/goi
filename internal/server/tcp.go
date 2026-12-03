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
)

// TCPListener serves goi connections over TCP, with TLS when TLS is set.
// Call Listen, then Serve; Close releases a bound listener that is never
// served.
type TCPListener struct {
	addr    string
	tls     *tls.Config
	handler ConnHandler
	log     *slog.Logger

	mu    sync.Mutex // guards ln
	ln    net.Listener
	conns connSet
	once  sync.Once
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

// Listen binds the address.
func (l *TCPListener) Listen(ctx context.Context) error {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", l.addr)
	if err != nil {
		return fmt.Errorf("%s listener: %w", l.Transport(), err)
	}
	if l.tls != nil {
		ln = tls.NewListener(ln, l.tls)
	}
	l.mu.Lock()
	l.ln = ln
	l.mu.Unlock()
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

// Close closes the bound listener. It is safe to call more than once and
// after Serve.
func (l *TCPListener) Close() error {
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
func (l *TCPListener) Serve(ctx context.Context) error {
	ln := l.listener()
	if ln == nil {
		return errors.New("tcp listener: Serve before Listen")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() {
		// Unblocks Accept; the error is the expected "use of closed".
		_ = l.Close()
		l.conns.closeAll()
	})
	defer stop()
	defer l.conns.wg.Wait()
	defer cancel() // runs first: close everything before waiting

	transport := l.Transport()
	var backoff time.Duration
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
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
		conn := Conn(c)
		if !l.conns.add(conn) {
			_ = conn.Close() // shutting down
			continue
		}
		go func() {
			defer l.conns.remove(conn)
			serveConn(ctx, l.log, transport, l.handler, conn)
		}()
	}
}
