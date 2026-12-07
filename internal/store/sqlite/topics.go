package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/hop-/goi/internal/broker"
)

// Times and durations are stored as Unix milliseconds.
func toMS(t time.Time) int64         { return t.UnixMilli() }
func fromMS(v int64) time.Time       { return time.UnixMilli(v) }
func durMS(d time.Duration) int64    { return d.Milliseconds() }
func msDur(v int64) time.Duration    { return time.Duration(v) * time.Millisecond }
func notFound(name string) error     { return fmt.Errorf("topic %q %w", name, broker.ErrNotFound) }
func exists(name string) error       { return fmt.Errorf("topic %q %w", name, broker.ErrAlreadyExists) }
func dbErr(op string, e error) error { return fmt.Errorf("sqlite store: %s: %w", op, e) }

// topicRow is a topics row.
type topicRow struct {
	id         int64
	nextOffset int64
	info       broker.TopicInfo
}

const topicColumns = `id, name, created_at, next_offset, max_age_ms, max_messages, ack_wait_ms, max_deliver`

type scanner interface{ Scan(dest ...any) error }

func scanTopic(sc scanner) (topicRow, error) {
	var t topicRow
	var created, maxAge, ackWait int64
	var maxDeliver int64
	err := sc.Scan(&t.id, &t.info.Name, &created, &t.nextOffset, &maxAge, &t.info.Settings.MaxMessages, &ackWait, &maxDeliver)
	if err != nil {
		return topicRow{}, err
	}
	t.info.CreatedAt = fromMS(created)
	t.info.Settings.MaxAge = msDur(maxAge)
	t.info.Settings.AckWait = msDur(ackWait)
	t.info.Settings.MaxDeliver = int(maxDeliver)
	return t, nil
}

// getTopic reads the named topic in tx; a missing topic wraps
// broker.ErrNotFound.
func getTopic(ctx context.Context, tx *sql.Tx, name string) (topicRow, error) {
	t, err := scanTopic(tx.QueryRowContext(ctx, `SELECT `+topicColumns+` FROM topics WHERE name = ?`, name))
	if errors.Is(err, sql.ErrNoRows) {
		return topicRow{}, notFound(name)
	}
	if err != nil {
		return topicRow{}, dbErr("reading topic "+name, err)
	}
	return t, nil
}

// insertTopic creates a topic with next offset 1.
func insertTopic(ctx context.Context, tx *sql.Tx, name string, set broker.TopicSettings, now time.Time) (topicRow, error) {
	res, err := tx.ExecContext(ctx,
		`INSERT INTO topics (name, created_at, next_offset, max_age_ms, max_messages, ack_wait_ms, max_deliver) VALUES (?, ?, 1, ?, ?, ?, ?)`,
		name, toMS(now), durMS(set.MaxAge), set.MaxMessages, durMS(set.AckWait), set.MaxDeliver)
	if err != nil {
		return topicRow{}, dbErr("creating topic "+name, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return topicRow{}, dbErr("creating topic "+name, err)
	}
	return topicRow{id: id, nextOffset: 1, info: broker.TopicInfo{Name: name, CreatedAt: fromMS(toMS(now)), Settings: set}}, nil
}

// CreateTopic implements broker.Store.
func (s *Store) CreateTopic(ctx context.Context, name string, set broker.TopicSettings, now time.Time) (broker.TopicInfo, error) {
	var info broker.TopicInfo
	err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := getTopic(ctx, tx, name); err == nil {
			return exists(name)
		} else if !errors.Is(err, broker.ErrNotFound) {
			return err
		}
		t, err := insertTopic(ctx, tx, name, set, now)
		info = t.info
		return err
	})
	return info, err
}

// GetTopic implements broker.Store.
func (s *Store) GetTopic(ctx context.Context, name string) (broker.TopicInfo, error) {
	var info broker.TopicInfo
	err := s.read(ctx, func(tx *sql.Tx) error {
		t, err := getTopic(ctx, tx, name)
		info = t.info
		return err
	})
	return info, err
}

// ListTopics implements broker.Store.
func (s *Store) ListTopics(ctx context.Context) ([]broker.TopicInfo, error) {
	var out []broker.TopicInfo
	err := s.read(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT `+topicColumns+` FROM topics ORDER BY name`)
		if err != nil {
			return dbErr("listing topics", err)
		}
		defer rows.Close()
		out = []broker.TopicInfo{}
		for rows.Next() {
			t, err := scanTopic(rows)
			if err != nil {
				return dbErr("listing topics", err)
			}
			out = append(out, t.info)
		}
		if err := rows.Err(); err != nil {
			return dbErr("listing topics", err)
		}
		return nil
	})
	return out, err
}

// UpdateTopic implements broker.Store.
func (s *Store) UpdateTopic(ctx context.Context, name string, set broker.TopicSettings) (broker.TopicInfo, error) {
	var info broker.TopicInfo
	err := s.write(ctx, func(tx *sql.Tx) error {
		t, err := getTopic(ctx, tx, name)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE topics SET max_age_ms = ?, max_messages = ?, ack_wait_ms = ?, max_deliver = ? WHERE id = ?`,
			durMS(set.MaxAge), set.MaxMessages, durMS(set.AckWait), set.MaxDeliver, t.id)
		if err != nil {
			return dbErr("updating topic "+name, err)
		}
		info = t.info
		info.Settings = set
		return nil
	})
	return info, err
}

// DeleteTopic implements broker.Store. The foreign keys cascade to the
// topic's messages, groups and pending entries.
func (s *Store) DeleteTopic(ctx context.Context, name string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		t, err := getTopic(ctx, tx, name)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM topics WHERE id = ?`, t.id); err != nil {
			return dbErr("deleting topic "+name, err)
		}
		s.forgetCap(t.id) // ids are reused; capBound checks created_at as well
		return nil
	})
}
