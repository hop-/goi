package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hop-/goi/internal/config"
	"github.com/hop-/goi/internal/docs"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
)

// run executes the CLI with args and env (HOME set to a temp dir unless
// given) and returns the exit code, stdout and stderr.
func run(t *testing.T, ctx context.Context, env map[string]string, args ...string) (int, string, string) {
	t.Helper()
	return runWith(t, ctx, env, defaultSeams(), args...)
}

// runWith is run with the given seams.
func runWith(t *testing.T, ctx context.Context, env map[string]string, s seams, args ...string) (int, string, string) {
	t.Helper()
	if env == nil {
		env = map[string]string{}
	}
	if _, ok := env["HOME"]; !ok {
		env["HOME"] = t.TempDir()
	}
	var out, errOut bytes.Buffer
	code := executeWith(ctx, args, func(k string) string { return env[k] }, &out, &errOut, s)
	return code, out.String(), errOut.String()
}

func TestVersion(t *testing.T) {
	code, out, errOut := run(t, context.Background(), nil, "version")
	if code != 0 || errOut != "" {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if out != "goi version "+getVersion()+"\n" {
		t.Errorf("output %q", out)
	}
}

// TestVersionJSON: R-37 fields.
func TestVersionJSON(t *testing.T) {
	code, out, _ := run(t, context.Background(), nil, "version", "--json")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if got["version"] != getVersion() || got["go"] != runtime.Version() {
		t.Errorf("version/go: %v", got)
	}
	if got["storageFormat"] != float64(1) {
		t.Errorf("storageFormat = %v", got["storageFormat"])
	}
	wp, ok := got["wireProtocol"].([]any)
	if !ok || len(wp) != 1 || wp[0] != float64(1) {
		t.Errorf("wireProtocol = %v", got["wireProtocol"])
	}
	if p, _ := got["mcpProtocol"].(string); len(p) != len("2006-01-02") || p[4] != '-' || p[7] != '-' {
		t.Errorf("mcpProtocol = %v, want a YYYY-MM-DD version", got["mcpProtocol"])
	}
	if want := mcp.SupportedProtocolVersions()[0]; got["mcpProtocol"] != want {
		t.Errorf("mcpProtocol = %v, want %q (the newest MCP protocol version, F-017)", got["mcpProtocol"], want)
	}
}

// TestGetVersion: R-37 resolution order: ldflags, then build info, then
// v0.0.0-dev (a test binary has no module version).
func TestGetVersion(t *testing.T) {
	old := Version
	defer func() { Version = old }()
	Version = ""
	if got := getVersion(); got != defaultVersion {
		t.Errorf("no ldflags: %q, want %q", got, defaultVersion)
	}
	Version = "v1.2.3"
	if got := getVersion(); got != "v1.2.3" {
		t.Errorf("ldflags: %q", got)
	}
	code, out, _ := run(t, context.Background(), nil, "version")
	if code != 0 || out != "goi version v1.2.3\n" {
		t.Errorf("version with ldflags: %d %q", code, out)
	}
}

func TestDocsIndex(t *testing.T) {
	code, out, _ := run(t, context.Background(), nil, "docs")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	for _, n := range docs.Names {
		if !strings.Contains(out, n) {
			t.Errorf("index lacks %q", n)
		}
	}
	code, out, _ = run(t, context.Background(), nil, "docs", "--format", "json")
	var idx []indexEntry
	if code != 0 || json.Unmarshal([]byte(out), &idx) != nil || len(idx) != len(docs.Names) {
		t.Errorf("json index: %d %q", code, out)
	}
}

func TestDocsTopic(t *testing.T) {
	want, err := docs.Get("config")
	if err != nil {
		t.Fatal(err)
	}
	code, out, _ := run(t, context.Background(), nil, "docs", "config")
	if code != 0 || out != want.Content {
		t.Errorf("docs config: exit %d", code)
	}
	code, out, _ = run(t, context.Background(), nil, "docs", "overview", "-f", "json")
	var tp docs.Topic
	if code != 0 || json.Unmarshal([]byte(out), &tp) != nil || tp.Name != "overview" || tp.Content == "" {
		t.Errorf("docs overview json: %d %q", code, out)
	}
}

func TestDocsAll(t *testing.T) {
	code, out, _ := run(t, context.Background(), nil, "docs", "--all")
	if code != 0 || strings.Count(out, "\n---\n") != len(docs.Names)-1 {
		t.Errorf("docs --all: exit %d, separators %d", code, strings.Count(out, "\n---\n"))
	}
	code, out, _ = run(t, context.Background(), nil, "docs", "-a", "--format", "json")
	var all []docs.Topic
	if code != 0 || json.Unmarshal([]byte(out), &all) != nil || len(all) != len(docs.Names) {
		t.Errorf("docs --all json: %d", code)
	}
}

// TestDocsErrors: unknown topic → exit 1 with the topic list on stderr
// (AC-4); bad flags → exit 1.
func TestDocsErrors(t *testing.T) {
	code, out, errOut := run(t, context.Background(), nil, "docs", "nope")
	if code != 1 || out != "" {
		t.Errorf("unknown topic: exit %d, stdout %q", code, out)
	}
	if !strings.HasPrefix(errOut, "Error: ") || strings.Count(errOut, "Error:") != 1 {
		t.Errorf("stderr %q: want one Error: line", errOut)
	}
	for _, n := range docs.Names {
		if !strings.Contains(errOut, n) {
			t.Errorf("stderr lacks topic %q", n)
		}
	}
	for _, args := range [][]string{
		{"docs", "--format", "xml"},
		{"docs", "config", "--all"},
		{"docs", "a", "b"},
	} {
		if code, _, errOut := run(t, context.Background(), nil, args...); code != 1 || !strings.Contains(errOut, "Error:") {
			t.Errorf("%v: exit %d, stderr %q", args, code, errOut)
		}
	}
}

func TestConfigErrorExits1(t *testing.T) {
	code, _, errOut := run(t, context.Background(), map[string]string{"TCP_PORT": "x"}, "version")
	if code != 1 || !strings.Contains(errOut, "Error:") || !strings.Contains(errOut, "TCP_PORT") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
}

func TestUnknownCommandExits1(t *testing.T) {
	code, _, errOut := run(t, context.Background(), nil, "bogus")
	if code != 1 || !strings.Contains(errOut, `Error: unknown command "bogus"`) {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
}

// serverEnv runs the server on free ports with the in-memory store; tests
// of the SQLite default delete STORAGE.
func serverEnv(t *testing.T) map[string]string {
	return map[string]string{
		"HOME": t.TempDir(), "TCP_PORT": "0", "QUIC_PORT": "0", "MCP_HTTP": "false", "LOG_LEVEL": "debug",
		"STORAGE": "memory",
	}
}

// syncBuffer is a bytes.Buffer safe for a server goroutine to write while
// the test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type serverResult struct {
	code int
	logs string
}

// startServer runs the CLI with args until ctx ends and returns once the
// logs hold every string in ready (the listeners' "listening" lines), so
// tests wait for the server instead of sleeping. It fails the test if the
// server exits first or isn't ready within 10 s.
func startServer(t *testing.T, ctx context.Context, env map[string]string, ready []string, args ...string) <-chan serverResult {
	t.Helper()
	return startServerWith(t, ctx, env, defaultSeams(), ready, args...)
}

// startServerWith is startServer with the given seams.
func startServerWith(t *testing.T, ctx context.Context, env map[string]string, s seams, ready []string, args ...string) <-chan serverResult {
	t.Helper()
	logs := &syncBuffer{}
	res := make(chan serverResult, 1)
	go func() {
		var out bytes.Buffer
		code := executeWith(ctx, args, func(k string) string { return env[k] }, &out, logs, s)
		res <- serverResult{code, logs.String()}
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		got := logs.String()
		missing := false
		for _, want := range ready {
			if !strings.Contains(got, want) {
				missing = true
			}
		}
		if !missing {
			return res
		}
		if time.Now().After(deadline) {
			t.Fatalf("server not ready within 10 s; logs:\n%s", got)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestServerRunsAndStops: goi and goi app run the server until the context
// is cancelled (as SIGINT/SIGTERM do), then exit 0 (AC-4, AC-6).
func TestServerRunsAndStops(t *testing.T) {
	for _, args := range [][]string{nil, {"app"}} {
		t.Run(strings.Join(append([]string{"goi"}, args...), " "), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			res := startServer(t, ctx, serverEnv(t), []string{"transport=quic", "transport=tcp"}, args...)
			cancel()
			select {
			case r := <-res:
				if r.code != 0 {
					t.Fatalf("exit %d:\n%s", r.code, r.logs)
				}
				if !strings.Contains(r.logs, "msg=stopped") {
					t.Errorf("logs lack %q:\n%s", "msg=stopped", r.logs)
				}
			case <-time.After(15 * time.Second):
				t.Fatal("server didn't stop within 15s")
			}
		})
	}
}

func TestServerFlagsOverrideEnv(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// With --quic=false the TCP listener is the only one, so its
	// "listening" line means every listener is bound.
	res := startServer(t, ctx, serverEnv(t), []string{`"transport":"tcp"`}, "app", "--quic=false", "--log-format", "json")
	cancel()
	select {
	case r := <-res:
		if r.code != 0 {
			t.Fatalf("exit %d:\n%s", r.code, r.logs)
		}
		if strings.Contains(r.logs, `"transport":"quic"`) || !strings.Contains(r.logs, `"msg":"stopped"`) {
			t.Errorf("flags not applied:\n%s", r.logs)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("server didn't stop within 15s")
	}
}

// TestServerBindFailureExits1: R-36.
func TestServerBindFailureExits1(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	env := serverEnv(t)
	env["TCP_PORT"] = strconv.Itoa(busy.Addr().(*net.TCPAddr).Port)
	code, _, errOut := run(t, context.Background(), env)
	if code != 1 || !strings.Contains(errOut, "Error: starting the server") {
		t.Errorf("exit %d, stderr:\n%s", code, errOut)
	}
}

// TestServerDefaultSQLite: plain goi uses STORAGE=sqlite in ROOT_DIR
// (default ~/.goi), holds the data-directory lock while it runs, so a
// second server on the directory exits 1 (R-30), and exits 0 on cancel.
func TestServerDefaultSQLite(t *testing.T) {
	env := serverEnv(t)
	delete(env, "STORAGE")
	root := filepath.Join(env["HOME"], ".goi")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		code   int
		errOut string
	}
	res := make(chan result, 1)
	go func() {
		code, _, errOut := run(t, ctx, env)
		res <- result{code, errOut}
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(root, "goi.db")); err == nil {
			break
		}
		select {
		case r := <-res:
			t.Fatalf("server exited early: %d\n%s", r.code, r.errOut)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("goi.db not created within 10 s")
		}
		time.Sleep(20 * time.Millisecond)
	}
	code, _, errOut := run(t, context.Background(), env, "app")
	if code != 1 || !strings.Contains(errOut, "data directory is in use by another goi process") {
		t.Errorf("second server: exit %d, stderr:\n%s", code, errOut)
	}
	cancel()
	select {
	case r := <-res:
		if r.code != 0 || !strings.Contains(r.errOut, "engine=sqlite") {
			t.Errorf("first server: exit %d, stderr:\n%s", r.code, r.errOut)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("server did not stop within 15 s")
	}
}

func TestServerInvalidConfigExits1(t *testing.T) {
	code, _, errOut := run(t, context.Background(), serverEnv(t), "app", "--tcp=false", "--quic=false")
	if code != 1 || !strings.Contains(errOut, "Error: invalid configuration") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
}

func TestHealthcheck(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ok.Close()
	unhealthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer unhealthy.Close()
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}))
	defer slow.Close()
	tlsOK := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	defer tlsOK.Close()

	u, _ := url.Parse(ok.URL)
	_, port, _ := net.SplitHostPort(u.Host)

	tests := []struct {
		name     string
		env      map[string]string
		args     []string
		wantCode int
		wantErr  string
	}{
		{"explicit url 200", nil, []string{"--url", ok.URL + "/healthz"}, 0, ""},
		{"https loopback self-signed", nil, []string{"--url", tlsOK.URL + "/healthz"}, 0, ""},
		{"503", nil, []string{"--url", unhealthy.URL + "/healthz"}, 1, "unhealthy: 503"},
		{"404", nil, []string{"--url", ok.URL + "/other"}, 1, "unhealthy: 404"},
		{"unreachable", nil, []string{"--url", "http://127.0.0.1:1/healthz"}, 1, "Error: healthcheck"},
		{"bad url", nil, []string{"--url", "://"}, 1, "Error: healthcheck"},
		{"default url from env port", map[string]string{"MCP_PORT": port}, nil, 0, ""},
		{"default url from flag port", nil, []string{"--mcp-port", port}, 0, ""},
		{"unspecified host probes loopback", map[string]string{"HOST": "0.0.0.0", "MCP_PORT": port}, nil, 0, ""},
		{"mcp off: nothing to probe", map[string]string{"MCP_HTTP": "false"}, nil, 0, "nothing to probe"},
		{"mcp off flag", nil, []string{"--mcp-http=false"}, 0, "nothing to probe"},
		{"https default url", map[string]string{"MCP_PORT": port, "TLS_CERT": "c", "TLS_KEY": "k"}, nil, 1, "https://127.0.0.1:" + port},
		{"unspecified IPv6 host probes loopback", map[string]string{"HOST": "::", "MCP_PORT": port}, nil, 0, ""},
		{"IPv6 host is bracketed", map[string]string{"HOST": "::1", "MCP_PORT": port, "TLS_CERT": "c", "TLS_KEY": "k"}, nil, 1, "https://[::1]:" + port},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, _, errOut := run(t, context.Background(), tt.env, append([]string{"healthcheck"}, tt.args...)...)
			if code != tt.wantCode {
				t.Errorf("exit %d, want %d; stderr %q", code, tt.wantCode, errOut)
			}
			if !strings.Contains(errOut, tt.wantErr) {
				t.Errorf("stderr %q lacks %q", errOut, tt.wantErr)
			}
		})
	}

	t.Run("IPv6 loopback host", func(t *testing.T) {
		ln, err := net.Listen("tcp", "[::1]:0")
		if err != nil {
			t.Skipf("no IPv6 loopback: %v", err)
		}
		srv := httptest.NewUnstartedServer(ok.Config.Handler)
		srv.Listener = ln
		srv.Start()
		defer srv.Close()
		port6 := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
		code, _, errOut := run(t, context.Background(), map[string]string{"HOST": "::1", "MCP_PORT": port6}, "healthcheck")
		if code != 0 {
			t.Errorf("exit %d, want 0; stderr %q", code, errOut)
		}
	})

	t.Run("3s timeout", func(t *testing.T) {
		begin := time.Now()
		code, _, _ := run(t, context.Background(), nil, "healthcheck", "--url", slow.URL+"/healthz")
		if d := time.Since(begin); code != 1 || d < 2*time.Second || d > 6*time.Second {
			t.Errorf("exit %d after %v, want 1 after about 3s", code, d)
		}
	})
}

