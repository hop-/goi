//go:build goi_e2e

package cmd

import (
	"fmt"
	"io"
	"time"
)

// Built only with -tags goi_e2e, by test/e2e's
// TestSecondSignalEndsSlowShutdown: after the server stopped, the shutdown
// blocks, as a slow one would, until a second signal kills the process.
// The test waits for the line printed here before it sends that signal.
func init() {
	testShutdownHook = func(stderr io.Writer) {
		fmt.Fprintln(stderr, "e2e: slow shutdown hook: blocking until a second signal")
		time.Sleep(time.Hour)
	}
}
