package mcpserver

import (
	"fmt"
	"log/slog"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// DefaultMaxResultBytes is the default MCP_MAX_RESULT_BYTES (R-33).
const DefaultMaxResultBytes = 1 << 20

// DefaultMax is the max of fetch and peek when the call gives none (R-33).
const DefaultMax = 10

// Options configure a Server.
type Options struct {
	// Version is the goi version, reported as the MCP implementation
	// version.
	Version string
	// Admin registers the admin tools (MCP_ADMIN).
	Admin bool
	// MaxResultBytes caps the message bytes (payload and headers) of one
	// fetch or peek result, which still holds at least one message
	// (MCP_MAX_RESULT_BYTES); 0 means DefaultMaxResultBytes.
	MaxResultBytes int64
	// Logger receives warnings; nil means slog.Default().
	Logger *slog.Logger
}

// Server is goi's MCP server: the tools over one Backend. It serves no
// transport itself; the HTTP handler and the stdio bridge run it.
type Server struct {
	backend        Backend
	admin          bool
	maxResultBytes int64
	log            *slog.Logger
	version        string
	server         *mcp.Server

	drain     chan struct{} // closed by Drain
	drainOnce sync.Once
}

// New returns the MCP server of backend, with the server instructions and
// the goi://docs resources.
func New(backend Backend, opts Options) (*Server, error) {
	s := &Server{
		backend:        backend,
		admin:          opts.Admin,
		maxResultBytes: opts.MaxResultBytes,
		log:            opts.Logger,
		version:        opts.Version,
		drain:          make(chan struct{}),
	}
	if s.maxResultBytes <= 0 {
		s.maxResultBytes = DefaultMaxResultBytes
	}
	if s.log == nil {
		s.log = slog.Default()
	}
	s.server = mcp.NewServer(&mcp.Implementation{
		Name:    "goi",
		Title:   "goi message queue",
		Version: opts.Version,
	}, &mcp.ServerOptions{Instructions: Instructions()})
	s.registerTools(s.server)
	if err := registerDocsResources(s.server); err != nil {
		return nil, fmt.Errorf("creating the MCP server: %w", err)
	}
	return s, nil
}

// MCP returns the SDK server, to run on a transport.
func (s *Server) MCP() *mcp.Server { return s.server }
