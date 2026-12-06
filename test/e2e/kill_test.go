// Package e2e builds the goi binary and drives it as a separate process.
// It runs with the rest of the suite (go test ./...); no build tag.
package e2e

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hop-/goi/client"
	"github.com/hop-/goi/internal/testutil"
)

// goiBin is the binary TestMain builds.
var goiBin string

func TestMain(m *testing.M) {
	os.Exit(runMain(m))
}

func runMain(m *testing.M) int {
	flag.Parse()
	if testing.Short() {
		// Every e2e test skips without the binary; don't pay for the build.
		return m.Run()
	}
	dir, err := os.MkdirTemp("", "goi-e2e-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e:", err)
		return 1
	}
	defer os.RemoveAll(dir)
	bin := filepath.Join(dir, "goi")
	build := exec.Command(goTool(), "build", "-o", bin, "github.com/hop-/goi")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "e2e: building goi: %v\n%s", err, out)
		return 1
	}
	goiBin = bin
	return m.Run()
}

// goTool returns the go command of the toolchain running the tests (from
// $GOROOT, else runtime.GOROOT()), so the binary is built by the same Go
// as the test, not whichever go is first on PATH. It falls back to "go".
func goTool() string {
	root := os.Getenv("GOROOT")
	if root == "" {
		// The test binary's own toolchain is the one wanted here; go test
		// doesn't set $GOROOT, and the deprecation is about binaries copied
		// to other machines, which a test binary isn't.
		//lint:ignore SA1019 see above
		root = runtime.GOROOT()
	}
	if root != "" {
		p := filepath.Join(root, "bin", "go")
		if runtime.GOOS == "windows" {
			p += ".exe"
		}
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return "go"
}

// requireBinary skips t when TestMain built no binary (-short).
func requireBinary(t *testing.T) {
	t.Helper()
	if goiBin == "" {
		t.Skip("e2e: skipped with -short (no goi binary built)")
	}
}

// server is a goi process on a data directory.
type server struct {
	cmd  *exec.Cmd
	url  string
	log  string // the file with the process's stdout and stderr
	done chan error
}

// startServer runs goi on dir with TCP on a free port and waits until a
// client connects.
func startServer(t *testing.T, dir string) *server {
	t.Helper()
	requireBinary(t)
	return startBinary(t, goiBin, dir)
}

// startBinary is startServer for the goi binary at bin.
func startBinary(t *testing.T, bin, dir string) *server {
	t.Helper()
	port := testutil.FreeTCPPort(t)
	logf, err := os.Create(filepath.Join(dir, fmt.Sprintf("server-%d.log", port)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { logf.Close() })
	cmd := exec.Command(bin, "app",
		"--storage", "sqlite", "-R", dir, "--host", "127.0.0.1",
		"--quic=false", "--tcp-port", strconv.Itoa(port), "--mcp-http=false", "--log-level", "warn")
	cmd.Stdout, cmd.Stderr = logf, logf
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting goi: %v", err)
	}
	s := &server{cmd: cmd, url: "tcp://127.0.0.1:" + strconv.Itoa(port), log: logf.Name(), done: make(chan error, 1)}
	go func() { s.done <- cmd.Wait() }()
	t.Cleanup(func() {
		if err := cmd.Process.Kill(); err == nil {
			<-s.done
		}
	})
	deadline := time.Now().Add(15 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		c, err := client.Dial(ctx, s.url)
		cancel()
		if err == nil {
			if err := c.Close(); err != nil {
				t.Logf("closing the probe client: %v", err)
			}
			return s
		}
		select {
		case err := <-s.done:
			log, _ := os.ReadFile(logf.Name())
			t.Fatalf("goi exited before serving: %v\n%s", err, log)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("goi did not serve %s within 15 s: %v", s.url, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// kill sends SIGKILL and waits for the process to end.
func (s *server) kill(t *testing.T) {
	t.Helper()
	if err := s.cmd.Process.Kill(); err != nil {
		t.Fatalf("kill: %v", err)
	}
	<-s.done
}

func dial(t *testing.T, url string) *client.Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := client.Dial(ctx, url)
	if err != nil {
		t.Fatalf("Dial %s: %v", url, err)
	}
	t.Cleanup(func() { _ = c.Close() }) // the server may be gone already
	return c
}

func timeout() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 5*time.Second)
}

// TestR12KillLosesNoAcknowledgedPublish (R-12, AC-17): a goi process
// killed with SIGKILL while a producer publishes keeps every publish it
// acknowledged, every ack, and the in-flight deliveries, which are
// redelivered after the restart once their deadline has passed. SIGKILL
// keeps the OS page cache, so this proves each acknowledged write was
// committed before its ack, not that it reached the disk (fsync, from
// synchronous=FULL, is pinned by the store's pragma test instead).
func TestR12KillLosesNoAcknowledgedPublish(t *testing.T) {
	dir := t.TempDir()
	srv := startServer(t, dir)
	c := dial(t, srv.url)

	ctx, cancel := timeout()
	ackWait := time.Second
	if _, err := c.CreateTopic(ctx, "orders", client.TopicSettingsUpdate{AckWait: &ackWait}); err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	cancel()

	acked := map[int64]string{} // every publish the server acknowledged
	for i := range 50 {
		ctx, cancel := timeout()
		payload := "batch-" + strconv.Itoa(i)
		offs, err := c.Publish(ctx, "orders", client.Message{Payload: []byte(payload)})
		cancel()
		if err != nil || len(offs) != 1 {
			t.Fatalf("Publish %d = %v, %v", i, offs, err)
		}
		acked[offs[0]] = payload
	}
	// Deliver 1–20 to group g, ack 1–10; 11–20 stay in flight.
	ctx, cancel = timeout()
	ds, err := c.Fetch(ctx, "orders", "g", client.FetchOptions{Max: 20})
	cancel()
	if err != nil || len(ds) != 20 {
		t.Fatalf("Fetch = %d deliveries, %v", len(ds), err)
	}
	ackedOffsets := map[int64]bool{}
	inFlight := map[int64]bool{}
	for _, d := range ds {
		if d.Offset <= 10 {
			ctx, cancel := timeout()
			if err := d.Ack(ctx); err != nil {
				t.Fatalf("Ack %d: %v", d.Offset, err)
			}
			cancel()
			ackedOffsets[d.Offset] = true
		} else {
			inFlight[d.Offset] = true
		}
	}

	// A producer publishes until the process dies; it records each
	// acknowledged publish.
	var mu sync.Mutex
	live := 0
	pc := dial(t, srv.url)
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := 0; ; i++ {
			ctx, cancel := timeout()
			payload := "live-" + strconv.Itoa(i)
			offs, err := pc.Publish(ctx, "orders", client.Message{Payload: []byte(payload)})
			cancel()
			if err != nil {
				return
			}
			mu.Lock()
			acked[offs[0]] = payload
			live++
			mu.Unlock()
		}
	})
	for start := time.Now(); ; {
		mu.Lock()
		n := live
		mu.Unlock()
		if n >= 100 {
			break
		}
		if time.Since(start) > 15*time.Second {
			t.Fatalf("only %d live publishes in 15 s", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
	srv.kill(t)
	wg.Wait()

	// Let the in-flight deadlines pass while the server is down.
	time.Sleep(ackWait + 100*time.Millisecond)
	srv = startServer(t, dir)
	c = dial(t, srv.url)

	// Every acknowledged publish is stored with its payload.
	stored := map[int64]string{}
	for from := int64(1); ; {
		ctx, cancel := timeout()
		msgs, err := c.Peek(ctx, "orders", client.PeekOptions{From: from, Max: 1000})
		cancel()
		if err != nil {
			t.Fatalf("Peek: %v", err)
		}
		if len(msgs) == 0 {
			break
		}
		for _, m := range msgs {
			stored[m.Offset] = string(m.Payload)
		}
		from = msgs[len(msgs)-1].Offset + 1
	}
	// Offsets stay gapless across the kill, and every stored message is
	// one the producers sent (a publish cut off by the kill is either
	// fully stored or absent).
	for off := int64(1); off <= int64(len(stored)); off++ {
		p, ok := stored[off]
		if !ok {
			t.Fatalf("offset %d missing: stored offsets are not contiguous from 1 (%d stored)", off, len(stored))
		}
		if !strings.HasPrefix(p, "batch-") && !strings.HasPrefix(p, "live-") {
			t.Errorf("offset %d holds %q, which no producer sent", off, p)
		}
	}
	for off, payload := range acked {
		if got, ok := stored[off]; !ok || got != payload {
			t.Errorf("acknowledged publish %d (%q) after restart: %q, %v", off, payload, got, ok)
		}
	}

	// The acks survived, and the expired in-flight deliveries come back
	// first, as second attempts.
	ctx, cancel = timeout()
	ds, err = c.Fetch(ctx, "orders", "g", client.FetchOptions{Max: 1000})
	cancel()
	if err != nil {
		t.Fatalf("Fetch after restart: %v", err)
	}
	redelivered := 0
	for _, d := range ds {
		switch {
		case ackedOffsets[d.Offset]:
			t.Errorf("offset %d was acked before the kill but was delivered again", d.Offset)
		case inFlight[d.Offset]:
			redelivered++
			if d.DeliveryCount != 2 {
				t.Errorf("redelivered offset %d has delivery count %d, want 2", d.Offset, d.DeliveryCount)
			}
		case d.Offset <= 20:
			t.Errorf("offset %d delivered after restart, want only 11-20 again", d.Offset)
		}
	}
	if redelivered != len(inFlight) {
		t.Errorf("%d of %d in-flight deliveries redelivered after restart", redelivered, len(inFlight))
	}
	if len(ds) == 0 || ds[len(ds)-1].Offset < 21 {
		t.Errorf("fetch after restart did not continue at offset 21: %d deliveries", len(ds))
	}
}
