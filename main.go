// Command goi is a lightweight message queue manager: producers and
// consumers talk to it over QUIC or TCP/TLS, and AI agents over MCP.
package main

import "github.com/hop-/goi/internal/cmd"

func main() {
	cmd.Execute()
}
