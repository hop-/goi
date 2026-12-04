package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/hop-/goi/internal/broker"
)

// groupRow is a groups row.
type groupRow struct {
	id         int64
	name       string
	createdAt  time.Time
	nextOffset int64
}

func groupNotFound(topic, group string) error {
	return fmt.Errorf("group %q of topic %q %w", group, topic, broker.ErrNotFound)
}

// getGroup reads a group of t; a missing group wraps broker.ErrNotFound.
func getGroup(ctx context.Context, tx *sql.Tx, t topicRow, name string) (groupRow, error) {
	g := groupRow{name: name}
	var created int64
	err := tx.QueryRowContext(ctx, `SELECT id, created_at, next_offset FROM groups WHERE topic_id = ? AND name = ?`, t.id, name).
		Scan(&g.id, &created, &g.nextOffset)
	if errors.Is(err, sql.ErrNoRows) {
		return groupRow{}, groupNotFound(t.info.Name, name)
	}
	if err != nil {
		return groupRow{}, dbErr(fmt.Sprintf("reading group %q of topic %q", name, t.info.Name), err)
	}
	g.createdAt = fromMS(created)
	return g, nil
}

// insertGroup creates a group of t with next offset next.
func insertGroup(ctx context.Context, tx *sql.Tx, t topicRow, name string, next int64, now time.Time) (groupRow, error) {
	res, err := tx.ExecContext(ctx, `INSERT INTO groups (topic_id, name, created_at, next_offset) VALUES (?, ?, ?, ?)`,
		t.id, name, toMS(now), next)
	if err != nil {
		return groupRow{}, dbErr(fmt.Sprintf("creating group %q of topic %q", name, t.info.Name), err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return groupRow{}, dbErr(fmt.Sprintf("creating group %q of topic %q", name, t.info.Name), err)
	}
	return groupRow{id: id, name: name, createdAt: fromMS(toMS(now)), nextOffset: next}, nil
}

// state reads g's pending entries and returns its broker.GroupState.
func (g groupRow) state(ctx context.Context, tx *sql.Tx, topic string) (broker.GroupState, error) {
	rows, err := tx.QueryContext(ctx, `SELECT "offset", delivery_count, deadline FROM pending WHERE group_id = ?`, g.id)
	if err != nil {
		return broker.GroupState{}, dbErr(fmt.Sprintf("reading pending of group %q of topic %q", g.name, topic), err)
	}
	defer rows.Close()
	pending := map[int64]broker.PendingEntry{}
	for rows.Next() {
		var off, count, deadline int64
		if err := rows.Scan(&off, &count, &deadline); err != nil {
			return broker.GroupState{}, dbErr(fmt.Sprintf("reading pending of group %q of topic %q", g.name, topic), err)
		}
		pending[off] = broker.PendingEntry{DeliveryCount: int(count), Deadline: fromMS(deadline)}
	}
	if err := rows.Err(); err != nil {
		return broker.GroupState{}, dbErr(fmt.Sprintf("reading pending of group %q of topic %q", g.name, topic), err)
	}
	return broker.GroupState{Topic: topic, Name: g.name, CreatedAt: g.createdAt, NextOffset: g.nextOffset, Pending: pending}, nil
}

// GetOrCreateGroup implements broker.Store. An existing group is read on
// the read pool; only a missing one takes the writer.
func (s *Store) GetOrCreateGroup(ctx context.Context, topic, group string, start broker.Start, now time.Time) (broker.GroupState, error) {
	gs, err := s.GetGroup(ctx, topic, group)
	if err == nil || !errors.Is(err, broker.ErrNotFound) {
		return gs, err
	}
	err = s.write(ctx, func(tx *sql.Tx) error {
		t, err := getTopic(ctx, tx, topic)
		if err != nil {
			return err
		}
		g, err := getGroup(ctx, tx, t, group)
		if errors.Is(err, broker.ErrNotFound) {
			next := t.nextOffset
			if start != broker.StartLatest {
				if next, err = earliest(ctx, tx, t); err != nil {
					return err
				}
			}
			g, err = insertGroup(ctx, tx, t, group, next, now)
		}
		if err != nil {
			return err
		}
		gs, err = g.state(ctx, tx, topic)
		return err
	})
	return gs, err
}

// GetGroup implements broker.Store.
func (s *Store) GetGroup(ctx context.Context, topic, group string) (broker.GroupState, error) {
	var gs broker.GroupState
	err := s.read(ctx, func(tx *sql.Tx) error {
		t, err := getTopic(ctx, tx, topic)
		if err != nil {
			return err
		}
		g, err := getGroup(ctx, tx, t, group)
		if err != nil {
			return err
		}
		gs, err = g.state(ctx, tx, topic)
		return err
	})
	return gs, err
}

// ListGroups implements broker.Store.
func (s *Store) ListGroups(ctx context.Context, topic string) ([]broker.GroupState, error) {
	var out []broker.GroupState
	err := s.read(ctx, func(tx *sql.Tx) error {
		t, err := getTopic(ctx, tx, topic)
		if err != nil {
			return err
		}
		groups, err := listGroupRows(ctx, tx, t)
		if err != nil {
			return err
		}
		out = make([]broker.GroupState, 0, len(groups))
		for _, g := range groups {
			gs, err := g.state(ctx, tx, topic)
			if err != nil {
				return err
			}
			out = append(out, gs)
		}
		return nil
	})
	return out, err
}

func listGroupRows(ctx context.Context, tx *sql.Tx, t topicRow) ([]groupRow, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, name, created_at, next_offset FROM groups WHERE topic_id = ? ORDER BY name`, t.id)
	if err != nil {
		return nil, dbErr("listing groups of "+t.info.Name, err)
	}
	defer rows.Close()
	var groups []groupRow
	for rows.Next() {
		var g groupRow
		var created int64
		if err := rows.Scan(&g.id, &g.name, &created, &g.nextOffset); err != nil {
			return nil, dbErr("listing groups of "+t.info.Name, err)
		}
		g.createdAt = fromMS(created)
		groups = append(groups, g)
	}
	if err := rows.Err(); err != nil {
		return nil, dbErr("listing groups of "+t.info.Name, err)
	}
	return groups, nil
}

// DeleteGroup implements broker.Store. The foreign key cascades to the
// group's pending entries.
func (s *Store) DeleteGroup(ctx context.Context, topic, group string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		t, err := getTopic(ctx, tx, topic)
		if err != nil {
			return err
		}
		g, err := getGroup(ctx, tx, t, group)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM groups WHERE id = ?`, g.id); err != nil {
			return dbErr(fmt.Sprintf("deleting group %q of topic %q", group, topic), err)
		}
		return nil
	})
}

