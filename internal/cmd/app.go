package cmd

import (
	"log/slog"

	"github.com/hop-/goi/internal/app"
	"github.com/hop-/goi/internal/config"
	"github.com/spf13/cobra"
)

func newAppCmd(cfg *config.Config) *cobra.Command {
	c := &cobra.Command{
		Use:   "app",
		Short: "Run the server (the same as goi with no command)",
		Long: `Run the goi server: the QUIC listener (UDP) and the TCP listener, each
on when its setting is on. TCP uses TLS when --tls-cert and --tls-key are
set; without them QUIC uses an in-memory self-signed certificate (logged
as a WARN) and TCP is plaintext.

Messages and group state are kept in ROOT_DIR/goi.db (SQLite), and the
server holds ROOT_DIR/goi.lock while it runs, so a second server or
"goi utils" on the same directory fails. STORAGE=memory keeps everything
in memory instead (lost when the server stops).

If any enabled listener fails to bind, the server stops the others and
exits 1. SIGINT or SIGTERM closes every listener and connection; the
server exits 0 within 10 seconds. See "goi docs config" for every setting.`,
		Example: `  goi app                                          # defaults: 127.0.0.1:4554
  goi app --host 0.0.0.0 --tls-cert c.pem --tls-key k.pem   # every interface, TLS
  goi app --quic=false --tcp-port 5000             # TCP only, on port 5000
  LOG_FORMAT=json LOG_LEVEL=debug goi app          # JSON debug logs`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runServer(cmd, cfg)
		},
	}
	config.RegisterFlags(c.Flags(), cfg, config.ScopeServer)
	return c
}

// runServer installs the slog logger from the configuration and runs the
// server until the command context ends.
func runServer(cmd *cobra.Command, cfg *config.Config) error {
	cmd.SilenceUsage = true
	log := app.NewLogger(cmd.ErrOrStderr(), cfg.LogLevel, cfg.LogFormat)
	slog.SetDefault(log)
	a, err := app.New(*cfg, nil, log, app.WithVersion(getVersion()))
	if err != nil {
		return err
	}
	return a.Run(cmd.Context())
}
