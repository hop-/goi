package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"runtime"
	"runtime/debug"

	"github.com/hop-/goi/internal/store/sqlite"
	"github.com/hop-/goi/internal/wire"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
)

func newVersionCmd() *cobra.Command {
	var asJSON bool
	c := &cobra.Command{
		Use:   "version",
		Short: "Show the goi version",
		Long: `Print the goi version. With --json, also print the Go version, the
storage format version, the wire protocol versions and the newest MCP
protocol version this build speaks, so tools can check compatibility. version never opens storage.`,
		Example: `  goi version
  goi version --json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			if asJSON {
				return printVersionJSON(cmd.OutOrStdout())
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "goi version %s\n", getVersion())
			return err
		},
	}
	c.Flags().BoolVar(&asJSON, "json", false, "print version details as JSON")
	return c
}

// versionInfo is the output of version --json (R-37). MCPProtocol is the
// newest MCP protocol version this build's MCP server speaks.
type versionInfo struct {
	Version       string `json:"version"`
	Go            string `json:"go"`
	StorageFormat int    `json:"storageFormat"`
	WireProtocol  []int  `json:"wireProtocol"`
	MCPProtocol   string `json:"mcpProtocol,omitempty"`
}

func currentVersionInfo() versionInfo {
	return versionInfo{
		Version:       getVersion(),
		Go:            runtime.Version(),
		StorageFormat: sqlite.FormatVersion,
		WireProtocol:  wire.SupportedProtocolVersions,
		MCPProtocol:   mcp.SupportedProtocolVersions()[0],
	}
}

func printVersionJSON(w io.Writer) error {
	data, err := json.MarshalIndent(currentVersionInfo(), "", "  ")
	if err != nil {
		return fmt.Errorf("encoding version: %w", err)
	}
	_, err = fmt.Fprintf(w, "%s\n", data)
	return err
}

// getVersion resolves the version (R-37): the ldflags Version, then the
// module version from the build info (go install ...@v1.2.3), then
// v0.0.0-dev.
func getVersion() string {
	if Version != "" {
		return Version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return defaultVersion
}