func TestHealthClient(t *testing.T) {
	for _, tt := range []struct {
		raw      string
		insecure bool
	}{
		{"http://127.0.0.1/healthz", false},
		{"https://example.com/healthz", false},
		{"https://127.0.0.1/healthz", true},
		{"https://[::1]/healthz", true},
		{"https://localhost/healthz", true},
	} {
		u, _ := url.Parse(tt.raw)
		c := healthClient(u)
		if (c != http.DefaultClient) != tt.insecure {
			t.Errorf("%s: special client = %v", tt.raw, c != http.DefaultClient)
		}
		if tt.insecure && c.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
			t.Errorf("%s: loopback client follows redirects", tt.raw)
		}
	}
}

// TestHelpTexts: every command has Examples, uses RunE, and the root Long
// text has a "For AI agents" paragraph (AC-4). cobra's own help and
// completion commands are skipped.
func TestHelpTexts(t *testing.T) {
	cfg := config.Default(t.TempDir())
	root := newRootCmd(&cfg, defaultSeams())
	if !strings.Contains(root.Long, "For AI agents") || !strings.Contains(root.Long, "goi docs") {
		t.Error("root Long lacks the For AI agents paragraph")
	}
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if c.Name() == "help" || c.Name() == "completion" || (c.Parent() != nil && c.Parent().Name() == "completion") {
			return
		}
		if c.Example == "" {
			t.Errorf("%q has no Examples", c.CommandPath())
		}
		if c.RunE == nil || c.Run != nil {
			t.Errorf("%q doesn't use RunE", c.CommandPath())
		}
		var help bytes.Buffer
		c.SetOut(&help)
		if err := c.Help(); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(help.String(), "Examples:") {
			t.Errorf("%q help lacks Examples", c.CommandPath())
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(root)
	for _, name := range []string{"app", "version", "docs", "healthcheck"} {
		if c, _, err := root.Find([]string{name}); err != nil || c.Name() != name {
			t.Errorf("command %q missing", name)
		}
	}
}

func TestHelpFlagExits0(t *testing.T) {
	code, out, _ := run(t, context.Background(), nil, "--help")
	if code != 0 || !strings.Contains(out, "For AI agents") {
		t.Errorf("exit %d", code)
	}
}

// The shutdown hook runs at the end of a server shutdown that the context
// (a signal) started, and not when the server fails to start; it never
// touches signal handling (F-072's e2e test relies on that). The hook is
// passed in as a seam, so no package variable changes (019 F-037).
func TestShutdownHookRunsOnlyAfterStop(t *testing.T) {
	var mu sync.Mutex
	ran := 0
	s := defaultSeams()
	s.shutdownHook = func(io.Writer) { mu.Lock(); ran++; mu.Unlock() }
	hookRuns := func() int { mu.Lock(); defer mu.Unlock(); return ran }

	if code, _, _ := runWith(t, context.Background(), serverEnv(t), s, "app", "--tcp=false", "--quic=false"); code != 1 || hookRuns() != 0 {
		t.Fatalf("exit %d, hook ran %d times; want 1 and no hook for a server that never started", code, hookRuns())
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	res := startServerWith(t, ctx, serverEnv(t), s, []string{"transport=tcp"}, "app", "--quic=false")
	cancel()
	select {
	case r := <-res:
		if r.code != 0 || hookRuns() != 1 {
			t.Fatalf("exit %d, hook ran %d times; want 0 and one run after the shutdown:\n%s", r.code, hookRuns(), r.logs)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("server didn't stop within 15s")
	}
}
