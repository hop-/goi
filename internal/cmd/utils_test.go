package cmd

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hop-/goi/internal/broker"
	"github.com/hop-/goi/internal/store/sqlite"
)

// seedStore writes a small data directory: topic "orders" with 3 messages
// and group "billing" (1 acked, 2 in flight, one of them expired), and an
// empty topic "quiet". It returns the directory.
func seedStore(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	s, err := sqlite.Open(ctx, dir, sqlite.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}()
	at := time.UnixMilli(1_760_000_000_000)
	set := broker.TopicSettings{MaxAge: time.Hour, MaxMessages: 10, AckWait: 30 * time.Second, MaxDeliver: 5}
	for _, name := range []string{"orders", "quiet"} {
		if _, err := s.CreateTopic(ctx, name, set, at); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Append(ctx, "orders", []broker.NewMessage{{Payload: []byte("aa")}, {Payload: []byte("bb")}, {Payload: []byte("cc")}}, at); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetOrCreateGroup(ctx, "orders", "billing", broker.StartEarliest, at); err != nil {
		t.Fatal(err)
	}
	far := time.Now().Add(time.Hour)
	if err := s.ApplyGroupChange(ctx, broker.GroupChange{Topic: "orders", Group: "billing", NextOffset: 3,
		Set: map[int64]broker.PendingEntry{2: {DeliveryCount: 1, Deadline: at}, 1: {DeliveryCount: 1, Deadline: far}}}); err != nil {
		t.Fatal(err)
	}
	// Ack 1: only 2 (expired) stays pending.
	if err := s.ApplyGroupChange(ctx, broker.GroupChange{Topic: "orders", Group: "billing", Remove: []int64{1}}); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestUtilsStatsText(t *testing.T) {
	dir := seedStore(t)
	code, out, errOut := run(t, context.Background(), nil, "utils", "stats", "-R", dir)
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	for _, want := range []string{
		filepath.Join(dir, "goi.db") + ": storage format 1,",
		"orders: 3 message(s), 6 bytes, offsets 1-3 (next 4), 1 group(s); max_age 1h0m0s, max_messages 10, ack_wait 30s, max_deliver 5",
		"└─ billing: next 3, ack floor 1, pending 1 (1 expired), lag 1",
		"quiet: no messages (next 1), 0 group(s); max_age",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	// F-050: an empty topic has no offset range to print.
	if strings.Contains(out, "offsets 0-0") || strings.Contains(out, "quiet: 0 message(s)") {
		t.Errorf("empty topic printed as a range:\n%s", out)
	}
}

func TestUtilsStatsJSON(t *testing.T) {
	dir := seedStore(t)
	code, out, errOut := run(t, context.Background(), map[string]string{"ROOT_DIR": dir}, "utils", "stats", "--format", "json")
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	var rep utilsStatsJSON
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if rep.Path != filepath.Join(dir, "goi.db") || rep.FormatVersion != sqlite.FormatVersion || rep.FileBytes <= 0 || len(rep.Topics) != 2 {
		t.Fatalf("report = %+v", rep)
	}
	o := rep.Topics[0]
	if o.Name != "orders" || o.FirstOffset != 1 || o.NextOffset != 4 || o.Count != 3 || o.Bytes != 6 ||
		o.Settings.AckWait != "30s" || o.Settings.MaxDeliver != 5 || len(o.Groups) != 1 {
		t.Fatalf("orders = %+v", o)
	}
	g := o.Groups[0]
	if g.Name != "billing" || g.NextOffset != 3 || g.AckFloor != 1 || g.Pending != 1 || g.Expired != 1 || g.Lag != 1 || g.CreatedAt == "" {
		t.Fatalf("billing = %+v", g)
	}
	if q := rep.Topics[1]; q.Name != "quiet" || q.Count != 0 || q.Groups == nil {
		t.Fatalf("quiet = %+v (groups must be [] in JSON)", q)
	}
}

func TestUtilsStatsNoTopics(t *testing.T) {
	dir := t.TempDir()
	s, err := sqlite.Open(context.Background(), dir, sqlite.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	code, out, _ := run(t, context.Background(), nil, "utils", "stats", "-R", dir)
	if code != 0 || !strings.Contains(out, "No topics") {
		t.Fatalf("exit %d, output %q", code, out)
	}
}

func TestUtilsVerifyOK(t *testing.T) {
	dir := seedStore(t)
	code, out, errOut := run(t, context.Background(), nil, "utils", "verify", "-R", dir)
	if code != 0 || errOut != "" {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if !strings.HasPrefix(out, "verify: ok: ") || !strings.Contains(out, "2 topic(s), 1 group(s), 3 message(s), 1 pending") {
		t.Fatalf("output %q", out)
	}
	code, out, _ = run(t, context.Background(), nil, "utils", "verify", "-R", dir, "-f", "json")
	var rep sqlite.VerifyReport
	if code != 0 || json.Unmarshal([]byte(out), &rep) != nil || !rep.OK || rep.Problems == nil || len(rep.Problems) != 0 {
		t.Fatalf("json: exit %d, %q", code, out)
	}
}

// verify checks without writing: a current-format goi.db keeps its bytes
// (no upgrade, no journal change) once the store is closed.
func TestUtilsVerifyLeavesFileUnchanged(t *testing.T) {
	dir := seedStore(t)
	path := filepath.Join(dir, "goi.db")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := run(t, context.Background(), nil, "utils", "verify", "-R", dir); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Error("verify changed goi.db")
	}
}

// verify exits 1 and lists each broken invariant.
func TestUtilsVerifyProblemsExit1(t *testing.T) {
	dir := seedStore(t)
	db, err := sql.Open("sqlite", filepath.Join(dir, "goi.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE groups SET next_offset = 99`); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := run(t, context.Background(), nil, "utils", "verify", "-R", dir)
	// F-057: names are quoted with Go's %q, like goi's other messages.
	if !strings.Contains(out, `group "billing" of topic "orders": next offset 99 > topic next offset 4`) {
		t.Errorf("problem line not Go-quoted:\n%s", out)
	}
	if code != 1 || !strings.Contains(out, "next offset 99 > topic next offset 4") || !strings.Contains(out, "verify: 1 problem(s): ") ||
		!strings.Contains(errOut, "Error: verify found problems: 1") {
		t.Fatalf("exit %d, out %q, stderr %q", code, out, errOut)
	}
	for i := range 105 { // more than the report lists
		if _, err := db.Exec(`INSERT INTO pending (group_id, "offset", delivery_count, deadline) VALUES (?, 1, 1, 0)`, 1000+i); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = run(t, context.Background(), nil, "utils", "verify", "-R", dir)
	if code != 1 || !strings.Contains(errOut, "Error: verify found problems: 106") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	for _, want := range []string{"foreign key: a pending row references a missing groups row", "... 6 more problem(s) not shown", "verify: 106 problem(s): "} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

// R-29 through verify: a file that isn't a goi database is a reported
// problem (exit 1), in text and JSON.
func TestUtilsVerifyIncompatibleFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "goi.db"), []byte(strings.Repeat("junk ", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := run(t, context.Background(), nil, "utils", "verify", "-R", dir)
	if code != 1 || !strings.Contains(out, "not a goi database") || !strings.Contains(errOut, "verify found problems: 1") {
		t.Fatalf("exit %d, out %q, stderr %q", code, out, errOut)
	}
	// F-050: the format of a file that failed the format check is unknown.
	if !strings.Contains(out, ", storage format unknown, ") {
		t.Errorf("summary doesn't report the format as unknown:\n%s", out)
	}
	_, out, _ = run(t, context.Background(), nil, "utils", "verify", "-R", dir, "--format", "json")
	var rep sqlite.VerifyReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil || rep.OK || len(rep.Problems) != 1 || rep.FormatVersion != 0 {
		t.Fatalf("json report = %+v, %v; want one problem and format_version 0 (unknown)", rep, err)
	}
}

// F-050, F-053: a goi file of a newer format is a problem with an unknown
// format in the summary, and verify leaves its bytes as they were.
func TestUtilsVerifyNewerFormatUnknownAndUntouched(t *testing.T) {
	dir := seedStore(t)
	path := filepath.Join(dir, "goi.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", sqlite.FormatVersion+1)); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	code, out, errOut := run(t, context.Background(), nil, "utils", "verify", "-R", dir)
	if code != 1 || !strings.Contains(out, "created by a newer goi") || !strings.Contains(out, "storage format unknown") ||
		!strings.Contains(errOut, "verify found problems: 1") {
		t.Fatalf("exit %d, out %q, stderr %q", code, out, errOut)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Error("verify changed a newer-format goi.db")
	}
}

// R-29, 019 F-029: on a file of the previous storage format, which the
// server would upgrade, goi utils verify reports that it needs an upgrade,
// exits 1, and changes no byte of the directory. goi has one format, so
// the test passes the store a next format (FormatVersion+1) with a
// migration from today's, through the openSQLite seam; the migration must
// never run.
func TestUtilsVerifyNeedsUpgrade(t *testing.T) {
	dir := seedStore(t)
	before := dirBytes(t, dir)
	var migrated bool
	s := defaultSeams()
	s.openSQLite = func(ctx context.Context, dir string, opts sqlite.Options) (*sqlite.Store, error) {
		opts.Format = &sqlite.Format{Version: sqlite.FormatVersion + 1, Migrations: []sqlite.Migration{{
			From:    sqlite.FormatVersion,
			Migrate: func(context.Context, *sql.Tx) error { migrated = true; return nil },
		}}}
		return sqlite.Open(ctx, dir, opts)
	}
	code, out, errOut := runWith(t, context.Background(), nil, s, "utils", "verify", "-R", dir)
	if code != 1 || !strings.Contains(out, "needs upgrade") || !strings.Contains(errOut, "verify found problems: 1") {
		t.Fatalf("exit %d, out %q, stderr %q", code, out, errOut)
	}
	_, out, _ = runWith(t, context.Background(), nil, s, "utils", "verify", "-R", dir, "--format", "json")
	var rep sqlite.VerifyReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil || rep.OK || len(rep.Problems) != 1 ||
		!strings.Contains(rep.Problems[0], "needs upgrade") {
		t.Fatalf("json report = %+v, %v; want one needs-upgrade problem", rep, err)
	}
	if migrated {
		t.Error("verify ran the migration")
	}
	after := dirBytes(t, dir)
	if len(after) != len(before) {
		t.Errorf("files before verify %v, after %v", keys(before), keys(after))
	}
	for name, b := range before {
		if string(after[name]) != string(b) {
			t.Errorf("verify changed %s", name)
		}
	}
}

// dirBytes returns the contents of every file in dir by name.
func dirBytes(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string][]byte{}
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		m[e.Name()] = b
	}
	return m
}

func keys(m map[string][]byte) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	return ks
}

// R-30, AC-19: while a server (here, an open store) holds the directory,
// both commands fail with the lock message and the client hint.
func TestUtilsLockHeld(t *testing.T) {
	dir := seedStore(t)
	s, err := sqlite.Open(context.Background(), dir, sqlite.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, sub := range []string{"stats", "verify"} {
		code, _, errOut := run(t, context.Background(), nil, "utils", sub, "-R", dir)
		if code != 1 || !strings.Contains(errOut, "data directory is in use by another goi process") ||
			!strings.Contains(errOut, "goi client topics stats") {
			t.Errorf("utils %s: exit %d, stderr %q", sub, code, errOut)
		}
	}
}

// The offline commands never create a database.
func TestUtilsNoDatabase(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	for _, sub := range []string{"stats", "verify"} {
		code, _, errOut := run(t, context.Background(), nil, "utils", sub, "-R", dir)
		if code != 1 || !strings.Contains(errOut, "no goi database") {
			t.Errorf("utils %s: exit %d, stderr %q", sub, code, errOut)
		}
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("directory created: %v", err)
	}
}

func TestUtilsBadFormatAndHelp(t *testing.T) {
	for _, sub := range []string{"stats", "verify"} {
		code, _, errOut := run(t, context.Background(), nil, "utils", sub, "--format", "xml")
		if code != 1 || !strings.Contains(errOut, `invalid --format "xml"`) {
			t.Errorf("utils %s: exit %d, stderr %q", sub, code, errOut)
		}
	}
	code, out, _ := run(t, context.Background(), nil, "utils")
	if code != 0 || !strings.Contains(out, "stats") || !strings.Contains(out, "verify") || !strings.Contains(out, "--root") {
		t.Errorf("utils help: exit %d, %q", code, out)
	}
}

// F-025 (plan 019): stats and verify both open the store with NoUpgrade and
// NoCreate, so neither ever upgrades or creates a database.
func TestUtilsOpenWithoutUpgrade(t *testing.T) {
	dir := seedStore(t)
	var got []sqlite.Options
	s := defaultSeams()
	s.openSQLite = func(ctx context.Context, dir string, opts sqlite.Options) (*sqlite.Store, error) {
		got = append(got, opts)
		return sqlite.Open(ctx, dir, opts)
	}
	for _, sub := range []string{"stats", "verify"} {
		got = nil
		if code, _, errOut := runWith(t, context.Background(), nil, s, "utils", sub, "-R", dir); code != 0 {
			t.Fatalf("utils %s: exit %d, stderr %q", sub, code, errOut)
		}
		if len(got) != 1 || !got[0].NoUpgrade || !got[0].NoCreate {
			t.Errorf("utils %s opened the store with %+v, want one open with NoUpgrade and NoCreate", sub, got)
		}
	}
}

// F-030 (plan 019): a pending entry whose delivery count is 0 (given back,
// waiting for redelivery) still counts as pending, and as expired only when
// its deadline passed.
func TestUtilsStatsCountZeroPending(t *testing.T) {
	dir := seedStore(t)
	ctx := context.Background()
	s, err := sqlite.Open(ctx, dir, sqlite.Options{})
	if err != nil {
		t.Fatal(err)
	}
	at := time.UnixMilli(1_760_000_000_000)
	if _, err := s.GetOrCreateGroup(ctx, "orders", "audit", broker.StartEarliest, at); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyGroupChange(ctx, broker.GroupChange{Topic: "orders", Group: "audit", NextOffset: 3,
		Set: map[int64]broker.PendingEntry{1: {DeliveryCount: 0, Deadline: time.Now().Add(time.Hour)}, 2: {DeliveryCount: 0, Deadline: at}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := run(t, ctx, nil, "utils", "stats", "-R", dir, "--format", "json")
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	var rep utilsStatsJSON
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, g := range rep.Topics[0].Groups {
		if g.Name == "audit" {
			if g.Pending != 2 || g.Expired != 1 || g.AckFloor != 0 {
				t.Fatalf("audit = %+v, want 2 pending, 1 expired, ack floor 0", g)
			}
			return
		}
	}
	t.Fatalf("no audit group in %+v", rep.Topics[0].Groups)
}

// Stats reports a file it can't read (here a newer format) and leaves its
// bytes as they were.
func TestUtilsStatsLeavesOtherFormatUntouched(t *testing.T) {
	dir := seedStore(t)
	path := filepath.Join(dir, "goi.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", sqlite.FormatVersion+1)); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	code, _, errOut := run(t, context.Background(), nil, "utils", "stats", "-R", dir)
	if code != 1 || !strings.Contains(errOut, "newer goi") {
		t.Fatalf("exit %d, stderr %q; want 1 and the newer-format error", code, errOut)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Error("stats changed a goi.db it could not read")
	}
	if _, err := os.Stat(path + "-wal"); err == nil {
		t.Error("stats left a WAL file next to a goi.db it could not read")
	}
}
