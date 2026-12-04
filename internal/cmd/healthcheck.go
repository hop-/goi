package cmd

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/hop-/goi/internal/config"
	"github.com/spf13/cobra"
)

// healthcheckTimeout bounds the whole probe (connect, request, response).
const healthcheckTimeout = 3 * time.Second

func newHealthcheckCmd(cfg *config.Config) *cobra.Command {
	var probeURL string
	c := &cobra.Command{
		Use:   "healthcheck",
		Short: "Check that a running server is healthy (exit 0) or not (exit 1)",
		Long: `Probe the /healthz endpoint of a running goi server's MCP HTTP listener.
Exit status 0 means it answered 200; 1 means it did not answer, answered
another status, or took longer than 3 seconds. The reason goes to stderr.

The URL defaults to http://<host>:<mcp-port>/healthz, with the host from
--host (127.0.0.1 when it is 0.0.0.0 or ::) and https when --tls-cert and
--tls-key are set. When MCP HTTP is off (--mcp-http=false or
MCP_HTTP=false) and no --url is given there is nothing to probe:
healthcheck prints a note and exits 0. An HTTPS URL on a loopback host is
probed without verifying the certificate. The Docker image uses this
command as its HEALTHCHECK.`,
		Example: `  goi healthcheck                                    # the local server, from the settings
  goi healthcheck --url http://127.0.0.1:4555/healthz  # one endpoint
  MCP_PORT=8080 goi healthcheck                      # local server on another port`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			ctx, cancel := context.WithTimeout(cmd.Context(), healthcheckTimeout)
			defer cancel()
			return healthcheck(ctx, cmd.ErrOrStderr(), probeURL, *cfg)
		},
	}
	c.Flags().StringVar(&probeURL, "url", "", "health endpoint to probe (default from --host and --mcp-port)")
	config.RegisterFlagsFor(c.Flags(), cfg, "HOST", "MCP_HTTP", "MCP_PORT", "TLS_CERT", "TLS_KEY")
	return c
}

// healthcheck probes target, or the local server's /healthz from cfg when
// target is empty, and returns nil only for HTTP 200. With an empty target
// and MCP HTTP off it writes a note to stderr and returns nil.
func healthcheck(ctx context.Context, stderr io.Writer, target string, cfg config.Config) error {
	if target == "" {
		if !cfg.MCPHTTP {
			_, err := fmt.Fprintln(stderr, "healthcheck: MCP HTTP is off; nothing to probe")
			return err
		}
		scheme := "http"
		if cfg.TLSCert != "" && cfg.TLSKey != "" {
			scheme = "https"
		}
		host := cfg.Host
		if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
			host = "127.0.0.1"
		}
		target = scheme + "://" + net.JoinHostPort(host, strconv.Itoa(cfg.MCPPort)) + "/healthz"
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return fmt.Errorf("healthcheck: %w", err)
	}
	resp, err := healthClient(req.URL).Do(req)
	if err != nil {
		return fmt.Errorf("healthcheck: %w", err)
	}
	defer resp.Body.Close()
	// Drain a little of the body so the connection closes cleanly; only the
	// status matters, so a read error changes nothing.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck: GET %s: unhealthy: %s", target, resp.Status)
	}
	return nil
}

// healthClient returns the client that probes u. HTTPS on a loopback host
// skips certificate verification: the certificate names the server's
// public host and is often self-signed, and the probe sends no secret.
// That client doesn't follow redirects, so only the loopback answer counts.
func healthClient(u *url.URL) *http.Client {
	if u.Scheme != "https" || !isLoopback(u.Hostname()) {
		return http.DefaultClient
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	return &http.Client{
		Transport: t,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
