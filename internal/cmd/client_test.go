package cmd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/hop-/goi/internal/app"
	"github.com/hop-/goi/internal/config"
	"github.com/hop-/goi/internal/server"
	"github.com/hop-/goi/internal/testutil"
)

// clientServer runs an in-process server (memory storage) for client
// command tests and returns its URLs by transport. With tlsOn the TCP
// listener serves TLS and QUIC uses the same certificate.
func clientServer(t *testing.T, tlsOn bool) (map[string]string, testutil.Cert) {
	t.Helper()
	c := config.Default(t.TempDir())
	c.TCPPort, c.QUICPort = 0, 0
	c.MCPHTTP = false
	c.QUIC = tlsOn
	c.Storage = config.StorageMemory
	var cert testutil.Cert
	if tlsOn {
		cert = testutil.SelfSignedCert(t)
		c.TLSCert, c.TLSKey = cert.CertFile, cert.KeyFile
	}
	a, err := app.New(c, nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	res := make(chan error, 1)
	go func() { res <- a.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-res; err != nil {
			t.Errorf("server Run = %v", err)
		}
	})
	select {
	case <-a.Ready():
	case err := <-res:
		t.Fatalf("server didn't start: %v", err)
	}
	urls := map[string]string{}
	for _, l := range a.Listeners() {
		urls[l.Transport()] = l.Transport() + "://" + l.Addr().String()
	}
	return urls, cert
}

// cli runs "goi client <args>" against url and returns exit code,
// stdout and stderr.
func cli(t *testing.T, url string, args ...string) (int, string, string) {
	t.Helper()
	return run(t, context.Background(), map[string]string{"GOI_URL": url}, append([]string{"client"}, args...)...)
}

// mustCLI runs a client command that must succeed.
func mustCLI(t *testing.T, url string, args ...string) string {
	t.Helper()
	code, out, errOut := cli(t, url, args...)
	if code != 0 {
		t.Fatalf("goi client %v: exit %d, stderr %q", args, code, errOut)
	}
	return out
}

// cliJSON runs a client command with --format json and decodes stdout.
func cliJSON(t *testing.T, url string, v any, args ...string) {
	t.Helper()
	out := mustCLI(t, url, append(args, "--format", "json")...)
	if err := json.Unmarshal([]byte(out), v); err != nil {
		t.Fatalf("goi client %v: not JSON: %v\n%s", args, err, out)
	}
}

// cliStdin runs a client command with stdin.
func cliStdin(t *testing.T, url, stdin string, args ...string) (string, error) {
	t.Helper()
	cfg := config.Default(t.TempDir())
	cfg.URL = url
	root := newRootCmd(&cfg)
	var out, errOut bytes.Buffer
	root.SetArgs(append([]string{"client"}, args...))
	root.SetIn(strings.NewReader(stdin))
	root.SetOut(&out)
	root.SetErr(&errOut)
	err := root.ExecuteContext(context.Background())
	return out.String(), err
}

type deliveryOut struct {
	Topic         string            `json:"topic"`
	Offset        int64             `json:"offset"`
	DeliveryCount int               `json:"delivery_count"`
	PublishedAt   string            `json:"published_at"`
	AckDeadline   string            `json:"ack_deadline"`
	Headers       map[string]string `json:"headers"`
	Payload       string            `json:"payload"`
	Encoding      string            `json:"encoding"`
}

