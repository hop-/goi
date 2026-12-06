package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	goiv1 "github.com/hop-/goi/api/goi/v1"
	"github.com/hop-/goi/internal/broker"
	"google.golang.org/protobuf/proto"
)

// encodeHeaders returns the protobuf goiv1.Headers wrapper of h, or nil
// (SQL NULL) when h is empty.
func encodeHeaders(h map[string]string) ([]byte, error) {
	if len(h) == 0 {
		return nil, nil
	}
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(&goiv1.Headers{Entries: h})
	if err != nil {
		return nil, fmt.Errorf("encoding headers: %w", err)
	}
	return b, nil
}

// decodeHeaders reverses encodeHeaders; NULL or empty gives nil.
func decodeHeaders(b []byte) (map[string]string, error) {
	if len(b) == 0 {
		return nil, nil
	}
	var h goiv1.Headers
	if err := proto.Unmarshal(b, &h); err != nil {
		return nil, fmt.Errorf("decoding headers: %w", err)
	}
	if len(h.Entries) == 0 {
		return nil, nil
	}
	return h.Entries, nil
}

const messageColumns = `"offset", published_at, headers, payload, size`

// scanMessage reads one messages row of messageColumns.
func scanMessage(sc scanner) (broker.Message, int64, error) {
	var m broker.Message
	var published, size int64
	var headers []byte
	if err := sc.Scan(&m.Offset, &published, &headers, &m.Payload, &size); err != nil {
		return broker.Message{}, 0, err
	}
	h, err := decodeHeaders(headers)
	if err != nil {
		return broker.Message{}, 0, fmt.Errorf("message %d: %w", m.Offset, err)
	}
	m.Headers = h
	m.PublishedAt = fromMS(published)
	if m.Payload == nil {
		m.Payload = []byte{}
	}
	return m, size, nil
}

// appendMessages appends msgs to t at now, moving the topic's next offset,
// and returns their offsets.
func appendMessages(ctx context.Context, tx *sql.Tx, t topicRow, msgs []broker.NewMessage, now time.Time) ([]int64, error) {
	offsets := make([]int64, len(msgs))
	if len(msgs) == 0 {
		return offsets, nil
	}
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO messages (topic_id, "offset", published_at, headers, payload, size) VALUES (?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return nil, dbErr("appending to "+t.info.Name, err)
	}
	defer stmt.Close()
	at := toMS(now)
	next := t.nextOffset
	for i, m := range msgs {
		h, err := encodeHeaders(m.Headers)
		if err != nil {
			return nil, err
		}
		payload := m.Payload
		if payload == nil {
			payload = []byte{} // NOT NULL: an empty payload is an empty blob
		}
		if _, err := stmt.ExecContext(ctx, t.id, next, at, h, payload, m.Size()); err != nil {
			return nil, dbErr("appending to "+t.info.Name, err)
		}
		offsets[i] = next
		next++
	}
	if _, err := tx.ExecContext(ctx, `UPDATE topics SET next_offset = ? WHERE id = ?`, next, t.id); err != nil {
		return nil, dbErr("appending to "+t.info.Name, err)
	}
	return offsets, nil
}

// Append implements broker.Store.
func (s *Store) Append(ctx context.Context, topic string, msgs []broker.NewMessage, now time.Time) ([]int64, error) {
	var offsets []int64
	err := s.write(ctx, func(tx *sql.Tx) error {
		t, err := getTopic(ctx, tx, topic)
		if err != nil {
			return err
		}
		offsets, err = appendMessages(ctx, tx, t, msgs, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	return offsets, nil
}

// ReadRange implements broker.Store.
func (s *Store) ReadRange(ctx context.Context, topic string, from int64, limit int, maxBytes int64) ([]broker.Message, error) {
	var out []broker.Message
	err := s.read(ctx, func(tx *sql.Tx) error {
		t, err := getTopic(ctx, tx, topic)
		if err != nil {
			return err
		}
		if limit <= 0 {
			return nil
		}
		rows, err := tx.QueryContext(ctx,
			`SELECT `+messageColumns+` FROM messages WHERE topic_id = ? AND "offset" >= ? ORDER BY "offset" LIMIT ?`,
			t.id, from, limit)
		if err != nil {
			return dbErr("reading "+topic, err)
		}
		defer rows.Close()
		var total int64
		for rows.Next() {
			m, size, err := scanMessage(rows)
			if err != nil {
				return dbErr("reading "+topic, err)
			}
			if maxBytes > 0 && len(out) > 0 && total+size > maxBytes {
				break
			}
			total += size
			out = append(out, m)
		}
		if err := rows.Err(); err != nil {
			return dbErr("reading "+topic, err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// readMessagesChunk bounds the placeholders of one ReadMessages query.
const readMessagesChunk = 500

// ReadMessages implements broker.Store.
func (s *Store) ReadMessages(ctx context.Context, topic string, offsets []int64) ([]broker.Message, error) {
	sorted := slices.Clone(offsets)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	var out []broker.Message
	err := s.read(ctx, func(tx *sql.Tx) error {
		t, err := getTopic(ctx, tx, topic)
		if err != nil {
			return err
		}
		for chunk := range slices.Chunk(sorted, readMessagesChunk) {
			args := make([]any, 0, len(chunk)+1)
			args = append(args, t.id)
			for _, off := range chunk {
				args = append(args, off)
			}
			q := `SELECT ` + messageColumns + ` FROM messages WHERE topic_id = ? AND "offset" IN (?` +
				strings.Repeat(", ?", len(chunk)-1) + `) ORDER BY "offset"`
			if err := scanInto(ctx, tx, &out, q, args...); err != nil {
				return dbErr("reading "+topic, err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func scanInto(ctx context.Context, tx *sql.Tx, out *[]broker.Message, q string, args ...any) error {
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		m, _, err := scanMessage(rows)
		if err != nil {
			return err
		}
		*out = append(*out, m)
	}
	return rows.Err()
}

// Counts implements broker.Store.
func (s *Store) Counts(ctx context.Context, topic string) (broker.TopicCounts, error) {
	var c broker.TopicCounts
	err := s.read(ctx, func(tx *sql.Tx) error {
		t, err := getTopic(ctx, tx, topic)
		if err != nil {
			return err
		}
		c.NextOffset = t.nextOffset
		// The first offset is one primary-key lookup; an empty topic needs
		// nothing more. Count and bytes have no stored totals (format 1),
		// so they scan the topic's messages.
		first, err := earliest(ctx, tx, t)
		if err != nil {
			return err
		}
		if first == t.nextOffset {
			return nil
		}
		c.FirstOffset = first
		err = tx.QueryRowContext(ctx,
			`SELECT count(*), coalesce(sum(size), 0) FROM messages WHERE topic_id = ?`, t.id).Scan(&c.Count, &c.Bytes)
		if err != nil {
			return dbErr("counting "+topic, err)
		}
		return nil
	})
	return c, err
}

// earliest returns t's earliest available offset: its first stored
// message, or its next offset when it holds none.
func earliest(ctx context.Context, tx *sql.Tx, t topicRow) (int64, error) {
	var off int64
	err := tx.QueryRowContext(ctx, `SELECT "offset" FROM messages WHERE topic_id = ? ORDER BY "offset" LIMIT 1`, t.id).Scan(&off)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return t.nextOffset, nil
	case err != nil:
		return 0, dbErr("reading the earliest offset of "+t.info.Name, err)
	}
	return off, nil
}
