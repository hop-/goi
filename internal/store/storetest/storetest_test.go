package storetest_test

import (
	"context"
	"errors"
	"flag"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/store/memory"
	"github.com/hop-/goi/internal/store/storetest"
)

// TestRunOverMemory runs the suite against the memory store, so the suite
// itself is exercised (and counted) in its own package.
func TestRunOverMemory(t *testing.T) {
	storetest.Run(t, newMemory)
}

func newMemory(t *testing.T) broker.Store {
	s := memory.New()
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return s
}

// brokenEnv selects the broken store TestBrokenStoreChild runs the suite
// against; it is set only in the child processes of
// TestSuiteCatchesBrokenStores.
const brokenEnv = "GOI_STORETEST_BROKEN"

// TestSuiteCatchesBrokenStores checks that the suite fails for stores that
// break the contract. Each broken store runs in a child process of this
// test binary (a failing suite fails the test that runs it), sharing the
// coverage directory so the suite's failure paths count.
func TestSuiteCatchesBrokenStores(t *testing.T) {
	if os.Getenv(brokenEnv) != "" {
		t.Skip("in a child process")
	}
	if testing.Short() {
		t.Skip("spawns child processes")
	}
	for _, kind := range []string{"failing", "zero", "nosentinel", "noop", "sloppy"} {
		t.Run(kind, func(t *testing.T) {
			args := []string{"-test.run=^TestBrokenStoreChild$", "-test.count=1"}
			if f := flag.Lookup("test.gocoverdir"); f != nil && f.Value.String() != "" {
				args = append(args, "-test.gocoverdir="+f.Value.String())
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], args...)
			cmd.Env = append(os.Environ(), brokenEnv+"="+kind)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) {
				t.Fatalf("the suite passed a %s store (err %v):\n%s", kind, err, out)
			}
			if !strings.Contains(string(out), "--- FAIL: TestBrokenStoreChild") {
				t.Errorf("child output has no suite failure:\n%s", out)
			}
		})
	}
}

// TestBrokenStoreChild is the child side of TestSuiteCatchesBrokenStores.
func TestBrokenStoreChild(t *testing.T) {
	kind := os.Getenv(brokenEnv)
	if kind == "" {
		t.Skip("run by TestSuiteCatchesBrokenStores")
	}
	storetest.Run(t, func(t *testing.T) broker.Store {
		mem := newMemory(t)
		switch kind {
		case "failing":
			return failingStore{}
		case "zero":
			return zeroStore{}
		case "nosentinel":
			return noSentinelStore{mem}
		case "noop":
			return noopStore{mem}
		case "sloppy":
			return sloppyStore{mem}
		}
		t.Fatalf("unknown broken store %q", kind)
		return nil
	})
}

var errBroken = errors.New("broken store")

// failingStore fails every call.
type failingStore struct{}

func (failingStore) CreateTopic(context.Context, string, broker.TopicSettings, time.Time) (broker.TopicInfo, error) {
	return broker.TopicInfo{}, errBroken
}
func (failingStore) GetTopic(context.Context, string) (broker.TopicInfo, error) {
	return broker.TopicInfo{}, errBroken
}
func (failingStore) ListTopics(context.Context) ([]broker.TopicInfo, error) { return nil, errBroken }
func (failingStore) UpdateTopic(context.Context, string, broker.TopicSettings) (broker.TopicInfo, error) {
	return broker.TopicInfo{}, errBroken
}
func (failingStore) DeleteTopic(context.Context, string) error { return errBroken }
func (failingStore) Append(context.Context, string, []broker.NewMessage, time.Time) ([]int64, error) {
	return nil, errBroken
}
func (failingStore) ReadRange(context.Context, string, int64, int, int64) ([]broker.Message, error) {
	return nil, errBroken
}
func (failingStore) ReadMessages(context.Context, string, []int64) ([]broker.Message, error) {
	return nil, errBroken
}
func (failingStore) Counts(context.Context, string) (broker.TopicCounts, error) {
	return broker.TopicCounts{}, errBroken
}
func (failingStore) GetOrCreateGroup(context.Context, string, string, broker.Start, time.Time) (broker.GroupState, error) {
	return broker.GroupState{}, errBroken
}
func (failingStore) GetGroup(context.Context, string, string) (broker.GroupState, error) {
	return broker.GroupState{}, errBroken
}
func (failingStore) ListGroups(context.Context, string) ([]broker.GroupState, error) {
	return nil, errBroken
}
func (failingStore) DeleteGroup(context.Context, string, string) error          { return errBroken }
func (failingStore) ApplyGroupChange(context.Context, broker.GroupChange) error { return errBroken }
func (failingStore) ResetGroup(context.Context, string, string, broker.ResetTarget, time.Time) (broker.GroupState, error) {
	return broker.GroupState{}, errBroken
}
func (failingStore) ApplyRetention(context.Context, string, time.Time, int64) (broker.RetentionResult, error) {
	return broker.RetentionResult{}, errBroken
}
func (failingStore) PurgeTopic(context.Context, string) error { return errBroken }
func (failingStore) ReplayDLQ(context.Context, string, string, int, time.Time, func(broker.Message) broker.NewMessage) ([]int64, error) {
	return nil, errBroken
}
func (failingStore) Close() error { return errBroken }

