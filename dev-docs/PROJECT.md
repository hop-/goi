# goi — project overview

goi is a single-binary message queue. Producers publish messages to **topics** (append-only logs
with offsets from 1); **consumer groups** fetch them, each message in flight to one consumer of a
group at a time, and ack, nack or extend each delivery. Delivery is at-least-once with ack
deadlines, redelivery up to `max_deliver`, and a dead-letter topic `<topic>.dlq`. Programs speak a
length-prefixed protobuf protocol over QUIC or TCP (optionally TLS); AI agents use MCP over HTTP or
the `goi mcp` stdio bridge. Storage is SQLite (`modernc.org/sqlite`, pure Go, `CGO_ENABLED=0`) or
memory.

Scope of v1 (plan 018): no authentication (an `Authorizer` seam with `AllowAll`), compression
`none` only, one QUIC stream per connection, no metrics export.

## Architecture

```
            programs                                    AI agents
   client/ (Go)   goi client (CLI)          MCP HTTP client        goi mcp (stdio)
        \             /                          |                       |
         quic:// tls:// tcp://                   |              client/ over the wire
              |                                  |                       |
   +----------v-----------+          +-----------v-----------+           |
   | internal/server      |          | internal/mcpserver    |<----------+  (remote.Backend
   |  QUICListener        |          |  HTTPListener /mcp    |              in the bridge
   |  TCPListener (TLS)   |          |  /healthz             |              process)
   |  SessionHandler      |          |  BrokerBackend        |
   +----------+-----------+          +-----------+-----------+
              |   wire: internal/wire (frames,   |
              |   handshake, error codes)        |
              +-----------------+----------------+
                                v
                      internal/broker.Broker        R-1–R-22, Authorizer, long polls,
                                |                   retention loop (Run)
                                v
                      broker.Store interface
                     /                    \
   internal/store/sqlite (goi.db)    internal/store/memory
```

`internal/app` builds all of this from `config.Config` and runs it; `internal/cmd` is the cobra
CLI on top.

## Packages

| Package | Responsibility |
| --- | --- |
| `main.go` | Calls `cmd.Execute()` so `go install github.com/hop-/goi@latest` works |
| `internal/cmd` | Commands (`root.go` `execute()` returns an exit code for tests; SIGINT/SIGTERM cancel the context) |
| `internal/config` | `Config`, `Default`, `Load(env)`, `Validate`; the `settings` table drives env loading, flags and `goi docs config` |
| `internal/app` | `New(cfg, h, log, opts...)`, `Run(ctx)`: store, broker, listeners, MCP HTTP, shutdown |
| `internal/broker` | `Broker` (delivery and admin), `Store` interface, sentinels and `Code`, `Authorizer`, `Clock` |
| `internal/store/memory` | In-memory `Store` (tests, `STORAGE=memory`) |
| `internal/store/sqlite` | Persistent `Store`, format check and migrations (R-29), data-dir lock (R-30), `Verify`, `compatgen` |
| `internal/store/storetest` | `storetest.Run`: the conformance suite every store passes |
| `proto/goi/v1`, `api/goi/v1` | Schema (`frame.proto`, `broker.proto`) and generated `goiv1` (committed) |
| `internal/wire` | `ReadFrame`/`WriteFrame`, `MaxFrameBytes`, `ServerHandshake`/`ClientHandshake`, error ↔ code mapping, `FuzzFrameDecode` |
| `internal/server` | `QUICListener` (ALPN `goi/1`), `TCPListener`, `SessionHandler` (requests → broker), self-signed dev cert, `FuzzSession` |
| `client` | Public Go client: `Dial`, request methods, `Delivery` helpers, `Consume`, typed errors |
| `internal/mcpserver` | MCP tools over a `Backend`; `BrokerBackend`; HTTP handler and listener; `ServeIO` (stdio); docs resources and instructions |
| `internal/mcpserver/remote` | `Backend` over the Go client, used by `goi mcp` |
| `internal/payload` | Text/base64 payload encoding (R-32) shared by MCP and the CLI |
| `internal/docs` | Embedded agent docs topics (`topics/*.md`), `Get`, `All`, generated config tables |
| `internal/testutil`, `internal/testutil/fakeclock` | Test certificates and free ports; the tests' one fake clock (a leaf package, stdlib only) |
| `test/e2e`, `test/rules` | Real-process tests; TESTING.md rule-map check |
| `examples/` | `producer`, `consumer`, `agent-mcp-config` |

## Request flow

1. **Connect.** A listener accepts a connection and runs `SessionHandler.Handle` in its own
   goroutine under `recover()` (`internal/server/conn.go` `serveConn`). The first frame must be
   `Hello`; `wire.ServerHandshake` answers `Welcome` (session ID, limits, server version) or an
   `unsupported_protocol` error (R-28).