// AC-15: publish (args, stdin, headers), fetch (text, json, --max,
// --wait, --ack), the R-32 payload rule, and attempt-aware ack/nack/extend.
func TestClientPublishFetchSettle(t *testing.T) {
	urls, _ := clientServer(t, false)
	url := urls[server.TransportTCP]

	out := mustCLI(t, url, "publish", "orders", `{"id":1}`, "--header", "source=cli", "-H", "kind=test")
	if strings.TrimSpace(out) != "1" {
		t.Fatalf("publish text = %q, want the offset", out)
	}
	var pub struct {
		Offsets []int64 `json:"offsets"`
	}
	cliJSON(t, url, &pub, "publish", "orders", "hi")
	if len(pub.Offsets) != 1 || pub.Offsets[0] != 2 {
		t.Fatalf("publish json = %+v", pub)
	}
	if out, err := cliStdin(t, url, "\xff\xfebinary", "publish", "orders", "-"); err != nil || strings.TrimSpace(out) != "3" {
		t.Fatalf("publish - = %q, %v", out, err)
	}
	if out, err := cliStdin(t, url, "from stdin", "publish", "orders"); err != nil || strings.TrimSpace(out) != "4" {
		t.Fatalf("publish without DATA = %q, %v", out, err)
	}

	// Text fetch: offset, attempt, headers sorted, payload, settle hint.
	out = mustCLI(t, url, "fetch", "orders", "billing")
	for _, want := range []string{"offset 1  attempt 1", "(settle as 1:1)", "  header kind=test\n  header source=cli\n", `  payload {"id":1}`} {
		if !strings.Contains(out, want) {
			t.Errorf("fetch text lacks %q:\n%s", want, out)
		}
	}
	// JSON fetch: stable fields, base64 for non-UTF-8.
	var fetched struct {
		Deliveries []deliveryOut `json:"deliveries"`
	}
	cliJSON(t, url, &fetched, "fetch", "orders", "billing", "--max", "3")
	if len(fetched.Deliveries) != 3 {
		t.Fatalf("fetch json = %+v", fetched)
	}
	d2, d3, d4 := fetched.Deliveries[0], fetched.Deliveries[1], fetched.Deliveries[2]
	if d2.Topic != "orders" || d2.Offset != 2 || d2.DeliveryCount != 1 || d2.Payload != "hi" || d2.Encoding != "text" ||
		d2.Headers == nil || d2.PublishedAt == "" || d2.AckDeadline == "" {
		t.Errorf("delivery 2 = %+v", d2)
	}
	if _, err := time.Parse(time.RFC3339, d2.PublishedAt); err != nil {
		t.Errorf("published_at %q: %v", d2.PublishedAt, err)
	}
	if want := base64.StdEncoding.EncodeToString([]byte("\xff\xfebinary")); d3.Encoding != "base64" || d3.Payload != want {
		t.Errorf("binary delivery = %+v, want base64 %q", d3, want)
	}
	if out := mustCLI(t, url, "peek", "orders", "--from", "3", "--max", "1"); !strings.Contains(out, "  payload (base64) "+base64.StdEncoding.EncodeToString([]byte("\xff\xfebinary"))+"\n") {
		t.Errorf("peek text of a binary payload = %q, want the (base64) marker", out)
	}
	if d4.Payload != "from stdin" {
		t.Errorf("delivery 4 = %+v", d4)
	}
	// Empty result.
	var empty map[string][]deliveryOut
	cliJSON(t, url, &empty, "fetch", "orders", "billing", "--wait", "100ms")
	if d, ok := empty["deliveries"]; !ok || d == nil || len(d) != 0 {
		t.Errorf("empty fetch json = %v, want deliveries: []", empty)
	}
	if code, out, _ := cli(t, url, "fetch", "orders", "billing"); code != 0 || out != "" {
		t.Errorf("empty fetch text: exit %d, %q", code, out)
	}

	// ack with attempts: 1:1 and 2:1 ack; 3:2 is a stale attempt.
	var acked struct {
		Acked      []int64 `json:"acked"`
		NotPending []int64 `json:"not_pending"`
	}
	cliJSON(t, url, &acked, "ack", "orders", "billing", "1:1", "2:1", "3:2")
	if len(acked.Acked) != 2 || len(acked.NotPending) != 1 || acked.NotPending[0] != 3 {
		t.Errorf("ack json = %+v", acked)
	}
	out = mustCLI(t, url, "ack", "orders", "billing", "1")
	if out != "acked: \nnot pending: 1\n" {
		t.Errorf("ack text = %q", out)
	}
	// extend 3 (any attempt), then nack it with a delay; nack 4 to DLQ.
	out = mustCLI(t, url, "extend", "orders", "billing", "3")
	if out != "extended: 3\n" {
		t.Errorf("extend text = %q", out)
	}
	var nacked struct {
		Nacked     []int64 `json:"nacked"`
		NotPending []int64 `json:"not_pending"`
	}
	cliJSON(t, url, &nacked, "nack", "orders", "billing", "3:1", "--delay", "1h")
	if len(nacked.Nacked) != 1 || nacked.NotPending == nil {
		t.Errorf("nack json = %+v", nacked)
	}
	var extended map[string][]int64
	cliJSON(t, url, &extended, "extend", "orders", "billing", "99")
	if len(extended["extended"]) != 0 || len(extended["not_pending"]) != 1 {
		t.Errorf("extend json = %v", extended)
	}
	if out := mustCLI(t, url, "nack", "orders", "billing", "4:1", "--dead-letter"); out != "nacked: 4\n" {
		t.Errorf("nack text = %q", out)
	}
	var peeked struct {
		Messages []struct {
			Offset   int64             `json:"offset"`
			Headers  map[string]string `json:"headers"`
			Payload  string            `json:"payload"`
			Encoding string            `json:"encoding"`
		} `json:"messages"`
	}
	cliJSON(t, url, &peeked, "peek", "orders.dlq")
	if len(peeked.Messages) != 1 || peeked.Messages[0].Payload != "from stdin" || peeked.Messages[0].Headers["goi-dlq-reason"] != "nack" {
		t.Errorf("peek dlq = %+v", peeked)
	}

	// fetch --ack acks with the attempt after printing.
	mustCLI(t, url, "publish", "jobs", "j1")
	out = mustCLI(t, url, "fetch", "jobs", "w", "--ack", "--wait", "1s")
	if !strings.Contains(out, "payload j1") {
		t.Errorf("fetch --ack output = %q", out)
	}
	var gs map[string]any
	cliJSON(t, url, &gs, "groups", "stats", "jobs", "w")
	if gs["pending"] != float64(0) || gs["ack_floor"] != float64(1) {
		t.Errorf("after fetch --ack: %v", gs)
	}
	// --ack with JSON output.
	mustCLI(t, url, "publish", "jobs", "j2")
	var fj struct {
		Deliveries []deliveryOut `json:"deliveries"`
	}
	cliJSON(t, url, &fj, "fetch", "jobs", "w", "--ack")
	if len(fj.Deliveries) != 1 {
		t.Errorf("fetch --ack json = %+v", fj)
	}
	// --start latest for a new group: nothing until a new message.
	if out := mustCLI(t, url, "fetch", "jobs", "late", "--start", "latest"); out != "" {
		t.Errorf("fetch --start latest = %q", out)
	}
}

