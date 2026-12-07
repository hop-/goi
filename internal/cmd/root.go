// Package cmd holds goi's cobra command tree. Every command uses RunE;
// Execute prints an error once as "Error: <message>" and exits 1.
package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/hop-/goi/internal/config"
	"github.com/hop-/goi/internal/store/sqlite"
	"github.com/spf13/cobra"
)

// Version is set at build time:
//
//	go build -ldflags "-X github.com/hop-/goi/internal/cmd.Version=v1.2.3"
var Version = ""

// defaultVersion is reported when neither the ldflags nor the build info
// name a version.
const defaultVersion = "v0.0.0-dev"

const rootLong = `goi is a lightweight message queue manager. Producers publish messages to
topics; consumers fetch them through consumer groups and acknowledge each
one. Delivery is at-least-once: a message that isn't acked before its
deadline is delivered again, up to max_deliver times, then dead-lettered.

Running:
  With no command, goi runs the server (the same as "goi app"): QUIC
  (UDP) and TCP on 127.0.0.1:4554, and MCP over HTTP on
  127.0.0.1:4555/mcp. SIGINT or SIGTERM stops it cleanly.

For AI agents:
  Run "goi docs" to list the built-in documentation topics, then
  "goi docs <topic>" to read one, for example "goi docs config", or
  "goi docs --all --format json" for everything at once.

Settings: flag > environment variable > default; see "goi docs config".`

// seams are the command tree's test hooks, passed down explicitly rather
// than held in package variables that tests would swap (019 F-037).
type seams struct {
	// shutdownHook, when not nil, runs at the end of a server shutdown
	// that a signal (or the parent context) started, while the command is
	// still running, as a slow last step. It does nothing to signal
	// handling: only execute's context.AfterFunc(ctx, stop) lets a second
	// signal end it.
	shutdownHook func(stderr io.Writer)
	// openSQLite opens the store for the offline utils commands.
	openSQLite func(ctx context.Context, dir string, opts sqlite.Options) (*sqlite.Store, error)
}

// defaultSeams are the production hooks: sqlite.Open, and a shutdown hook
// only in a goi_e2e build.
func defaultSeams() seams {
	return seams{shutdownHook: e2eShutdownHook, openSQLite: sqlite.Open}
}

// newRootCmd builds the command tree over cfg, the configuration loaded
// from the environment; the commands' flags write into it.
func newRootCmd(cfg *config.Config, s seams) *cobra.Command {
	root := &cobra.Command{
		Use:   "goi",
		Short: "A lightweight QUIC and TCP message queue manager with MCP",
		Long:  rootLong,
		Example: `  goi                                 # run the server with the defaults
  goi --storage memory --tcp-port 5000 # in-memory storage, TCP on port 5000
  QUIC=false goi                      # settings from the environment
  goi docs                            # built-in documentation topics
  goi client topics                   # talk to a running server`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runServer(cmd, cfg, s.shutdownHook)
		},
		// execute prints the error once; commands silence the usage text
		// themselves once their arguments are valid.
		SilenceErrors: true,
	}
	config.RegisterFlags(root.Flags(), cfg, config.ScopeServer)
	root.AddCommand(
		newAppCmd(cfg, s),
		newVersionCmd(),
		newDocsCmd(),
		newHealthcheckCmd(cfg),
		newMCPCmd(cfg),
		newClientCmd(cfg),
		newUtilsCmd(cfg, s.openSQLite),
	)
	return root
}

// Execute runs the CLI with os.Args and the process environment, and exits
// with status 1 on error. SIGINT and SIGTERM cancel the command context.
func Execute() {
	if code := execute(context.Background(), os.Args[1:], os.Getenv, os.Stdout, os.Stderr); code != 0 {
		os.Exit(code)
	}
}

// execute runs the command line args with the environment env and returns
// the exit status, printing an error to stderr instead of exiting, so tests
// can check it.
func execute(ctx context.Context, args []string, env func(string) string, stdout, stderr io.Writer) int {
	return executeWith(ctx, args, env, stdout, stderr, defaultSeams())
}

// executeWith is execute with the given seams.
func executeWith(ctx context.Context, args []string, env func(string) string, stdout, stderr io.Writer, s seams) int {
	cfg, err := config.Load(env)
	if err != nil {
		fmt.Fprintln(stderr, "Error:", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Restore the default signal behaviour once the first signal (or the
	// parent context) cancels ctx, so a second SIGINT or SIGTERM during a
	// slow shutdown terminates the process instead of being swallowed.
	context.AfterFunc(ctx, stop)

	root := newRootCmd(&cfg, s)
	root.SetArgs(args)
	root.SetOut(stdout)
	root.SetErr(stderr)
	if err := root.ExecuteContext(ctx); err != nil {
		fmt.Fprintln(stderr, "Error:", err)
		return 1
	}
	return 0
}
