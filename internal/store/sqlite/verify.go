package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
)

// maxProblems caps the problems one Verify lists; the rest are counted in
// VerifyReport.Omitted.
const maxProblems = 100

// VerifyReport is the result of Store.Verify.
type VerifyReport struct {
	Path string `json:"path"`
	// FormatVersion is the storage format verified, or 0 (unknown) when
	// the file failed the format check.
	FormatVersion int      `json:"format_version"`
	OK            bool     `json:"ok"`
	Topics        int64    `json:"topics"`
	Groups        int64    `json:"groups"`
	Messages      int64    `json:"messages"`
	Pending       int64    `json:"pending"`
	Problems      []string `json:"problems"`
	Omitted       int      `json:"omitted,omitempty"`
}

func (r *VerifyReport) problem(format string, args ...any) {
	if len(r.Problems) >= maxProblems {
		r.Omitted++
		return
	}
	r.Problems = append(r.Problems, fmt.Sprintf(format, args...))
}

// invariants are the offset rules a consistent database keeps, each a
// query listing the violations and the function that describes one row.
// Names are quoted with Go's %q, like goi's other messages.
var invariants = []struct {
	name, query string
	describe    func(*sql.Rows) (string, error)
}{
	{"group next offset beyond the topic's next offset", `
		SELECT g.name, t.name, g.next_offset, t.next_offset
		FROM groups g JOIN topics t ON t.id = g.topic_id WHERE g.next_offset > t.next_offset`,
		func(rows *sql.Rows) (string, error) {
			var group, topic string
			var next, topicNext int64
			err := rows.Scan(&group, &topic, &next, &topicNext)
			return fmt.Sprintf("group %q of topic %q: next offset %d > topic next offset %d", group, topic, next, topicNext), err
		}},
	{"pending offset not below the group's next offset", `
		SELECT g.name, t.name, p."offset", g.next_offset
		FROM pending p JOIN groups g ON g.id = p.group_id JOIN topics t ON t.id = g.topic_id WHERE p."offset" >= g.next_offset`,
		func(rows *sql.Rows) (string, error) {
			var group, topic string
			var off, next int64
			err := rows.Scan(&group, &topic, &off, &next)
			return fmt.Sprintf("group %q of topic %q: pending offset %d >= next offset %d", group, topic, off, next), err
		}},
	{"message offset not below the topic's next offset", `
		SELECT t.name, m."offset", t.next_offset
		FROM messages m JOIN topics t ON t.id = m.topic_id WHERE m."offset" >= t.next_offset`,
		func(rows *sql.Rows) (string, error) {
			var topic string
			var off, next int64
			err := rows.Scan(&topic, &off, &next)
			return fmt.Sprintf("topic %q: message offset %d >= next offset %d", topic, off, next), err
		}},
}

// Verify checks the open database (offline, under the data-directory
// lock): PRAGMA integrity_check, PRAGMA foreign_key_check, and the offset
// invariants: every group's next offset is at most its topic's, every
// pending offset is below its group's next offset, and every message
// offset is below its topic's next offset. The format and version were
// checked by Open. An error means Verify could not run; problems found
// are in the report.
func (s *Store) Verify(ctx context.Context) (VerifyReport, error) {
	r := VerifyReport{Path: s.path, FormatVersion: FormatVersion, Problems: []string{}}
	err := s.read(ctx, func(tx *sql.Tx) error {
		if err := eachRow(ctx, tx, `PRAGMA integrity_check`, func(rows *sql.Rows) error {
			var msg string
			if err := rows.Scan(&msg); err != nil {
				return err
			}
			if msg != "ok" {
				r.problem("integrity: %s", msg)
			}
			return nil
		}); err != nil {
			return fmt.Errorf("integrity check: %w", err)
		}
		if err := eachRow(ctx, tx, `PRAGMA foreign_key_check`, func(rows *sql.Rows) error {
			var table, parent string
			var rowid sql.NullInt64
			var fk int64
			if err := rows.Scan(&table, &rowid, &parent, &fk); err != nil {
				return err
			}
			if rowid.Valid {
				r.problem("foreign key: %s row %d references a missing %s row", table, rowid.Int64, parent)
			} else {
				r.problem("foreign key: a %s row references a missing %s row", table, parent)
			}
			return nil
		}); err != nil {
			return fmt.Errorf("foreign key check: %w", err)
		}
		for _, inv := range invariants {
			if err := eachRow(ctx, tx, inv.query, func(rows *sql.Rows) error {
				msg, err := inv.describe(rows)
				if err != nil {
					return err
				}
				r.problem("%s", msg)
				return nil
			}); err != nil {
				return fmt.Errorf("checking %s: %w", inv.name, err)
			}
		}
		return tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM topics), (SELECT count(*) FROM groups),
			(SELECT count(*) FROM messages), (SELECT count(*) FROM pending)`).Scan(&r.Topics, &r.Groups, &r.Messages, &r.Pending)
	})
	if err != nil {
		return VerifyReport{}, fmt.Errorf("verifying %s: %w", s.path, err)
	}
	r.OK = len(r.Problems) == 0 && r.Omitted == 0
	return r, nil
}

// eachRow runs query in tx and calls fn for every row.
func eachRow(ctx context.Context, tx *sql.Tx, query string, fn func(*sql.Rows) error) error {
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := fn(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// FileBytes returns the size of the database file plus its write-ahead
// log.
func (s *Store) FileBytes() (int64, error) {
	var n int64
	for _, p := range []string{s.path, s.path + "-wal"} {
		fi, err := os.Stat(p)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, err
		}
		n += fi.Size()
	}
	return n, nil
}
