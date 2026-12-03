// Package app builds the goi server from a config.Config and runs it: it
// binds every enabled listener, serves until the context ends, and shuts
// everything down within StopTimeout.
package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/hop-/goi/internal/config"
	"github.com/hop-/goi/internal/server"
)

// StopTimeout bounds the shutdown after the run context ends.
const StopTimeout = 10 * time.Second

// selfSignedValidity is the lifetime of the development certificate.
const selfSignedValidity = 365 * 24 * time.Hour

// Listener is a network listener the app runs. Listen binds it; Serve runs
// it until ctx ends; Close releases a bound listener that never served.
type Listener interface {
	Transport() string
	Listen(ctx context.Context) error
	Serve(ctx context.Context) error
	Addr() net.Addr
	Close() error
}

// App is a configured goi server.
type App struct {
	log         *slog.Logger
	listeners   []Listener
	stopTimeout time.Duration
	ready       chan struct{}
}

// New validates cfg and builds the server's listeners. h handles every
// connection (nil: a server.DrainHandler with cfg.IdleTimeout, until the
// wire protocol exists). log nil means slog.Default().
func New(cfg config.Config, h server.ConnHandler, log *slog.Logger) (*App, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if log == nil {
		log = slog.Default()
	}
	if h == nil {
		h = server.DrainHandler{IdleTimeout: cfg.IdleTimeout}
	}
	a := &App{log: log, stopTimeout: StopTimeout, ready: make(chan struct{})}

	var fileCert *tls.Config
	if cfg.TLSCert != "" {
		cert, err := tls.LoadX509KeyPair(cfg.TLSCert, cfg.TLSKey)
		if err != nil {
			return nil, fmt.Errorf("loading TLS_CERT/TLS_KEY: %w", err)
		}
		fileCert = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	}

	if cfg.QUIC {
		tc := fileCert
		if tc == nil {
			cert, err := server.SelfSignedCert([]string{cfg.Host}, selfSignedValidity)
			if err != nil {
				return nil, fmt.Errorf("generating the self-signed QUIC certificate: %w", err)
			}
			tc = &tls.Config{Certificates: []tls.Certificate{cert}}
			log.Warn("no TLS_CERT/TLS_KEY: QUIC uses an in-memory self-signed certificate (development only); clients need --ca-file or --insecure",
				"transport", server.TransportQUIC, "subject", cert.Leaf.Subject.CommonName)
		}
		addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.QUICPort))
		a.listeners = append(a.listeners, server.NewQUICListener(addr, tc, cfg.IdleTimeout, h, log))
	}
	if cfg.TCP {
		addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.TCPPort))
		a.listeners = append(a.listeners, server.NewTCPListener(addr, fileCert, h, log))
	}
	if cfg.MCPHTTP {
		// The MCP HTTP listener is added with the MCP server (plan set 6).
		log.Debug("MCP HTTP is not available in this build yet", "port", cfg.MCPPort)
	}
	return a, nil
}

// Listeners returns the app's listeners. Their addresses are set once
// Ready is closed.
func (a *App) Listeners() []Listener { return a.listeners }

// Ready is closed once Run has bound every listener. It stays open when a
// bind fails.
func (a *App) Ready() <-chan struct{} { return a.ready }

// Run binds every listener and serves until ctx ends or a listener fails.
// Call it once.
// If any listener fails to bind, the ones already bound are closed and Run
// returns the error (R-36). After ctx ends, every listener and connection
// is closed and Run returns nil, or an error if the shutdown took longer
// than StopTimeout.
func (a *App) Run(ctx context.Context) error {
	for i, l := range a.listeners {
		if err := l.Listen(ctx); err != nil {
			for _, bound := range a.listeners[:i] {
				if cerr := bound.Close(); cerr != nil {
					a.log.Warn("closing listener after a bind failure", "transport", bound.Transport(), "error", cerr)
				}
			}
			return fmt.Errorf("starting the server: %w", err)
		}
		a.log.Info("listening", "transport", l.Transport(), "addr", l.Addr().String())
	}

	close(a.ready)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	errc := make(chan error, len(a.listeners))
	var wg sync.WaitGroup
	for _, l := range a.listeners {
		wg.Go(func() {
			if err := l.Serve(runCtx); err != nil {
				errc <- err
				cancel() // one listener failing stops the server
			}
		})
	}

	<-runCtx.Done()
	a.log.Info("shutting down")
	done := make(chan struct{})
	go func() { // exits when the listeners do, even after a timeout
		wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(a.stopTimeout)
	defer timer.Stop()
	var errs []error
	select {
	case <-done:
	case <-timer.C:
		errs = append(errs, fmt.Errorf("shutdown did not finish within %s", a.stopTimeout))
	}
	// errc is buffered for every listener, so no sender blocks; after a
	// timeout a late failure is simply not reported.
collect:
	for {
		select {
		case err := <-errc:
			errs = append(errs, err)
		default:
			break collect
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	a.log.Info("stopped")
	return nil
}
