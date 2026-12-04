package wire_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	goiv1 "github.com/hop-/goi/api/goi/v1"
	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/wire"
	"google.golang.org/protobuf/proto"
)

// header returns a 4-byte big-endian length prefix.
func header(n uint32) []byte { return binary.BigEndian.AppendUint32(nil, n) }

// R-23: MAX_FRAME_BYTES = MAX_MESSAGE_BYTES × 4 + 64 KiB.
func TestR23MaxFrameBytes(t *testing.T) {
	if got, want := wire.MaxFrameBytes(1<<20), int64(4<<20+64<<10); got != want {
		t.Errorf("MaxFrameBytes(1MiB) = %d, want %d", got, want)
	}
	if got := wire.MaxFrameBytes(0); got != 64<<10 {
		t.Errorf("MaxFrameBytes(0) = %d", got)
	}
}

// failReader fails the test if anything reads past the bytes it holds:
// proves ReadFrame rejects a length before reading (or allocating for)
// the payload.
type failReader struct {
	t *testing.T
	r *bytes.Reader
}

func (f failReader) Read(p []byte) (int, error) {
	if f.r.Len() == 0 {
		f.t.Fatal("read past the length prefix")
	}
	return f.r.Read(p)
}

// R-23, AC-14: zero, oversized, truncated and invalid frames are errors,
// checked before the payload is read.
func TestR23ReadFrameRejects(t *testing.T) {
	const max = 1024
	good, err := wire.AppendFrame(nil, &goiv1.Frame{RequestId: 5, Body: &goiv1.Frame_Ping{Ping: &goiv1.Ping{Nonce: 1}}}, max)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		in   []byte
		want error
	}{
		{"nothing", nil, io.EOF},
		{"truncated header", []byte{0, 0}, io.ErrUnexpectedEOF},
		{"zero length", header(0), wire.ErrEmptyFrame},
		{"one over the limit", header(max + 1), wire.ErrFrameTooLarge},
		{"largest uint32", header(0xffffffff), wire.ErrFrameTooLarge},
		{"negative as int32", header(0x80000000), wire.ErrFrameTooLarge},
		{"2024 crash: int64 LE -4", binary.LittleEndian.AppendUint64(nil, uint64(0xfffffffffffffffc)), wire.ErrFrameTooLarge},
		{"truncated payload", append(header(10), 1, 2, 3), io.ErrUnexpectedEOF},
		{"payload cut at the header", header(10), io.ErrUnexpectedEOF},
		{"invalid protobuf", append(header(2), 0xff, 0xff), wire.ErrMalformedFrame},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var r io.Reader = bytes.NewReader(tc.in)
			if errors.Is(tc.want, wire.ErrEmptyFrame) || errors.Is(tc.want, wire.ErrFrameTooLarge) {
				r = failReader{t, bytes.NewReader(tc.in[:4])}
			}
			f, err := wire.ReadFrame(r, max)
			if !errors.Is(err, tc.want) || f != nil {
				t.Fatalf("ReadFrame = %v, %v; want %v", f, err, tc.want)
			}
		})
	}
	t.Run("exactly the limit", func(t *testing.T) {
		f := &goiv1.Frame{RequestId: 1, Body: &goiv1.Frame_Publish{Publish: &goiv1.Publish{Topic: "t"}}}
		n := proto.Size(f)
		b, err := wire.AppendFrame(nil, f, int64(n))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := wire.ReadFrame(bytes.NewReader(b), int64(n)); err != nil {
			t.Fatalf("frame of exactly MAX_FRAME_BYTES: %v", err)
		}
		if _, err := wire.ReadFrame(bytes.NewReader(b), int64(n-1)); !errors.Is(err, wire.ErrFrameTooLarge) {
			t.Fatalf("one byte over: %v", err)
		}
	})
	t.Run("good frame", func(t *testing.T) {
		f, err := wire.ReadFrame(bytes.NewReader(good), max)
		if err != nil || f.GetRequestId() != 5 || f.GetPing().GetNonce() != 1 {
			t.Fatalf("ReadFrame = %v, %v", f, err)
		}
	})
}

