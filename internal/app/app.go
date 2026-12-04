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

	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/config"
	"github.com/hop-/goi/internal/mcpserver"
	"github.com/hop-/goi/internal/server"
	"github.com/hop-/goi/internal/store/memory"
	"github.com/hop-/goi/internal/store/sqlite"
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

// Drainer is a part of the server with a graceful stop (R-26): the wire
// protocol's server.SessionHandler and the MCP HTTP listener. Run calls
// every Drainer's Shutdown, at the same time, before it stops the
// listeners.
type Drainer interface {
	Shutdown(ctx context.Context) error
}

// App is a configured goi server.
type App struct {
	log          *slog.Logger
	listeners    []Listener
	stopTimeout  time.Duration
	drainTimeout time.Duration
	drainers     []Drainer
	broker       *broker.Broker
	closeStore   func() error
	ready        chan struct{}
}

// Option changes how New builds the app.
type Option func(*options)

type options struct {
	version string
}

// WithVersion sets the server version reported in the handshake's
// Welcome.
func WithVersion(v string) Option { return func(o *options) { o.version = v } }

// New validates cfg and builds the server's listeners. h handles every
// connection; nil builds the broker over the configured store and serves
// the wire protocol with a server.SessionHandler. log nil means
// slog.Default().
func New(cfg config.Config, h server.ConnHandler, log *slog.Logger, opts ...Option) (*App, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if log == nil {
		log = slog.Default()
	}
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	a := &App{log: log, stopTimeout: StopTimeout, drainTimeout: server.DrainTimeout, ready: make(chan struct{})}
	var fileCert *tls.Config
	if cfg.TLSCert != "" {
		cert, err := tls.LoadX509KeyPair(cfg.TLSCert, cfg.TLSKey)
		if err != nil {
			return nil, fmt.Errorf("loading TLS_CERT/TLS_KEY: %w", err)
		}
		fileCert = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	}

	if h == nil {
		sh, err := a.buildBroker(cfg, o.version)
		if err != nil {
			return nil, err
		}
		h = sh
	}
	if d, ok := h.(Drainer); ok {
		a.drainers = append(a.drainers, d)
	}

	if cfg.QUIC {
		tc := fileCert
		if tc == nil {
			cert, err := server.SelfSignedCert([]string{cfg.Host}, selfSignedValidity)
			if err != nil {
				return nil, errors.Join(fmt.Errorf("generating the self-signed QUIC certificate: %w", err), a.closeBackend())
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
		if a.broker == nil {
			return nil, errors.New("MCP_HTTP needs the server's own broker: turn it off when passing a connection handler")
		}
		srv, err := mcpserver.New(mcpserver.BrokerBackend{Broker: a.broker}, mcpserver.Options{
			Version:        o.version,
			Admin:          cfg.MCPAdmin,
			MaxResultBytes: int64(cfg.MCPMaxResultBytes),
			Logger:         log,
		})
		if err != nil {
			return nil, errors.Join(err, a.closeBackend())
		}
		addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.MCPPort))
		l := mcpserver.NewHTTPListener(addr, fileCert, srv, mcpserver.HTTPOptions{
			MaxRequestBodyBytes: mcpserver.RequestBodyBytes(int64(cfg.MaxMessageBytes)),
			Logger:              log,
		}, log)
		a.listeners = append(a.listeners, l)
		a.drainers = append(a.drainers, l)
	}
	return a, nil
}

// buildBroker opens the store, builds the broker from cfg, and returns
// the session handler that serves it.
func (a *App) buildBroker(cfg config.Config, version string) (*server.SessionHandler, error) {
	store, err := a.openStore(cfg)
	if err != nil {
		return nil, err
	}
	b, err := broker.New(store, nil, nil, broker.Options{
		Defaults: broker.TopicSettings{
			MaxAge:     cfg.DefaultMaxAge,
			AckWait:    cfg.DefaultAckWait,
			MaxDeliver: cfg.DefaultMaxDeliver,
		},
		AutoCreateTopics:  cfg.AutoCreateTopics,
		RetentionInterval: cfg.RetentionInterval,
		MaxMessageBytes:   int64(cfg.MaxMessageBytes),
		MaxFetchBytes:     int64(cfg.MaxFetchBytes),
		Logger:            a.log,
	})
	if err != nil {
		return nil, errors.Join(err, store.Close())
	}
	a.broker, a.closeStore = b, store.Close
	return &server.SessionHandler{
		Broker:          b,
		MaxMessageBytes: int64(cfg.MaxMessageBytes),
		IdleTimeout:     cfg.IdleTimeout,
		MaxInflight:     cfg.MaxInflightRequests,
		ServerVersion:   version,
		Log:             a.log,
	}, nil
}

