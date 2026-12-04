// Command compatgen writes a storage compatibility fixture (spec §5.3): a
// goi.db written by the SQLite store it is built with, and expected.json,
// the content that file must read as, computed from the operations it
// performs rather than by reading the store back.
//
// It uses only sqlite.Open, Close and broker.Store methods, so the same
// file can be copied into a worktree of an older release tag and run
// there. See internal/store/sqlite/testdata/compat/README.md.
//
//	go run ./internal/store/sqlite/compatgen -out /tmp/fixture -version v1.0.0
package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/store/sqlite"
)

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "compatgen:", err)
		os.Exit(1)
	}
}

// Fixture is expected.json. Its shape is the contract with
// TestCompatFixtures and every fixture already committed: only add
// fields.
type Fixture struct {
	Version       string  `json:"version"`
	FormatVersion int     `json:"format_version"`
	Topics        []Topic `json:"topics"`
}

// Topic is one topic's expected content.
type Topic struct {
	Name        string    `json:"name"`
	CreatedAtMS int64     `json:"created_at_ms"`
	MaxAgeMS    int64     `json:"max_age_ms"`
	MaxMessages int64     `json:"max_messages"`
	AckWaitMS   int64     `json:"ack_wait_ms"`
	MaxDeliver  int       `json:"max_deliver"`
	NextOffset  int64     `json:"next_offset"`
	Messages    []Message `json:"messages"`
	Groups      []Group   `json:"groups"`
}

// Message is one stored message; Payload is base64 in JSON.
type Message struct {
	Offset        int64             `json:"offset"`
	PublishedAtMS int64             `json:"published_at_ms"`
	Headers       map[string]string `json:"headers,omitempty"`
	Payload       []byte            `json:"payload"`
}

// Group is one group's expected state.
type Group struct {
	Name        string    `json:"name"`
	CreatedAtMS int64     `json:"created_at_ms"`
	NextOffset  int64     `json:"next_offset"`
	Pending     []Pending `json:"pending"`
}

// Pending is one in-flight entry.
type Pending struct {
	Offset        int64 `json:"offset"`
	DeliveryCount int   `json:"delivery_count"`
	DeadlineMS    int64 `json:"deadline_ms"`
}

