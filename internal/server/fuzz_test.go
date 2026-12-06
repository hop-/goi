package server

import (
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	goiv1 "github.com/hop-/goi/api/goi/v1"
	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/store/memory"
	"github.com/hop-/goi/internal/wire"
)

// fuzzFrames encodes frames back to back.
func fuzzFrames(tb testing.TB, frames ...*goiv1.Frame) []byte {
	tb.Helper()
	var b []byte
	for _, f := range frames {
		var err error
		if b, err = wire.AppendFrame(b, f, 1<<20); err != nil {
			tb.Fatal(err)
		}
	}
	return b
}

func fuzzReq(id uint64, body *goiv1.Frame) *goiv1.Frame {
	body.RequestId = id
	return body
}

// FuzzSession feeds arbitrary bytes to a session over an in-memory pipe
// (R-27, AC-14): no input may panic, hang the session, or affect anything
// beyond it. Seeds start with a valid Hello so the fuzzer explores the
// request path, plus handshake failures and the 2024 crash inputs.
func FuzzSession(f *testing.F) {
	hello := &goiv1.Frame{Body: &goiv1.Frame_Hello{Hello: &goiv1.Hello{ProtocolVersion: 1, ClientName: "fuzz"}}}
	h := fuzzFrames(f, hello)
	f.Add([]byte{})
	f.Add(h)
	f.Add(fuzzFrames(f, &goiv1.Frame{Body: &goiv1.Frame_Hello{Hello: &goiv1.Hello{ProtocolVersion: 99}}}))
	f.Add(fuzzFrames(f, fuzzReq(1, &goiv1.Frame{Body: &goiv1.Frame_ListTopics{ListTopics: &goiv1.ListTopics{}}})))
	f.Add(append(fuzzFrames(f, hello), 0, 0, 0, 0))                          // zero length after the handshake
	f.Add(append(fuzzFrames(f, hello), 0xff, 0xff, 0xff, 0xff))              // oversized length
	f.Add(append(fuzzFrames(f, hello), 0, 0, 0, 9, 1))                       // truncated
	f.Add(binary.LittleEndian.AppendUint64(nil, uint64(0xfffffffffffffffc))) // 2024 crash: int64 length -4
	f.Add(fuzzFrames(f, hello,
		fuzzReq(1, &goiv1.Frame{Body: &goiv1.Frame_Publish{Publish: &goiv1.Publish{Topic: "t", Messages: []*goiv1.NewMessage{{Payload: []byte("x")}}}}}),
		fuzzReq(2, &goiv1.Frame{Body: &goiv1.Frame_Fetch{Fetch: &goiv1.Fetch{Topic: "t", Group: "g", Max: 10, WaitMs: 50}}}),
		fuzzReq(3, &goiv1.Frame{Body: &goiv1.Frame_Ack{Ack: &goiv1.Ack{Topic: "t", Group: "g", Items: []*goiv1.AckItem{{Offset: 1, DeliveryCount: 1}}}}}),
		fuzzReq(4, &goiv1.Frame{Body: &goiv1.Frame_Nack{Nack: &goiv1.Nack{Topic: "t", Group: "g", Items: []*goiv1.AckItem{{Offset: 1}}, DeadLetter: true}}}),
		fuzzReq(5, &goiv1.Frame{Body: &goiv1.Frame_Extend{Extend: &goiv1.Extend{Topic: "t", Group: "g", Items: []*goiv1.AckItem{{Offset: 1}}}}}),
		fuzzReq(6, &goiv1.Frame{Body: &goiv1.Frame_Peek{Peek: &goiv1.Peek{Topic: "t", Max: 5}}}),
		fuzzReq(7, &goiv1.Frame{Body: &goiv1.Frame_TopicStats{TopicStats: &goiv1.TopicStats{Topic: "t"}}}),
		fuzzReq(8, &goiv1.Frame{Body: &goiv1.Frame_GroupStats{GroupStats: &goiv1.GroupStats{Topic: "t", Group: "g"}}}),
		fuzzReq(9, &goiv1.Frame{Body: &goiv1.Frame_ListGroups{ListGroups: &goiv1.ListGroups{Topic: "t"}}}),
		fuzzReq(10, &goiv1.Frame{Body: &goiv1.Frame_CreateTopic{CreateTopic: &goiv1.CreateTopic{Topic: "u"}}}),
		fuzzReq(11, &goiv1.Frame{Body: &goiv1.Frame_UpdateTopic{UpdateTopic: &goiv1.UpdateTopic{Topic: "u", Settings: &goiv1.TopicSettingsUpdate{}}}}),
		fuzzReq(12, &goiv1.Frame{Body: &goiv1.Frame_ResetGroup{ResetGroup: &goiv1.ResetGroup{Topic: "t", Group: "g", Kind: goiv1.ResetKind_RESET_KIND_LATEST}}}),
		fuzzReq(13, &goiv1.Frame{Body: &goiv1.Frame_ReplayDlq{ReplayDlq: &goiv1.ReplayDLQ{Topic: "t"}}}),
		fuzzReq(14, &goiv1.Frame{Body: &goiv1.Frame_DeleteGroup{DeleteGroup: &goiv1.DeleteGroup{Topic: "t", Group: "g"}}}),
		fuzzReq(15, &goiv1.Frame{Body: &goiv1.Frame_PurgeTopic{PurgeTopic: &goiv1.PurgeTopic{Topic: "t"}}}),
		fuzzReq(16, &goiv1.Frame{Body: &goiv1.Frame_DeleteTopic{DeleteTopic: &goiv1.DeleteTopic{Topic: "u"}}}),
		&goiv1.Frame{Body: &goiv1.Frame_Ping{Ping: &goiv1.Ping{Nonce: 7}}},
		fuzzReq(17, &goiv1.Frame{Body: &goiv1.Frame_Welcome{Welcome: &goiv1.Welcome{}}}),
		&goiv1.Frame{Body: &goiv1.Frame_GoAway{GoAway: &goiv1.GoAway{}}},
	))
	// R-38: Cancel of a waiting fetch, of a fetch that got deliveries, of
	// an unknown or finished request, and with a non-zero frame request_id.
	cancel := func(id uint64) *goiv1.Frame {
		return &goiv1.Frame{Body: &goiv1.Frame_Cancel{Cancel: &goiv1.Cancel{RequestId: id}}}
	}
	f.Add(fuzzFrames(f, hello,
		fuzzReq(1, &goiv1.Frame{Body: &goiv1.Frame_Fetch{Fetch: &goiv1.Fetch{Topic: "c", Group: "g", Max: 2, WaitMs: 30000}}}),
		cancel(1),
		cancel(1),
		cancel(99),
		fuzzReq(2, &goiv1.Frame{Body: &goiv1.Frame_Publish{Publish: &goiv1.Publish{Topic: "c", Messages: []*goiv1.NewMessage{{Payload: []byte("x")}}}}}),
		fuzzReq(3, &goiv1.Frame{Body: &goiv1.Frame_Fetch{Fetch: &goiv1.Fetch{Topic: "c", Group: "g", Max: 2, MaxBytes: 1}}}),
		cancel(3),
		fuzzReq(7, cancel(2)),
		cancel(0),
	))

	store := memory.New()
	f.Cleanup(func() { _ = store.Close() })
	b, err := broker.New(store, nil, nil, broker.DefaultOptions())
	if err != nil {
		f.Fatal(err)
	}
	sh := &SessionHandler{Broker: b, MaxMessageBytes: 4096, IdleTimeout: 5 * time.Second, MaxInflight: 4,
		Log: slog.New(slog.DiscardHandler)}

	f.Fuzz(func(t *testing.T, data []byte) {
		client, srv := net.Pipe()
		done := make(chan struct{})
		go func() {
			defer close(done)
			serveConn(context.Background(), slog.New(slog.DiscardHandler), "pipe", sh, srv)
		}()
		read := make(chan struct{})
		go func() { // the client reads every answer, so the server never blocks writing
			defer close(read)
			_, _ = io.Copy(io.Discard, client)
		}()
		_ = client.SetWriteDeadline(time.Now().Add(5 * time.Second))
		_, _ = client.Write(data) // the server may close early; that's fine
		_ = client.Close()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("session didn't end after the client closed")
		}
		<-read
	})
}
