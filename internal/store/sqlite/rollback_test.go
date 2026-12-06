package sqlite

import (
	"context"
	"database/sql"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hop-/goi/internal/broker"
)

// Every Store mutation is one transaction (AC-16, R-8, R-12, R-16): a
// failure injected after earlier statements of the same call ran must
// leave the database exactly as it was. The failures come from SQLite
// triggers added through a raw connection, so they fire inside the
// store's own transaction at a chosen statement.

// snapshotDB returns every row of the four tables as text, so a test can
// compare the whole database before and after a failed call.
func snapshotDB(t *testing.T, db *sql.DB) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for table, q := range map[string]string{
		"topics":   `SELECT printf('%d %s %d', id, name, next_offset) FROM topics ORDER BY id`,
		"messages": `SELECT printf('%d %d %s', topic_id, "offset", hex(payload)) FROM messages ORDER BY topic_id, "offset"`,
		"groups":   `SELECT printf('%d %d %s %d', id, topic_id, name, next_offset) FROM groups ORDER BY id`,
		"pending":  `SELECT printf('%d %d %d %d', group_id, "offset", delivery_count, deadline) FROM pending ORDER BY group_id, "offset"`,
	} {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out[table] = append(out[table], s)
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func sameDB(t *testing.T, what string, before, after map[string][]string) {
	t.Helper()
	if !maps.EqualFunc(before, after, slices.Equal) {
		t.Fatalf("%s changed the database:\nbefore %v\nafter  %v", what, before, after)
	}
}

// rollbackFixture opens a store with topic t (messages 1–4, the second
// half newer), its DLQ t.dlq (messages 1–3) and groups with pending
// entries on both, and returns it with a raw handle on the same file.
func rollbackFixture(t *testing.T) (*Store, *sql.DB) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	s := openT(t, dir)
	set := broker.TopicSettings{AckWait: time.Second}
	old, newer := time.UnixMilli(1_000), time.UnixMilli(9_000)
	for _, name := range []string{"t", "t.dlq"} {
		if _, err := s.CreateTopic(ctx, name, set, old); err != nil {
			t.Fatal(err)
		}
	}
	msg := func(p string) broker.NewMessage { return broker.NewMessage{Payload: []byte(p)} }
	if _, err := s.Append(ctx, "t", []broker.NewMessage{msg("a"), msg("b")}, old); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(ctx, "t", []broker.NewMessage{msg("c"), msg("d")}, newer); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(ctx, "t.dlq", []broker.NewMessage{msg("x"), msg("y"), msg("z")}, old); err != nil {
		t.Fatal(err)
	}
	for _, tg := range [][2]string{{"t", "g"}, {"t.dlq", "d"}} {
		if _, err := s.GetOrCreateGroup(ctx, tg[0], tg[1], broker.StartEarliest, old); err != nil {
			t.Fatal(err)
		}
		if err := s.ApplyGroupChange(ctx, broker.GroupChange{Topic: tg[0], Group: tg[1], NextOffset: 3,
			Set: map[int64]broker.PendingEntry{1: {DeliveryCount: 1, Deadline: old}, 2: {DeliveryCount: 2, Deadline: old}}}); err != nil {
			t.Fatal(err)
		}
	}
	db := rawDB(t, filepath.Join(dir, FileName))
	return s, db
}

// boom makes SQLite abort the statement the trigger is on.
const boom = `BEGIN SELECT RAISE(ABORT, 'injected failure'); END`

func wantInjected(t *testing.T, what string, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "injected failure") {
		t.Fatalf("%s = %v, want the injected failure", what, err)
	}
}

func TestRollbackAppendBatch(t *testing.T) {
	s, db := rollbackFixture(t)
	// The third message of the batch fails after two were inserted.
	exec(t, db, `CREATE TRIGGER fail BEFORE INSERT ON messages WHEN NEW.payload = x'33' `+boom)
	before := snapshotDB(t, db)
	_, err := s.Append(context.Background(), "t", []broker.NewMessage{{Payload: []byte("1")}, {Payload: []byte("2")}, {Payload: []byte("3")}}, time.UnixMilli(1))
	wantInjected(t, "Append", err)
	sameDB(t, "a failed Append", before, snapshotDB(t, db))
}