// ApplyGroupChange implements broker.Store: the cursor move, the pending
// changes, and the dead letters with their DLQ topic are one transaction.
func (s *Store) ApplyGroupChange(ctx context.Context, c broker.GroupChange) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		t, err := getTopic(ctx, tx, c.Topic)
		if err != nil {
			return err
		}
		g, err := getGroup(ctx, tx, t, c.Group)
		if err != nil {
			return err
		}
		what := fmt.Sprintf("group %q of topic %q", c.Group, c.Topic)
		if c.NextOffset < 0 {
			return fmt.Errorf("%s: %w: next offset %d", what, broker.ErrInvalidArgument, c.NextOffset)
		}
		if len(c.DeadLetters) > 0 && (c.DLQTopic == "" || c.DLQTopic == c.Topic) {
			return fmt.Errorf("%s: %w: dead letters need a separate DLQ topic", what, broker.ErrInvalidArgument)
		}
		if c.NextOffset > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE groups SET next_offset = ? WHERE id = ?`, c.NextOffset, g.id); err != nil {
				return dbErr("updating "+what, err)
			}
		}
		if len(c.Set) > 0 {
			stmt, err := tx.PrepareContext(ctx, `INSERT INTO pending (group_id, "offset", delivery_count, deadline) VALUES (?, ?, ?, ?)
				ON CONFLICT (group_id, "offset") DO UPDATE SET delivery_count = excluded.delivery_count, deadline = excluded.deadline`)
			if err != nil {
				return dbErr("updating "+what, err)
			}
			defer stmt.Close()
			for off, p := range c.Set {
				if _, err := stmt.ExecContext(ctx, g.id, off, p.DeliveryCount, toMS(p.Deadline)); err != nil {
					return dbErr("updating "+what, err)
				}
			}
		}
		if len(c.Remove) > 0 {
			stmt, err := tx.PrepareContext(ctx, `DELETE FROM pending WHERE group_id = ? AND "offset" = ?`)
			if err != nil {
				return dbErr("updating "+what, err)
			}
			defer stmt.Close()
			for _, off := range c.Remove {
				if _, err := stmt.ExecContext(ctx, g.id, off); err != nil {
					return dbErr("updating "+what, err)
				}
			}
		}
		if len(c.DeadLetters) == 0 {
			return nil
		}
		dlq, err := getTopic(ctx, tx, c.DLQTopic)
		if errors.Is(err, broker.ErrNotFound) {
			dlq, err = insertTopic(ctx, tx, c.DLQTopic, c.DLQSettings, c.Now)
		}
		if err != nil {
			return err
		}
		_, err = appendMessages(ctx, tx, dlq, c.DeadLetters, c.Now)
		return err
	})
}

// ResetGroup implements broker.Store.
func (s *Store) ResetGroup(ctx context.Context, topic, group string, target broker.ResetTarget, now time.Time) (broker.GroupState, error) {
	var gs broker.GroupState
	err := s.write(ctx, func(tx *sql.Tx) error {
		t, err := getTopic(ctx, tx, topic)
		if err != nil {
			return err
		}
		var next int64
		switch target.Kind {
		case broker.ResetEarliest:
			if next, err = earliest(ctx, tx, t); err != nil {
				return err
			}
		case broker.ResetLatest:
			next = t.nextOffset
		case broker.ResetOffset:
			if target.Offset < 1 || target.Offset > t.nextOffset {
				return fmt.Errorf("reset group %q of topic %q: %w: offset %d is outside 1-%d", group, topic, broker.ErrInvalidArgument, target.Offset, t.nextOffset)
			}
			next = target.Offset
		case broker.ResetTime:
			// messages_published orders by (published_at, offset).
			err := tx.QueryRowContext(ctx,
				`SELECT "offset" FROM messages WHERE topic_id = ? AND published_at >= ? ORDER BY published_at, "offset" LIMIT 1`,
				t.id, toMS(target.Time)).Scan(&next)
			if errors.Is(err, sql.ErrNoRows) {
				next, err = t.nextOffset, nil
			}
			if err != nil {
				return dbErr("reading "+topic, err)
			}
		default:
			return fmt.Errorf("reset group %q of topic %q: %w: unknown target kind %d", group, topic, broker.ErrInvalidArgument, target.Kind)
		}
		g, err := getGroup(ctx, tx, t, group)
		switch {
		case errors.Is(err, broker.ErrNotFound):
			g, err = insertGroup(ctx, tx, t, group, next, now)
			if err != nil {
				return err
			}
		case err != nil:
			return err
		default:
			what := fmt.Sprintf("resetting group %q of topic %q", group, topic)
			if _, err := tx.ExecContext(ctx, `UPDATE groups SET next_offset = ? WHERE id = ?`, next, g.id); err != nil {
				return dbErr(what, err)
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM pending WHERE group_id = ?`, g.id); err != nil {
				return dbErr(what, err)
			}
			g.nextOffset = next
		}
		gs = broker.GroupState{Topic: topic, Name: group, CreatedAt: g.createdAt, NextOffset: next, Pending: map[int64]broker.PendingEntry{}}
		return nil
	})
	return gs, err
}
