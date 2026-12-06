package wire

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	goiv1 "github.com/hop-/goi/api/goi/v1"
)

// SupportedProtocolVersions are the wire protocol versions this build
// speaks (R-28), oldest first. `goi version --json` reports them.
var SupportedProtocolVersions = []int{int(goiv1.ProtocolVersion_PROTOCOL_VERSION_1)}

// ProtocolVersion is the version this build offers in Hello: the newest
// supported one.
const ProtocolVersion = uint32(goiv1.ProtocolVersion_PROTOCOL_VERSION_1)

// ALPN is the TLS application protocol of wire protocol v1, which QUIC
// connections must negotiate. Server and client share it from here.
const ALPN = "goi/1"

// HandshakeTimeout bounds the handshake: Hello must arrive, and Welcome or
// Error answer it, within it (R-28).
const HandshakeTimeout = 10 * time.Second

// CompressionNone is the payload compression every side supports. Only it
// ships in v1; later codecs join SupportedCompressions.
const CompressionNone = "none"

// SupportedCompressions are the payload compressions of this build, in
// the server's order.
var SupportedCompressions = []string{CompressionNone}

// ErrHandshake is a handshake that broke the protocol: a first frame that
// is not Hello, or an answer that is neither Welcome nor Error.
var ErrHandshake = errors.New("handshake failed")

// Stream is what the handshake needs from a connection: the byte stream
// and a read deadline. A net.Conn, a QUIC stream and a server.Conn
// satisfy it.
type Stream interface {
	io.ReadWriter
	SetReadDeadline(t time.Time) error
}

// Supports reports whether v is one of SupportedProtocolVersions.
func Supports(v uint32) bool {
	return slices.Contains(SupportedProtocolVersions, int(v))
}

// supportedVersions returns SupportedProtocolVersions as the wire type.
func supportedVersions() []uint32 {
	out := make([]uint32, len(SupportedProtocolVersions))
	for i, v := range SupportedProtocolVersions {
		out[i] = uint32(v)
	}
	return out
}

// NegotiateCompression returns the first compression in offered that this
// build supports, or CompressionNone (R-28).
func NegotiateCompression(offered []string) string {
	for _, c := range offered {
		if slices.Contains(SupportedCompressions, c) {
			return c
		}
	}
	return CompressionNone
}

// ServerHandshake runs the server side of R-28 on s: it reads the first
// frame within HandshakeTimeout and, for a Hello with a supported
// protocol version, writes the Welcome that welcome builds (its
// protocol_version and compression are filled in when unset) and returns
// the Hello. Otherwise it answers best effort and returns an error:
// Error{unsupported_protocol, supported_versions} for another version
// (wrapping ErrUnsupportedProtocol), Error{invalid_argument} for a first
// frame that isn't Hello (wrapping ErrHandshake), GoAway{frame_too_large}
// for an oversized frame. The caller closes the connection on error. The
// read deadline is cleared on success.
func ServerHandshake(s Stream, maxFrameBytes int64, welcome func(*goiv1.Hello) *goiv1.Welcome) (*goiv1.Hello, error) {
	if err := s.SetReadDeadline(time.Now().Add(HandshakeTimeout)); err != nil {
		return nil, fmt.Errorf("handshake: %w", err)
	}
	f, err := ReadFrame(s, maxFrameBytes)
	if err != nil {
		if errors.Is(err, ErrFrameTooLarge) {
			writeBestEffort(s, GoAwayFrame(goiv1.GoAwayReason_GO_AWAY_REASON_FRAME_TOO_LARGE, err.Error()), maxFrameBytes)
		} else if errors.Is(err, ErrEmptyFrame) || errors.Is(err, ErrMalformedFrame) {
			writeBestEffort(s, ErrorFrame(0, invalidArgument(err)), maxFrameBytes)
		}
		return nil, fmt.Errorf("handshake: %w", err)
	}
	hello := f.GetHello()
	if hello == nil {
		err := fmt.Errorf("%w: the first frame must be Hello; got %s", ErrHandshake, BodyName(f))
		writeBestEffort(s, ErrorFrame(f.GetRequestId(), invalidArgument(err)), maxFrameBytes)
		return nil, fmt.Errorf("handshake: %w", err)
	}
	if !Supports(hello.GetProtocolVersion()) {
		we := &Error{
			Code: goiv1.ErrorCode_ERROR_CODE_UNSUPPORTED_PROTOCOL,
			Message: fmt.Sprintf("handshake: protocol version %d is not supported; hint: use a client that speaks version %v",
				hello.GetProtocolVersion(), SupportedProtocolVersions),
			SupportedVersions: supportedVersions(),
		}
		writeBestEffort(s, ErrorFrame(f.GetRequestId(), we), maxFrameBytes)
		return nil, we
	}
	w := welcome(hello)
	if w.GetProtocolVersion() == 0 {
		w.ProtocolVersion = hello.GetProtocolVersion()
	}
	if w.GetCompression() == "" {
		w.Compression = NegotiateCompression(hello.GetCompressions())
	}
	if err := WriteFrame(s, &goiv1.Frame{Body: &goiv1.Frame_Welcome{Welcome: w}}, maxFrameBytes); err != nil {
		return nil, fmt.Errorf("handshake: %w", err)
	}
	if err := s.SetReadDeadline(time.Time{}); err != nil {
		return nil, fmt.Errorf("handshake: %w", err)
	}
	return hello, nil
}

