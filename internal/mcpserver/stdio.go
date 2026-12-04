package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// errServerClosing is the SDK's "server is closing" JSON-RPC error (code
// -32004); the SDK's jsonrpc.Error.Is compares codes.
var errServerClosing = &jsonrpc.Error{Code: -32004}

// isEndOfInput reports whether err only says that the client closed its
// end of the connection, which is how a stdio session normally ends.
func isEndOfInput(err error) bool {
	return errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, mcp.ErrConnectionClosed) ||
		errors.Is(err, errServerClosing)
}

// nopWriteCloser is an io.WriteCloser whose Close does nothing: the
// caller owns the writer (stdout).
type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// ServeIO serves one MCP session over r and w, one JSON-RPC message per
// line (the stdio transport of "goi mcp"), until ctx ends or r reaches
// end of input. Both are a clean end and return nil. w carries only MCP
// messages; logs go elsewhere.
//
// When the input ends while requests are still in flight, the SDK
// (v1.8.0) cancels them and their responses aren't written: a client
// keeps its end open until it has read the responses it needs.
func (s *Server) ServeIO(ctx context.Context, r io.Reader, w io.Writer) error {
	t := &mcp.IOTransport{Reader: io.NopCloser(r), Writer: nopWriteCloser{w}}
	err := s.server.Run(ctx, t)
	switch {
	case err == nil, isEndOfInput(err):
		return nil
	case ctx.Err() != nil && errors.Is(err, ctx.Err()):
		return nil
	default:
		return fmt.Errorf("MCP stdio transport: %w", err)
	}
}
