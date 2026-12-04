// Package sqlite is the default broker.Store: one SQLite file,
// <ROOT_DIR>/goi.db, on the pure-Go driver modernc.org/sqlite (spec §5.2,
// plan D2), so CGO_ENABLED=0 builds work.
//
// Every connection gets the pragmas of spec §5.2 from the DSN, so they
// apply to each pooled connection, not just the first: journal_mode(WAL),
// foreign_keys(1), busy_timeout(5000) and synchronous(FULL). Writes go
// through a dedicated pool of one connection, which serializes them; each
// Store method that changes state is one transaction on it. Reads use a
// separate pool of read-only connections and run in read transactions, so
// a read sees one committed state.
//
// Open takes the data-directory lock goi.lock (R-30) and checks the file's
// application_id and user_version (FormatVersion) before it uses the file
// (R-29); see format.go. Compatibility fixtures of released formats live in
// testdata/compat, written by ./compatgen.
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/hop-/goi/internal/broker"

	// Registers the "sqlite" database/sql driver.
	_ "modernc.org/sqlite"
)

// FileName is the database file in the data directory.
const FileName = "goi.db"

// pragmas are applied to every connection through the DSN (spec §5.2).
var pragmas = []string{
	"journal_mode(WAL)",
	"foreign_keys(1)",
	"busy_timeout(5000)",
	"synchronous(FULL)",
}

// Options configure Open.
type Options struct {
	// Logger receives the store's notices; nil means slog.Default().
	Logger *slog.Logger
	// MaxReaders bounds the read pool; 0 means max(4, GOMAXPROCS).
	MaxReaders int
	// NoCreate makes Open fail with ErrNoDatabase, creating nothing, when
	// the directory has no goi database (the offline utils commands).
	NoCreate bool
}

// Store is a broker.Store backed by SQLite. It is safe for concurrent use.
type Store struct {
	path    string
	log     *slog.Logger
	lock    *dirLock
	writer  *sql.DB // one connection: serializes writes
	readers *sql.DB // read-only connections

	closed    atomic.Bool
	closeOnce sync.Once
	closeErr  error
}

var _ broker.Store = (*Store)(nil)

// dsn returns the connection string for path. Writers begin their
// transactions with BEGIN IMMEDIATE; readers are query_only.
func dsn(path string, readOnly bool) string {
	q := url.Values{}
	for _, p := range pragmas {
		q.Add("_pragma", p)
	}
	if readOnly {
		q.Add("_pragma", "query_only(1)")
	} else {
		q.Set("_txlock", "immediate")
	}
	// A plain file name, not a "file:" URI: the driver cuts the query off
	// and SQLite opens the path as is.
	return path + "?" + q.Encode()
}

// Open opens the store in dir, whose database file is dir/goi.db. It
// takes the data-directory lock dir/goi.lock (ErrDataDirInUse while
// another process or Store holds it, R-30), then checks the file's format
// (R-29): a new or empty file is created, the current format opens, the
// previous one is migrated, and anything else fails with
// ErrIncompatibleStore. The lock is held until Close.
func Open(ctx context.Context, dir string, opts Options) (_ *Store, err error) {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.MaxReaders <= 0 {
		opts.MaxReaders = max(4, runtime.GOMAXPROCS(0))
	}
	path := filepath.Join(dir, FileName)
	if strings.ContainsRune(path, '?') {
		return nil, fmt.Errorf("data directory %s: a path with '?' is not supported", dir)
	}
	if opts.NoCreate {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w in %s", ErrNoDatabase, dir)
		} else if err != nil {
			return nil, fmt.Errorf("opening %s: %w", path, err)
		}
	} else if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("creating data directory %s: %w", dir, err)
	}

	lock, err := acquireLock(filepath.Join(dir, LockFileName))
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, lock.Release())
		}
	}()
	if lock.unsupported {
		opts.Logger.Warn("data-directory locking is not supported on "+runtime.GOOS+"; never run two goi processes on one data directory", "dir", dir)
	}
	if err := checkFormat(ctx, path, opts.NoCreate, opts.Logger); err != nil {
		return nil, err
	}
	s := &Store{path: path, log: opts.Logger, lock: lock}

	w, err := sql.Open("sqlite", dsn(path, false))
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", path, err)
	}
	w.SetMaxOpenConns(1)
	w.SetMaxIdleConns(1)
	w.SetConnMaxLifetime(0)
	w.SetConnMaxIdleTime(0)
	// Connecting the writer switches the file to WAL before any reader
	// connects.
	if err := w.PingContext(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("opening %s: %w", path, err), w.Close())
	}
	r, err := sql.Open("sqlite", dsn(path, true))
	if err != nil {
		return nil, errors.Join(fmt.Errorf("opening %s: %w", path, err), w.Close())
	}
	r.SetMaxOpenConns(opts.MaxReaders)
	r.SetMaxIdleConns(opts.MaxReaders)
	if err := r.PingContext(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("opening %s: %w", path, err), r.Close(), w.Close())
	}
	s.writer, s.readers = w, r
	return s, nil
}

// Path returns the database file's path.
func (s *Store) Path() string { return s.path }

// Close closes both pools, then releases the data-directory lock. Later
// calls return the first call's result; other methods fail with
// broker.ErrUnavailable after Close.
func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		err := errors.Join(s.readers.Close(), s.writer.Close())
		if err != nil {
			err = fmt.Errorf("closing %s: %w", s.path, err)
		}
		s.closeErr = errors.Join(err, s.lock.Release())
	})
	return s.closeErr
}

func (s *Store) check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.closed.Load() {
		return fmt.Errorf("sqlite store: %w: closed", broker.ErrUnavailable)
	}
	return nil
}

// write runs fn in one write transaction and commits it; an error from fn
// rolls everything back.
func (s *Store) write(ctx context.Context, fn func(tx *sql.Tx) error) error {
	if err := s.check(ctx); err != nil {
		return err
	}
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite store: begin: %w", err)
	}
	if err := fn(tx); err != nil {
		if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
			return errors.Join(err, fmt.Errorf("sqlite store: rollback: %w", rerr))
		}
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite store: commit: %w", err)
	}
	return nil
}

// read runs fn in one read-only transaction on the read pool.
func (s *Store) read(ctx context.Context, fn func(tx *sql.Tx) error) error {
	if err := s.check(ctx); err != nil {
		return err
	}
	tx, err := s.readers.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("sqlite store: begin read: %w", err)
	}
	// A read transaction has nothing to commit; Rollback ends it. Its
	// error matters only when fn succeeded.
	err = fn(tx)
	if rerr := tx.Rollback(); err == nil && rerr != nil && !errors.Is(rerr, sql.ErrTxDone) {
		err = fmt.Errorf("sqlite store: end read: %w", rerr)
	}
	return err
}
