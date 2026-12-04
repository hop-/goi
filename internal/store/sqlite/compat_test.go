package sqlite_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/store/sqlite"
)

// compatFixture is the shape of testdata/compat/<version>/expected.json,
// written by compatgen. Every fixture already committed uses it: only add
// fields.
type compatFixture struct {
	Version       string `json:"version"`
	FormatVersion int    `json:"format_version"`
	Topics        []struct {
		Name        string `json:"name"`
		CreatedAtMS int64  `json:"created_at_ms"`
		MaxAgeMS    int64  `json:"max_age_ms"`
		MaxMessages int64  `json:"max_messages"`
		AckWaitMS   int64  `json:"ack_wait_ms"`
		MaxDeliver  int    `json:"max_deliver"`
		NextOffset  int64  `json:"next_offset"`
		Messages    []struct {
			Offset        int64             `json:"offset"`
			PublishedAtMS int64             `json:"published_at_ms"`
			Headers       map[string]string `json:"headers"`
			Payload       []byte            `json:"payload"`
		} `json:"messages"`
		Groups []struct {
			Name        string `json:"name"`
			CreatedAtMS int64  `json:"created_at_ms"`
			NextOffset  int64  `json:"next_offset"`
			Pending     []struct {
				Offset        int64 `json:"offset"`
				DeliveryCount int   `json:"delivery_count"`
				DeadlineMS    int64 `json:"deadline_ms"`
			} `json:"pending"`
		} `json:"groups"`
	} `json:"topics"`
}

// TestCompatFixtures opens the goi.db of every release fixture
// (testdata/compat/<version>/data, see the README there) with this build,
// through any migrations, and checks it reads exactly the content the
// release wrote and still takes writes (spec §5.3, R-29). It skips until
// the first release commits a fixture.
func TestCompatFixtures(t *testing.T) {
	fixtures, err := filepath.Glob(filepath.Join("testdata", "compat", "v*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(fixtures) == 0 {
		t.Skip("no compatibility fixtures yet: each release adds one (testdata/compat/README.md)")
	}
	for _, dir := range fixtures {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			checkCompatFixture(t, dir)
		})
	}
}

// checkCompatFixture checks one fixture directory against this build.
func checkCompatFixture(t *testing.T, fixture string) {
	t.Helper()
	ctx := context.Background()
	raw, err := os.ReadFile(filepath.Join(fixture, "expected.json"))
	if err != nil {
		t.Fatal(err)
	}
	var want compatFixture
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatalf("expected.json: %v", err)
	}
	db, err := os.ReadFile(filepath.Join(fixture, "data", sqlite.FileName))
	if err != nil {
		t.Fatal(err)
	}
	// Opening may migrate the file and switches it to WAL: use a copy.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, sqlite.FileName), db, 0o600); err != nil {
		t.Fatal(err)
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := sqlite.Open(ctx, dir, sqlite.Options{Logger: quiet, NoCreate: true})
	if err != nil {
		t.Fatalf("Open %s (storage format %d): %v", want.Version, want.FormatVersion, err)
	}
	closed := false
	defer func() {
		if !closed {
			if err := s.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		}
	}()

	topics, err := s.ListTopics(ctx)
	if err != nil {
		t.Fatalf("ListTopics: %v", err)
	}
	if len(topics) != len(want.Topics) {
		t.Fatalf("%d topics, want %d", len(topics), len(want.Topics))
	}
	for i, wt := range want.Topics {
		got := topics[i]
		wantSet := broker.TopicSettings{
			MaxAge: time.Duration(wt.MaxAgeMS) * time.Millisecond, MaxMessages: wt.MaxMessages,
			AckWait: time.Duration(wt.AckWaitMS) * time.Millisecond, MaxDeliver: wt.MaxDeliver,
		}
		if got.Name != wt.Name || got.CreatedAt.UnixMilli() != wt.CreatedAtMS || got.Settings != wantSet {
			t.Fatalf("topic %d = %+v, want %s created %d settings %+v", i, got, wt.Name, wt.CreatedAtMS, wantSet)
		}
		counts, err := s.Counts(ctx, wt.Name)
		if err != nil || counts.NextOffset != wt.NextOffset || counts.Count != int64(len(wt.Messages)) {
			t.Fatalf("Counts(%s) = %+v, %v; want next %d, %d messages", wt.Name, counts, err, wt.NextOffset, len(wt.Messages))
		}
		msgs, err := s.ReadRange(ctx, wt.Name, 1, len(wt.Messages)+1, 0)
		if err != nil {
			t.Fatalf("ReadRange(%s): %v", wt.Name, err)
		}
		if len(msgs) != len(wt.Messages) {
			t.Fatalf("%s: %d messages, want %d", wt.Name, len(msgs), len(wt.Messages))
		}
		for j, wm := range wt.Messages {
			m := msgs[j]
			if m.Offset != wm.Offset || m.PublishedAt.UnixMilli() != wm.PublishedAtMS ||
				!bytes.Equal(m.Payload, wm.Payload) || !maps.Equal(m.Headers, wm.Headers) {
				t.Fatalf("%s message %d = %+v, want %+v", wt.Name, j, m, wm)
			}
		}
		groups, err := s.ListGroups(ctx, wt.Name)
		if err != nil {
			t.Fatalf("ListGroups(%s): %v", wt.Name, err)
		}
		if len(groups) != len(wt.Groups) {
			t.Fatalf("%s: %d groups, want %d", wt.Name, len(groups), len(wt.Groups))
		}
		for j, wg := range wt.Groups {
			g := groups[j]
			if g.Name != wg.Name || g.CreatedAt.UnixMilli() != wg.CreatedAtMS || g.NextOffset != wg.NextOffset || len(g.Pending) != len(wg.Pending) {
				t.Fatalf("%s group %d = %+v, want %+v", wt.Name, j, g, wg)
			}
			for _, wp := range wg.Pending {
				p, ok := g.Pending[wp.Offset]
				if !ok || p.DeliveryCount != wp.DeliveryCount || p.Deadline.UnixMilli() != wp.DeadlineMS {
					t.Fatalf("%s group %s pending %d = %+v (%v), want %+v", wt.Name, wg.Name, wp.Offset, p, ok, wp)
				}
			}
		}
	}

	// The opened file takes writes and reopens with them.
	if len(want.Topics) > 0 {
		name := want.Topics[0].Name
		offs, err := s.Append(ctx, name, []broker.NewMessage{{Payload: []byte("after upgrade")}}, time.Now())
		if err != nil || len(offs) != 1 || offs[0] != want.Topics[0].NextOffset {
			t.Fatalf("Append after open = %v, %v; want offset %d", offs, err, want.Topics[0].NextOffset)
		}
		closed = true
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		s2, err := sqlite.Open(ctx, dir, sqlite.Options{Logger: quiet, NoCreate: true})
		if err != nil {
			t.Fatalf("reopen: %v", err)
		}
		defer func() {
			if err := s2.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		}()
		if c, err := s2.Counts(ctx, name); err != nil || c.NextOffset != want.Topics[0].NextOffset+1 {
			t.Fatalf("Counts after reopen = %+v, %v", c, err)
		}
	}
}
