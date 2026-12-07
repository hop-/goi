package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/testutil/fakeclock"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func openT(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(context.Background(), dir, Options{Logger: quiet})
	if err != nil {
		t.Fatalf("Open(%s): %v", dir, err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return s
}

// rawDB opens path with no goi pragmas, for preparing and inspecting files.
func rawDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func exec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func pragmaInt(t *testing.T, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, name string) int64 {
	t.Helper()
	var v int64
	if err := q.QueryRowContext(context.Background(), "PRAGMA "+name).Scan(&v); err != nil {
		t.Fatalf("PRAGMA %s: %v", name, err)
	}
	return v
}

// AC-16: the spec §5.2 pragmas apply to every pooled connection, not only
// the first, and readers are query_only.
func TestPragmasOnEveryConnection(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, t.TempDir(), Options{Logger: quiet, MaxReaders: 3})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	check := func(name string, c *sql.Conn, queryOnly int64) {
		t.Helper()
		var mode string
		if err := c.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
			t.Errorf("%s journal_mode = %q, %v; want wal", name, mode, err)
		}
		for pragma, want := range map[string]int64{"foreign_keys": 1, "busy_timeout": 5000, "synchronous": 2, "query_only": queryOnly} {
			if got := pragmaInt(t, c, pragma); got != want {
				t.Errorf("%s %s = %d, want %d", name, pragma, got, want)
			}
		}
	}
	// Hold every reader at once, so each is a separate pooled connection.
	var readers []*sql.Conn
	for i := range 3 {
		c, err := s.readers.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		readers = append(readers, c)
		check(fmt.Sprintf("reader %d", i), c, 1)
	}
	for _, c := range readers {
		c.Close()
	}
	if open := s.readers.Stats().OpenConnections; open != 3 {
		t.Errorf("reader pool has %d connections, want 3", open)
	}
	w, err := s.writer.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	check("writer", w, 0)
	w.Close()
}

// AC-16: one writer connection serializes writes; reads use their own pool
// and are not blocked by an open write transaction.
func TestSingleWriterSeparateReaders(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, t.TempDir(), Options{Logger: quiet, MaxReaders: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := s.writer.Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("writer MaxOpenConnections = %d, want 1", got)
	}
	if got := s.readers.Stats().MaxOpenConnections; got != 2 {
		t.Fatalf("reader MaxOpenConnections = %d, want 2", got)
	}
	if _, err := s.CreateTopic(ctx, "t", broker.TopicSettings{AckWait: time.Second}, time.UnixMilli(1)); err != nil {
		t.Fatal(err)
	}

	// Hold the writer: a second write waits, a read does not.
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetTopic(ctx, "t"); err != nil {
		t.Fatalf("read during a write transaction: %v", err)
	}
	wctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	_, err = s.Append(wctx, "t", []broker.NewMessage{{Payload: []byte("x")}}, time.UnixMilli(1))
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Append while the writer is held: %v, want a deadline error", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	// Concurrent appends through the one writer stay gapless.
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 25 {
				if _, err := s.Append(ctx, "t", []broker.NewMessage{{Payload: []byte("y")}}, time.UnixMilli(1)); err != nil {
					t.Errorf("Append: %v", err)
				}
			}
		})
	}
	wg.Wait()
	c, err := s.Counts(ctx, "t")
	if err != nil || c.Count != 100 || c.NextOffset != 101 || c.FirstOffset != 1 {
		t.Fatalf("Counts = %+v, %v", c, err)
	}
}

// ReadMessages batches its IN lists; more offsets than one chunk still
// come back complete and in order.
func TestReadMessagesChunks(t *testing.T) {
	ctx := context.Background()
	s := openT(t, t.TempDir())
	if _, err := s.CreateTopic(ctx, "t", broker.TopicSettings{AckWait: time.Second}, time.UnixMilli(1)); err != nil {
		t.Fatal(err)
	}
	n := readMessagesChunk*2 + 7
	msgs := make([]broker.NewMessage, n)
	offsets := make([]int64, 0, n)
	for i := range msgs {
		msgs[i] = broker.NewMessage{Payload: []byte{byte(i)}}
		offsets = append(offsets, int64(n-i)) // descending
	}
	if _, err := s.Append(ctx, "t", msgs, time.UnixMilli(1)); err != nil {
		t.Fatal(err)
	}
	got, err := s.ReadMessages(ctx, "t", offsets)
	if err != nil || len(got) != n {
		t.Fatalf("ReadMessages = %d messages, %v; want %d", len(got), err, n)
	}
	for i, m := range got {
		if m.Offset != int64(i+1) {
			t.Fatalf("message %d has offset %d", i, m.Offset)
		}
	}
}

