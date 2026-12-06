package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/hop-/goi/internal/broker"
)

// dropMessages deletes t's messages matching where (a condition on
// messages columns, with args), first dropping the pending entries of
// the deleted offsets. It returns the counts of both; the caller moves
// the group cursors (moveCursors).
func dropMessages(ctx context.Context, tx *sql.Tx, t topicRow, where string, args ...any) (deleted, dropped int64, err error) {
	what := "deleting messages of " + t.info.Name
	pargs := append([]any{t.id, t.id}, args...)
	res, err := tx.ExecContext(ctx,
		`DELETE FROM pending WHERE group_id IN (SELECT id FROM groups WHERE topic_id = ?)
			AND "offset" IN (SELECT "offset" FROM messages WHERE topic_id = ? AND `+where+`)`, pargs...)
	if err != nil {
		return 0, 0, dbErr(what, err)
	}
	if dropped, err = res.RowsAffected(); err != nil {
		return 0, 0, dbErr(what, err)
	}
	res, err = tx.ExecContext(ctx, `DELETE FROM messages WHERE topic_id = ? AND `+where, append([]any{t.id}, args...)...)
	if err != nil {
		return 0, 0, dbErr(what, err)
	}
	if deleted, err = res.RowsAffected(); err != nil {
		return 0, 0, dbErr(what, err)
	}
	return deleted, dropped, nil
}

// moveCursors moves every group of t whose next offset is below the
// earliest available offset up to it.
func moveCursors(ctx context.Context, tx *sql.Tx, t topicRow) error {
	first, err := earliest(ctx, tx, t)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE groups SET next_offset = ? WHERE topic_id = ? AND next_offset < ?`, first, t.id, first); err != nil {
		return dbErr("moving the group cursors of "+t.info.Name, err)
	}
	return nil
}

// capMessages deletes t's oldest messages beyond its newest maxMessages.
// Every stored offset is unique and in [earliest, nextOffset), so t holds
// at most nextOffset - earliest messages: a topic within its cap by that
// bound costs one primary-key lookup, and only a topic that may be over it
// runs the query that finds the cut.
func capMessages(ctx context.Context, tx *sql.Tx, t topicRow, maxMessages int64) (deleted, dropped int64, err error) {
	first, err := earliest(ctx, tx, t)
	if err != nil {
		return 0, 0, err
	}
	if t.nextOffset-first <= maxMessages {
		return 0, 0, nil
	}
	// The newest message beyond the cap; it and everything older go.
	var cut int64
	err = tx.QueryRowContext(ctx,
		`SELECT "offset" FROM messages WHERE topic_id = ? ORDER BY "offset" DESC LIMIT 1 OFFSET ?`, t.id, maxMessages).Scan(&cut)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return 0, 0, nil
	case err != nil:
		return 0, 0, dbErr("applying retention to "+t.info.Name, err)
	}
	return dropMessages(ctx, tx, t, `"offset" <= ?`, cut)
}

// ApplyRetention implements broker.Store: the age limit, then the count
// cap, then the cursor moves, in one transaction.
func (s *Store) ApplyRetention(ctx context.Context, topic string, olderThan time.Time, maxMessages int64) (broker.RetentionResult, error) {
	var r broker.RetentionResult
	err := s.write(ctx, func(tx *sql.Tx) error {
		t, err := getTopic(ctx, tx, topic)
		if err != nil {
			return err
		}
		if !olderThan.IsZero() {
			d, p, err := dropMessages(ctx, tx, t, `published_at < ?`, toMS(olderThan))
			if err != nil {
				return err
			}
			r.DeletedMessages += d
			r.DroppedPending += p
		}
		if maxMessages > 0 {
			d, p, err := capMessages(ctx, tx, t, maxMessages)
			if err != nil {
				return err
			}
			r.DeletedMessages += d
			r.DroppedPending += p
		}
		if r.DeletedMessages == 0 {
			return nil
		}
		return moveCursors(ctx, tx, t)
	})
	if err != nil {
		return broker.RetentionResult{}, err
	}
	return r, nil
}

// PurgeTopic implements broker.Store.
func (s *Store) PurgeTopic(ctx context.Context, topic string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		t, err := getTopic(ctx, tx, topic)
		if err != nil {
			return err
		}
		what := "purging " + topic
		if _, err := tx.ExecContext(ctx, `DELETE FROM pending WHERE group_id IN (SELECT id FROM groups WHERE topic_id = ?)`, t.id); err != nil {
			return dbErr(what, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE topic_id = ?`, t.id); err != nil {
			return dbErr(what, err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE groups SET next_offset = ? WHERE topic_id = ?`, t.nextOffset, t.id); err != nil {
			return dbErr(what, err)
		}
		return nil
	})
}

// ReplayDLQ implements broker.Store: reading the oldest DLQ messages,
// appending their rewrites to topic, and deleting them from dlq are one
// transaction.
func (s *Store) ReplayDLQ(ctx context.Context, dlq, topic string, limit int, now time.Time, rewrite func(broker.Message) broker.NewMessage) ([]int64, error) {
	if dlq == topic {
		return nil, fmt.Errorf("replay %q: %w: source and target are the same topic", topic, broker.ErrInvalidArgument)
	}
	var offsets []int64
	err := s.write(ctx, func(tx *sql.Tx) error {
		d, err := getTopic(ctx, tx, dlq)
		if err != nil {
			return err
		}
		t, err := getTopic(ctx, tx, topic)
		if err != nil {
			return err
		}
		if limit <= 0 {
			return nil
		}
		var msgs []broker.Message
		if err := scanInto(ctx, tx, &msgs,
			`SELECT `+messageColumns+` FROM messages WHERE topic_id = ? ORDER BY "offset" LIMIT ?`, d.id, limit); err != nil {
			return dbErr("reading "+dlq, err)
		}
		if len(msgs) == 0 {
			return nil
		}
		out := make([]broker.NewMessage, len(msgs))
		for i, m := range msgs {
			out[i] = rewrite(m)
		}
		if offsets, err = appendMessages(ctx, tx, t, out, now); err != nil {
			return err
		}
		if _, _, err := dropMessages(ctx, tx, d, `"offset" <= ?`, msgs[len(msgs)-1].Offset); err != nil {
			return err
		}
		return moveCursors(ctx, tx, d)
	})
	if err != nil || len(offsets) == 0 {
		return nil, err
	}
	return offsets, nil
}
