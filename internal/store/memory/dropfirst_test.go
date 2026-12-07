package memory

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/hop-/goi/internal/broker"
)

func newTopic(t *testing.T, n int) (*Store, *topic) {
	t.Helper()
	ctx := context.Background()
	s := New()
	if _, err := s.CreateTopic(ctx, "t", broker.TopicSettings{AckWait: time.Second}, time.UnixMilli(1)); err != nil {
		t.Fatal(err)
	}
	msgs := make([]broker.NewMessage, n)
	for i := range msgs {
		msgs[i] = broker.NewMessage{Payload: []byte(fmt.Sprint(i + 1))}
	}
	if _, err := s.Append(ctx, "t", msgs, time.UnixMilli(1)); err != nil {
		t.Fatal(err)
	}
	return s, s.topics["t"]
}

// F-020: dropFirst zeroes the dropped slots and reslices in place, so a
// small drop costs O(n), not a copy of what remains.
func TestDropFirstZeroesAndReslices(t *testing.T) {
	_, tp := newTopic(t, 10)
	backing := tp.messages[:cap(tp.messages)]
	tp.dropFirst(2)
	if len(tp.messages) != 8 || tp.messages[0].Offset != 3 {
		t.Fatalf("messages after dropping 2 = %d, first %d", len(tp.messages), tp.messages[0].Offset)
	}
	if &tp.messages[0] != &backing[2] {
		t.Error("a small drop copied the remaining messages; want a reslice of the same array")
	}
	for i, m := range backing[:2] {
		if m.Offset != 0 || m.Payload != nil || m.Headers != nil {
			t.Errorf("dropped slot %d = %+v, want zeroed", i, m)
		}
	}
	if tp.dead != 2 {
		t.Errorf("dead = %d, want 2", tp.dead)
	}
}

// F-020: once the dead prefix passes half of the backing array, the
// remaining messages move to a new array and the prefix is gone.
func TestDropFirstReallocatesPastHalf(t *testing.T) {
	_, tp := newTopic(t, 10)
	backing := tp.messages[:cap(tp.messages)]
	total := len(backing)
	drop := total/2 + 1
	tp.dropFirst(drop)
	if tp.dead != 0 {
		t.Errorf("dead = %d after dropping %d of %d, want 0 (reallocated)", tp.dead, drop, total)
	}
	if &tp.messages[0] == &backing[drop] {
		t.Error("the remaining messages still sit behind a dead prefix past half of the array")
	}
	if len(tp.messages) != 10-drop || tp.messages[0].Offset != int64(drop+1) {
		t.Fatalf("messages = %d, first %d", len(tp.messages), tp.messages[0].Offset)
	}
}

// F-020: an append that grows the array resets the dead count, and the
// store's content stays right through many drop and append rounds.
func TestDropFirstAndAppendRounds(t *testing.T) {
	ctx := context.Background()
	s, tp := newTopic(t, 4)
	next := int64(5)
	for round := range 50 {
		if _, err := s.Append(ctx, "t", []broker.NewMessage{{Payload: []byte("a")}, {Payload: []byte("b")}}, time.UnixMilli(1)); err != nil {
			t.Fatal(err)
		}
		next += 2
		if _, err := s.ApplyRetention(ctx, "t", time.Time{}, 3); err != nil {
			t.Fatal(err)
		}
		// dropFirst reallocates once the dead prefix passes half of the
		// backing array (dead + cap), so dead never exceeds the live
		// capacity.
		if tp.dead < 0 || tp.dead > cap(tp.messages) {
			t.Fatalf("round %d: dead = %d, cap %d: the dead prefix is past half of the backing array", round, tp.dead, cap(tp.messages))
		}
		msgs, err := s.ReadRange(ctx, "t", 0, 10, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(msgs) != 3 || msgs[0].Offset != next-3 || msgs[2].Offset != next-1 {
			t.Fatalf("round %d: messages %+v, want the last 3 before %d", round, msgs, next)
		}
	}
	c, err := s.Counts(ctx, "t")
	if err != nil || c.Count != 3 || c.Bytes != 3 || c.FirstOffset != next-3 {
		t.Fatalf("Counts = %+v, %v", c, err)
	}
	if err := s.PurgeTopic(ctx, "t"); err != nil {
		t.Fatal(err)
	}
	if tp.dead != 0 || len(tp.messages) != 0 {
		t.Errorf("after purge: dead %d, messages %d", tp.dead, len(tp.messages))
	}
}

// F-030 (plan 019): at exactly half of the backing array dead, the array
// is kept (the copy starts only past half), whatever the capacity is.
func TestDropFirstKeepsArrayAtExactlyHalf(t *testing.T) {
	_, tp := newTopic(t, 10)
	// A backing array of exactly the messages, so the test doesn't depend
	// on how append grew it (019 F-038).
	exact := make([]broker.Message, len(tp.messages))
	copy(exact, tp.messages)
	tp.messages = exact
	backing := exact
	total := len(backing)
	half := total / 2
	tp.dropFirst(half)
	if tp.dead != half {
		t.Errorf("dead = %d after dropping exactly half (%d of %d), want %d (no reallocation)", tp.dead, half, total, half)
	}
	if len(tp.messages) > 0 && &tp.messages[0] != &backing[half] {
		t.Error("dropping exactly half copied the remaining messages")
	}
}