// --- format check (R-29) ---

// withFormat raises the current format to v for one test, with migs as
// the registered migrations.
func withFormat(t *testing.T, v int, migs ...Migration) {
	t.Helper()
	old := buildFormat
	buildFormat = Format{Version: v, Migrations: migs}
	t.Cleanup(func() { buildFormat = old })
}

func TestFormatNewFileIsMarked(t *testing.T) {
	for _, name := range []string{"missing", "empty file"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if name == "empty file" {
				if err := os.WriteFile(filepath.Join(dir, FileName), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			s, err := Open(context.Background(), dir, Options{Logger: quiet})
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			db := rawDB(t, filepath.Join(dir, FileName))
			if got := pragmaInt(t, db, "application_id"); got != int64(ApplicationID) {
				t.Errorf("application_id = %#x, want %#x", got, ApplicationID)
			}
			if got := pragmaInt(t, db, "user_version"); got != FormatVersion {
				t.Errorf("user_version = %d, want %d", got, FormatVersion)
			}
			var tables int
			if err := db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name IN ('topics','messages','groups','pending')`).Scan(&tables); err != nil || tables != 4 {
				t.Errorf("tables = %d, %v; want 4", tables, err)
			}
		})
	}
}

func TestFormatCurrentReopensWithData(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, dir, Options{Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateTopic(ctx, "t", broker.TopicSettings{AckWait: time.Second}, time.UnixMilli(1)); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openT(t, dir)
	if _, err := s.GetTopic(ctx, "t"); err != nil {
		t.Fatalf("topic after reopen: %v", err)
	}
}

func TestFormatIncompatible(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name    string
		prepare func(t *testing.T, path string)
		want    []string
	}{
		{"newer", func(t *testing.T, path string) {
			exec(t, rawDB(t, path), fmt.Sprintf("PRAGMA user_version = %d", FormatVersion+1))
		}, []string{"created by a newer goi", "upgrade goi", fmt.Sprintf("storage format %d", FormatVersion+1)}},
		{"older without a migration", func(t *testing.T, path string) {
			exec(t, rawDB(t, path), "PRAGMA user_version = 0")
		}, []string{"storage format 0", "cannot upgrade"}},
		{"foreign application_id", func(t *testing.T, path string) {
			exec(t, rawDB(t, path), "PRAGMA application_id = 42")
		}, []string{"not a goi database"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			s, err := Open(ctx, dir, Options{Logger: quiet})
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			tc.prepare(t, filepath.Join(dir, FileName))
			_, err = Open(ctx, dir, Options{Logger: quiet})
			if !errors.Is(err, ErrIncompatibleStore) {
				t.Fatalf("Open = %v, want ErrIncompatibleStore", err)
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q lacks %q", err, w)
				}
			}
			// A failed Open releases the lock.
			l, err := acquireLock(filepath.Join(dir, LockFileName))
			if err != nil {
				t.Fatalf("lock after a failed Open: %v", err)
			}
			if err := l.Release(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A file that isn't goi's is reported and left as it was: no tables, no
// marks, and its journal mode isn't switched to WAL.
func TestFormatForeignFilesUntouched(t *testing.T) {
	ctx := context.Background()
	t.Run("foreign sqlite", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, FileName)
		db := rawDB(t, path)
		exec(t, db, "CREATE TABLE notes (body TEXT)")
		_, err := Open(ctx, dir, Options{Logger: quiet})
		if !errors.Is(err, ErrIncompatibleStore) || !strings.Contains(err.Error(), "not a goi database") {
			t.Fatalf("Open = %v", err)
		}
		var mode string
		if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "delete" {
			t.Errorf("journal_mode = %q, %v; want delete (unchanged)", mode, err)
		}
		if got := pragmaInt(t, db, "application_id"); got != 0 {
			t.Errorf("application_id = %d, want 0 (unchanged)", got)
		}
		var n int
		if err := db.QueryRow("SELECT count(*) FROM sqlite_schema").Scan(&n); err != nil || n != 1 {
			t.Errorf("schema objects = %d, %v; want 1", n, err)
		}
	})
	t.Run("not sqlite", func(t *testing.T) {
		dir := t.TempDir()
		junk := []byte(strings.Repeat("this is not a database file. ", 20))
		path := filepath.Join(dir, FileName)
		if err := os.WriteFile(path, junk, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Open(ctx, dir, Options{Logger: quiet})
		if !errors.Is(err, ErrIncompatibleStore) || !strings.Contains(err.Error(), "not a goi database") {
			t.Fatalf("Open = %v", err)
		}
		if got, _ := os.ReadFile(path); string(got) != string(junk) {
			t.Error("the file was changed")
		}
	})
}

// formatOneDir returns a new data directory holding a pristine format-1
// database with topic t, so each format test starts from its own file.
func formatOneDir(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, dir, Options{Logger: quiet}) // format 1
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateTopic(ctx, "t", broker.TopicSettings{AckWait: time.Second}, time.UnixMilli(1)); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return dir
}

// R-29: the previous format with a registered migration is upgraded in one
// transaction, user_version last, and logged. Each subtest works on its
// own pristine format-1 file (F-054), so they don't depend on order.
func TestFormatMigration(t *testing.T) {
	ctx := context.Background()

	t.Run("failing migration changes nothing", func(t *testing.T) {
		dir := formatOneDir(t)
		path := filepath.Join(dir, FileName)
		withFormat(t, 2, Migration{From: 1, Migrate: func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, "CREATE TABLE half_done (x INTEGER)"); err != nil {
				return err
			}
			return errors.New("boom")
		}})
		_, err := Open(ctx, dir, Options{Logger: quiet})
		if err == nil || !strings.Contains(err.Error(), "boom") || !strings.Contains(err.Error(), "from storage format 1 to 2") {
			t.Fatalf("Open = %v", err)
		}
		db := rawDB(t, path)
		if v := pragmaInt(t, db, "user_version"); v != 1 {
			t.Errorf("user_version = %d, want 1", v)
		}
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE name = 'half_done'`).Scan(&n); err != nil || n != 0 {
			t.Errorf("half_done tables = %d, %v; want rolled back", n, err)
		}
		db.Close()
	})

	t.Run("migrates to the current format", func(t *testing.T) {
		dir := formatOneDir(t)
		path := filepath.Join(dir, FileName)
		var sawVersion int64 = -1
		withFormat(t, 2, Migration{From: 1, Migrate: func(ctx context.Context, tx *sql.Tx) error {
			// user_version is set after the migration.
			if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&sawVersion); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, "CREATE TABLE added_in_v2 (x INTEGER) STRICT")
			return err
		}})
		var logs strings.Builder
		var mu sync.Mutex
		log := slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
			mu.Lock()
			defer mu.Unlock()
			return logs.Write(p)
		}), nil))
		s, err := Open(ctx, dir, Options{Logger: log})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := s.GetTopic(ctx, "t"); err != nil {
			t.Errorf("data after migration: %v", err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if sawVersion != 1 {
			t.Errorf("user_version during the migration = %d, want 1", sawVersion)
		}
		db := rawDB(t, path)
		if v := pragmaInt(t, db, "user_version"); v != 2 {
			t.Errorf("user_version = %d, want 2", v)
		}
		mu.Lock()
		if !strings.Contains(logs.String(), "upgraded the storage format") || !strings.Contains(logs.String(), "level=INFO") {
			t.Errorf("log = %q", logs.String())
		}
		mu.Unlock()
		db.Close()
	})

	t.Run("two versions behind is too old", func(t *testing.T) {
		dir := formatOneDir(t)
		path := filepath.Join(dir, FileName)
		withFormat(t, 3, Migration{From: 1, Migrate: func(context.Context, *sql.Tx) error { return nil }})
		exec(t, rawDB(t, path), "PRAGMA user_version = 1")
		_, err := Open(ctx, dir, Options{Logger: quiet})
		if !errors.Is(err, ErrIncompatibleStore) || !strings.Contains(err.Error(), "storage format 1") {
			t.Fatalf("Open = %v", err)
		}
	})
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// --- lock (R-30) and NoCreate ---