func TestRollbackApplyGroupChange(t *testing.T) {
	s, db := rollbackFixture(t)
	// The dead letter is appended last, after the cursor move, the pending
	// updates and removals, and the DLQ topic creation.
	// The trigger also checks that the cursor already moved to 4 and the
	// DLQ topic exists, so the failure is the last step (F-058).
	exec(t, db, `CREATE TRIGGER fail BEFORE INSERT ON messages WHEN NEW.payload = x'646c'
		AND (SELECT next_offset FROM groups WHERE name = 'g') = 4
		AND (SELECT count(*) FROM topics WHERE name = 't.new-dlq') = 1 `+boom)
	before := snapshotDB(t, db)
	err := s.ApplyGroupChange(context.Background(), broker.GroupChange{
		Topic: "t", Group: "g", NextOffset: 4,
		Set:         map[int64]broker.PendingEntry{3: {DeliveryCount: 1, Deadline: time.UnixMilli(5)}, 2: {DeliveryCount: 3, Deadline: time.UnixMilli(5)}},
		Remove:      []int64{1},
		DeadLetters: []broker.NewMessage{{Payload: []byte("dl")}},
		DLQTopic:    "t.new-dlq", DLQSettings: broker.TopicSettings{AckWait: time.Second}, Now: time.UnixMilli(5),
	})
	wantInjected(t, "ApplyGroupChange", err)
	sameDB(t, "a failed ApplyGroupChange", before, snapshotDB(t, db))
}

func TestRollbackApplyRetention(t *testing.T) {
	s, db := rollbackFixture(t)
	// The cursor move runs after the age cut and the count cap. The
	// trigger fires only once both deleted their messages in this
	// transaction (F-058): age drops 1–2, the cap of 1 drops 3, and g's
	// cursor moves from 3 to 4. A fixture change that moved the failure
	// earlier would leave the trigger silent and the call successful.
	exec(t, db, `CREATE TRIGGER fail BEFORE UPDATE OF next_offset ON groups
		WHEN NEW.next_offset = 4 AND (SELECT group_concat("offset") FROM messages WHERE topic_id = OLD.topic_id) = '4' `+boom)
	before := snapshotDB(t, db)
	_, err := s.ApplyRetention(context.Background(), "t", time.UnixMilli(5_000), 1)
	wantInjected(t, "ApplyRetention", err)
	sameDB(t, "a failed ApplyRetention", before, snapshotDB(t, db))
}

func TestRollbackPurgeTopic(t *testing.T) {
	s, db := rollbackFixture(t)
	// Groups are reset after the pending entries and messages are deleted;
	// the trigger checks that both are gone (F-058).
	exec(t, db, `CREATE TRIGGER fail BEFORE UPDATE OF next_offset ON groups
		WHEN (SELECT count(*) FROM messages WHERE topic_id = OLD.topic_id) = 0
		AND (SELECT count(*) FROM pending WHERE group_id = OLD.id) = 0 `+boom)
	before := snapshotDB(t, db)
	wantInjected(t, "PurgeTopic", s.PurgeTopic(context.Background(), "t"))
	sameDB(t, "a failed PurgeTopic", before, snapshotDB(t, db))
}

