package client

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/hop-/goi/internal/wire"
	"github.com/quic-go/quic-go"
)

// DefaultPort is the port of a URL that names none: goi's QUIC and TCP
// port.
const DefaultPort = 4554

// quicKeepAlive keeps a quiet QUIC connection's packets flowing, whatever
// idle timeout the two sides negotiate; the wire-level Ping keeps the
// server's session alive (R-25).
const quicKeepAlive = 15 * time.Second

// Option configures Dial.
type Option func(*options)

type options struct {
	name            string
	authToken       string
	tlsConfig       *tls.Config
	caFile          string
	insecure        bool
	logger          *slog.Logger
	protocolVersion uint32 // tests only: offer another version
}

// WithName sets the client name sent in Hello and shown in the server's
// logs. The default is "<hostname>-<pid>".
func WithName(name string) Option { return func(o *options) { o.name = name } }

// WithAuthToken sets the token sent in Hello. The server passes it to its
// authorizer; the default authorizer ignores it.
func WithAuthToken(token string) Option { return func(o *options) { o.authToken = token } }

// WithTLSConfig sets the TLS configuration of quic:// and tls://
// connections. It is cloned; ServerName defaults to the URL's host, and
// the QUIC application protocol is set by the client. WithCAFile and
// WithInsecureSkipVerify apply on top of it.
func WithTLSConfig(c *tls.Config) Option { return func(o *options) { o.tlsConfig = c } }

// WithCAFile trusts the CA certificates in a PEM file, instead of the
// system roots, when verifying the server certificate.
func WithCAFile(path string) Option { return func(o *options) { o.caFile = path } }

// WithInsecureSkipVerify turns off verification of the server
// certificate. Use it only for local development against a self-signed
// server; anyone on the path can impersonate the server.
func WithInsecureSkipVerify() Option { return func(o *options) { o.insecure = true } }

// WithLogger sets the logger of the client's rare background events, such
// as a given-up fetch answered after Shutdown's half-close, whose
// deliveries then wait for their ack wait. The default is slog.Default.
func WithLogger(l *slog.Logger) Option { return func(o *options) { o.logger = l } }

// stream is what the client needs from a connection: the byte stream,
// deadlines, a half-close and a full close.
type stream interface {
	io.ReadWriter
	SetReadDeadline(t time.Time) error
	SetWriteDeadline(t time.Time) error
	// CloseWrite closes the sending side; the server then finishes the
	// requests in flight (cutting long polls short) and closes.
	CloseWrite() error
	// Close closes the connection.
	Close() error
}

// target is a parsed server URL.
type target struct {
	scheme string // quic, tls or tcp
	addr   string // host:port
	host   string
}

// parseURL parses a quic://, tls:// or tcp:// URL. A missing port is
// DefaultPort.
func parseURL(raw string) (target, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return target{}, fmt.Errorf("dial: %w: %w", ErrInvalidArgument, err)
	}
	switch u.Scheme {
	case "quic", "tls", "tcp":
	default:
		return target{}, fmt.Errorf("dial: %w: URL %q: the scheme must be quic://, tls:// or tcp://", ErrInvalidArgument, raw)
	}
	if u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.User != nil {
		return target{}, fmt.Errorf("dial: %w: URL %q: want %s://host[:port]", ErrInvalidArgument, raw, u.Scheme)
	}
	host, port := u.Hostname(), u.Port()
	if host == "" {
		return target{}, fmt.Errorf("dial: %w: URL %q has no host", ErrInvalidArgument, raw)
	}
	if port == "" {
		port = strconv.Itoa(DefaultPort)
	}
	return target{scheme: u.Scheme, addr: net.JoinHostPort(host, port), host: host}, nil
}

// tls builds the client TLS configuration from the options. Its errors
// are configuration errors (ErrInvalidArgument).
func (o *options) tls(host string) (*tls.Config, error) {
	var c *tls.Config
	if o.tlsConfig != nil {
		c = o.tlsConfig.Clone()
	} else {
		c = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	if c.ServerName == "" {
		c.ServerName = host
	}
	if o.caFile != "" {
		pem, err := os.ReadFile(o.caFile)
		if err != nil {
			return nil, fmt.Errorf("%w: reading the CA file: %w", ErrInvalidArgument, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%w: CA file %s holds no PEM certificate", ErrInvalidArgument, o.caFile)
		}
		c.RootCAs = pool
	}
	if o.insecure {
		c.InsecureSkipVerify = true
	}
	return c, nil
}

// dialStream opens the connection for t, with tc the TLS configuration of
// tls:// and quic:// (nil for tcp://). There is no fallback between
// transports: a quic:// server that doesn't answer is an error.
func dialStream(ctx context.Context, t target, tc *tls.Config) (stream, error) {
	switch t.scheme {
	case "tcp":
		var d net.Dialer
		c, err := d.DialContext(ctx, "tcp", t.addr)
		if err != nil {
			return nil, err
		}
		return c.(*net.TCPConn), nil
	case "tls":
		d := tls.Dialer{Config: tc}
		c, err := d.DialContext(ctx, "tcp", t.addr)
		if err != nil {
			return nil, err
		}
		return c.(*tls.Conn), nil
	default: // quic
		tc.NextProtos = []string{wire.ALPN}
		qc, err := quic.DialAddr(ctx, t.addr, tc, &quic.Config{
			HandshakeIdleTimeout: 10 * time.Second,
			KeepAlivePeriod:      quicKeepAlive,
		})
		if err != nil {
			return nil, err
		}
		s, err := qc.OpenStreamSync(ctx)
		if err != nil {
			return nil, errors.Join(err, qc.CloseWithError(0, ""))
		}
		return &quicStream{Stream: s, conn: qc}, nil
	}
}

// quicStream is the one bidirectional stream of a QUIC connection
// (spec §4.1).
type quicStream struct {
	*quic.Stream
	conn *quic.Conn
}

// CloseWrite sends the stream's FIN; reading goes on.
func (s *quicStream) CloseWrite() error { return s.Stream.Close() }

// Close closes the stream and the connection.
func (s *quicStream) Close() error {
	s.Stream.CancelRead(0)
	return s.conn.CloseWithError(0, "")
}

// defaultName returns "<hostname>-<pid>".
func defaultName() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		h = "goi-client"
	}
	return h + "-" + strconv.Itoa(os.Getpid())
}
