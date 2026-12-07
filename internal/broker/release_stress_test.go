package broker_test

import (
	"context"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/hop-/goi/internal/broker"
)

// R-38 (019 F-012): ReleaseDeliveries runs concurrently with Fetch, Ack and
// expiry redelivery of the same offsets. Run with -race. Every offset is
// held by at most one fetcher per clock epoch (no double delivery), an
// acked offset never comes back, and each offset's final delivery_count is
// exactly its real attempts: fetches minus the releases that took effect.
//
// Fetches, acks and releases run concurrently; the clock advances (past
// ack_wait, so every held delivery expires) only while no call is in
// flight, which lets the test tell an expiry redelivery from a double
// delivery. It takes well under a second.
func TestR38ReleaseStress(t *testing.T) {
	const (
		messages = 24
		workers  = 6
		rounds   = 150
		ackWait  = 10 * time.Second
	)
	ctx := context.Background()
	e := newEnv(t)
	e.createTopic(t, "t", broker.SettingsUpdate{MaxDeliver: ptr(0), AckWait: ptr(ackWait)}) // unlimited: nothing dead-letters
	payloads := make([]string, messages)
	for i := range payloads {
		payloads[i] = "m"
	}
	e.publish(t, "t", payloads...)

	type hold struct {
		epoch int
		count int
	}
	var (
		gate     sync.RWMutex // calls hold it shared; a clock advance holds it alone
		mu       sync.Mutex   // guards the records below
		epoch    int
		held     = map[int64]hold{}
		fetches  = map[int64]int{}
		releases = map[int64]int{}
		acked    = map[int64]bool{}
	)

	// fetch takes up to 3 deliveries and records them; the caller holds gate.
	fetch := func() []broker.Delivery {
		ds, err := e.b.Fetch(ctx, broker.FetchRequest{Topic: "t", Group: "g", Max: 3})
		if err != nil {
			t.Errorf("Fetch: %v", err)
			return nil
		}
		mu.Lock()
		defer mu.Unlock()
		for _, d := range ds {
			fetches[d.Offset]++
			if acked[d.Offset] {
				t.Errorf("offset %d delivered after its ack succeeded", d.Offset)
			}
			if h, ok := held[d.Offset]; ok && h.epoch == epoch {
				t.Errorf("offset %d delivered twice in epoch %d (attempts %d and %d)", d.Offset, epoch, h.count, d.DeliveryCount)
			}
			if d.DeliveryCount < 1 || d.DeliveryCount > fetches[d.Offset] {
				t.Errorf("offset %d: delivery_count %d after %d fetches", d.Offset, d.DeliveryCount, fetches[d.Offset])
			}
			held[d.Offset] = hold{epoch: epoch, count: d.DeliveryCount}
		}
		return ds
	}
	// letGo drops the caller's hold on d before it is acked or released,
	// so another fetch of d after the ack or release commits isn't taken
	// for a double delivery. A hold from an earlier epoch was already
	// superseded by the expiry.
	letGo := func(d broker.Delivery) {
		mu.Lock()
		defer mu.Unlock()
		if h, ok := held[d.Offset]; ok && h.count == d.DeliveryCount {
			delete(held, d.Offset)
		}
	}

	ack := func(d broker.Delivery) {
		letGo(d)
		res, err := e.b.Ack(ctx, "t", "g", []broker.AckItem{{Offset: d.Offset, DeliveryCount: d.DeliveryCount}})
		if err != nil {
			t.Errorf("Ack: %v", err)
		}
		if len(res.Acked) == 1 {
			mu.Lock()
			acked[d.Offset] = true
			mu.Unlock()
		}
	}
	release := func(d broker.Delivery) { // as a cancelled fetch's server does
		letGo(d)
		rel, _, err := e.b.ReleaseDeliveries(ctx, "t", "g", []broker.AckItem{{Offset: d.Offset, DeliveryCount: d.DeliveryCount}})
		if err != nil {
			t.Errorf("ReleaseDeliveries: %v", err)
		}
		if len(rel) == 1 {
			mu.Lock()
			releases[d.Offset]++
			mu.Unlock()
		}
	}

	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			rng := rand.New(rand.NewPCG(uint64(w), 20))
			var kept []broker.Delivery
			for r := range rounds {
				if w == 0 && r%25 == 24 {
					gate.Lock() // every holder's deadline passes: redelivery is due
					mu.Lock()
					epoch++
					mu.Unlock()
					e.clk.Advance(ackWait)
					gate.Unlock()
				}
				gate.RLock()
				// Each fresh delivery is acked (odd offsets only, now and
				// then, so even offsets stay in play to the end), released,
				// or kept until it expires. One kept handle per round is
				// then released or acked late: after an expiry it names a
				// superseded attempt and must change nothing.
				for _, d := range fetch() {
					switch n := rng.IntN(10); {
					case n == 0 && d.Offset%2 == 1:
						ack(d)
					case n < 6:
						release(d)
					default:
						kept = append(kept, d)
					}
				}
				if len(kept) > 0 && rng.IntN(2) == 0 {
					d := kept[0]
					kept = kept[1:]
					if rng.IntN(4) == 0 && d.Offset%2 == 1 {
						ack(d)
					} else {
						release(d)
					}
				}
				gate.RUnlock()
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		return
	}

	// Everything left becomes due; one more fetch per offset shows its
	// count: the real attempts so far plus this one.
	e.clk.Advance(ackWait)
	left := map[int64]int{}
	for {
		ds, err := e.b.Fetch(ctx, broker.FetchRequest{Topic: "t", Group: "g", Max: messages})
		if err != nil {
			t.Fatal(err)
		}
		if len(ds) == 0 {
			break
		}
		for _, d := range ds {
			if _, dup := left[d.Offset]; dup {
				t.Fatalf("offset %d delivered twice in the final pass", d.Offset)
			}
			left[d.Offset] = d.DeliveryCount
		}
	}
	for off := int64(1); off <= messages; off++ {
		n, ok := left[off]
		switch {
		case acked[off] && ok:
			t.Errorf("offset %d: acked but delivered again", off)
		case !acked[off] && !ok:
			t.Errorf("offset %d: neither acked nor delivered at the end", off)
		case ok && n != fetches[off]-releases[off]+1:
			t.Errorf("offset %d: final delivery_count %d, want %d (fetches %d, releases %d, plus this one)",
				off, n, fetches[off]-releases[off]+1, fetches[off], releases[off])
		}
	}
	if len(releases) == 0 || len(acked) == 0 || len(left) == 0 {
		t.Errorf("the run exercised too little: %d offsets released, %d acked, %d left", len(releases), len(acked), len(left))
	}
}
