# MCP server

AI agents use goi through MCP (`github.com/modelcontextprotocol/go-sdk` v1.8.0). One tool set
(`internal/mcpserver`) runs over two transports: streamable HTTP inside the server process, and
`goi mcp`, a stdio bridge that forwards calls to a running server over the wire protocol (R-31).
See [PROJECT.md](PROJECT.md) for context. Agent-facing docs: `goi docs mcp`, `goi docs tools`,
`goi docs errors`; example client configs in `examples/agent-mcp-config/`.

```
 MCP client ──HTTP POST /mcp──▶ HTTPListener ─▶ Server ─▶ BrokerBackend ─▶ broker (in process)
 MCP client ──stdio──▶ goi mcp ─▶ Server ─▶ remote.Backend ─▶ client.Client ──wire──▶ goi server
```

## Files

| File | Contents |
| --- | --- |
| `server.go` | `Options{Version, Admin, MaxResultBytes, Logger}`, `New(backend, opts)`, `Server.MCP()`; `DefaultMaxResultBytes` (1 MiB), `DefaultMax` (10) |
| `backend.go` | `Backend` interface (the broker's request methods), `BrokerBackend{Broker}` |
| `tools.go` | Typed input/output structs, `toolSpec`/`newSpec`, annotation helpers, the tool list, `registerTools` (admin tools only with `Admin`) |
| `handlers.go` | Tool handlers: argument mapping, payload encoding, result bounds |
| `errors.go` | `ErrorCodes`, `ErrorCodeDescriptions`, `ErrorCodeOf`, `[code]` error rendering |
| `http.go` | `HTTPHandler(HTTPOptions{MaxRequestBodyBytes, Auth, Logger})` (`/mcp` + `/healthz`; larger bodies get 413), `Middleware`, `Auth` hook, `RequestBodyBytes`, `NewHTTPListener` (an app `Listener` and `Drainer`), `Drain` |
| `stdio.go` | `ServeIO(ctx, r, w)`: one session over newline-delimited JSON-RPC; EOF ends it with nil |
| `docs.go` | `ToolDocs`, `DocsTopics` (fills the generated `tools` and `errors` topics), `Instructions`, `registerDocsResources` (`goi://docs/<topic>`) |
| `remote/remote.go` | `remote.New(*client.Client)`: `Backend` over the Go client; `remote.NewRedialing(c, dial)` redials lazily (used by `goi mcp`) |
| `internal/payload/payload.go` | Text/base64 encoding shared with `goi client` |

## Tools

Ten always-on tools and seven admin tools (registered only with `MCP_ADMIN=true`):

| Tool | Annotations | Backend call |
| --- | --- | --- |
| `list_topics`, `topic_stats`, `peek`, `list_groups`, `group_stats` | read-only | `ListTopics`, `TopicStats`, `Peek`, `ListGroups`, `GroupStats` |
| `publish` | write | `Publish` |
| `fetch`, `ack`, `nack`, `extend` | write | `Fetch`, `Ack`, `Nack`, `Extend` |
| admin: `create_topic`, `update_topic`, `delete_topic`, `purge_topic`, `reset_group`, `delete_group`, `replay_dlq` | write; destructive where data is lost | admin methods |

Exact annotations, schemas and an example call per tool are generated into `goi docs tools`
from `tools.go`; `TestToolAnnotations` pins them.

## Rules (R-32–R-35)

- **Payload encoding (R-32):** inputs take `payload` plus `encoding` `text` (default) or
  `base64`; outputs return text when the payload is valid UTF-8, else base64 with
  `encoding: "base64"` (`internal/payload`).
- **Result bounds (R-33):** `fetch` and `peek` default `max` to `DefaultMax` (10; the CLI fetch
  defaults to 1) and stop at `MCP_MAX_RESULT_BYTES` (1 MiB), always returning at least one
  message. With `BrokerBackend` the bound goes to the broker as `FetchRequest.MaxBytes`; the remote
  backend sends it as the wire `max_bytes` (R-39), so a bounded fetch or peek is one round trip
  and nothing is given back.
- **Errors (R-34):** a failing call returns an MCP tool error (`isError: true`) whose text reads
  `[code] action: cause (hint: …)`, the same through both backends. Codes are `ErrorCodes`
  (the spec §4.5 set). Schema-validation errors raised by the SDK keep the SDK's text.
- **Self-description (R-35):** `Instructions()` gives the fetch → work → ack loop; every docs
  topic is a resource `goi://docs/<topic>` (`DocsURIPrefix`).

## HTTP transport (`http.go`)

- The app builds `mcpserver.New(BrokerBackend{Broker: a.broker}, …)` and
  `NewHTTPListener(addr, cert, srv, HTTPOptions{MaxRequestBodyBytes, Logger}, log)` on
  `MCP_PORT` (4555) when `MCP_HTTP` is on (`internal/app/app.go`). HTTPS when `TLS_CERT`/`TLS_KEY`
  are set.
- `/mcp`: `mcp.StreamableHTTPOptions{Stateless: true}` (protocol 2026-07-28 needs it; the tools
  keep no per-session state), wrapped by the `Auth` middleware hook (pass-through until auth
  exists, spec-interfaces §11). Request bodies are capped by `RequestBodyBytes(MAX_MESSAGE_BYTES)`.
- `/healthz`: `200 {"status":"ok","version":…}`; `503 {"status":"unavailable"}` after `Drain`;
  `405` for non-GET. No token. `goi healthcheck` and the Docker `HEALTHCHECK` probe it.
- The `http.Server` sets `IdleTimeout` 2 min and no `WriteTimeout` (a long-poll fetch may write
  late).
- Shutdown: the listener is a `Drainer`; `Drain` ends waiting fetches with empty results and
  flips `/healthz` to 503, then the HTTP server shuts down. `HTTPListener.Shutdown` always cancels
  its base context.

## stdio bridge (`goi mcp`, `internal/cmd/mcp.go`)

- Dials `--url` (`GOI_URL`, default `quic://127.0.0.1:4554`, with `--ca-file`/`--insecure`)
  within 10 s, exits 1 if it can't; then serves `mcpserver.New(remote.NewRedialing(c, dial), …)`
  over stdin/stdout (`ServeIO`). It never opens storage, so it runs next to the server.
- **Redial:** once the connection's `Done` closes (a server restart), the next call redials:
  concurrent calls share one dial (`startDialLocked` → `runDial` on its own goroutine, with a ctx
  from `context.WithoutCancel` of the first call's), each waiting only as long as its own ctx
  allows; the backend's mutex is never held across a dial. Failed dials back off 100 ms → 5 s
  (calls inside the backoff fail `unavailable` without dialing). A failed call is never retried,
  since a failed publish may have committed (`TestBridgeDropMidCallNotRetried`).
- `Backend.Close` closes the current connection and cancels a dial in flight without waiting for
  it: waiters fail `unavailable` (closed), and a connection the dial still makes is closed on the
  `runDial` goroutine. That goroutine is the one exception to "every goroutine is joined on
  shutdown" (DEVELOPMENT.md): it ends when the Dialer returns, which Close's cancel bounds.
- `--mcp-admin` (`MCP_ADMIN`) and `--mcp-max-result-bytes` apply to the bridge itself.
- stdout carries only MCP messages; logs go to stderr. EOF on stdin ends the bridge with exit 0;
  requests still in flight at EOF are cancelled (an SDK behaviour, so clients keep stdin open
  until they have the responses).

## Adding or changing a tool

1. Add the input/output structs and a `newSpec(...)` entry in `tools.go` (name, description,
   annotations, admin flag, example arguments); implement the handler in `handlers.go` against
   `Backend`.
2. If it needs a new broker method, add it to `Backend`, `BrokerBackend` and `remote.Backend`
   (and the wire protocol and client — see [PROTOCOL.md](PROTOCOL.md#changing-the-protocol)).
3. Run the tests: the generated `tools` topic, `TestToolsRegistered`, `TestToolAnnotations` and
   `remote.TestBackendsAgree` (same scenario and results through both backends) must pass.
4. Mention it in `internal/docs/topics/mcp.md` if the agent loop changes.
