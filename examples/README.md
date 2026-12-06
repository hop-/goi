# goi examples

Programs and configurations showing the ways to use goi. Run the Go
examples from the repository root, against a running server:

```sh
go run . --storage memory     # a throwaway server: QUIC and TCP on 127.0.0.1:4554, MCP on :4555
```

Both Go examples connect to `--url`, else `GOI_URL`, else
`tcp://127.0.0.1:4554` (plaintext TCP). For QUIC use
`-url quic://127.0.0.1:4554 -insecure` (the server's development certificate
is self-signed), or `-ca-file ca.pem` with a server started with
`--tls-cert`/`--tls-key`.

## 1. producer/ — publish with the Go client

Publishes `-n` messages (`"order #1"`, …, each with a `seq` header) to a
topic with `client.Publish`, printing the offset of each. Publish returns
once the server has stored the message.

```sh
go run ./examples/producer                         # 10 messages to "orders"
go run ./examples/producer -n 100 -topic events
```

| Flag | Default | Description |
| --- | --- | --- |
| `-url` | `GOI_URL`, else `tcp://127.0.0.1:4554` | Server URL (`quic://`, `tls://`, `tcp://`) |
| `-ca-file` | none | PEM CA bundle that verifies the server certificate |
| `-insecure` | `false` | Skip certificate verification (development only) |
| `-topic` | `orders` | Topic; auto-created on first publish by default |
| `-n` | `10` | Number of messages |

## 2. consumer/ — the Consume loop

Reads a topic as a consumer group with `client.Consume`: a handler that
returns nil acks its message, an error nacks it for immediate redelivery.
It runs until Ctrl-C, or until `-n` messages were acked. `-fail SEQ` nacks
the first delivery of the message with that `seq` header, so you can watch
it come back as attempt 2.

```sh
go run ./examples/consumer                         # group "billing" on "orders", until Ctrl-C
go run ./examples/consumer -n 10 -fail 3           # stop after 10 acks; message seq 3 is redelivered once
go run ./examples/consumer -group audit            # a second group gets every message again
```

| Flag | Default | Description |
| --- | --- | --- |
| `-url`, `-ca-file`, `-insecure` | as for the producer | Connection |
| `-topic` | `orders` | Topic to consume |
| `-group` | `billing` | Consumer group (created at the topic's earliest message on first use) |
| `-n` | `0` | Stop after this many acked messages; `0` runs until interrupted |
| `-concurrency` | `1` | Handlers running at once (with more than 1, a few more than `-n` messages can be acked: handlers already running when the count is reached still finish) |
| `-fail` | none | `seq` header value whose first delivery is nacked |

A flag error (an unknown flag, a malformed value) is printed once, with the
usage, and both examples exit with status 2, as Go's `flag` package does;
other errors exit 1.

A typical session, with the server running:

```text
$ go run ./examples/producer -n 5
connected to tcp://127.0.0.1:4554 (server v0.0.0-dev)
published "order #1" to orders at offset 1
...
$ go run ./examples/consumer -n 5 -fail 3
connected to tcp://127.0.0.1:4554 (server v0.0.0-dev); consuming orders as group billing
offset 1 attempt 1: "order #1" processed
offset 2 attempt 1: "order #2" processed
offset 3 attempt 1: "order #3" failed, nacking
offset 3 attempt 2: "order #3" processed
offset 4 attempt 1: "order #4" processed
offset 5 attempt 1: "order #5" processed
```

## 3. agent-mcp-config/ — connect an AI agent

`.mcp.json` files for the two MCP transports: streamable HTTP to the
server's `/mcp` endpoint on port 4555, and stdio through `goi mcp`, which
forwards each tool call to a running server. See
[agent-mcp-config/README.md](agent-mcp-config/README.md).

```sh
claude mcp add --transport http goi http://127.0.0.1:4555/mcp
claude mcp add goi -- goi mcp --url tcp://127.0.0.1:4554
```
