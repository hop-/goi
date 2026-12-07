# goi

[![test](https://github.com/hop-/goi/actions/workflows/test.yml/badge.svg?branch=master)](https://github.com/hop-/goi/actions/workflows/test.yml)
[![docker](https://github.com/hop-/goi/actions/workflows/docker.yml/badge.svg)](https://github.com/hop-/goi/actions/workflows/docker.yml)
[![Docker Image Version](https://img.shields.io/docker/v/hovhannespalyan/goi?sort=semver&label=docker%20image)](https://hub.docker.com/r/hovhannespalyan/goi)
[![Docker Pulls](https://img.shields.io/docker/pulls/hovhannespalyan/goi)](https://hub.docker.com/r/hovhannespalyan/goi)
[![Latest tag](https://img.shields.io/github/v/tag/hop-/goi?sort=semver&label=release)](https://github.com/hop-/goi/tags)
[![Go Reference](https://pkg.go.dev/badge/github.com/hop-/goi.svg)](https://pkg.go.dev/github.com/hop-/goi/client)
[![Go version](https://img.shields.io/github/go-mod/go-version/hop-/goi)](go.mod)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

goi is a lightweight message queue in a single Go binary. Producers publish
messages to **topics**; consumers fetch them through **consumer groups** and
acknowledge each one. Programs talk to goi over QUIC or TCP (optionally TLS)
with a small protobuf protocol; AI agents talk to it over
[MCP](https://modelcontextprotocol.io), through HTTP or a stdio bridge.
Messages are stored in SQLite (pure Go, no cgo) in a data directory.

- **At-least-once delivery** with ack deadlines, redelivery, `max_deliver`
  and a dead-letter topic per topic.
- **Long polls:** a fetch waits (up to 30 s) until a message arrives.
- **One binary:** server, client CLI, offline tools, MCP bridge and the
  embedded docs (`goi docs`).
- **A Go client** (`github.com/hop-/goi/client`) with a `Consume` loop.

## Install

```sh
go install github.com/hop-/goi@latest        # needs Go 1.27 or later
```

Release images are on Docker Hub as `hovhannespalyan/goi` (`latest`, `X.Y`
and `X.Y.Z` tags for `linux/amd64` and `linux/arm64`; see `DOCKERHUB.md`):

```sh
docker run -d --name goi -p 4554:4554/tcp -p 4554:4554/udp -p 4555:4555 -v goi-data:/data hovhannespalyan/goi
docker run --rm hovhannespalyan/goi version --json
```

For a local change, build the image from this repository:

```sh
docker build --build-arg VERSION=v0.0.0-local -t goi .
```

The image is distroless, runs as UID 65532, listens on `0.0.0.0` with its
data in `/data`, and uses `goi healthcheck` as its Docker `HEALTHCHECK`.
goi has no authentication yet: publish its ports only on a trusted network.

## Run the server

```sh
goi                      # QUIC and TCP on 127.0.0.1:4554, MCP HTTP on :4555, data in ~/.goi
goi --storage memory     # nothing written to disk; everything is lost on exit
goi -R /var/lib/goi      # another data directory (one server per directory)
goi version --json       # version, Go, storage format and protocol versions
goi healthcheck          # exit 0 when the local server's /healthz answers
```

SIGINT or SIGTERM stops the server cleanly: connections get a `GoAway`, long
polls return, and the process exits 0.

## Configuration

Every setting is a flag and an environment variable; a flag beats the
variable, which beats the default. Empty variables count as unset. The most
used ones:

| Environment | Flag | Default |
| --- | --- | --- |
| `HOST` | `--host` | `127.0.0.1` |
| `TCP_PORT` / `QUIC_PORT` | `--tcp-port` / `--quic-port` | `4554` |
| `MCP_HTTP` / `MCP_PORT` | `--mcp-http` / `--mcp-port` | `true` / `4555` |
| `MCP_ADMIN` | `--mcp-admin` | `false` |
| `TLS_CERT` / `TLS_KEY` | `--tls-cert` / `--tls-key` | none (QUIC then uses a self-signed development certificate) |
| `ROOT_DIR` | `-R`, `--root` | `~/.goi` |
| `STORAGE` | `--storage` | `sqlite` (or `memory`) |
| `LOG_LEVEL` / `LOG_FORMAT` | `--log-level` / `--log-format` | `info` / `text` |

`goi docs config` lists every setting with its default and format (message
and fetch size limits, topic defaults, retention interval, idle timeout and
more).

## Use it from the shell

`goi client` talks to a running server. The address is `--url`, else
`GOI_URL`, else `quic://127.0.0.1:4554`; `tcp://` is plaintext, `tls://` and
`quic://` verify the server certificate (`--ca-file`, or `--insecure` for
local development).

```sh
export GOI_URL=tcp://127.0.0.1:4554
goi client publish orders 'hello'                 # prints the offset; the topic is auto-created
echo '{"id":1}' | goi client publish orders -     # payload from stdin
goi client fetch orders billing --max 10 --ack    # fetch for group "billing" and ack
goi client fetch orders billing --wait 10s        # long poll; settle later with ack/nack OFFSET:ATTEMPT
goi client nack orders billing 7:1 --delay 5s     # give one delivery back
goi client peek orders --max 5                    # read without consuming
goi client topics list
goi client groups stats orders billing
goi client replay-dlq orders                      # move dead letters back
goi utils verify                                  # offline check of a stopped server's data directory
```

## Use it from Go

```go
c, err := client.Dial(ctx, "tcp://127.0.0.1:4554", client.WithName("billing-worker"))
if err != nil { /* ... */ }
defer c.Close()

offsets, err := c.Publish(ctx, "orders", client.Message{Payload: []byte("order #1")})

// Consume until ctx ends: a nil result acks, an error nacks for redelivery.
err = c.Consume(ctx, "orders", "billing", func(ctx context.Context, d client.Delivery) error {
	return process(d.Payload)
}, client.ConsumeOptions{Concurrency: 4})
```

`Fetch`, `Delivery.Ack/Nack/Extend/DeadLetter` and the admin calls
(`CreateTopic`, `TopicStats`, `ResetGroup`, `ReplayDLQ`, …) are there for
finer control. `client.WithLogger` sets the client's `slog` logger (default
`slog.Default()`); it logs a Warn when a fetch whose caller gave up is
answered after `Close` half-closed the connection, as its deliveries then
wait for their ack wait. Errors match sentinels with `errors.Is` (`client.ErrNotFound`,
`client.ErrNotPending`, `client.ErrUnavailable`, …). Runnable programs are in
[`examples/`](examples/README.md).

## Connect an AI agent (MCP)

The server serves MCP over streamable HTTP at `http://127.0.0.1:4555/mcp`
(with `/healthz` beside it). `goi mcp` serves the same tools over stdio and
forwards each call to a running server.

```sh
claude mcp add --transport http goi http://127.0.0.1:4555/mcp   # HTTP
claude mcp add goi -- goi mcp --url tcp://127.0.0.1:4554        # stdio bridge
```

Agents get `publish`, `fetch`, `ack`, `nack`, `extend`, `peek` and the stats
tools; the admin tools appear only with `MCP_ADMIN=true`. MCP `fetch` and
`peek` return 10 messages by default (the CLI's `fetch` returns 1). Payloads
are text or base64. `goi docs mcp` explains the agent loop, `goi docs tools`
lists every tool, and [`examples/agent-mcp-config/`](examples/agent-mcp-config/)
has ready-made `.mcp.json` files.

## Delivery model in brief

- A topic is an append-only log; offsets start at 1.
- Every group sees every message; the consumers of one group share them,
  and a message is in flight to one consumer at a time.
- A fetched message must be acked before its deadline (`ack_wait`, 30 s by
  default), or it is delivered again, up to `max_deliver` (5) attempts; then
  it moves to `<topic>.dlq`.
- Retention drops messages by age (`max_age`, 168 h) and count.
- A publish is acknowledged only after it is committed to storage.

`goi docs concepts` has the full rules, and `goi docs` lists every topic.

## Development

```sh
make lint     # build, gofmt, vet, staticcheck, go mod tidy -diff
make test     # go test -race ./...
make cover    # tests with the per-package 80% coverage gate
make build    # bin/goi
```

[TESTING.md](TESTING.md) describes the test layers and maps every spec rule
to its tests.

## License

MIT — see [LICENSE](LICENSE).