// R-23: an oversized length allocates nothing beyond the header.
func TestR23OversizedLengthDoesNotAllocate(t *testing.T) {
	in := header(0xffffffff)
	allocs := testing.AllocsPerRun(100, func() {
		_, _ = wire.ReadFrame(bytes.NewReader(in), 1<<20)
	})
	// The reader and the error value allocate a little; a payload buffer
	// of 4 GiB would fail the run long before this check.
	if allocs > 10 {
		t.Errorf("ReadFrame allocated %v times for an oversized length", allocs)
	}
}

// R-27: nesting deeper than any goi.v1 message is rejected, not recursed
// into without bound.
func TestR27DeepNestingRejected(t *testing.T) {
	payload := bytes.Repeat([]byte{0x7b}, 10000) // nested unknown groups
	if _, err := wire.DecodeFrame(payload); !errors.Is(err, wire.ErrMalformedFrame) {
		t.Fatalf("DecodeFrame(deep groups) = %v", err)
	}
	if _, err := wire.DecodeFrame(nil); !errors.Is(err, wire.ErrEmptyFrame) {
		t.Fatalf("DecodeFrame(nil) = %v", err)
	}
}

// R-27: a body case this version doesn't know decodes with a nil body and
// its request_id, for the session to answer.
func TestUnknownBodyCase(t *testing.T) {
	// request_id 9, then field 200 (length-delimited, empty).
	f, err := wire.DecodeFrame([]byte{0x08, 0x09, 0xc2, 0x0c, 0x00})
	if err != nil {
		t.Fatal(err)
	}
	if f.GetBody() != nil || f.GetRequestId() != 9 || wire.BodyName(f) != "unknown" {
		t.Fatalf("frame = %v (body %q)", f, wire.BodyName(f))
	}
	if got := wire.BodyName(&goiv1.Frame{Body: &goiv1.Frame_ReplayDlq{}}); got != "replay_dlq" {
		t.Errorf("BodyName = %q", got)
	}
}

// countingWriter counts Write calls.
type countingWriter struct {
	bytes.Buffer
	calls int
	err   error
}

func (w *countingWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.err != nil {
		return 0, w.err
	}
	return w.Buffer.Write(p)
}

// R-23, R-24: a frame is written with its prefix in one Write call, and
// reads back equal.
func TestWriteFrame(t *testing.T) {
	f := &goiv1.Frame{RequestId: 3, Body: &goiv1.Frame_Ack{Ack: &goiv1.Ack{Topic: "t", Group: "g",
		Items: []*goiv1.AckItem{{Offset: 1, DeliveryCount: 2}}}}}
	var w countingWriter
	if err := wire.WriteFrame(&w, f, 1024); err != nil {
		t.Fatal(err)
	}
	if w.calls != 1 {
		t.Errorf("WriteFrame made %d Write calls, want 1", w.calls)
	}
	if n := binary.BigEndian.Uint32(w.Bytes()[:4]); int(n) != w.Len()-4 {
		t.Errorf("prefix %d for a %d-byte payload", n, w.Len()-4)
	}
	got, err := wire.ReadFrame(&w.Buffer, 1024)
	if err != nil || !proto.Equal(got, f) {
		t.Fatalf("round trip = %v, %v", got, err)
	}

	t.Run("empty frame", func(t *testing.T) {
		if err := wire.WriteFrame(&countingWriter{}, &goiv1.Frame{}, 1024); !errors.Is(err, wire.ErrEmptyFrame) {
			t.Fatalf("WriteFrame(empty) = %v", err)
		}
	})
	t.Run("too large", func(t *testing.T) {
		big := &goiv1.Frame{Body: &goiv1.Frame_Publish{Publish: &goiv1.Publish{Topic: strings.Repeat("x", 100)}}}
		var w countingWriter
		if err := wire.WriteFrame(&w, big, 50); !errors.Is(err, wire.ErrFrameTooLarge) || w.calls != 0 {
			t.Fatalf("WriteFrame(too large) = %v after %d writes", err, w.calls)
		}
	})
	t.Run("write error", func(t *testing.T) {
		boom := errors.New("boom")
		if err := wire.WriteFrame(&countingWriter{err: boom}, f, 1024); !errors.Is(err, boom) {
			t.Fatalf("WriteFrame = %v", err)
		}
	})
	t.Run("append keeps the prefix bytes", func(t *testing.T) {
		b, err := wire.AppendFrame([]byte("xy"), f, 1024)
		if err != nil || string(b[:2]) != "xy" {
			t.Fatalf("AppendFrame = %q, %v", b, err)
		}
		if b, err := wire.AppendFrame([]byte("xy"), &goiv1.Frame{}, 1024); err == nil || string(b) != "xy" {
			t.Fatalf("AppendFrame(empty) = %q, %v", b, err)
		}
	})
}

