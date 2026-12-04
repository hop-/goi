package sqlite_test

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/store/sqlite"
)

// benchBroker returns a broker over a fresh SQLite store. The benchmarks
// have no thresholds yet (plan open question on targets); they track
// regressions: go test -run '^$' -bench . ./internal/store/sqlite/
func benchBroker(b *testing.B) *broker.Broker {
	b.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := sqlite.Open(context.Background(), b.TempDir(), sqlite.Options{Logger: log})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })
	opts := broker.DefaultOptions()
	opts.Logger = log
	br, err := broker.New(s, nil, nil, opts)
	if err != nil {
		b.Fatal(err)
	}
	return br
}

var benchPayload = make([]byte, 256)

// BenchmarkPublish publishes one 256-byte message per operation; each is
// a committed (synchronous=FULL) transaction.
func BenchmarkPublish(b *testing.B) {
	ctx := context.Background()
	br := benchBroker(b)
	msg := []broker.NewMessage{{Payload: benchPayload, Headers: map[string]string{"k": "v"}}}
	b.SetBytes(int64(len(benchPayload)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := br.Publish(ctx, "bench", msg); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkFetchAck fetches and acks one message per operation from a
// topic filled beforehand.
func BenchmarkFetchAck(b *testing.B) {
	ctx := context.Background()
	br := benchBroker(b)
	batch := make([]broker.NewMessage, 1000)
	for i := range batch {
		batch[i] = broker.NewMessage{Payload: benchPayload}
	}
	fill := func() {
		if _, err := br.Publish(ctx, "bench", batch); err != nil {
			b.Fatal(err)
		}
	}
	fill()
	b.SetBytes(int64(len(benchPayload)))
	b.ReportAllocs()
	for b.Loop() {
		ds, err := br.Fetch(ctx, broker.FetchRequest{Topic: "bench", Group: "g", Max: 1})
		if err != nil {
			b.Fatal(err)
		}
		if len(ds) == 0 {
			b.StopTimer()
			fill()
			b.StartTimer()
			continue
		}
		if _, err := br.Ack(ctx, "bench", "g", []broker.AckItem{{Offset: ds[0].Offset, DeliveryCount: ds[0].DeliveryCount}}); err != nil {
			b.Fatal(err)
		}
	}
}