// zeroStore succeeds at everything and stores nothing. Reads return one
// blank message and groups an empty pending map, so the suite reports
// mismatches instead of panicking on an empty result.
type zeroStore struct{}

func blank() []broker.Message {
	return []broker.Message{{Headers: map[string]string{}, Payload: []byte("zzz")}}
}

func (zeroStore) CreateTopic(context.Context, string, broker.TopicSettings, time.Time) (broker.TopicInfo, error) {
	return broker.TopicInfo{}, nil
}
func (zeroStore) GetTopic(context.Context, string) (broker.TopicInfo, error) {
	return broker.TopicInfo{}, nil
}
func (zeroStore) ListTopics(context.Context) ([]broker.TopicInfo, error) { return nil, nil }
func (zeroStore) UpdateTopic(context.Context, string, broker.TopicSettings) (broker.TopicInfo, error) {
	return broker.TopicInfo{}, nil
}
func (zeroStore) DeleteTopic(context.Context, string) error { return nil }
func (zeroStore) Append(_ context.Context, _ string, msgs []broker.NewMessage, _ time.Time) ([]int64, error) {
	return make([]int64, len(msgs)), nil
}
func (zeroStore) ReadRange(context.Context, string, int64, int, int64) ([]broker.Message, error) {
	return blank(), nil
}
func (zeroStore) ReadMessages(context.Context, string, []int64) ([]broker.Message, error) {
	return blank(), nil
}
func (zeroStore) Counts(context.Context, string) (broker.TopicCounts, error) {
	return broker.TopicCounts{}, nil
}
func (zeroStore) GetOrCreateGroup(context.Context, string, string, broker.Start, time.Time) (broker.GroupState, error) {
	return broker.GroupState{Pending: map[int64]broker.PendingEntry{}}, nil
}
func (zeroStore) GetGroup(context.Context, string, string) (broker.GroupState, error) {
	return broker.GroupState{Pending: map[int64]broker.PendingEntry{}}, nil
}
func (zeroStore) ListGroups(context.Context, string) ([]broker.GroupState, error) { return nil, nil }
func (zeroStore) DeleteGroup(context.Context, string, string) error               { return nil }
func (zeroStore) ApplyGroupChange(context.Context, broker.GroupChange) error      { return nil }
func (zeroStore) ResetGroup(context.Context, string, string, broker.ResetTarget, time.Time) (broker.GroupState, error) {
	return broker.GroupState{Pending: map[int64]broker.PendingEntry{}}, nil
}
func (zeroStore) ApplyRetention(context.Context, string, time.Time, int64) (broker.RetentionResult, error) {
	return broker.RetentionResult{}, nil
}
func (zeroStore) PurgeTopic(context.Context, string) error { return nil }
func (zeroStore) ReplayDLQ(context.Context, string, string, int, time.Time, func(broker.Message) broker.NewMessage) ([]int64, error) {
	return nil, nil
}
func (zeroStore) Close() error { return nil }

// noSentinelStore is the memory store with every error flattened, so no
// error wraps a broker sentinel.
type noSentinelStore struct{ broker.Store }

func flat(err error) error {
	if err == nil {
		return nil
	}
	return errors.New(err.Error())
}

