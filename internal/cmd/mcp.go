package cmd

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/hop-/goi/client"
	"github.com/hop-/goi/internal/app"
	"github.com/hop-/goi/internal/config"
	"github.com/hop-/goi/internal/mcpserver"
	"github.com/hop-/goi/internal/mcpserver/remote"
	"github.com/spf13/cobra"
)

// mcpDialTimeout bounds connecting to the server when the bridge starts.
const mcpDialTimeout = 10 * time.Second

const mcpLong = `Serve goi's MCP tools over stdio, for AI agents and apps that start MCP
servers as a subprocess (Claude Code, desktop apps). Every tool call is
forwarded to a running goi server over the wire protocol, with the Go
client library; "goi mcp" never opens storage, so it runs next to the
server.

The server address is --url, else GOI_URL, else quic://127.0.0.1:4554,
with --ca-file (GOI_CA_FILE) and --insecure (GOI_INSECURE) as for
"goi client". The bridge connects at start and exits 1 if it can't.
If the connection is lost later (a server restart, say), the next tool
call reconnects; a call that failed is not retried, since a publish may
already have committed.
The tools are those of the server's MCP HTTP endpoint; the admin tools
(create, update, delete and purge topics, reset and delete groups, replay
the DLQ) are listed only with --mcp-admin (MCP_ADMIN) on the bridge.

stdout carries only MCP messages; logs go to stderr. Closing stdin ends
the bridge with exit status 0 and closes its connection. Requests still
in flight when stdin closes are cancelled, so keep stdin open until you
have read the responses. See "goi docs mcp".`

func newMCPCmd(cfg *config.Config) *cobra.Command {
	c := &cobra.Command{
		Use:   "mcp",
		Short: "Serve the MCP tools over stdio, backed by a running server",
		Long:  mcpLong,
		Example: `  goi mcp                                       # the local server over QUIC (needs --ca-file or --insecure without TLS files)
  goi mcp --url tcp://127.0.0.1:4554            # plaintext TCP on this machine
  goi mcp --url quic://mq.example.com:4554 --ca-file ca.pem --mcp-admin
  claude mcp add goi -- goi mcp --url tcp://127.0.0.1:4554   # register with Claude Code`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			log := app.NewLogger(cmd.ErrOrStderr(), cfg.LogLevel, cfg.LogFormat)
			return runMCPBridge(cmd.Context(), cfg, cmd.InOrStdin(), cmd.OutOrStdout(), log)
		},
	}
	config.RegisterFlags(c.Flags(), cfg, config.ScopeClient)
	config.RegisterFlagsFor(c.Flags(), cfg, "MCP_ADMIN", "MCP_MAX_RESULT_BYTES", "LOG_LEVEL", "LOG_FORMAT")
	return c
}

// runMCPBridge connects to the server at cfg.URL and serves the MCP tools
// over stdin and stdout until stdin ends or ctx is cancelled, then closes
// the connection.
func runMCPBridge(ctx context.Context, cfg *config.Config, stdin io.Reader, stdout io.Writer, log *slog.Logger) (err error) {
	dial := func(ctx context.Context) (*client.Client, error) {
		dctx, cancel := context.WithTimeout(ctx, mcpDialTimeout)
		defer cancel()
		return client.Dial(dctx, cfg.URL, clientOptions(cfg)...)
	}
	c, err := dial(ctx)
	if err != nil {
		return dialHint(fmt.Errorf("connecting to the goi server: %w", err))
	}
	backend := remote.NewRedialing(c, func(ctx context.Context) (*client.Client, error) {
		c, err := dial(ctx)
		if err == nil {
			log.Info("goi mcp: reconnected", "url", cfg.URL, "server_version", c.ServerVersion())
		}
		return c, err
	})
	defer func() {
		if cerr := backend.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("closing the connection: %w", cerr)
		}
	}()
	log.Info("goi mcp: serving MCP over stdio", "url", cfg.URL, "server_version", c.ServerVersion(), "admin", cfg.MCPAdmin)
	srv, err := mcpserver.New(backend, mcpserver.Options{
		Version:        getVersion(),
		Admin:          cfg.MCPAdmin,
		MaxResultBytes: int64(cfg.MCPMaxResultBytes),
		Logger:         log,
	})
	if err != nil {
		return err
	}
	return srv.ServeIO(ctx, stdin, stdout)
}
