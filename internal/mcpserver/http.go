package mcpserver

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Transport names of the HTTP listener, as app.Listener reports them.
const (
	TransportHTTP  = "mcp-http"
	TransportHTTPS = "mcp-https"
)

// MinRequestBodyBytes is the smallest body limit of /mcp requests.
const MinRequestBodyBytes = 4 << 20

// readHeaderTimeout bounds reading a request's headers (slowloris).
const readHeaderTimeout = 10 * time.Second

// idleTimeout closes a keep-alive connection with no request for this
// long. The server sets no WriteTimeout: streamed responses (long-poll
// fetches) can run longer than any fixed bound.
const idleTimeout = 2 * time.Minute

// RequestBodyBytes returns the body limit of /mcp requests for a server
// with MAX_MESSAGE_BYTES maxMessageBytes: room for a full publish batch
// (4 × MAX_MESSAGE_BYTES of payload, R-20) sent as base64 (4/3 larger) in
// JSON, and at least MinRequestBodyBytes.
func RequestBodyBytes(maxMessageBytes int64) int64 {
	return max(8*maxMessageBytes, MinRequestBodyBytes)
}

// Middleware wraps an HTTP handler.
type Middleware func(http.Handler) http.Handler

// Auth is the auth hook of /mcp (D3, spec-interfaces §11): every MCP HTTP
// request passes through it before the MCP transport. In this version it
// allows every request; token checks (a bearer token mapped to a
// broker.Principal in the request context) go here and nowhere else.
// /healthz never passes through it.
func Auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r)
	})
}

// HTTPOptions configure Server.HTTPHandler.
type HTTPOptions struct {
	// MaxRequestBodyBytes limits the body of /mcp requests; 0 means
	// MinRequestBodyBytes. Larger bodies get 413.
	MaxRequestBodyBytes int64
	// Auth wraps /mcp; nil means Auth (allow everything).
	Auth Middleware
	// Logger receives the SDK's transport errors; nil logs nothing.
	Logger *slog.Logger
}

// HTTPHandler returns the HTTP handler of the MCP listener: the streamable
// HTTP transport at /mcp, behind the auth hook, and the health endpoint at
// /healthz. The transport is stateless, which protocol 2026-07-28 needs;
// older clients are served without sessions (each request stands alone,
// as the tools keep no per-session state).
func (s *Server) HTTPHandler(opts HTTPOptions) http.Handler {
	limit := opts.MaxRequestBodyBytes
	if limit <= 0 {
		limit = MinRequestBodyBytes
	}
	auth := opts.Auth
	if auth == nil {
		auth = Auth
	}
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s.server },
		&mcp.StreamableHTTPOptions{Stateless: true, MaxRequestBodyBytes: limit, Logger: opts.Logger})
	mux := http.NewServeMux()
	mux.Handle("/mcp", auth(mcpHandler))
	mux.HandleFunc("/healthz", s.healthz)
	return mux
}

// healthResponse is the body of GET /healthz.
type healthResponse struct {
	Status  string `json:"status"`
	Version string `json:"version,omitempty"`
}

// healthz answers GET /healthz: 200 {"status":"ok","version":...} while
// serving, 503 {"status":"unavailable"} once the server is shutting down
// (Drain), and 405 for other methods. It needs no token; "goi
// healthcheck" probes it.
func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	code, body := http.StatusOK, healthResponse{Status: "ok", Version: s.version}
	if s.Draining() {
		code, body = http.StatusServiceUnavailable, healthResponse{Status: "unavailable"}
	}
	data, err := json.Marshal(body)
	if err != nil {
		// Two plain strings; this can't happen.
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	// A write error means the client went away; nothing to report.
	_, _ = w.Write(append(data, '\n'))
}

// Drain starts the shutdown: /healthz answers 503, and fetches waiting
// for messages (long polls) return what they have, an empty result, so
// they don't hold the shutdown. Other calls run to the end. Drain is
// idempotent.
func (s *Server) Drain() {
	s.drainOnce.Do(func() { close(s.drain) })
}

