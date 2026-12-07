package sqlite

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/hop-/goi/internal/broker"
)

// F-027: retention's count cap skips the query that finds the cut while a
// topic is within its cap, also when interior offset gaps make
// nextOffset - earliest overstate the count: the count learned on one pass
// bounds the next ones until enough is published.
func TestF027CountCapSkipsQueryWithinCap(t *testing.T) {
	ctx := context.Background()
	apply := func(t *testing.T, s *Store, max int64, wantDeleted int64) {
		t.Helper()
		r, err := s.ApplyRetention(ctx, "t", time.Time{}, max)
		if err != nil || r.DeletedMessages != wantDeleted {
			t.Fatalf("ApplyRetention = %+v, %v; want %d deleted", r, err, wantDeleted)
		}
	}
	scans := func(s *Store) int64 { return s.capScans.Load() }

	t.Run("contiguous within the cap never scans", func(t *testing.T) {
		s, _ := countCapStore(t, 3)
		for range 3 {
			apply(t, s, 3, 0)
		}
		if n := scans(s); n != 0 {
			t.Errorf("cap scans = %d, want 0", n)
		}
	})

	t.Run("gaps within the cap scan once", func(t *testing.T) {
		s, db := countCapStore(t, 6) // offsets 1-6
		exec(t, db, `DELETE FROM messages WHERE "offset" IN (2, 3, 4)`)
		apply(t, s, 4, 0) // bound 6 > 4: scans, finds 3 messages
		if n := scans(s); n != 1 {
			t.Fatalf("cap scans after the first pass = %d, want 1", n)
		}
		for range 3 {
			apply(t, s, 4, 0)
		}
		if n := scans(s); n != 1 {
			t.Errorf("cap scans after more passes with nothing published = %d, want 1", n)
		}
		// One more message: 4 stored, still within the cap by the kept count.
		if _, err := s.Append(ctx, "t", []broker.NewMessage{{Payload: []byte("g")}}, time.UnixMilli(2)); err != nil {
			t.Fatal(err)
		}
		apply(t, s, 4, 0)
		if n := scans(s); n != 1 {
			t.Errorf("cap scans within the cap after a publish = %d, want 1", n)
		}
		// Another: 5 stored, over the cap: it scans and cuts the oldest.
		if _, err := s.Append(ctx, "t", []broker.NewMessage{{Payload: []byte("h")}}, time.UnixMilli(2)); err != nil {
			t.Fatal(err)
		}
		apply(t, s, 4, 1)
		if n := scans(s); n != 2 {
			t.Errorf("cap scans once over the cap = %d, want 2", n)
		}
		if got := storedOffsets(t, s); fmt.Sprint(got) != "[5 6 7 8]" {
			t.Errorf("offsets = %v, want [5 6 7 8]", got)
		}
		// After the cut the topic holds exactly the cap: no scan.
		apply(t, s, 4, 0)
		if n := scans(s); n != 2 {
			t.Errorf("cap scans after the cut = %d, want 2", n)
		}
	})

	t.Run("a recreated topic doesn't inherit the bound", func(t *testing.T) {
		s, db := countCapStore(t, 6)
		exec(t, db, `DELETE FROM messages WHERE "offset" IN (2, 3, 4, 5)`)
		apply(t, s, 4, 0) // keeps count 2 at next offset 7
		if err := s.DeleteTopic(ctx, "t"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.CreateTopic(ctx, "t", broker.TopicSettings{AckWait: time.Second}, time.UnixMilli(5)); err != nil {
			t.Fatal(err)
		}
		msgs := make([]broker.NewMessage, 9)
		for i := range msgs {
			msgs[i] = broker.NewMessage{Payload: []byte{byte('a' + i)}}
		}
		if _, err := s.Append(ctx, "t", msgs, time.UnixMilli(5)); err != nil {
			t.Fatal(err)
		}
		apply(t, s, 4, 5)
		if got := storedOffsets(t, s); len(got) != 4 {
			t.Errorf("offsets = %v, want the newest 4", got)
		}
	})

	t.Run("a stale bound for a reused id is ignored", func(t *testing.T) {
		s, _ := countCapStore(t, 6)
		var id int64
		if err := s.readers.QueryRowContext(ctx, `SELECT id FROM topics WHERE name = 't'`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		// A bound left behind for this id by an older topic (another
		// created_at): it would say the topic holds nothing.
		s.keepCap(id, capBound{createdAt: 999, nextOffset: 7, count: 0})
		apply(t, s, 4, 2)
		if got := storedOffsets(t, s); fmt.Sprint(got) != "[3 4 5 6]" {
			t.Errorf("offsets = %v, want [3 4 5 6]", got)
		}
	})
}
