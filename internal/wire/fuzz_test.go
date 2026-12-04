package wire_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"

	goiv1 "github.com/hop-/goi/api/goi/v1"
	"github.com/hop-/goi/internal/wire"
	"google.golang.org/protobuf/proto"
)

// fuzzMaxFrame keeps the fuzzer's allocations small; the limit check is
// the same code for every value.
const fuzzMaxFrame = 1 << 16

// le64 is a 2024-protocol length prefix: int64 little-endian.
func le64(n int64) []byte { return binary.LittleEndian.AppendUint64(nil, uint64(n)) }

// frameBytes encodes f with its length prefix.
func frameBytes(tb testing.TB, f *goiv1.Frame) []byte {
	tb.Helper()
	b, err := wire.AppendFrame(nil, f, fuzzMaxFrame)
	if err != nil {
		tb.Fatal(err)
	}
	return b
}

// FuzzFrameDecode feeds arbitrary bytes to ReadFrame until it fails (R-23,
// R-27, AC-14). No input may panic or allocate beyond the frame limit, and
// every frame that decodes must re-encode to a frame that decodes equal.
func FuzzFrameDecode(f *testing.F) {
	hello := frameBytes(f, &goiv1.Frame{Body: &goiv1.Frame_Hello{Hello: &goiv1.Hello{ProtocolVersion: 1, ClientName: "fuzz"}}})
	publish := frameBytes(f, &goiv1.Frame{RequestId: 7, Body: &goiv1.Frame_Publish{Publish: &goiv1.Publish{
		Topic: "t", Messages: []*goiv1.NewMessage{{Headers: map[string]string{"k": "v"}, Payload: []byte("p")}},
	}}})
	ack := frameBytes(f, &goiv1.Frame{RequestId: 8, Body: &goiv1.Frame_Ack{Ack: &goiv1.Ack{
		Topic: "t", Group: "g", Items: []*goiv1.AckItem{{Offset: 1, DeliveryCount: 2}},
	}}})

	seeds := [][]byte{
		{},                         // nothing
		{0, 0, 0, 0},               // zero length (R-23)
		{0xff, 0xff, 0xff, 0xff},   // oversized length, the largest uint32
		{0x80, 0, 0, 0},            // would be negative as int32
		{0, 0, 0, 10, 1, 2},        // truncated payload
		{0, 0},                     // truncated header
		{0, 0, 0, 2, 0xff, 0xff},   // invalid protobuf
		le64(-4),                   // 2024 crash: negative int64 length (makeslice: len out of range)
		bytes.Repeat(le64(-2), 64), // 2024 crash: nested "special message" lengths, unbounded recursion
		append(binary.BigEndian.AppendUint32(nil, 4096), bytes.Repeat([]byte{0x7b}, 4096)...), // deeply nested unknown groups
		hello,
		publish,
		append(append(clone(hello), publish...), ack...), // several frames back to back
		append(clone(ack), 0, 0, 0, 5),                   // a good frame, then a truncated one
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		r := bytes.NewReader(data)
		for {
			fr, err := wire.ReadFrame(r, fuzzMaxFrame)
			if err != nil {
				if errors.Is(err, io.EOF) && r.Len() != 0 {
					t.Fatalf("io.EOF with %d bytes left", r.Len())
				}
				return
			}
			b, err := wire.AppendFrame(nil, fr, fuzzMaxFrame)
			if errors.Is(err, wire.ErrEmptyFrame) && proto.Size(fr) == 0 {
				// The payload decoded to nothing (request_id set to 0
				// last, no body): valid protobuf, but not a frame anyone
				// can send. Sessions reject it as having no body.
				continue
			}
			if err != nil {
				t.Fatalf("re-encoding a decoded frame: %v", err)
			}
			again, err := wire.ReadFrame(bytes.NewReader(b), fuzzMaxFrame)
			if err != nil {
				t.Fatalf("decoding a re-encoded frame: %v", err)
			}
			if !proto.Equal(fr, again) {
				t.Fatalf("round trip changed the frame:\n%v\n%v", fr, again)
			}
		}
	})
}

func clone(b []byte) []byte { return append([]byte(nil), b...) }