// AC-15: peek and the topics and groups admin commands, text and JSON.
func TestClientAdminCommands(t *testing.T) {
	urls, _ := clientServer(t, false)
	url := urls[server.TransportTCP]

	out := mustCLI(t, url, "topics", "create", "jobs", "--ack-wait", "1m", "--max-deliver", "1")
	for _, want := range []string{"name:", "jobs", "ack_wait:", "1m0s", "max_deliver:", "1"} {
		if !strings.Contains(out, want) {
			t.Errorf("topics create text lacks %q:\n%s", want, out)
		}
	}
	var topic struct {
		Name      string `json:"name"`
		CreatedAt string `json:"created_at"`
		Settings  struct {
			MaxAge      string `json:"max_age"`
			MaxMessages int64  `json:"max_messages"`
			AckWait     string `json:"ack_wait"`
			MaxDeliver  int    `json:"max_deliver"`
		} `json:"settings"`
	}
	cliJSON(t, url, &topic, "topics", "update", "jobs", "--max-age", "1h", "--max-messages", "50")
	if topic.Name != "jobs" || topic.Settings.MaxAge != "1h0m0s" || topic.Settings.MaxMessages != 50 ||
		topic.Settings.AckWait != "1m0s" || topic.Settings.MaxDeliver != 1 || topic.CreatedAt == "" {
		t.Errorf("topics update json = %+v", topic)
	}
	code, _, errOut := cli(t, url, "topics", "create", "jobs")
	if code != 1 || !strings.HasPrefix(errOut, "Error: [already_exists]") {
		t.Errorf("duplicate create: exit %d, %q", code, errOut)
	}
	cliJSON(t, url, &topic, "topics", "create", "plain")
	if topic.Settings.AckWait != "30s" {
		t.Errorf("default settings = %+v", topic.Settings)
	}

	mustCLI(t, url, "publish", "jobs", "a")
	mustCLI(t, url, "publish", "jobs", "b")
	mustCLI(t, url, "fetch", "jobs", "w")

	// peek
	out = mustCLI(t, url, "peek", "jobs", "--max", "1")
	if !strings.Contains(out, "offset 1  published ") || !strings.Contains(out, "payload a") || strings.Contains(out, "payload b") {
		t.Errorf("peek text = %q", out)
	}
	out = mustCLI(t, url, "peek", "jobs", "--from", "2")
	if strings.Contains(out, "payload a") || !strings.Contains(out, "payload b") {
		t.Errorf("peek --from 2 = %q", out)
	}

	// topics list / bare topics / stats
	out = mustCLI(t, url, "topics", "list")
	if !strings.HasPrefix(out, "NAME") || !strings.Contains(out, "jobs") || !strings.Contains(out, "plain") {
		t.Errorf("topics list = %q", out)
	}
	if bare := mustCLI(t, url, "topics"); bare != out {
		t.Errorf("topics = %q, want the same as topics list", bare)
	}
	var list struct {
		Topics []struct {
			Name string `json:"name"`
		} `json:"topics"`
	}
	cliJSON(t, url, &list, "topics")
	if len(list.Topics) != 2 || list.Topics[0].Name != "jobs" {
		t.Errorf("topics json = %+v", list)
	}
	var stats struct {
		Name        string   `json:"name"`
		FirstOffset int64    `json:"first_offset"`
		NextOffset  int64    `json:"next_offset"`
		Count       int64    `json:"count"`
		Bytes       int64    `json:"bytes"`
		Groups      []string `json:"groups"`
	}
	cliJSON(t, url, &stats, "topics", "stats", "jobs")
	if stats.Name != "jobs" || stats.Count != 2 || stats.FirstOffset != 1 || stats.NextOffset != 3 || len(stats.Groups) != 1 {
		t.Errorf("topics stats json = %+v", stats)
	}
	out = mustCLI(t, url, "topics", "stats", "jobs")
	for _, want := range []string{"count:", "next_offset:", "groups:", "w"} {
		if !strings.Contains(out, want) {
			t.Errorf("topics stats text lacks %q:\n%s", want, out)
		}
	}

	// groups
	out = mustCLI(t, url, "groups", "list", "jobs")
	if !strings.HasPrefix(out, "NAME") || !strings.Contains(out, "w ") {
		t.Errorf("groups list = %q", out)
	}
	var groups struct {
		Groups []struct {
			Topic      string `json:"topic"`
			Name       string `json:"name"`
			NextOffset int64  `json:"next_offset"`
		} `json:"groups"`
	}
	cliJSON(t, url, &groups, "groups", "list", "jobs")
	if len(groups.Groups) != 1 || groups.Groups[0].Name != "w" || groups.Groups[0].NextOffset != 2 {
		t.Errorf("groups list json = %+v", groups)
	}
	out = mustCLI(t, url, "groups", "stats", "jobs", "w")
	for _, want := range []string{"pending:", "lag:", "ack_floor:"} {
		if !strings.Contains(out, want) {
			t.Errorf("groups stats text lacks %q:\n%s", want, out)
		}
	}
	for _, tc := range []struct {
		to   string
		next float64
	}{
		{"latest", 3}, {"earliest", 1}, {"2", 2}, {"2000-01-01T00:00:00Z", 1},
	} {
		var g map[string]any
		cliJSON(t, url, &g, "groups", "reset", "jobs", "w", "--to", tc.to)
		if g["next_offset"] != tc.next || g["name"] != "w" || g["topic"] != "jobs" {
			t.Errorf("reset --to %s = %v", tc.to, g)
		}
	}
	out = mustCLI(t, url, "groups", "reset", "jobs", "w", "--to", "earliest")
	if !strings.Contains(out, "next_offset:") {
		t.Errorf("groups reset text = %q", out)
	}
	if out := mustCLI(t, url, "groups", "delete", "jobs", "w"); out != "deleted group w of topic jobs\n" {
		t.Errorf("groups delete = %q", out)
	}

	// replay-dlq
	ds := mustCLI(t, url, "fetch", "jobs", "w2", "--format", "json")
	var fetched struct {
		Deliveries []deliveryOut `json:"deliveries"`
	}
	if err := json.Unmarshal([]byte(ds), &fetched); err != nil || len(fetched.Deliveries) != 1 {
		t.Fatalf("fetch = %s, %v", ds, err)
	}
	mustCLI(t, url, "nack", "jobs", "w2", "1:1", "--dead-letter")
	var replay map[string]int
	cliJSON(t, url, &replay, "replay-dlq", "jobs", "--max", "5")
	if replay["count"] != 1 {
		t.Errorf("replay-dlq json = %v", replay)
	}
	if out := mustCLI(t, url, "replay-dlq", "jobs"); out != "replayed 0 messages from jobs.dlq to jobs\n" {
		t.Errorf("replay-dlq text = %q", out)
	}

	// purge and delete
	if out := mustCLI(t, url, "topics", "purge", "jobs"); out != "purged topic jobs\n" {
		t.Errorf("purge = %q", out)
	}
	cliJSON(t, url, &stats, "topics", "stats", "jobs")
	if stats.Count != 0 {
		t.Errorf("after purge: %+v", stats)
	}
	if out := mustCLI(t, url, "topics", "delete", "jobs"); out != "deleted topic jobs\n" {
		t.Errorf("delete = %q", out)
	}
	code, _, errOut = cli(t, url, "topics", "stats", "jobs")
	if code != 1 || errOut != "Error: [not_found] topic stats: topic \"jobs\" not found\n" {
		t.Errorf("stats of a deleted topic: exit %d, %q", code, errOut)
	}
}

