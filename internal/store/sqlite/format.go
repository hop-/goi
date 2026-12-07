package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// FormatVersion is the storage format this build reads and writes, kept
// in PRAGMA user_version (R-29). Change it only with a migration from the
// previous version (buildFormat's Migrations) and a new compatibility fixture.
const FormatVersion = 1

// ApplicationID marks a goi database in PRAGMA application_id ("goi!").
const ApplicationID int32 = 0x676f6921

// ErrIncompatibleStore is returned by Open for a file this build can't use:
// not a goi database, written by a newer goi, or too old to upgrade (R-29).
var ErrIncompatibleStore = errors.New("incompatible goi database")

// ErrNeedsUpgrade is returned by Open with Options.NoUpgrade for a file of
// the previous storage format that a normal Open would upgrade; the file
// is left as it is.
var ErrNeedsUpgrade = errors.New("goi database needs upgrade")

// ErrNoDatabase is returned by Open with Options.NoCreate when the data
// directory holds no goi database yet.
var ErrNoDatabase = errors.New("no goi database")

// Format is a storage format: its version and the migrations that reach
// it from earlier versions. Open checks against this build's format
// (FormatVersion; format 1 is the first, so there are no migrations yet)
// unless Options.Format names another. That lets tests of the code around
// Open, such as goi utils verify, meet a previous-format file before the
// first real migration exists (019 F-029).
type Format struct {
	Version    int
	Migrations []Migration
}

// Migration upgrades the database from format version From to From+1. It
// runs inside the open's write transaction; user_version is set after it.
type Migration struct {
	From    int
	Migrate func(ctx context.Context, tx *sql.Tx) error
}

// buildFormat is this build's format: a new version adds its migration
// here. The package's own tests swap it.
var buildFormat = Format{Version: FormatVersion}

func (f Format) migration(from int) (Migration, bool) {
	for _, m := range f.Migrations {
		if m.From == from {
			return m, true
		}
	}
	return Migration{}, false
}

// probeDSN is the connection string of the format check: the pragmas of
// spec §5.2 except journal_mode, which is persistent and must not change a
// file that turns out not to be goi's. A readOnly probe is query_only and
// begins a deferred transaction; the other begins an immediate one, as it
// may create or upgrade the file.
func probeDSN(path string, readOnly bool) string {
	q := url.Values{}
	for _, p := range pragmas {
		if p != "journal_mode(WAL)" {
			q.Add("_pragma", p)
		}
	}
	if readOnly {
		q.Add("_pragma", "query_only(1)")
	} else {
		q.Set("_txlock", "immediate")
	}
	return path + "?" + q.Encode()
}

// checkFormat applies R-29 to the database file at path, in one write
// transaction on its own connection: a new or empty file gets the schema
// and the version marks, the current version opens, the previous version
// with a registered migration is upgraded, anything else is
// ErrIncompatibleStore. With noCreate, a new or empty file is
// ErrNoDatabase instead; with noUpgrade, a file a migration would upgrade
// is ErrNeedsUpgrade. With both, the check is read-only and never changes
// the file.
func checkFormat(ctx context.Context, path string, f Format, noCreate, noUpgrade bool, log *slog.Logger) (err error) {
	currentFormat := f.Version
	db, err := sql.Open("sqlite", probeDSN(path, noCreate && noUpgrade))
	if err != nil {
		return fmt.Errorf("opening %s: %w", path, err)
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	db.SetMaxOpenConns(1)

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return notADatabase(path, err)
	}
	// After Commit, Rollback is a no-op returning sql.ErrTxDone; on an
	// earlier return the error being returned is the one that matters.
	defer func() { _ = tx.Rollback() }()

	var appID int32
	var version, objects int
	if err := tx.QueryRowContext(ctx, `PRAGMA application_id`).Scan(&appID); err != nil {
		return notADatabase(path, err)
	}
	if err := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return notADatabase(path, err)
	}
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema`).Scan(&objects); err != nil {
		return notADatabase(path, err)
	}

	switch {
	case appID == 0 && version == 0 && objects == 0:
		if noCreate {
			return fmt.Errorf("%w in %s", ErrNoDatabase, path)
		}
		if _, err := tx.ExecContext(ctx, schema); err != nil {
			return fmt.Errorf("creating the schema in %s: %w", path, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA application_id = %d`, ApplicationID)); err != nil {
			return fmt.Errorf("marking %s: %w", path, err)
		}
	case appID != ApplicationID:
		return fmt.Errorf("%w: %s is not a goi database", ErrIncompatibleStore, path)
	case version == currentFormat:
		return nil
	case version > currentFormat:
		return fmt.Errorf("%w: %s was created by a newer goi (storage format %d; this goi reads format %d); upgrade goi",
			ErrIncompatibleStore, path, version, currentFormat)
	default:
		m, ok := f.migration(version)
		if !ok || version != currentFormat-1 {
			return fmt.Errorf("%w: %s has storage format %d, which this goi (format %d) cannot upgrade; use the goi release that wrote it, or move the file away",
				ErrIncompatibleStore, path, version, currentFormat)
		}
		if noUpgrade {
			return fmt.Errorf("%w: %s has storage format %d; this goi upgrades it to format %d when the server opens it",
				ErrNeedsUpgrade, path, version, currentFormat)
		}
		if err := m.Migrate(ctx, tx); err != nil {
			return fmt.Errorf("upgrading %s from storage format %d to %d: %w", path, version, currentFormat, err)
		}
		defer func() {
			if err == nil {
				log.Info("upgraded the storage format", "path", path, "from", version, "to", currentFormat)
			}
		}()
	}
	// user_version is set last, in the same transaction.
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, currentFormat)); err != nil {
		return fmt.Errorf("setting the storage format of %s: %w", path, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing the format check of %s: %w", path, err)
	}
	return nil
}

// notADatabase maps SQLite's "file is not a database" to
// ErrIncompatibleStore and wraps any other error.
func notADatabase(path string, err error) error {
	var se *sqlite.Error
	if errors.As(err, &se) && se.Code()&0xff == sqlite3.SQLITE_NOTADB {
		return fmt.Errorf("%w: %s is not a goi database (%v)", ErrIncompatibleStore, path, err)
	}
	return fmt.Errorf("reading %s: %w", path, err)
}
