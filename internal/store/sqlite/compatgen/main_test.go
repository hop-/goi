package main

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/store/sqlite"
)

func TestRunUsage(t *testing.T) {
	ctx := context.Background()
	exists := t.TempDir()
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"no flags", nil, "usage"},
		{"no version", []string{"-out", filepath.Join(t.TempDir(), "f")}, "usage"},
		{"extra argument", []string{"-out", filepath.Join(t.TempDir(), "f"), "-version", "v1", "x"}, "usage"},
		{"bad flag", []string{"-nope"}, "not defined"},
		{"out exists", []string{"-out", exists, "-version", "v1"}, "exists"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			err := run(ctx, tc.args, &stderr)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("run(%q) = %v, want %q", tc.args, err, tc.want)
			}
		})
	}
}

// The generated fixture is goi.db alone plus expected.json, and the
// database reads back exactly as expected.json says.
func TestRunWritesFixture(t *testing.T) {
	ctx := context.Background()
	out := filepath.Join(t.TempDir(), "v9.9.9")
	if err := run(ctx, []string{"-out", out, "-version", "v9.9.9"}, &bytes.Buffer{}); err != nil {
		t.Fatalf("run: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(out, "data"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != sqlite.FileName {
		t.Fatalf("data/ holds %v, want only %s", entries, sqlite.FileName)
	}
	raw, err := os.ReadFile(filepath.Join(out, "expected.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fx Fixture
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatal(err)
	}
	if fx.Version != "v9.9.9" || fx.FormatVersion != sqlite.FormatVersion {
		t.Fatalf("fixture header = %q, %d", fx.Version, fx.FormatVersion)
	}
	var names []string
	for _, tp := range fx.Topics {
		names = append(names, tp.Name)
	}
	if strings.Join(names, ",") != "events,orders,orders.dlq" {
		t.Fatalf("topics = %v", names)
	}

	s, err := sqlite.Open(ctx, filepath.Join(out, "data"), sqlite.Options{NoCreate: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := snapshot(t, s); !reflect.DeepEqual(got, fx.Topics) {
		gj, _ := json.MarshalIndent(got, "", " ")
		t.Fatalf("store content differs from expected.json:\n%s\nwant:\n%s", gj, raw)
	}
}

// snapshot reads s into the fixture's shape.
func snapshot(t *testing.T, s *sqlite.Store) []Topic {
	t.Helper()
	ctx := context.Background()
	infos, err := s.ListTopics(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var out []Topic
	for _, ti := range infos {
		c, err := s.Counts(ctx, ti.Name)
		if err != nil {
			t.Fatal(err)
		}
		tp := Topic{
			Name: ti.Name, CreatedAtMS: ti.CreatedAt.UnixMilli(), NextOffset: c.NextOffset,
			MaxAgeMS: ti.Settings.MaxAge.Milliseconds(), MaxMessages: ti.Settings.MaxMessages,
			AckWaitMS: ti.Settings.AckWait.Milliseconds(), MaxDeliver: ti.Settings.MaxDeliver,
			Messages: []Message{}, Groups: []Group{},
		}
		msgs, err := s.ReadRange(ctx, ti.Name, 1, 1000, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range msgs {
			var h map[string]string
			if len(m.Headers) > 0 {
				h = maps.Clone(m.Headers)
			}
			tp.Messages = append(tp.Messages, Message{Offset: m.Offset, PublishedAtMS: m.PublishedAt.UnixMilli(), Headers: h, Payload: m.Payload})
		}
		groups, err := s.ListGroups(ctx, ti.Name)
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range groups {
			gr := Group{Name: g.Name, CreatedAtMS: g.CreatedAt.UnixMilli(), NextOffset: g.NextOffset, Pending: []Pending{}}
			for off := g.NextOffset - 1; off >= 1; off-- {
				if p, ok := g.Pending[off]; ok {
					gr.Pending = append([]Pending{{Offset: off, DeliveryCount: p.DeliveryCount, DeadlineMS: p.Deadline.UnixMilli()}}, gr.Pending...)
				}
			}
			tp.Groups = append(tp.Groups, gr)
		}
		out = append(out, tp)
	}
	return out
}

// generate fails cleanly when the store can't be opened.
func TestGenerateOpenError(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, sqlite.FileName), bytes.Repeat([]byte("junk "), 100), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := generate(context.Background(), dir, "v1"); err == nil {
		t.Fatal("generate on a junk goi.db: want an error")
	}
}

// A step that fails is reported with its number.
func TestModelStepError(t *testing.T) {
	ctx := context.Background()
	s, err := sqlite.Open(ctx, t.TempDir(), sqlite.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	m := &model{s: s, topics: map[string]*Topic{}}
	set := broker.TopicSettings{AckWait: time.Second}
	if err := m.create(ctx, "t", set, time.UnixMilli(1)); err != nil {
		t.Fatal(err)
	}
	if err := m.create(ctx, "t", set, time.UnixMilli(1)); err == nil {
		t.Fatal("duplicate create: want an error")
	}
	if err := m.append(ctx, "missing", time.UnixMilli(1)); err == nil {
		t.Fatal("append to a missing topic: want an error")
	}
	if err := m.group(ctx, "missing", "g", time.UnixMilli(1)); err == nil {
		t.Fatal("group of a missing topic: want an error")
	}
	if err := m.change(ctx, broker.GroupChange{Topic: "t", Group: "missing"}); err == nil {
		t.Fatal("change of a missing group: want an error")
	}
	if err := m.keepLast(ctx, "missing", 1); err == nil {
		t.Fatal("retention of a missing topic: want an error")
	}
}
