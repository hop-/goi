# goi — AI Agent Context

> Entry point for AI coding agents working in this repository.

goi is a lightweight message queue in one Go binary: producers publish to topics, consumer groups
fetch and ack with at-least-once delivery, programs speak a protobuf protocol over QUIC or TCP/TLS,
AI agents use MCP (HTTP or the `goi mcp` stdio bridge), and messages live in SQLite (pure Go).

## Quick Reference

- **Language / module**: Go 1.27 (`go.mod`: `go 1.27`), `github.com/hop-/goi`
- **Build**: `go build ./...`; binary: `make build` (→ `bin/goi`, version from `git describe`)
- **Test**: `go test -race ./...` (`-short` skips the `test/e2e` binary build)
- **Lint**: `make lint` (build, gofmt, vet, staticcheck v0.8.2, `go mod tidy -diff`)
- **Coverage gate**: `make cover` — every package ≥ 80% (`scripts/coverage-gate.sh`)
- **Protobuf**: `make proto` (buf lint + generate into `api/goi/v1`), `make proto-check` (CI: no diff)
- **CI**: merge checks only (`.github/workflows/test.yml` on PRs and pushes to `master`, plus
  `docker.yml`); no scheduled runs. `make actionlint` lints the workflows (actionlint v1.7.12).
  Longer fuzzing and race stress are manual:
  `go test -run '^$' -fuzz '^FuzzFrameDecode$' -fuzztime 5m ./internal/wire` (and `^FuzzSession$`
  in `./internal/server`), `go test -race -count=20 ./...`
- **Run**: `go run .` (QUIC + TCP on 127.0.0.1:4554, MCP HTTP on :4555, data in `~/.goi`);
  `go run . --storage memory` for a throwaway server
- **Config**: flag > env > default; every setting: `go run . docs config` (`internal/config/settings.go`)
- **CLI**: `goi [app]`, `goi client …`, `goi mcp`, `goi utils stats|verify`, `goi docs [topic]`,
  `goi version [--json]`, `goi healthcheck`
- **MCP**: `http://127.0.0.1:4555/mcp` (stateless streamable HTTP) or `goi mcp --url tcp://…`;
  admin tools need `MCP_ADMIN=true`
- **Docker**: `docker build --build-arg VERSION=vX.Y.Z -t goi .`; `.github/workflows/docker.yml`
  smoke-tests PRs and `v*` tags, and on tags publishes `hovhannespalyan/goi` to Docker Hub
  (`DOCKERHUB.md` is the Hub overview; release steps in `dev-docs/DEVELOPMENT.md`)

## Developer Documentation

Read before modifying code. Start with `PROJECT.md`, then `DEVELOPMENT.md`.

| Document | Contents |
| --- | --- |
| [`dev-docs/PROJECT.md`](dev-docs/PROJECT.md) | **Main doc**: architecture, packages, request flow, lifecycle, design decisions |
| [`dev-docs/BROKER.md`](dev-docs/BROKER.md) | Delivery semantics (R-1–R-22), `Store` interface, locking, long polls, retention, auth seam |
| [`dev-docs/PROTOCOL.md`](dev-docs/PROTOCOL.md) | Wire protocol v1: framing, handshake, requests, errors; server sessions; the Go client |
| [`dev-docs/STORAGE.md`](dev-docs/STORAGE.md) | SQLite schema, pools and pragmas, format version and migrations, lock, compat fixtures |
| [`dev-docs/MCP.md`](dev-docs/MCP.md) | MCP server: tools, backends, HTTP and stdio transports, errors, bounds, docs resources |
| [`dev-docs/CLI.md`](dev-docs/CLI.md) | Commands, configuration table, agent docs topics |
| [`dev-docs/DEVELOPMENT.md`](dev-docs/DEVELOPMENT.md) | Rules, patterns (new request, tool, setting, format change), testing, releasing, limitations |

User-facing docs: [`README.md`](README.md), [`TESTING.md`](TESTING.md) (test layers, rule → test map),
[`examples/README.md`](examples/README.md), [`DOCKERHUB.md`](DOCKERHUB.md) (Docker Hub overview).

## Key Source Locations

| Path | Role |
| --- | --- |
| `main.go`, `internal/cmd/` | `cmd.Execute()`; cobra commands, `Version` (ldflags) |
| `internal/config/` | `Config`, settings table, `ByteSize` |
| `internal/app/` | Builds store, broker, listeners, MCP HTTP; `Run` lifecycle (R-36, two-phase stop) |
| `internal/broker/` | Delivery rules over `Store`; errors and codes; `Authorizer` |
| `internal/store/{memory,sqlite,storetest}/` | Stores and the shared conformance suite |
| `proto/goi/v1/`, `api/goi/v1/` | Schema sources; generated Go (`goiv1`, committed) |
| `internal/wire/`, `internal/server/` | Framing, handshake, error mapping; QUIC/TCP listeners and sessions |
| `client/` | Public Go client (`Dial`, `Publish`, `Fetch`, `Consume`, admin) |
| `internal/mcpserver/`, `internal/payload/` | MCP tools, HTTP/stdio, docs resources; text/base64 payloads |
| `internal/docs/topics/` | Embedded agent docs (`goi docs`, `goi://docs/<topic>`) |
| `test/e2e/`, `test/rules/` | Real-process tests (kill, SIGTERM, second SIGTERM via the `goi_e2e` tag's hook); rule map check |