func run(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("compatgen", flag.ContinueOnError)
	fs.SetOutput(stderr)
	out := fs.String("out", "", "fixture directory to create (must not exist)")
	version := fs.String("version", "", "goi release the fixture is written with, e.g. v1.0.0")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" || *version == "" || fs.NArg() > 0 {
		return errors.New("usage: compatgen -out DIR -version vX.Y.Z")
	}
	if _, err := os.Stat(*out); err == nil {
		return fmt.Errorf("%s exists", *out)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	data := filepath.Join(*out, "data")
	fx, err := generate(ctx, data, *version)
	if err != nil {
		return err
	}
	// The fixture is goi.db alone; the store has released its lock.
	if err := os.Remove(filepath.Join(data, sqlite.LockFileName)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	js, err := json.MarshalIndent(fx, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(*out, "expected.json"), append(js, '\n'), 0o644)
}

// model mirrors what generate does to the store.
type model struct {
	s      broker.Store
	topics map[string]*Topic
}

func (m *model) create(ctx context.Context, name string, set broker.TopicSettings, at time.Time) error {
	if _, err := m.s.CreateTopic(ctx, name, set, at); err != nil {
		return err
	}
	m.topics[name] = &Topic{
		Name: name, CreatedAtMS: at.UnixMilli(), NextOffset: 1,
		MaxAgeMS: set.MaxAge.Milliseconds(), MaxMessages: set.MaxMessages,
		AckWaitMS: set.AckWait.Milliseconds(), MaxDeliver: set.MaxDeliver,
		Messages: []Message{}, Groups: []Group{},
	}
	return nil
}

// appendModel records msgs as appended to t at at.
func (t *Topic) appendModel(msgs []broker.NewMessage, at time.Time) {
	for _, nm := range msgs {
		p := nm.Payload
		if p == nil {
			p = []byte{}
		}
		var h map[string]string
		if len(nm.Headers) > 0 {
			h = maps.Clone(nm.Headers)
		}
		t.Messages = append(t.Messages, Message{Offset: t.NextOffset, PublishedAtMS: at.UnixMilli(), Headers: h, Payload: p})
		t.NextOffset++
	}
}

func (m *model) append(ctx context.Context, topic string, at time.Time, msgs ...broker.NewMessage) error {
	if _, err := m.s.Append(ctx, topic, msgs, at); err != nil {
		return err
	}
	m.topics[topic].appendModel(msgs, at)
	return nil
}

func (m *model) group(ctx context.Context, topic, name string, at time.Time) error {
	if _, err := m.s.GetOrCreateGroup(ctx, topic, name, broker.StartEarliest, at); err != nil {
		return err
	}
	t := m.topics[topic]
	next := t.NextOffset
	if len(t.Messages) > 0 {
		next = t.Messages[0].Offset
	}
	t.Groups = append(t.Groups, Group{Name: name, CreatedAtMS: at.UnixMilli(), NextOffset: next, Pending: []Pending{}})
	return nil
}

func (m *model) change(ctx context.Context, c broker.GroupChange) error {
	if err := m.s.ApplyGroupChange(ctx, c); err != nil {
		return err
	}
	t := m.topics[c.Topic]
	g := &t.Groups[slices.IndexFunc(t.Groups, func(g Group) bool { return g.Name == c.Group })]
	if c.NextOffset > 0 {
		g.NextOffset = c.NextOffset
	}
	for off, p := range c.Set {
		g.Pending = slices.DeleteFunc(g.Pending, func(e Pending) bool { return e.Offset == off })
		g.Pending = append(g.Pending, Pending{Offset: off, DeliveryCount: p.DeliveryCount, DeadlineMS: p.Deadline.UnixMilli()})
	}
	for _, off := range c.Remove {
		g.Pending = slices.DeleteFunc(g.Pending, func(e Pending) bool { return e.Offset == off })
	}
	if len(c.DeadLetters) > 0 {
		dlq, ok := m.topics[c.DLQTopic]
		if !ok {
			s := c.DLQSettings
			dlq = &Topic{
				Name: c.DLQTopic, CreatedAtMS: c.Now.UnixMilli(), NextOffset: 1,
				MaxAgeMS: s.MaxAge.Milliseconds(), MaxMessages: s.MaxMessages,
				AckWaitMS: s.AckWait.Milliseconds(), MaxDeliver: s.MaxDeliver,
				Messages: []Message{}, Groups: []Group{},
			}
			m.topics[c.DLQTopic] = dlq
		}
		dlq.appendModel(c.DeadLetters, c.Now)
	}
	return nil
}

// keepLast applies retention by count: only the newest n messages stay,
// and cursors below the new earliest offset move up to it.
func (m *model) keepLast(ctx context.Context, topic string, n int64) error {
	if _, err := m.s.ApplyRetention(ctx, topic, time.Time{}, n); err != nil {
		return err
	}
	t := m.topics[topic]
	if drop := int64(len(t.Messages)) - n; drop > 0 {
		gone := t.Messages[:drop]
		t.Messages = slices.Clone(t.Messages[drop:])
		first := t.Messages[0].Offset
		for i := range t.Groups {
			g := &t.Groups[i]
			g.Pending = slices.DeleteFunc(g.Pending, func(e Pending) bool {
				return slices.ContainsFunc(gone, func(m Message) bool { return m.Offset == e.Offset })
			})
			g.NextOffset = max(g.NextOffset, first)
		}
	}
	return nil
}

// generate writes the fixture database in dir and returns its expected
// content.
func generate(ctx context.Context, dir, version string) (fx Fixture, err error) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := sqlite.Open(ctx, dir, sqlite.Options{Logger: log})
	if err != nil {
		return Fixture{}, err
	}
	defer func() { err = errors.Join(err, s.Close()) }()
	m := &model{s: s, topics: map[string]*Topic{}}

	base := time.UnixMilli(1_760_000_000_000)
	at := func(sec int) time.Time { return base.Add(time.Duration(sec) * time.Second) }
	orders := broker.TopicSettings{MaxAge: 168 * time.Hour, MaxMessages: 1000, AckWait: 30 * time.Second, MaxDeliver: 5}
	events := broker.TopicSettings{AckWait: 12 * time.Hour}
	msg := func(payload string, kv ...string) broker.NewMessage {
		nm := broker.NewMessage{Payload: []byte(payload)}
		if len(kv) > 0 {
			nm.Headers = map[string]string{}
			for i := 0; i+1 < len(kv); i += 2 {
				nm.Headers[kv[i]] = kv[i+1]
			}
		}
		return nm
	}

	steps := []func() error{
		func() error { return m.create(ctx, "orders", orders, at(0)) },
		func() error { return m.create(ctx, "events", events, at(1)) },
		func() error {
			return m.append(ctx, "orders", at(2), msg(`{"id":1}`, "content-type", "application/json"),
				msg(`{"id":2}`), broker.NewMessage{Payload: []byte{0, 1, 2, 0xff}}, broker.NewMessage{})
		},
		func() error { return m.append(ctx, "orders", at(3), msg("five", "k", "", "trace", "abc")) },
		func() error { return m.append(ctx, "events", at(4), msg("e1"), msg("e2"), msg("e3")) },
		func() error { return m.group(ctx, "orders", "billing", at(5)) },
		func() error { return m.group(ctx, "orders", "audit", at(5)) },
		// billing: 1–3 delivered, 2 acked, 1 redelivered.
		func() error {
			return m.change(ctx, broker.GroupChange{Topic: "orders", Group: "billing", NextOffset: 4, Now: at(6),
				Set: map[int64]broker.PendingEntry{1: {DeliveryCount: 1, Deadline: at(36)}, 2: {DeliveryCount: 1, Deadline: at(36)}, 3: {DeliveryCount: 1, Deadline: at(36)}}})
		},
		func() error {
			return m.change(ctx, broker.GroupChange{Topic: "orders", Group: "billing", Remove: []int64{2}, Now: at(7),
				Set: map[int64]broker.PendingEntry{1: {DeliveryCount: 2, Deadline: at(67)}}})
		},
		// audit: 1 delivered and dead-lettered to orders.dlq.
		func() error {
			return m.change(ctx, broker.GroupChange{Topic: "orders", Group: "audit", NextOffset: 2, Now: at(8),
				Set: map[int64]broker.PendingEntry{1: {DeliveryCount: 5, Deadline: at(38)}}})
		},
		func() error {
			return m.change(ctx, broker.GroupChange{Topic: "orders", Group: "audit", Remove: []int64{1}, Now: at(9),
				DLQTopic: "orders.dlq", DLQSettings: broker.TopicSettings{AckWait: 30 * time.Second},
				DeadLetters: []broker.NewMessage{msg(`{"id":1}`, "content-type", "application/json",
					broker.HeaderDLQTopic, "orders", broker.HeaderDLQOffset, "1", broker.HeaderDLQGroup, "audit", broker.HeaderDLQReason, broker.ReasonMaxDeliver)}})
		},
		// events: a group, then retention drops the first message.
		func() error { return m.group(ctx, "events", "reader", at(10)) },
		func() error { return m.keepLast(ctx, "events", 2) },
	}
	for i, step := range steps {
		if err := step(); err != nil {
			return Fixture{}, fmt.Errorf("step %d: %w", i+1, err)
		}
	}

	fx = Fixture{Version: version, FormatVersion: sqlite.FormatVersion}
	for _, name := range slices.Sorted(maps.Keys(m.topics)) {
		t := m.topics[name]
		slices.SortFunc(t.Groups, func(a, b Group) int { return cmp.Compare(a.Name, b.Name) })
		for i := range t.Groups {
			slices.SortFunc(t.Groups[i].Pending, func(a, b Pending) int { return cmp.Compare(a.Offset, b.Offset) })
		}
		fx.Topics = append(fx.Topics, *t)
	}
	return fx, nil
}