// spec §4.5: every broker sentinel maps to its wire code and back, so
// errors.Is works on both sides.
func TestErrorMapping(t *testing.T) {
	tests := []struct {
		sentinel error
		code     goiv1.ErrorCode
		text     string
	}{
		{broker.ErrNotFound, goiv1.ErrorCode_ERROR_CODE_NOT_FOUND, "not_found"},
		{broker.ErrAlreadyExists, goiv1.ErrorCode_ERROR_CODE_ALREADY_EXISTS, "already_exists"},
		{broker.ErrInvalidName, goiv1.ErrorCode_ERROR_CODE_INVALID_NAME, "invalid_name"},
		{broker.ErrInvalidArgument, goiv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT, "invalid_argument"},
		{broker.ErrLimitExceeded, goiv1.ErrorCode_ERROR_CODE_LIMIT_EXCEEDED, "limit_exceeded"},
		{broker.ErrPermissionDenied, goiv1.ErrorCode_ERROR_CODE_PERMISSION_DENIED, "permission_denied"},
		{wire.ErrUnsupportedProtocol, goiv1.ErrorCode_ERROR_CODE_UNSUPPORTED_PROTOCOL, "unsupported_protocol"},
		{broker.ErrUnavailable, goiv1.ErrorCode_ERROR_CODE_UNAVAILABLE, "unavailable"},
		{context.Canceled, goiv1.ErrorCode_ERROR_CODE_CANCELLED, "cancelled"},
		{broker.ErrInternal, goiv1.ErrorCode_ERROR_CODE_INTERNAL, "internal"},
	}
	for _, tc := range tests {
		t.Run(tc.text, func(t *testing.T) {
			err := fmt.Errorf("fetch: topic %q: %w", "x", tc.sentinel)
			if got := wire.CodeOf(err); got != tc.code {
				t.Errorf("CodeOf = %v, want %v", got, tc.code)
			}
			if got := wire.CodeText(tc.code); got != tc.text {
				t.Errorf("CodeText = %q, want %q", got, tc.text)
			}
			if got := wire.ParseCode(tc.text); got != tc.code {
				t.Errorf("ParseCode = %v", got)
			}
			pe := wire.ErrorFrame(42, err)
			if pe.GetRequestId() != 42 || pe.GetError().GetCode() != tc.code || pe.GetError().GetMessage() != err.Error() {
				t.Errorf("ErrorFrame = %v", pe)
			}
			back := wire.FromProto(pe.GetError())
			if !errors.Is(back, tc.sentinel) {
				t.Errorf("errors.Is(FromProto, sentinel) is false for %v", back)
			}
			want := "[" + tc.text + "] " + err.Error()
			if back.Error() != want {
				t.Errorf("Error() = %q, want %q", back.Error(), want)
			}
		})
	}
	t.Run("edge cases", func(t *testing.T) {
		if wire.CodeOf(nil) != goiv1.ErrorCode_ERROR_CODE_UNSPECIFIED {
			t.Error("CodeOf(nil) not unspecified")
		}
		if wire.CodeOf(context.DeadlineExceeded) != goiv1.ErrorCode_ERROR_CODE_CANCELLED {
			t.Error("deadline exceeded is not cancelled")
		}
		if wire.CodeOf(errors.New("plain")) != goiv1.ErrorCode_ERROR_CODE_INTERNAL {
			t.Error("a plain error is not internal")
		}
		if wire.ParseCode("nonsense") != goiv1.ErrorCode_ERROR_CODE_INTERNAL || wire.CodeText(goiv1.ErrorCode(99)) != "internal" {
			t.Error("unknown codes are not internal")
		}
		unknown := wire.FromProto(&goiv1.Error{Code: goiv1.ErrorCode(99), Message: "m"})
		if unknown.Unwrap() != nil {
			t.Error("an unknown code unwraps to a sentinel")
		}
		// A wrapped *wire.Error keeps its code, details and versions.
		we := &wire.Error{Code: goiv1.ErrorCode_ERROR_CODE_LIMIT_EXCEEDED, Message: "m",
			Details: map[string]string{"k": "v"}, SupportedVersions: []uint32{1}}
		pe := wire.ToProto(fmt.Errorf("wrapped: %w", we))
		if pe.GetCode() != we.Code || pe.GetMessage() != "m" || pe.GetDetails()["k"] != "v" || !slices.Equal(pe.GetSupportedVersions(), []uint32{1}) {
			t.Errorf("ToProto(wrapped *Error) = %v", pe)
		}
		if s := we.Error(); !strings.Contains(s, "supported versions: [1]") {
			t.Errorf("Error() = %q", s)
		}
	})
}