func TestRollbackReplayDLQ(t *testing.T) {
	ctx := context.Background()
	rewrite := func(m broker.Message) broker.NewMessage { return broker.NewMessage{Payload: m.Payload} }
	t.Run("append to the target fails midway", func(t *testing.T) {
		s, db := rollbackFixture(t)
		exec(t, db, `CREATE TRIGGER fail BEFORE INSERT ON messages WHEN NEW.payload = x'79' `+boom) // "y"
		before := snapshotDB(t, db)
		_, err := s.ReplayDLQ(ctx, "t.dlq", "t", 3, time.UnixMilli(5), rewrite)
		wantInjected(t, "ReplayDLQ", err)
		sameDB(t, "a failed ReplayDLQ", before, snapshotDB(t, db))
	})
	t.Run("cursor move fails after the DLQ delete", func(t *testing.T) {
		s, db := rollbackFixture(t)
		// Group d of t.dlq is at 3; deleting 1–3 moves it to 4 last. The
		// trigger checks the DLQ is empty and t holds the three replayed
		// messages, so the failure is the last step (F-058).
		exec(t, db, `CREATE TRIGGER fail BEFORE UPDATE OF next_offset ON groups
			WHEN NEW.next_offset = 4 AND (SELECT count(*) FROM messages WHERE topic_id = OLD.topic_id) = 0
			AND (SELECT count(*) FROM messages m JOIN topics tt ON tt.id = m.topic_id WHERE tt.name = 't') = 7 `+boom)
		before := snapshotDB(t, db)
		_, err := s.ReplayDLQ(ctx, "t.dlq", "t", 3, time.UnixMilli(5), rewrite)
		wantInjected(t, "ReplayDLQ", err)
		sameDB(t, "a failed ReplayDLQ", before, snapshotDB(t, db))
	})
}

func TestRollbackResetGroup(t *testing.T) {
	s, db := rollbackFixture(t)
	// Pending entries are cleared after the cursor moved to the latest
	// offset (5); the trigger checks the move happened first (F-058).
	exec(t, db, `CREATE TRIGGER fail BEFORE DELETE ON pending
		WHEN (SELECT next_offset FROM groups WHERE id = OLD.group_id) = 5 `+boom)
	before := snapshotDB(t, db)
	_, err := s.ResetGroup(context.Background(), "t", "g", broker.ResetTarget{Kind: broker.ResetLatest}, time.UnixMilli(5))
	wantInjected(t, "ResetGroup", err)
	sameDB(t, "a failed ResetGroup", before, snapshotDB(t, db))
}

// The store stays usable after a rolled-back call: the single writer
// connection isn't left inside a transaction.
func TestWriterUsableAfterRollback(t *testing.T) {
	s, db := rollbackFixture(t)
	exec(t, db, `CREATE TRIGGER fail BEFORE INSERT ON messages WHEN NEW.payload = x'33' `+boom)
	_, err := s.Append(context.Background(), "t", []broker.NewMessage{{Payload: []byte("3")}}, time.UnixMilli(1))
	wantInjected(t, "Append", err)
	exec(t, db, `DROP TRIGGER fail`)
	offs, err := s.Append(context.Background(), "t", []broker.NewMessage{{Payload: []byte("3")}}, time.UnixMilli(1))
	if err != nil || len(offs) != 1 || offs[0] != 5 {
		t.Fatalf("Append after a rollback = %v, %v; want [5]", offs, err)
	}
}

// R-12 at the store level: a write that never committed (its process
// stopped mid-transaction) is absent when the files are opened again,
// and committed writes are present.
func TestUncommittedWriteAbsentAfterReopen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, dir, Options{Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateTopic(ctx, "t", broker.TopicSettings{AckWait: time.Second}, time.UnixMilli(1)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(ctx, "t", []broker.NewMessage{{Payload: []byte("committed")}}, time.UnixMilli(1)); err != nil {
		t.Fatal(err)
	}
	// Write without committing, then copy the files as a crash would
	// leave them (WAL included).
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO messages (topic_id, "offset", published_at, payload, size) SELECT id, 2, 1, x'00', 1 FROM topics`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`UPDATE topics SET next_offset = 3`); err != nil {
		t.Fatal(err)
	}
	crash := t.TempDir()
	for _, name := range []string{FileName, FileName + "-wal"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("reading %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(crash, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	r := openT(t, crash)
	c, err := r.Counts(ctx, "t")
	if err != nil || c.Count != 1 || c.NextOffset != 2 {
		t.Fatalf("Counts after reopening the crashed files = %+v, %v; want 1 message, next 2", c, err)
	}
	msgs, err := r.ReadRange(ctx, "t", 1, 10, 0)
	if err != nil || len(msgs) != 1 || string(msgs[0].Payload) != "committed" {
		t.Fatalf("messages = %+v, %v", msgs, err)
	}
}
