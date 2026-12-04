// Package wire is goi's wire protocol v1 framing layer (spec §4.2–§4.5),
// shared by the server and the client: length-prefixed goi.v1.Frame
// reading and writing with the size limits checked before any allocation
// (R-23), the versioned handshake (R-28), and the mapping between broker
// errors and wire error codes (§4.5).
//
// Nothing here starts a goroutine or keeps a connection: callers own the
// stream, its deadlines and its writer.
package wire

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	goiv1 "github.com/hop-/goi/api/goi/v1"
	"google.golang.org/protobuf/proto"
)

// HeaderSize is the size of a frame's length prefix (R-23).
const HeaderSize = 4

// frameSlack is what MAX_FRAME_BYTES adds to four messages' worth of
// bytes, for the envelope and the other fields of a batch (R-23).
const frameSlack = 64 << 10

// recursionLimit bounds protobuf nesting while decoding a frame. goi.v1
// has no recursive messages, so legitimate frames nest only a few levels;
// anything deeper (unknown groups, say) is rejected without deep
// recursion.
const recursionLimit = 32

// MaxFrameBytes returns MAX_FRAME_BYTES for a MAX_MESSAGE_BYTES setting:
// MAX_MESSAGE_BYTES × 4 + 64 KiB (R-23).
func MaxFrameBytes(maxMessageBytes int64) int64 {
	return 4*maxMessageBytes + frameSlack
}

// Framing errors. ReadFrame and WriteFrame wrap them with the sizes
// involved.
var (
	// ErrEmptyFrame is a frame of length 0, which R-23 forbids.
	ErrEmptyFrame = errors.New("empty frame")
	// ErrFrameTooLarge is a frame longer than MAX_FRAME_BYTES. The
	// connection should end with GoAway{frame_too_large} (R-23).
	ErrFrameTooLarge = errors.New("frame too large")
	// ErrMalformedFrame is a frame whose payload is not a valid
	// goi.v1.Frame.
	ErrMalformedFrame = errors.New("malformed frame")
)

// ReadFrame reads one frame from r. The length prefix is checked against
// 0 and maxFrameBytes before the payload is allocated, so no length can
// cause a large or invalid allocation. A stream that ends before the
// first byte returns io.EOF; one that ends inside a frame returns
// io.ErrUnexpectedEOF; other read errors are returned as they are.
func ReadFrame(r io.Reader, maxFrameBytes int64) (*goiv1.Frame, error) {
	var hdr [HeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:]) // unsigned: never negative
	switch {
	case n == 0:
		return nil, fmt.Errorf("read frame: %w", ErrEmptyFrame)
	case int64(n) > maxFrameBytes:
		return nil, fmt.Errorf("read frame: %w: %d bytes; the limit is %d (MAX_FRAME_BYTES)", ErrFrameTooLarge, n, maxFrameBytes)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, fmt.Errorf("read frame: %d-byte payload: %w", n, err)
	}
	return DecodeFrame(buf)
}

// DecodeFrame decodes a frame payload (the bytes after the length
// prefix). Unknown fields are kept; a frame whose body is a oneof case
// this version doesn't know decodes with a nil Body, for the caller to
// reject.
func DecodeFrame(payload []byte) (*goiv1.Frame, error) {
	if len(payload) == 0 {
		return nil, fmt.Errorf("decode frame: %w", ErrEmptyFrame)
	}
	f := new(goiv1.Frame)
	opts := proto.UnmarshalOptions{RecursionLimit: recursionLimit}
	if err := opts.Unmarshal(payload, f); err != nil {
		return nil, fmt.Errorf("decode frame: %w: %w", ErrMalformedFrame, err)
	}
	return f, nil
}

// AppendFrame appends f's length prefix and encoding to b. It fails when
// f encodes to nothing (a frame with no request_id and no body) or to
// more than maxFrameBytes.
func AppendFrame(b []byte, f *goiv1.Frame, maxFrameBytes int64) ([]byte, error) {
	size := proto.Size(f)
	switch {
	case size == 0:
		return b, fmt.Errorf("write frame: %w", ErrEmptyFrame)
	case int64(size) > maxFrameBytes:
		return b, fmt.Errorf("write frame: %w: %d bytes; the limit is %d (MAX_FRAME_BYTES)", ErrFrameTooLarge, size, maxFrameBytes)
	}
	b = binary.BigEndian.AppendUint32(b, uint32(size))
	b, err := proto.MarshalOptions{UseCachedSize: true}.MarshalAppend(b, f)
	if err != nil {
		return b, fmt.Errorf("write frame: %w", err)
	}
	return b, nil
}

// WriteFrame writes f to w as one length-prefixed frame, in a single
// Write call. Callers that share w between goroutines must serialize
// calls (R-24: one writer per connection).
func WriteFrame(w io.Writer, f *goiv1.Frame, maxFrameBytes int64) error {
	b, err := AppendFrame(nil, f, maxFrameBytes)
	if err != nil {
		return err
	}
	if _, err := w.Write(b); err != nil {
		return fmt.Errorf("write frame: %w", err)
	}
	return nil
}