// fakeStream is a wire.Stream over buffers that records read deadlines.
type fakeStream struct {
	in        *bytes.Reader
	out       bytes.Buffer
	deadlines []time.Time
	dlErr     error
}

func newStream(in []byte) *fakeStream { return &fakeStream{in: bytes.NewReader(in)} }

func (s *fakeStream) Read(p []byte) (int, error)  { return s.in.Read(p) }
func (s *fakeStream) Write(p []byte) (int, error) { return s.out.Write(p) }
func (s *fakeStream) SetReadDeadline(t time.Time) error {
	s.deadlines = append(s.deadlines, t)
	return s.dlErr
}

// written returns the frames written to s.
func (s *fakeStream) written(t *testing.T) []*goiv1.Frame {
	t.Helper()
	var out []*goiv1.Frame
	for s.out.Len() > 0 {
		f, err := wire.ReadFrame(&s.out, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, f)
	}
	return out
}

func frames(t *testing.T, fs ...*goiv1.Frame) []byte {
	t.Helper()
	var b []byte
	for _, f := range fs {
		var err error
		if b, err = wire.AppendFrame(b, f, 1<<20); err != nil {
			t.Fatal(err)
		}
	}
	return b
}

func helloFrame(h *goiv1.Hello) *goiv1.Frame { return &goiv1.Frame{Body: &goiv1.Frame_Hello{Hello: h}} }

