package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hop-/goi/internal/broker"
)

// --- F-047: a panic inside a store call ends its transaction ---

// recoverPanic runs f and returns the value it panicked with, if any.
func recoverPanic(f func()) (v any) {
	defer func() { v = recover() }()
	f()
	return nil
}

// A panic in the ReplayDLQ rewrite callback, after the store read the DLQ
// inside its write transaction, rolls the transaction back: the database
// is unchanged and the single writer connection is free for the next
// write. Before F-047 the transaction stayed open and the next write
// waited for the connection forever.
func TestPanicInWriteRollsBack(t *testing.T) {
	s, db := rollbackFixture(t)
	before := snapshotDB(t, db)
	calls := 0
	v := recoverPanic(func() {
		_, _ = s.ReplayDLQ(context.Background(), "t.dlq", "t", 3, time.UnixMilli(5), func(m broker.Message) broker.NewMessage {
			calls++
			if calls == 2 {
				panic("rewrite failed")
			}
			return broker.NewMessage{Payload: m.Payload}
		})
	})
	if v != "rewrite failed" || calls != 2 {
		t.Fatalf("ReplayDLQ panicked with %v after %d rewrites, want the rewrite's panic on the second", v, calls)
	}
	sameDB(t, "a panicking ReplayDLQ", before, snapshotDB(t, db))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	offs, err := s.Append(ctx, "t", []broker.NewMessage{{Payload: []byte("after")}}, time.UnixMilli(6))
	if err != nil || len(offs) != 1 || offs[0] != 5 {
		t.Fatalf("Append after the panic = %v, %v; want [5] (writer connection free)", offs, err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close after the panic: %v", err)
	}
}

// A panic inside a read transaction returns its connection to the pool:
// with one reader, later reads still run.
func TestPanicInReadReleasesReader(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, t.TempDir(), Options{Logger: quiet, MaxReaders: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	for i := range 3 {
		// A short timeout per read: if a panic kept the only reader, the
		// next read fails on its ctx instead of hanging the test.
		rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		var rerr error
		v := recoverPanic(func() {
			rerr = s.read(rctx, func(tx *sql.Tx) error {
				var n int
				if err := tx.QueryRowContext(rctx, `SELECT count(*) FROM topics`).Scan(&n); err != nil {
					return err
				}
				panic(fmt.Sprint("read panic ", i))
			})
		})
		cancel()
		if v != fmt.Sprint("read panic ", i) {
			t.Fatalf("read %d panicked with %v (read error %v), want its own panic: the reader wasn't released", i, v, rerr)
		}
	}
	rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := s.ListTopics(rctx); err != nil {
		t.Fatalf("ListTopics after panicking reads = %v, want the reader back in the pool", err)
	}
}

// --- F-048: Close waits for running calls ---

// waitUnavailable polls until a new call on s fails with ErrUnavailable,
// which it does as soon as Close has begun.
func waitUnavailable(t *testing.T, s *Store) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, err := s.ListTopics(context.Background())
		if errors.Is(err, broker.ErrUnavailable) {
			return
		}
		if err != nil {
			t.Fatalf("ListTopics while closing = %v, want nil or ErrUnavailable", err)
		}
		if time.Now().After(deadline) {
			t.Fatal("Close never began refusing new calls")
		}
		time.Sleep(time.Millisecond)
	}
}