// openStore opens the configured store: SQLite in ROOT_DIR, holding the
// data-directory lock until the store is closed (R-29, R-30), or memory,
// whose data is lost on restart.
func (a *App) openStore(cfg config.Config) (broker.Store, error) {
	if cfg.Storage == config.StorageMemory {
		a.log.Warn("STORAGE=memory: messages and group state are lost when the server stops")
		return memory.New(), nil
	}
	s, err := sqlite.Open(context.Background(), cfg.RootDir, sqlite.Options{Logger: a.log})
	if err != nil {
		return nil, fmt.Errorf("opening the store (STORAGE=%s, ROOT_DIR=%s): %w", cfg.Storage, cfg.RootDir, err)
	}
	a.log.Info("storage", "engine", config.StorageSQLite, "path", s.Path(), "format", sqlite.FormatVersion)
	return s, nil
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
// returns the error (R-36). After ctx ends, the shutdown has two phases
// (R-26): the handler's sessions get GoAway and up to the drain timeout to
// finish requests in flight, then every listener and connection is closed.
// Run returns nil, or an error if the shutdown took longer than
// StopTimeout.
func (a *App) Run(ctx context.Context) error {
	for i, l := range a.listeners {
		if err := l.Listen(ctx); err != nil {
			for _, bound := range a.listeners[:i] {
				if cerr := bound.Close(); cerr != nil {
					a.log.Warn("closing listener after a bind failure", "transport", bound.Transport(), "error", cerr)
				}
			}
			return errors.Join(fmt.Errorf("starting the server: %w", err), a.closeBackend())
		}
		a.log.Info("listening", "transport", l.Transport(), "addr", l.Addr().String())
	}

	close(a.ready)

	// stopCtx ends when shutdown starts; serveCtx when the listeners stop.
	stopCtx, stop := context.WithCancel(ctx)
	defer stop()
	serveCtx, cancelServe := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelServe()
	errc := make(chan error, len(a.listeners))
	var wg sync.WaitGroup
	for _, l := range a.listeners {
		wg.Go(func() {
			if err := l.Serve(serveCtx); err != nil {
				errc <- err
				stop() // one listener failing stops the server
			}
		})
	}
	if a.broker != nil {
		wg.Go(func() {
			// Run returns nil when its ctx ends; it has no other exit.
			_ = a.broker.Run(serveCtx)
		})
	}

	<-stopCtx.Done()
	a.log.Info("shutting down")
	begin := time.Now()
	a.drain()
	cancelServe()
	done := make(chan struct{})
	go func() { // exits when the listeners do, even after a timeout
		wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(max(a.stopTimeout-time.Since(begin), 0))
	defer timer.Stop()
	var errs []error
	select {
	case <-done:
		if err := a.closeBackend(); err != nil {
			errs = append(errs, err)
		}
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

// drain runs every Drainer's Shutdown at the same time, bounded by the
// drain timeout.
func (a *App) drain() {
	if len(a.drainers) == 0 {
		return
	}
	d := min(a.drainTimeout, a.stopTimeout)
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	var wg sync.WaitGroup
	for _, dr := range a.drainers {
		wg.Go(func() {
			if err := dr.Shutdown(ctx); err != nil {
				a.log.Warn("requests still in flight after the drain timeout; closing their connections", "drain_timeout", d, "error", err)
			}
		})
	}
	wg.Wait()
}

// closeBackend closes the store the app opened, if any.
func (a *App) closeBackend() error {
	if a.closeStore == nil {
		return nil
	}
	if err := a.closeStore(); err != nil {
		return fmt.Errorf("closing the store: %w", err)
	}
	return nil
}
