package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"runtime"
	"runtime/debug"

	"github.com/spf13/cobra"
)

// Placeholders until the packages that own these versions exist. Later
// plan sets replace them: storageFormatVersion with
// internal/store/sqlite.FormatVersion (set 5), wireProtocolVersions with
// internal/wire.SupportedProtocolVersions (set 3), and the MCP protocol
// version comes from the MCP SDK (set 6).
const storageFormatVersion = 1

var wireProtocolVersions = []int{1}

func newVersionCmd() *cobra.Command {
	var asJSON bool
	c := &cobra.Command{
		Use:   "version",
		Short: "Show the goi version",
		Long: `Print the goi version. With --json, also print the Go version, the
storage format version, and the wire protocol versions this build speaks,
so tools can check compatibility. version never opens storage.`,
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

// versionInfo is the output of version --json. MCPProtocol stays empty, and
// is left out, until the MCP server exists.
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
		StorageFormat: storageFormatVersion,
		WireProtocol:  wireProtocolVersions,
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