// Close waits for a write that is running: it doesn't close the pools or
// release goi.lock under it, the write commits, and calls that start
// after Close began fail with ErrUnavailable. Before F-048 Close released
// the lock at once and the running call failed with "sql: database is
// closed".
func TestCloseWaitsForRunningWrite(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, dir, Options{Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	writeErr := make(chan error, 1)
	go func() {
		writeErr <- s.write(ctx, func(tx *sql.Tx) error {
			close(started)
			<-release
			_, err := tx.ExecContext(ctx, `INSERT INTO topics (name, created_at, max_age_ms, max_messages, ack_wait_ms, max_deliver, next_offset) VALUES ('late', 1, 0, 0, 1000, 0, 1)`)
			return err
		})
	}()
	<-started
	closeErr := make(chan error, 1)
	go func() { closeErr <- s.Close() }()
	waitUnavailable(t, s)

	select {
	case err := <-closeErr:
		t.Fatalf("Close returned (%v) while a write was running", err)
	default:
	}
	if l, err := acquireLock(filepath.Join(dir, LockFileName)); !errors.Is(err, ErrDataDirInUse) {
		if err == nil {
			_ = l.Release()
		}
		t.Fatalf("goi.lock while Close waits = %v, want still held (ErrDataDirInUse)", err)
	}
	if err := s.write(ctx, func(*sql.Tx) error { return nil }); !errors.Is(err, broker.ErrUnavailable) {
		t.Fatalf("write after Close began = %v, want ErrUnavailable", err)
	}

	close(release)
	if err := <-writeErr; err != nil {
		t.Fatalf("running write = %v, want it to commit", err)
	}
	if err := <-closeErr; err != nil {
		t.Fatalf("Close = %v", err)
	}
	r := openT(t, dir) // the lock is free again
	if _, err := r.GetTopic(ctx, "late"); err != nil {
		t.Fatalf("topic written while Close waited: %v", err)
	}
}

// Under load, Close turns every later call into ErrUnavailable: no call
// sees the closed pools' "sql: database is closed".
func TestCloseUnderLoadOnlyUnavailable(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, t.TempDir(), Options{Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateTopic(ctx, "t", broker.TopicSettings{AckWait: time.Second}, time.UnixMilli(1)); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	ready := make(chan struct{}, 16)
	for i := range 16 {
		wg.Go(func() {
			first := true
			for {
				var err error
				if i%2 == 0 {
					_, err = s.Append(ctx, "t", []broker.NewMessage{{Payload: []byte("x")}}, time.UnixMilli(2))
				} else {
					_, err = s.ReadRange(ctx, "t", 0, 10, 0)
				}
				if first {
					ready <- struct{}{}
					first = false
				}
				if err != nil {
					errs <- err
					return
				}
			}
		})
	}
	for range 16 {
		<-ready
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close under load: %v", err)
	}
	wg.Wait()
	close(errs)
	n := 0
	for err := range errs {
		n++
		if !errors.Is(err, broker.ErrUnavailable) || strings.Contains(err.Error(), "database is closed") {
			t.Errorf("call after Close = %v, want ErrUnavailable", err)
		}
	}
	if n != 16 {
		t.Errorf("%d workers stopped with an error, want 16", n)
	}
}

// --- F-053: NoUpgrade leaves a previous-format file as it is ---

func TestNoUpgradeLeavesPreviousFormat(t *testing.T) {
	ctx := context.Background()
	for _, opts := range []Options{{NoUpgrade: true}, {NoUpgrade: true, NoCreate: true}} {
		t.Run(fmt.Sprintf("NoCreate=%v", opts.NoCreate), func(t *testing.T) {
			dir := formatOneDir(t)
			path := filepath.Join(dir, FileName)
			ran := false
			withFormat(t, 2, Migration{From: 1, Migrate: func(ctx context.Context, tx *sql.Tx) error {
				ran = true
				_, err := tx.ExecContext(ctx, "CREATE TABLE added_in_v2 (x INTEGER)")
				return err
			}})
			opts.Logger = quiet
			_, err := Open(ctx, dir, opts)
			if !errors.Is(err, ErrNeedsUpgrade) || errors.Is(err, ErrIncompatibleStore) {
				t.Fatalf("Open = %v, want ErrNeedsUpgrade", err)
			}
			for _, w := range []string{"needs upgrade", "storage format 1", "format 2"} {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err, w)
				}
			}
			if ran {
				t.Error("the migration ran")
			}
			db := rawDB(t, path)
			if v := pragmaInt(t, db, "user_version"); v != 1 {
				t.Errorf("user_version = %d, want 1 (untouched)", v)
			}
			var n int
			if err := db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE name = 'added_in_v2'`).Scan(&n); err != nil || n != 0 {
				t.Errorf("added_in_v2 tables = %d, %v; want none", n, err)
			}
			db.Close()
			// The lock is released after the refusal, and a normal Open
			// still upgrades the file.
			s, err := Open(ctx, dir, Options{Logger: quiet})
			if err != nil || !ran {
				t.Fatalf("normal Open after the refusal = %v (migration ran %v)", err, ran)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// NoUpgrade with NoCreate is a read-only probe: the probe connection is
// query_only, so it can't write even by mistake, and a current-format
// file opens normally.
func TestNoUpgradeProbeIsReadOnly(t *testing.T) {
	ctx := context.Background()
	dsn := probeDSN("/x/goi.db", true)
	if !strings.Contains(dsn, "query_only") || strings.Contains(dsn, "_txlock") {
		t.Errorf("read-only probe DSN %q: want query_only and a deferred transaction", dsn)
	}
	if dsn := probeDSN("/x/goi.db", false); strings.Contains(dsn, "query_only") || !strings.Contains(dsn, "_txlock=immediate") {
		t.Errorf("probe DSN %q: want an immediate transaction", dsn)
	}
	dir := formatOneDir(t)
	s, err := Open(ctx, dir, Options{Logger: quiet, NoCreate: true, NoUpgrade: true})
	if err != nil {
		t.Fatalf("Open of a current-format file with NoUpgrade = %v", err)
	}
	if _, err := s.GetTopic(ctx, "t"); err != nil {
		t.Errorf("data: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// An empty file with both options is ErrNoDatabase and stays empty.
	empty := t.TempDir()
	db := rawDB(t, filepath.Join(empty, FileName))
	exec(t, db, "PRAGMA user_version = 0")
	if _, err := Open(ctx, empty, Options{Logger: quiet, NoCreate: true, NoUpgrade: true}); !errors.Is(err, ErrNoDatabase) {
		t.Fatalf("Open of an empty file = %v, want ErrNoDatabase", err)
	}
}

// --- F-054: a half-initialised file ---

// A file with goi's application_id but no schema and no format version
// (user_version 0) can't come from goi, which writes all three in one
// transaction. It is incompatible, not a new database, and stays as it
// was.
func TestFormatHalfInitialised(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, FileName)
	db := rawDB(t, path)
	exec(t, db, fmt.Sprintf("PRAGMA application_id = %d", ApplicationID))
	for _, opts := range []Options{{}, {NoCreate: true, NoUpgrade: true}} {
		opts.Logger = quiet
		_, err := Open(ctx, dir, opts)
		if !errors.Is(err, ErrIncompatibleStore) || !strings.Contains(err.Error(), "storage format 0") {
			t.Fatalf("Open(%+v) = %v, want ErrIncompatibleStore naming format 0", opts, err)
		}
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM sqlite_schema").Scan(&n); err != nil || n != 0 {
		t.Errorf("schema objects = %d, %v; want none (untouched)", n, err)
	}
	if v := pragmaInt(t, db, "user_version"); v != 0 {
		t.Errorf("user_version = %d, want 0", v)
	}
}

// --- F-051: the count cap's bound ---

// countCapStore returns a store with topic t holding offsets 1..n.
func countCapStore(t *testing.T, n int) (*Store, *sql.DB) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	s := openT(t, dir)
	if _, err := s.CreateTopic(ctx, "t", broker.TopicSettings{AckWait: time.Second}, time.UnixMilli(1)); err != nil {
		t.Fatal(err)
	}
	msgs := make([]broker.NewMessage, n)
	for i := range msgs {
		msgs[i] = broker.NewMessage{Payload: []byte{byte('a' + i)}}
	}
	if _, err := s.Append(ctx, "t", msgs, time.UnixMilli(1)); err != nil {
		t.Fatal(err)
	}
	return s, rawDB(t, filepath.Join(dir, FileName))
}

func storedOffsets(t *testing.T, s *Store) []int64 {
	t.Helper()
	msgs, err := s.ReadRange(context.Background(), "t", 0, 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]int64, len(msgs))
	for i, m := range msgs {
		out[i] = m.Offset
	}
	return out
}

func TestCountCapBound(t *testing.T) {
	ctx := context.Background()
	t.Run("within the cap by the bound deletes nothing", func(t *testing.T) {
		s, _ := countCapStore(t, 4)
		r, err := s.ApplyRetention(ctx, "t", time.Time{}, 4)
		if err != nil || r.DeletedMessages != 0 {
			t.Fatalf("ApplyRetention = %+v, %v", r, err)
		}
		if got := storedOffsets(t, s); fmt.Sprint(got) != "[1 2 3 4]" {
			t.Errorf("offsets = %v", got)
		}
	})
	t.Run("over the cap keeps the newest", func(t *testing.T) {
		s, _ := countCapStore(t, 6)
		r, err := s.ApplyRetention(ctx, "t", time.Time{}, 2)
		if err != nil || r.DeletedMessages != 4 {
			t.Fatalf("ApplyRetention = %+v, %v", r, err)
		}
		if got := storedOffsets(t, s); fmt.Sprint(got) != "[5 6]" {
			t.Errorf("offsets = %v", got)
		}
	})
	// A gap makes the bound larger than the count: the exact query
	// decides, and a topic within its cap keeps every message.
	t.Run("gap within the cap", func(t *testing.T) {
		s, db := countCapStore(t, 4)
		exec(t, db, `DELETE FROM messages WHERE "offset" = 2`)
		r, err := s.ApplyRetention(ctx, "t", time.Time{}, 3)
		if err != nil || r.DeletedMessages != 0 {
			t.Fatalf("ApplyRetention = %+v, %v", r, err)
		}
		if got := storedOffsets(t, s); fmt.Sprint(got) != "[1 3 4]" {
			t.Errorf("offsets = %v", got)
		}
	})
	t.Run("gap over the cap", func(t *testing.T) {
		s, db := countCapStore(t, 5)
		exec(t, db, `DELETE FROM messages WHERE "offset" = 3`)
		r, err := s.ApplyRetention(ctx, "t", time.Time{}, 2)
		if err != nil || r.DeletedMessages != 2 {
			t.Fatalf("ApplyRetention = %+v, %v", r, err)
		}
		if got := storedOffsets(t, s); fmt.Sprint(got) != "[4 5]" {
			t.Errorf("offsets = %v", got)
		}
	})
	t.Run("empty topic", func(t *testing.T) {
		s, _ := countCapStore(t, 3)
		if err := s.PurgeTopic(ctx, "t"); err != nil {
			t.Fatal(err)
		}
		r, err := s.ApplyRetention(ctx, "t", time.Time{}, 1)
		if err != nil || r.DeletedMessages != 0 {
			t.Fatalf("ApplyRetention = %+v, %v", r, err)
		}
	})
}

// Counts reads the first offset by key and skips the scan for an empty
// topic; with messages (gaps included) it reports exact totals.
func TestCountsFirstOffsetAndEmpty(t *testing.T) {
	ctx := context.Background()
	s, db := countCapStore(t, 4)
	exec(t, db, `DELETE FROM messages WHERE "offset" IN (1, 3)`)
	c, err := s.Counts(ctx, "t")
	if err != nil || c != (broker.TopicCounts{FirstOffset: 2, NextOffset: 5, Count: 2, Bytes: 2}) {
		t.Fatalf("Counts with gaps = %+v, %v", c, err)
	}
	if err := s.PurgeTopic(ctx, "t"); err != nil {
		t.Fatal(err)
	}
	c, err = s.Counts(ctx, "t")
	if err != nil || c != (broker.TopicCounts{NextOffset: 5}) {
		t.Fatalf("Counts of an empty topic = %+v, %v; want only next offset 5", c, err)
	}
	if _, err := s.Counts(ctx, "missing"); !errors.Is(err, broker.ErrNotFound) {
		t.Fatalf("Counts of a missing topic = %v", err)
	}
}
