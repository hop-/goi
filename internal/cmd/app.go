package cmd

import (
	"io"
	"log/slog"

	"github.com/hop-/goi/internal/app"
	"github.com/hop-/goi/internal/config"
	"github.com/spf13/cobra"
)

func newAppCmd(cfg *config.Config, s seams) *cobra.Command {
	c := &cobra.Command{
		Use:   "app",
		Short: "Run the server (the same as goi with no command)",
		Long: `Run the goi server: the QUIC listener (UDP), the TCP listener and the
MCP HTTP listener, each on when its setting is on. TCP and MCP HTTP use
TLS when --tls-cert and --tls-key are set; without them QUIC uses an
in-memory self-signed certificate (logged as a WARN) and TCP and MCP HTTP
are plaintext.

MCP HTTP serves AI agents at http://HOST:MCP_PORT/mcp (streamable HTTP,
default port 4555) and GET /healthz for health checks; --mcp-admin adds
the topic and group admin tools. See "goi docs mcp".

Messages and group state are kept in ROOT_DIR/goi.db (SQLite), and the
server holds ROOT_DIR/goi.lock while it runs, so a second server or
"goi utils" on the same directory fails. STORAGE=memory keeps everything
in memory instead (lost when the server stops).

If any enabled listener fails to bind, the server stops the others and
exits 1. SIGINT or SIGTERM closes every listener and connection; the
server exits 0 within 10 seconds (/healthz answers 503 meanwhile). See "goi docs config" for every setting.`,
		Example: `  goi app                                          # defaults: 127.0.0.1:4554
  goi app --host 0.0.0.0 --tls-cert c.pem --tls-key k.pem   # every interface, TLS
  goi app --quic=false --tcp-port 5000             # no QUIC; TCP on port 5000
  goi app --mcp-admin                              # MCP with the admin tools
  LOG_FORMAT=json LOG_LEVEL=debug goi app          # JSON debug logs`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runServer(cmd, cfg, s.shutdownHook)
		},
	}
	config.RegisterFlags(c.Flags(), cfg, config.ScopeServer)
	return c
}

// runServer installs the slog logger from the configuration and runs the
// server until the command context ends. hook, when not nil, runs at the
// end of a shutdown that the context started (see seams.shutdownHook).
func runServer(cmd *cobra.Command, cfg *config.Config, hook func(stderr io.Writer)) error {
	cmd.SilenceUsage = true
	log := app.NewLogger(cmd.ErrOrStderr(), cfg.LogLevel, cfg.LogFormat)
	slog.SetDefault(log)
	a, err := app.New(*cfg, nil, log, app.WithVersion(getVersion()))
	if err != nil {
		return err
	}
	err = a.Run(cmd.Context())
	if hook != nil && cmd.Context().Err() != nil {
		hook(cmd.ErrOrStderr())
	}
	return err
}

// e2eShutdownHook is the shutdown hook of the goi_e2e build tag
// (slowstop_e2e.go sets it at init), so test/e2e can prove that a second
// SIGINT or SIGTERM ends a slow shutdown; it is nil in every normal build.
// defaultSeams passes it to the commands; nothing changes it afterwards.
var e2eShutdownHook func(stderr io.Writer)
