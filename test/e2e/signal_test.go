package e2e

import (
	"runtime"
	"syscall"
	"testing"
	"time"
)

// TestSIGTERMExitsZero (AC-6, R-36's shutdown path): a real SIGTERM to the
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
