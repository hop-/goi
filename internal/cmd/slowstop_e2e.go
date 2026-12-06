//go:build goi_e2e

package cmd

import (
	"fmt"
	"io"
	"time"
)

// Built only with -tags goi_e2e, by test/e2e's
// TestSecondSignalEndsSlowShutdown: at the end of the server's shutdown,
// still inside the command, it blocks as a slow shutdown would. It leaves
// signal handling alone, so only the production restoration in execute
// (context.AfterFunc(ctx, stop)) lets a second signal kill the process.
// The test waits for the line printed here before it sends that signal.
func init() {
	testShutdownHook = func(stderr io.Writer) {
		fmt.Fprintln(stderr, "e2e: slow shutdown hook: blocking until a second signal")
		time.Sleep(time.Hour)
	}
}