// AC-15: every server error a command can hit prints "Error: [code] …"
// once on stderr and exits 1; bad arguments exit 1 before connecting.
func TestClientErrors(t *testing.T) {
	urls, _ := clientServer(t, false)
	url := urls[server.TransportTCP]
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"fetch", "nope", "g"}, "Error: [not_found]"},
		{[]string{"peek", "nope"}, "Error: [not_found]"},
		{[]string{"ack", "nope", "g", "1"}, "Error: [not_found]"},
		{[]string{"nack", "nope", "g", "1"}, "Error: [not_found]"},
		{[]string{"extend", "nope", "g", "1"}, "Error: [not_found]"},
		{[]string{"publish", "bad name", "x"}, "Error: [invalid_name]"},
		{[]string{"topics", "update", "nope", "--max-age", "1h"}, "Error: [not_found]"},
		{[]string{"topics", "delete", "nope"}, "Error: [not_found]"},
		{[]string{"topics", "purge", "nope"}, "Error: [not_found]"},
		{[]string{"topics", "create", "x", "--ack-wait", "1ms"}, "Error: [invalid_argument]"},
		{[]string{"groups", "list", "nope"}, "Error: [not_found]"},
		{[]string{"groups", "stats", "nope", "g"}, "Error: [not_found]"},
		{[]string{"groups", "reset", "nope", "g", "--to", "latest"}, "Error: [not_found]"},
		{[]string{"groups", "delete", "nope", "g"}, "Error: [not_found]"},
		{[]string{"replay-dlq", "nope"}, "Error: ["},
		// Argument errors, before any connection.
		{[]string{"fetch", "t", "g", "--format", "yaml"}, `Error: invalid --format "yaml": use text or json`},
		{[]string{"fetch", "t", "g", "--start", "middle"}, `Error: invalid --start "middle"`},
		{[]string{"ack", "t", "g", "x"}, `Error: invalid offset "x"`},
		{[]string{"ack", "t", "g", "--", "-1"}, `Error: invalid offset "-1"`},
		{[]string{"ack", "t", "g", "1:x"}, `Error: invalid attempt in "1:x"`},
		{[]string{"ack", "t", "g"}, "Error: requires at least 3 arg(s)"},
		{[]string{"publish", "t", "x", "--header", "novalue"}, `Error: invalid --header "novalue"`},
		{[]string{"publish", "t", "x", "--header", "=v"}, `Error: invalid --header "=v"`},
		{[]string{"groups", "reset", "t", "g"}, "Error: --to is required"},
		{[]string{"groups", "reset", "t", "g", "--to", "soon"}, `Error: invalid --to "soon"`},
		{[]string{"topics", "list", "--format", "xml"}, "Error: invalid --format"},
		{[]string{"topics", "--format", "xml"}, "Error: invalid --format"},
		{[]string{"topics", "stats", "t", "--format", "xml"}, "Error: invalid --format"},
		{[]string{"topics", "create", "t", "--format", "xml"}, "Error: invalid --format"},
		{[]string{"groups", "list", "t", "--format", "xml"}, "Error: invalid --format"},
		{[]string{"groups", "stats", "t", "g", "--format", "xml"}, "Error: invalid --format"},
		{[]string{"groups", "reset", "t", "g", "--to", "latest", "--format", "xml"}, "Error: invalid --format"},
		{[]string{"peek", "t", "--format", "xml"}, "Error: invalid --format"},
		{[]string{"publish", "t", "x", "--format", "xml"}, "Error: invalid --format"},
		{[]string{"ack", "t", "g", "1", "--format", "xml"}, "Error: invalid --format"},
		{[]string{"replay-dlq", "t", "--format", "xml"}, "Error: invalid --format"},
		{[]string{"publish", "t", "x", "--timeout", "0s"}, "Error: invalid --timeout"},
		{[]string{"bogus"}, `Error: unknown command "bogus" for "goi client"`},
		{[]string{"--url", "http://x", "topics"}, "Error: dial: invalid argument"},
		{[]string{"--url", "tcp://127.0.0.1:1", "topics"}, "Error: dial tcp://127.0.0.1:1: unavailable"},
	} {
		code, out, errOut := cli(t, url, tc.args...)
		if code != 1 || !strings.Contains(errOut, tc.want) || strings.Count(errOut, "Error:") != 1 {
			t.Errorf("goi client %v: exit %d, stdout %q, stderr %q; want exit 1 and %q once", tc.args, code, out, errOut, tc.want)
		}
	}
}