func TestLock(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, dir, Options{Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	_, err = Open(ctx, dir, Options{Logger: quiet})
	if !errors.Is(err, ErrDataDirInUse) || !strings.Contains(err.Error(), "data directory is in use by another goi process") {
		t.Fatalf("second Open = %v, want ErrDataDirInUse", err)
	}
	if _, err := Open(ctx, dir, Options{Logger: quiet, NoCreate: true}); !errors.Is(err, ErrDataDirInUse) {
		t.Fatalf("NoCreate Open while held = %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	openT(t, dir) // free again after Close
}

func TestNoCreate(t *testing.T) {
	ctx := context.Background()
	t.Run("missing directory", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "nope")
		_, err := Open(ctx, dir, Options{Logger: quiet, NoCreate: true})
		if !errors.Is(err, ErrNoDatabase) {
			t.Fatalf("Open = %v, want ErrNoDatabase", err)
		}
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("directory created: %v", err)
		}
	})
	t.Run("empty file", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, FileName)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Open(ctx, dir, Options{Logger: quiet, NoCreate: true})
		if !errors.Is(err, ErrNoDatabase) {
			t.Fatalf("Open = %v, want ErrNoDatabase", err)
		}
		if fi, err := os.Stat(path); err != nil || fi.Size() != 0 {
			t.Errorf("file changed: %v, %v", fi, err)
		}
	})
	t.Run("existing database", func(t *testing.T) {
		dir := t.TempDir()
		s, err := Open(ctx, dir, Options{Logger: quiet})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		s, err = Open(ctx, dir, Options{Logger: quiet, NoCreate: true})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestOpenRejectsQuestionMark(t *testing.T) {
	_, err := Open(context.Background(), filepath.Join(t.TempDir(), "a?b"), Options{Logger: quiet})
	if err == nil || !strings.Contains(err.Error(), "'?'") {
		t.Fatalf("Open = %v", err)
	}
}

func TestCloseIdempotentThenUnavailable(t *testing.T) {
	s, err := Open(context.Background(), t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := s.ListTopics(context.Background()); !errors.Is(err, broker.ErrUnavailable) {
		t.Fatalf("ListTopics after Close = %v, want ErrUnavailable", err)
	}
	if err := s.DeleteTopic(context.Background(), "t"); !errors.Is(err, broker.ErrUnavailable) {
		t.Fatalf("DeleteTopic after Close = %v, want ErrUnavailable", err)
	}
}

// --- durability (R-12, AC-17) ---

func newBroker(t *testing.T, s broker.Store, clock broker.Clock) *broker.Broker {
	t.Helper()
	opts := broker.DefaultOptions()
	opts.Logger = quiet
	b, err := broker.New(s, clock, nil, opts)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// R-12: published, delivered and acked state survives a close and reopen,
// and an in-flight message whose deadline passed while the store was
// closed is redelivered.
func TestR12CloseReopenKeepsState(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	clock := fakeclock.New(time.UnixMilli(1_760_000_000_000))
	s, err := Open(ctx, dir, Options{Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	b := newBroker(t, s, clock)
	if _, err := b.CreateTopic(ctx, "orders", broker.SettingsUpdate{AckWait: ptr(10 * time.Second)}); err != nil {
		t.Fatal(err)
	}
	offs, err := b.Publish(ctx, "orders", []broker.NewMessage{
		{Payload: []byte("a"), Headers: map[string]string{"k": "v"}}, {Payload: []byte("b")}, {Payload: []byte("c")}, {Payload: []byte("d")},
	})
	if err != nil || len(offs) != 4 {
		t.Fatalf("Publish = %v, %v", offs, err)
	}
	ds, err := b.Fetch(ctx, broker.FetchRequest{Topic: "orders", Group: "g", Max: 3})
	if err != nil || len(ds) != 3 {
		t.Fatalf("Fetch = %d, %v", len(ds), err)
	}
	if res, err := b.Ack(ctx, "orders", "g", broker.AnyAttempt(1)); err != nil || len(res.Acked) != 1 {
		t.Fatalf("Ack = %+v, %v", res, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	clock.Advance(11 * time.Second) // deadlines of 2 and 3 pass while closed
	s = openT(t, dir)
	g, err := s.GetGroup(ctx, "orders", "g")
	if err != nil || g.NextOffset != 4 || len(g.Pending) != 2 || g.Pending[2].DeliveryCount != 1 || g.Pending[3].DeliveryCount != 1 {
		t.Fatalf("group after reopen = %+v, %v", g, err)
	}
	b = newBroker(t, s, clock)
	ds, err = b.Fetch(ctx, broker.FetchRequest{Topic: "orders", Group: "g", Max: 10})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, d := range ds {
		got = append(got, fmt.Sprintf("%d/%d", d.Offset, d.DeliveryCount))
	}
	if strings.Join(got, " ") != "2/2 3/2 4/1" {
		t.Fatalf("deliveries after reopen = %v, want 2/2 3/2 4/1 (expired first, then new)", got)
	}
	msgs, err := s.ReadRange(ctx, "orders", 1, 10, 0)
	if err != nil || len(msgs) != 4 || msgs[0].Headers["k"] != "v" || string(msgs[3].Payload) != "d" {
		t.Fatalf("messages after reopen = %+v, %v", msgs, err)
	}
}

func ptr[T any](v T) *T { return &v }

// --- verify ---

func TestVerifyClean(t *testing.T) {
	ctx := context.Background()
	s := openT(t, t.TempDir())
	if _, err := s.CreateTopic(ctx, "t", broker.TopicSettings{AckWait: time.Second}, time.UnixMilli(1)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(ctx, "t", []broker.NewMessage{{Payload: []byte("a")}, {Payload: []byte("b")}}, time.UnixMilli(1)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetOrCreateGroup(ctx, "t", "g", broker.StartEarliest, time.UnixMilli(1)); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyGroupChange(ctx, broker.GroupChange{Topic: "t", Group: "g", NextOffset: 2,
		Set: map[int64]broker.PendingEntry{1: {DeliveryCount: 1, Deadline: time.UnixMilli(2)}}}); err != nil {
		t.Fatal(err)
	}
	r, err := s.Verify(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := VerifyReport{Path: s.Path(), FormatVersion: FormatVersion, OK: true, Topics: 1, Groups: 1, Messages: 2, Pending: 1}
	if r.OK != want.OK || r.Topics != 1 || r.Groups != 1 || r.Messages != 2 || r.Pending != 1 || len(r.Problems) != 0 || r.Path != want.Path {
		t.Fatalf("Verify = %+v, want %+v", r, want)
	}
	if n, err := s.FileBytes(); err != nil || n <= 0 {
		t.Fatalf("FileBytes = %d, %v", n, err)
	}
}

func TestVerifyFindsBrokenInvariants(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := openT(t, dir)
	if _, err := s.CreateTopic(ctx, "t", broker.TopicSettings{AckWait: time.Second}, time.UnixMilli(1)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(ctx, "t", []broker.NewMessage{{Payload: []byte("a")}}, time.UnixMilli(1)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetOrCreateGroup(ctx, "t", "g", broker.StartEarliest, time.UnixMilli(1)); err != nil {
		t.Fatal(err)
	}
	// Break each invariant behind the store's back, with foreign keys off.
	db := rawDB(t, filepath.Join(dir, FileName))
	exec(t, db, `UPDATE groups SET next_offset = 9`)                                                                 // > topic next 2
	exec(t, db, `INSERT INTO pending (group_id, "offset", delivery_count, deadline) SELECT id, 9, 1, 0 FROM groups`) // >= group next 9
	exec(t, db, `INSERT INTO messages (topic_id, "offset", published_at, payload, size) SELECT id, 5, 0, x'', 0 FROM topics`)
	exec(t, db, `INSERT INTO pending (group_id, "offset", delivery_count, deadline) VALUES (777, 1, 1, 0)`) // no such group
	r, err := s.Verify(ctx)
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(r.Problems, "\n")
	for _, want := range []string{
		`group "g" of topic "t": next offset 9 > topic next offset 2`,
		`group "g" of topic "t": pending offset 9 >= next offset 9`,
		`topic "t": message offset 5 >= next offset 2`,
		"foreign key: a pending row references a missing groups row",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("problems lack %q:\n%s", want, all)
		}
	}
	if r.OK {
		t.Error("OK = true with problems")
	}
}

func TestVerifyCapsProblems(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := openT(t, dir)
	db := rawDB(t, filepath.Join(dir, FileName))
	for i := range maxProblems + 5 {
		exec(t, db, `INSERT INTO pending (group_id, "offset", delivery_count, deadline) VALUES (?, 1, 1, 0)`, 1000+i)
	}
	r, err := s.Verify(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Problems) != maxProblems || r.Omitted != 5 || r.OK {
		t.Fatalf("problems %d, omitted %d, ok %v", len(r.Problems), r.Omitted, r.OK)
	}
}

func TestVerifyClosed(t *testing.T) {
	s, err := Open(context.Background(), t.TempDir(), Options{Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Verify(context.Background()); !errors.Is(err, broker.ErrUnavailable) {
		t.Fatalf("Verify after Close = %v", err)
	}
}

// --- headers ---

func TestHeadersRoundTrip(t *testing.T) {
	for _, h := range []map[string]string{nil, {}, {"a": "1", "": "empty key", "b": ""}} {
		b, err := encodeHeaders(h)
		if err != nil {
			t.Fatal(err)
		}
		if len(h) == 0 && b != nil {
			t.Errorf("encodeHeaders(%v) = %x, want nil", h, b)
		}
		got, err := decodeHeaders(b)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != len(h) {
			t.Errorf("round trip of %v = %v", h, got)
		}
		for k, v := range h {
			if got[k] != v {
				t.Errorf("round trip of %v = %v", h, got)
			}
		}
	}
	if _, err := decodeHeaders([]byte{0xff, 0xff, 0xff}); err == nil {
		t.Error("decodeHeaders(garbage): want an error")
	}
}

// A corrupt headers blob fails the read with an error instead of a panic
// or a silent empty map.
func TestCorruptHeadersFailRead(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := openT(t, dir)
	if _, err := s.CreateTopic(ctx, "t", broker.TopicSettings{AckWait: time.Second}, time.UnixMilli(1)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(ctx, "t", []broker.NewMessage{{Payload: []byte("a"), Headers: map[string]string{"k": "v"}}}, time.UnixMilli(1)); err != nil {
		t.Fatal(err)
	}
	exec(t, rawDB(t, filepath.Join(dir, FileName)), `UPDATE messages SET headers = x'ffffff'`)
	if _, err := s.ReadRange(ctx, "t", 1, 10, 0); err == nil || !strings.Contains(err.Error(), "decoding headers") {
		t.Fatalf("ReadRange = %v", err)
	}
	if _, err := s.ReadMessages(ctx, "t", []int64{1}); err == nil {
		t.Fatal("ReadMessages: want an error")
	}
}

// 019 F-029: Options.Format replaces this build's format for one Open, as
// other packages' tests use it: with NoUpgrade a file one format behind is
// ErrNeedsUpgrade and left as it is; without it the given migration runs
// and user_version becomes the given version. buildFormat is untouched.
func TestOptionsFormat(t *testing.T) {
	ctx := context.Background()
	next := func(ran *bool) *Format {
		return &Format{Version: FormatVersion + 1, Migrations: []Migration{{
			From:    FormatVersion,
			Migrate: func(context.Context, *sql.Tx) error { *ran = true; return nil },
		}}}
	}
	dir := t.TempDir()
	s, err := Open(ctx, dir, Options{Logger: quiet})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, FileName)

	var ran bool
	if _, err := Open(ctx, dir, Options{Logger: quiet, NoUpgrade: true, NoCreate: true, Format: next(&ran)}); !errors.Is(err, ErrNeedsUpgrade) {
		t.Fatalf("Open with NoUpgrade = %v, want ErrNeedsUpgrade", err)
	}
	if ran {
		t.Error("NoUpgrade ran the migration")
	}
	db := rawDB(t, path)
	if v := pragmaInt(t, db, "user_version"); v != FormatVersion {
		t.Errorf("user_version after the NoUpgrade open = %d, want %d", v, FormatVersion)
	}
	db.Close()

	s, err = Open(ctx, dir, Options{Logger: quiet, Format: next(&ran)})
	if err != nil {
		t.Fatalf("Open with the next format = %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if !ran {
		t.Error("the given migration didn't run")
	}
	db = rawDB(t, path)
	if v := pragmaInt(t, db, "user_version"); v != FormatVersion+1 {
		t.Errorf("user_version after the upgrade = %d, want %d", v, FormatVersion+1)
	}
	db.Close()
	if buildFormat.Version != FormatVersion {
		t.Errorf("buildFormat.Version = %d, want %d: Options.Format must not change it", buildFormat.Version, FormatVersion)
	}
	// This build's format now meets a newer file.
	if _, err := Open(ctx, dir, Options{Logger: quiet}); !errors.Is(err, ErrIncompatibleStore) {
		t.Errorf("Open of the upgraded file with this build's format = %v, want ErrIncompatibleStore", err)
	}
}