func (s noSentinelStore) CreateTopic(ctx context.Context, n string, st broker.TopicSettings, now time.Time) (broker.TopicInfo, error) {
	i, err := s.Store.CreateTopic(ctx, n, st, now)
	return i, flat(err)
}
func (s noSentinelStore) GetTopic(ctx context.Context, n string) (broker.TopicInfo, error) {
	i, err := s.Store.GetTopic(ctx, n)
	return i, flat(err)
}
func (s noSentinelStore) UpdateTopic(ctx context.Context, n string, st broker.TopicSettings) (broker.TopicInfo, error) {
	i, err := s.Store.UpdateTopic(ctx, n, st)
	return i, flat(err)
}
func (s noSentinelStore) DeleteTopic(ctx context.Context, n string) error {
	return flat(s.Store.DeleteTopic(ctx, n))
}
func (s noSentinelStore) Append(ctx context.Context, n string, m []broker.NewMessage, now time.Time) ([]int64, error) {
	o, err := s.Store.Append(ctx, n, m, now)
	return o, flat(err)
}
func (s noSentinelStore) ReadRange(ctx context.Context, n string, from int64, limit int, maxBytes int64) ([]broker.Message, error) {
	m, err := s.Store.ReadRange(ctx, n, from, limit, maxBytes)
	return m, flat(err)
}
func (s noSentinelStore) Counts(ctx context.Context, n string) (broker.TopicCounts, error) {
	c, err := s.Store.Counts(ctx, n)
	return c, flat(err)
}
func (s noSentinelStore) GetGroup(ctx context.Context, n, g string) (broker.GroupState, error) {
	st, err := s.Store.GetGroup(ctx, n, g)
	return st, flat(err)
}
func (s noSentinelStore) DeleteGroup(ctx context.Context, n, g string) error {
	return flat(s.Store.DeleteGroup(ctx, n, g))
}
func (s noSentinelStore) ApplyGroupChange(ctx context.Context, c broker.GroupChange) error {
	return flat(s.Store.ApplyGroupChange(ctx, c))
}
func (s noSentinelStore) ResetGroup(ctx context.Context, n, g string, tg broker.ResetTarget, now time.Time) (broker.GroupState, error) {
	st, err := s.Store.ResetGroup(ctx, n, g, tg, now)
	return st, flat(err)
}
func (s noSentinelStore) PurgeTopic(ctx context.Context, n string) error {
	return flat(s.Store.PurgeTopic(ctx, n))
}

// noopStore is the memory store whose state changes after the first
// append and group creation are silently dropped.
type noopStore struct{ broker.Store }

func (s noopStore) UpdateTopic(ctx context.Context, n string, _ broker.TopicSettings) (broker.TopicInfo, error) {
	return s.Store.GetTopic(ctx, n)
}
func (noopStore) DeleteTopic(context.Context, string) error                  { return nil }
func (noopStore) DeleteGroup(context.Context, string, string) error          { return nil }
func (noopStore) ApplyGroupChange(context.Context, broker.GroupChange) error { return nil }
func (s noopStore) ResetGroup(ctx context.Context, n, g string, _ broker.ResetTarget, now time.Time) (broker.GroupState, error) {
	return s.Store.GetOrCreateGroup(ctx, n, g, broker.StartEarliest, now)
}
func (noopStore) ApplyRetention(context.Context, string, time.Time, int64) (broker.RetentionResult, error) {
	return broker.RetentionResult{}, nil
}
func (noopStore) PurgeTopic(context.Context, string) error { return nil }
func (noopStore) ReplayDLQ(context.Context, string, string, int, time.Time, func(broker.Message) broker.NewMessage) ([]int64, error) {
	return nil, nil
}
func (noopStore) Close() error { return nil }

// sloppyStore is the memory store with loose reads: no bounds on ranges,
// empty lists and counts, and every new group at the earliest offset.
type sloppyStore struct{ broker.Store }

func (s sloppyStore) ReadRange(ctx context.Context, n string, from int64, _ int, _ int64) ([]broker.Message, error) {
	return s.Store.ReadRange(ctx, n, from, 1000, 0)
}
func (s sloppyStore) ReadMessages(ctx context.Context, n string, _ []int64) ([]broker.Message, error) {
	return s.Store.ReadRange(ctx, n, 0, 1000, 0)
}
func (sloppyStore) ListTopics(context.Context) ([]broker.TopicInfo, error)          { return nil, nil }
func (sloppyStore) ListGroups(context.Context, string) ([]broker.GroupState, error) { return nil, nil }
func (sloppyStore) Counts(context.Context, string) (broker.TopicCounts, error) {
	return broker.TopicCounts{}, nil
}
func (s sloppyStore) GetOrCreateGroup(ctx context.Context, n, g string, _ broker.Start, now time.Time) (broker.GroupState, error) {
	return s.Store.GetOrCreateGroup(ctx, n, g, broker.StartEarliest, now)
}