// Draining reports whether Drain was called.
func (s *Server) Draining() bool {
	select {
	case <-s.drain:
		return true
	default:
		return false
	}
}

// HTTPListener serves a Server's HTTP handler; it implements the app's
// Listener (Listen, Serve, Addr, Close) and Drainer (Shutdown). Call
// Listen, then Serve.
type HTTPListener struct {
	addr   string
	tls    *tls.Config
	srv    *Server
	http   *http.Server
	log    *slog.Logger
	cancel context.CancelFunc // cancels every request's context

	mu       sync.Mutex // guards ln and closed
	ln       net.Listener
	closed   bool
	shutdown atomic.Bool // Shutdown ran: Serve's ErrServerClosed is clean
}

// NewHTTPListener returns the MCP HTTP listener of srv on addr
// ("host:port"), serving srv.HTTPHandler(opts). tlsConf nil means plain
// HTTP. log nil means slog.Default().
func NewHTTPListener(addr string, tlsConf *tls.Config, srv *Server, opts HTTPOptions, log *slog.Logger) *HTTPListener {
	if log == nil {
		log = slog.Default()
	}
	// Requests outlive no listener: Shutdown cancels what is left after
	// its grace period. The context is not tied to a caller's, since the
	// listener outlives the call that builds it.
	base, cancel := context.WithCancel(context.Background())
	l := &HTTPListener{addr: addr, tls: tlsConf, srv: srv, log: log, cancel: cancel}
	l.http = &http.Server{
		Handler:           srv.HTTPHandler(opts),
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		BaseContext:       func(net.Listener) context.Context { return base },
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelDebug),
	}
	return l
}

// Transport returns "mcp-https" with TLS, else "mcp-http".
func (l *HTTPListener) Transport() string {
	if l.tls != nil {
		return TransportHTTPS
	}
	return TransportHTTP
}

// Listen binds the address. It fails after Close.
func (l *HTTPListener) Listen(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return fmt.Errorf("%s listener: %w", l.Transport(), net.ErrClosed)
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
func (l *HTTPListener) Addr() net.Addr {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ln == nil {
		return nil
	}
	return l.ln.Addr()
}

// Serve serves HTTP on the bound listener until ctx ends, then closes
// whatever Shutdown left open. It returns nil after a clean stop.
func (l *HTTPListener) Serve(ctx context.Context) error {
	l.mu.Lock()
	ln := l.ln
	l.mu.Unlock()
	if ln == nil {
		return fmt.Errorf("%s listener: Serve before Listen", l.Transport())
	}
	stop := context.AfterFunc(ctx, func() {
		l.cancel() // ends handlers still running
		if err := l.http.Close(); err != nil {
			l.log.Debug("closing the MCP HTTP server", "error", err)
		}
	})
	defer stop()
	err := l.http.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) && (ctx.Err() != nil || l.shutdown.Load()) {
		return nil
	}
	return fmt.Errorf("%s listener: %w", l.Transport(), err)
}

// Shutdown is the graceful stop: /healthz turns 503, long-poll fetches
// return empty, the listener stops accepting, and in-flight requests get
// until ctx ends to finish; then they are cancelled and their connections
// closed. Serve returns once it is done.
func (l *HTTPListener) Shutdown(ctx context.Context) error {
	l.srv.Drain()
	l.shutdown.Store(true)
	err := l.http.Shutdown(ctx)
	// Release the base context either way: after a clean Shutdown no
	// request is left, and after a timeout this ends the ones still running.
	l.cancel()
	if err != nil {
		err = errors.Join(err, l.http.Close())
	}
	return err
}

// Close closes the bound listener of a listener that never served; a later
// Listen fails. It is safe to call more than once.
func (l *HTTPListener) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	l.cancel()
	if l.ln == nil {
		return nil
	}
	err := l.ln.Close()
	l.ln = nil
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}