// AC-15: --url > GOI_URL > quic://127.0.0.1:4554; --ca-file / GOI_CA_FILE
// and --insecure / GOI_INSECURE reach TLS; verification failures get a
// hint.
func TestClientConnectionFlags(t *testing.T) {
	urls, cert := clientServer(t, true)
	tlsURL, quicURL := urls[server.TransportTLS], urls[server.TransportQUIC]

	// Default URL shows in help.
	_, help, _ := run(t, context.Background(), nil, "client", "--help")
	if !strings.Contains(help, "quic://127.0.0.1:4554") {
		t.Errorf("client help lacks the default URL:\n%s", help)
	}
	// The default URL is used when nothing else is set: with no server
	// there it fails naming that URL.
	code, _, errOut := run(t, context.Background(), map[string]string{"GOI_URL": "", "GOI_INSECURE": "true"}, "client", "topics", "--timeout", "1s")
	if code != 1 || !strings.Contains(errOut, "quic://127.0.0.1:4554") {
		t.Errorf("default URL: exit %d, %q", code, errOut)
	}

	for _, url := range []string{tlsURL, quicURL} {
		code, _, errOut := cli(t, url, "topics")
		if code != 1 || !strings.Contains(errOut, "hint: pass the server's CA with --ca-file") {
			t.Errorf("%s untrusted: exit %d, %q", url, code, errOut)
		}
		mustCLI(t, url, "topics", "--ca-file", cert.CertFile)
		mustCLI(t, url, "topics", "--insecure")
		env := map[string]string{"GOI_URL": url, "GOI_CA_FILE": cert.CertFile}
		if code, _, errOut := run(t, context.Background(), env, "client", "topics"); code != 0 {
			t.Errorf("GOI_CA_FILE: exit %d, %q", code, errOut)
		}
		env = map[string]string{"GOI_URL": url, "GOI_INSECURE": "true"}
		if code, _, errOut := run(t, context.Background(), env, "client", "topics"); code != 0 {
			t.Errorf("GOI_INSECURE: exit %d, %q", code, errOut)
		}
	}
	// --url beats GOI_URL.
	env := map[string]string{"GOI_URL": "tcp://127.0.0.1:1", "GOI_CA_FILE": cert.CertFile}
	if code, _, errOut := run(t, context.Background(), env, "client", "--url", tlsURL, "topics"); code != 0 {
		t.Errorf("--url over GOI_URL: exit %d, %q", code, errOut)
	}
	// Group commands without a subcommand print help.
	for _, args := range [][]string{{"client"}, {"client", "groups"}} {
		code, out, _ := run(t, context.Background(), nil, args...)
		if code != 0 || !strings.Contains(out, "Available Commands:") {
			t.Errorf("goi %v: exit %d, %q", args, code, out)
		}
	}
}