// R-28, AC-13: the server side of the handshake.
func TestR28ServerHandshake(t *testing.T) {
	welcome := func(*goiv1.Hello) *goiv1.Welcome { return &goiv1.Welcome{ServerVersion: "v9", SessionId: "s"} }

	t.Run("accepted", func(t *testing.T) {
		s := newStream(frames(t, helloFrame(&goiv1.Hello{ProtocolVersion: 1, ClientName: "c", AuthToken: "tok",
			Compressions: []string{"zstd", "none"}})))
		begin := time.Now()
		hello, err := wire.ServerHandshake(s, 1<<20, welcome)
		if err != nil || hello.GetAuthToken() != "tok" {
			t.Fatalf("ServerHandshake = %v, %v", hello, err)
		}
		out := s.written(t)
		w := out[0].GetWelcome()
		if len(out) != 1 || w.GetProtocolVersion() != 1 || w.GetCompression() != "none" || w.GetServerVersion() != "v9" {
			t.Fatalf("answer = %v", out)
		}
		// 10 s handshake deadline, cleared afterwards.
		if len(s.deadlines) != 2 || !s.deadlines[1].IsZero() {
			t.Fatalf("deadlines = %v", s.deadlines)
		}
		if d := s.deadlines[0].Sub(begin); d < 9*time.Second || d > 11*time.Second || wire.HandshakeTimeout != 10*time.Second {
			t.Errorf("handshake deadline %v after start", d)
		}
	})
	t.Run("explicit welcome values are kept", func(t *testing.T) {
		s := newStream(frames(t, helloFrame(&goiv1.Hello{ProtocolVersion: 1})))
		_, err := wire.ServerHandshake(s, 1<<20, func(*goiv1.Hello) *goiv1.Welcome {
			return &goiv1.Welcome{ProtocolVersion: 1, Compression: "custom"}
		})
		if err != nil || s.written(t)[0].GetWelcome().GetCompression() != "custom" {
			t.Fatalf("ServerHandshake: %v", err)
		}
	})
	t.Run("unsupported version", func(t *testing.T) {
		s := newStream(frames(t, helloFrame(&goiv1.Hello{ProtocolVersion: 2})))
		_, err := wire.ServerHandshake(s, 1<<20, welcome)
		if !errors.Is(err, wire.ErrUnsupportedProtocol) {
			t.Fatalf("err = %v", err)
		}
		e := s.written(t)[0].GetError()
		if e.GetCode() != goiv1.ErrorCode_ERROR_CODE_UNSUPPORTED_PROTOCOL || !slices.Equal(e.GetSupportedVersions(), []uint32{1}) {
			t.Fatalf("answer = %v", e)
		}
	})
	t.Run("version 0", func(t *testing.T) {
		s := newStream(frames(t, helloFrame(&goiv1.Hello{})))
		if _, err := wire.ServerHandshake(s, 1<<20, welcome); !errors.Is(err, wire.ErrUnsupportedProtocol) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("first frame not Hello", func(t *testing.T) {
		s := newStream(frames(t, &goiv1.Frame{RequestId: 4, Body: &goiv1.Frame_ListTopics{ListTopics: &goiv1.ListTopics{}}}))
		_, err := wire.ServerHandshake(s, 1<<20, welcome)
		if !errors.Is(err, wire.ErrHandshake) {
			t.Fatalf("err = %v", err)
		}
		f := s.written(t)[0]
		if f.GetError().GetCode() != goiv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT || f.GetRequestId() != 4 {
			t.Fatalf("answer = %v", f)
		}
	})
	badFrames := []struct {
		name   string
		in     []byte
		answer func(*goiv1.Frame) bool
	}{
		{"oversized", header(1 << 30), func(f *goiv1.Frame) bool {
			return f.GetGoAway().GetReason() == goiv1.GoAwayReason_GO_AWAY_REASON_FRAME_TOO_LARGE
		}},
		{"zero length", header(0), func(f *goiv1.Frame) bool {
			return f.GetError().GetCode() == goiv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT
		}},
		{"malformed", append(header(2), 0xff, 0xff), func(f *goiv1.Frame) bool {
			return f.GetError().GetCode() == goiv1.ErrorCode_ERROR_CODE_INVALID_ARGUMENT
		}},
	}
	for _, tc := range badFrames {
		t.Run(tc.name, func(t *testing.T) {
			s := newStream(tc.in)
			if _, err := wire.ServerHandshake(s, 1<<20, welcome); err == nil {
				t.Fatal("no error")
			}
			if out := s.written(t); len(out) != 1 || !tc.answer(out[0]) {
				t.Fatalf("answer = %v", out)
			}
		})
	}
	t.Run("client gone", func(t *testing.T) {
		s := newStream(nil)
		if _, err := wire.ServerHandshake(s, 1<<20, welcome); !errors.Is(err, io.EOF) || s.out.Len() != 0 {
			t.Fatalf("err = %v, wrote %d bytes", err, s.out.Len())
		}
	})
	t.Run("deadline error", func(t *testing.T) {
		s := newStream(nil)
		s.dlErr = errors.New("no deadlines")
		if _, err := wire.ServerHandshake(s, 1<<20, welcome); !errors.Is(err, s.dlErr) {
			t.Fatalf("err = %v", err)
		}
	})
}

// R-28, AC-13: the client side of the handshake.
func TestR28ClientHandshake(t *testing.T) {
	t.Run("welcome", func(t *testing.T) {
		s := newStream(frames(t, &goiv1.Frame{Body: &goiv1.Frame_Welcome{Welcome: &goiv1.Welcome{SessionId: "abc"}}}))
		w, err := wire.ClientHandshake(s, &goiv1.Hello{ClientName: "c"}, 1<<20)
		if err != nil || w.GetSessionId() != "abc" {
			t.Fatalf("ClientHandshake = %v, %v", w, err)
		}
		sent := s.written(t)[0].GetHello()
		if sent.GetProtocolVersion() != wire.ProtocolVersion || sent.GetClientName() != "c" {
			t.Errorf("Hello sent = %v", sent)
		}
		if len(s.deadlines) != 2 || !s.deadlines[1].IsZero() {
			t.Errorf("deadlines = %v", s.deadlines)
		}
	})
	t.Run("unsupported protocol", func(t *testing.T) {
		s := newStream(frames(t, &goiv1.Frame{Body: &goiv1.Frame_Error{Error: &goiv1.Error{
			Code: goiv1.ErrorCode_ERROR_CODE_UNSUPPORTED_PROTOCOL, Message: "no", SupportedVersions: []uint32{1, 2}}}}))
		_, err := wire.ClientHandshake(s, &goiv1.Hello{ProtocolVersion: 7}, 1<<20)
		var we *wire.Error
		if !errors.Is(err, wire.ErrUnsupportedProtocol) || !errors.As(err, &we) || !slices.Equal(we.SupportedVersions, []uint32{1, 2}) {
			t.Fatalf("err = %v", err)
		}
		if s.written(t)[0].GetHello().GetProtocolVersion() != 7 {
			t.Error("an explicit protocol version was replaced")
		}
	})
	t.Run("unexpected answer", func(t *testing.T) {
		s := newStream(frames(t, &goiv1.Frame{Body: &goiv1.Frame_Pong{Pong: &goiv1.Pong{}}}))
		if _, err := wire.ClientHandshake(s, &goiv1.Hello{}, 1<<20); !errors.Is(err, wire.ErrHandshake) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("server gone", func(t *testing.T) {
		if _, err := wire.ClientHandshake(newStream(nil), &goiv1.Hello{}, 1<<20); !errors.Is(err, io.EOF) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("deadline error", func(t *testing.T) {
		s := newStream(nil)
		s.dlErr = errors.New("no deadlines")
		if _, err := wire.ClientHandshake(s, &goiv1.Hello{}, 1<<20); !errors.Is(err, s.dlErr) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("hello too large", func(t *testing.T) {
		s := newStream(nil)
		if _, err := wire.ClientHandshake(s, &goiv1.Hello{ClientName: strings.Repeat("x", 100)}, 10); !errors.Is(err, wire.ErrFrameTooLarge) {
			t.Fatalf("err = %v", err)
		}
	})
}

// R-28: version list and compression negotiation.
func TestR28VersionsAndCompression(t *testing.T) {
	if !slices.Equal(wire.SupportedProtocolVersions, []int{1}) || !wire.Supports(1) || wire.Supports(2) || wire.Supports(0) {
		t.Errorf("versions = %v", wire.SupportedProtocolVersions)
	}
	for _, tc := range []struct {
		offered []string
		want    string
	}{
		{nil, "none"},
		{[]string{"zstd"}, "none"},
		{[]string{"zstd", "none"}, "none"},
		{[]string{"none", "zstd"}, "none"},
	} {
		if got := wire.NegotiateCompression(tc.offered); got != tc.want {
			t.Errorf("NegotiateCompression(%v) = %q", tc.offered, got)
		}
	}
}

// R-26: GoAway frames carry their reason.
func TestGoAwayFrame(t *testing.T) {
	f := wire.GoAwayFrame(goiv1.GoAwayReason_GO_AWAY_REASON_SHUTTING_DOWN, "bye")
	if f.GetRequestId() != 0 || f.GetGoAway().GetReason() != goiv1.GoAwayReason_GO_AWAY_REASON_SHUTTING_DOWN || f.GetGoAway().GetMessage() != "bye" {
		t.Fatalf("GoAwayFrame = %v", f)
	}
}
