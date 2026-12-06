package e2e

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestSIGTERMExitsZero (AC-6): a real SIGTERM to the
// built binary, serving on the default SQLite storage with a client
// connected, stops every listener and the process exits 0 within 10 s.
// docker stop relies on this.
func TestSIGTERMExitsZero(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGTERM cannot be sent to a process on Windows")
	}
	srv := startServer(t, t.TempDir())
	dial(t, srv.url) // a live session must not hold the shutdown up

	start := time.Now()
	if err := srv.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("sending SIGTERM: %v", err)
	}
	select {
	case err := <-srv.done:
		if err != nil {
			t.Fatalf("goi exited with %v after SIGTERM, want exit status 0", err)
		}
		t.Logf("goi exited 0 in %v", time.Since(start).Round(time.Millisecond))
	case <-time.After(10 * time.Second):
		t.Fatal("goi did not exit within 10 s of SIGTERM")
	}
}

// TestSecondSignalEndsSlowShutdown (F-006, F-072): once the first SIGTERM
// started the shutdown, a second SIGTERM ends the process even though the
// shutdown is still running. The binary is built with -tags goi_e2e, whose
// hook (internal/cmd/slowstop_e2e.go) blocks at the end of the shutdown,
// inside the command, and prints a marker line, so the test sends the
// second signal at a known point instead of racing a real slow shutdown.
func TestSecondSignalEndsSlowShutdown(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGTERM cannot be sent to a process on Windows")
	}
	requireBinary(t)
	bin := filepath.Join(t.TempDir(), "goi-e2e-hook")
	build := exec.Command(goTool(), "build", "-tags", "goi_e2e", "-o", bin, "github.com/hop-/goi")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building goi with -tags goi_e2e: %v\n%s", err, out)
	}
	srv := startBinary(t, bin, t.TempDir())

	if err := srv.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("sending the first SIGTERM: %v", err)
	}
	const marker = "e2e: slow shutdown hook: blocking until a second signal"
	deadline := time.Now().Add(10 * time.Second)
	for {
		log, _ := os.ReadFile(srv.log)
		if strings.Contains(string(log), marker) {
			break
		}
		select {
		case err := <-srv.done:
			t.Fatalf("goi exited (%v) before the slow shutdown hook ran:\n%s", err, log)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the slow shutdown hook didn't run within 10 s of SIGTERM:\n%s", log)
		}
		time.Sleep(20 * time.Millisecond)
	}

	// The hook leaves signal handling alone: only execute's
	// context.AfterFunc(ctx, stop), which runs on its own goroutine after the
	// first signal, makes SIGTERM fatal again. Send it until the process
	// ends, so that goroutine's scheduling can't make the test flaky; a
	// regression swallows every one of them.
	deadline = time.Now().Add(10 * time.Second)
	for {
		if err := srv.cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Fatalf("sending the second SIGTERM: %v", err)
		}
		select {
		case err := <-srv.done:
			var exit *exec.ExitError
			if !errors.As(err, &exit) {
				t.Fatalf("goi ended with %v, want death by SIGTERM", err)
			}
			ws, ok := exit.Sys().(syscall.WaitStatus)
			if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
				t.Fatalf("goi ended with %v, want death by SIGTERM", err)
			}
			return
		case <-time.After(200 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("a second SIGTERM didn't end the slow shutdown within 10 s")
		}
	}
}