2. **Requests.** Each request frame runs in its own goroutine, bounded by
   `MAX_INFLIGHT_REQUESTS` per connection (R-24); one writer goroutine sends responses in any
   order, matched by `request_id`. Keepalive pings and `IDLE_TIMEOUT` apply (R-25). A client
   ends a running request with a `Cancel` frame (R-38); a cancelled Fetch gives back what it had
   recorded without spending an attempt. Fetch and Peek take a byte bound (`max_bytes`, R-39).
3. **Broker.** `internal/server/requests.go` maps each request to a `broker.Broker` method. The
   broker authorizes, validates, takes the topic's lock for group-state changes, and persists each
   change with one `Store` call before returning (R-12).
4. **Errors.** Broker sentinels map to `goiv1.ErrorCode` (`internal/wire/errors.go`); the client
   turns them back into `*client.Error` matching the same sentinels. MCP tools render them as
   `[code] action: cause` (R-34).

The MCP HTTP listener calls the same broker in process through `mcpserver.BrokerBackend`; the
stdio bridge (`goi mcp`) is a separate process that uses `remote.Backend` over the Go client, so
both transports share tool definitions and handlers (R-31).

## Lifecycle (`internal/app/app.go`)

- `New` validates the config, opens the store (`openStore`: SQLite in `ROOT_DIR` with the lock,
  or memory with a WARN), builds the broker and `SessionHandler` (`buildBroker`), the QUIC and TCP
  listeners, and the MCP HTTP listener when `MCP_HTTP` is on. Without `TLS_CERT`/`TLS_KEY`, QUIC
  uses an in-memory self-signed certificate (WARN) and TCP is plaintext.
- `Run` binds every listener first; any bind failure closes the others and returns the error, so
  the process exits 1 (R-36). It then runs the broker's retention loop (`Broker.Run`) and serves.
- Shutdown (context cancelled by SIGINT/SIGTERM) has two phases (R-26): every `Drainer`
  (`SessionHandler`, MCP `HTTPListener`) gets `Shutdown` — sessions send `GoAway`, long polls
  return empty, in-flight requests finish within `server.DrainTimeout` (8 s), `/healthz` answers
  503 — then listeners and connections close and the store closes. `StopTimeout` is 10 s.
- `internal/cmd/root.go` restores default signal handling once the first signal arrives
  (`context.AfterFunc(ctx, stop)`), so a second signal kills a slow shutdown
  (`test/e2e` `TestSecondSignalEndsSlowShutdown`, with the `goi_e2e` build tag's hook).

## Key design decisions

The plan's decisions are recorded outside the repo (`ai-docs/plans/018-goi-restructure-and-v1-spec/`
in the workspace); the ones visible in the code:

- **Broker over a `Store` interface.** Delivery rules live once in `internal/broker`; stores only
  persist, and each multi-row change is one `Store` call (`ApplyGroupChange`, `ApplyRetention`,
  `ReplayDLQ`) so it is one transaction.
- **Acks name their attempt.** `AckItem{Offset, DeliveryCount}`; a stale attempt is
  `not_pending`, 0 means any attempt (R-5–R-7).
- **No polling.** Long polls wait on a per-topic notifier plus a clock timer for the earliest
  deadline; tests use an injected fake clock.
- **No transport fallback.** The client never downgrades QUIC → TLS → TCP; TLS is verified unless
  `WithInsecureSkipVerify`.
- **Env + flags, no config files.** One settings table; `goi docs config` is generated from it.
- **Versioned everything.** Wire protocol (`wire.SupportedProtocolVersions`), storage format
  (`sqlite.FormatVersion`), MCP protocol; all reported by `goi version --json` (R-37).
- **cachydb conventions.** CLI shape (`RunE`, `Error:` once, Examples in every help), `[code]`
  errors, docs topics, healthcheck, CI and Docker layout follow the sibling project cachydb.

## Dependencies

`github.com/quic-go/quic-go`, `google.golang.org/protobuf`, `modernc.org/sqlite`,
`github.com/modelcontextprotocol/go-sdk` v1.8.0, `github.com/google/jsonschema-go`,
`github.com/spf13/cobra` / `pflag`. Logging is `log/slog`. Tests use only `testing`.
buf and staticcheck run via `go run` at pinned versions and stay out of `go.mod`.

## Topic docs

- [BROKER.md](BROKER.md) — delivery rules and the store contract
- [PROTOCOL.md](PROTOCOL.md) — wire protocol, server sessions, Go client
- [STORAGE.md](STORAGE.md) — SQLite store, format, lock, fixtures
- [MCP.md](MCP.md) — MCP server and bridge
- [CLI.md](CLI.md) — commands and configuration
- [DEVELOPMENT.md](DEVELOPMENT.md) — rules, patterns, testing, releasing