// ClientHandshake runs the client side of R-28 on s: it sends hello
// (protocol_version defaults to ProtocolVersion) and waits up to
// HandshakeTimeout for the answer. It returns the Welcome, or the
// server's Error as an *Error (errors.Is(err, ErrUnsupportedProtocol)
// for a version mismatch, with SupportedVersions set), or an error
// wrapping ErrHandshake for any other answer. The read deadline is
// cleared on success.
func ClientHandshake(s Stream, hello *goiv1.Hello, maxFrameBytes int64) (*goiv1.Welcome, error) {
	if hello.GetProtocolVersion() == 0 {
		hello.ProtocolVersion = ProtocolVersion
	}
	if err := s.SetReadDeadline(time.Now().Add(HandshakeTimeout)); err != nil {
		return nil, fmt.Errorf("handshake: %w", err)
	}
	if err := WriteFrame(s, &goiv1.Frame{Body: &goiv1.Frame_Hello{Hello: hello}}, maxFrameBytes); err != nil {
		return nil, fmt.Errorf("handshake: %w", err)
	}
	f, err := ReadFrame(s, maxFrameBytes)
	if err != nil {
		return nil, fmt.Errorf("handshake: %w", err)
	}
	switch b := f.GetBody().(type) {
	case *goiv1.Frame_Welcome:
		if err := s.SetReadDeadline(time.Time{}); err != nil {
			return nil, fmt.Errorf("handshake: %w", err)
		}
		return b.Welcome, nil
	case *goiv1.Frame_Error:
		return nil, FromProto(b.Error)
	default:
		return nil, fmt.Errorf("handshake: %w: expected Welcome or Error; got %s", ErrHandshake, BodyName(f))
	}
}

// GoAwayFrame returns a GoAway frame (R-23, R-26).
func GoAwayFrame(reason goiv1.GoAwayReason, msg string) *goiv1.Frame {
	return &goiv1.Frame{Body: &goiv1.Frame_GoAway{GoAway: &goiv1.GoAway{Reason: reason, Message: msg}}}
}

// BodyName names a frame's body for errors and logs: the oneof field name
// ("publish", "hello"), or "unknown" when the body is missing or a case
// this version doesn't know.
func BodyName(f *goiv1.Frame) string {
	m := f.ProtoReflect()
	od := m.Descriptor().Oneofs().ByName("body")
	if fd := m.WhichOneof(od); fd != nil {
		return string(fd.Name())
	}
	return "unknown"
}

// invalidArgument wraps a protocol violation as an invalid_argument error.
func invalidArgument(err error) error {
	return &Error{Code: goiv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT, Message: err.Error()}
}

// writeBestEffort writes a last frame before the connection closes. The
// peer may already be gone; a write error has no one to report to.
func writeBestEffort(w io.Writer, f *goiv1.Frame, maxFrameBytes int64) {
	_ = WriteFrame(w, f, maxFrameBytes)
}
