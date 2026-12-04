---
name: quickstart
title: Quickstart
summary: Run a server, publish and consume from the shell, and connect an AI agent over MCP
---
# Quickstart

## 1. Run the server

```sh
goi                        # QUIC + TCP on 127.0.0.1:4554, MCP HTTP on 127.0.0.1:4555
goi --storage memory       # the same, keeping nothing on disk
```

Data lives in `~/.goi/goi.db` (SQLite) unless `--root`/`ROOT_DIR` says
otherwise. Without `TLS_CERT`/`TLS_KEY`, QUIC uses a self-signed
certificate, so local clients pass `--insecure` (or use `tcp://`).

## 2. Publish and consume from the shell

```sh
goi client --url tcp://127.0.0.1:4554 publish orders '{"id":1}'
goi client --url tcp://127.0.0.1:4554 fetch orders billing --max 10 --wait 5s
goi client --url tcp://127.0.0.1:4554 ack orders billing 1:1   # OFFSET:ATTEMPT
goi client --url tcp://127.0.0.1:4554 groups stats orders billing
```

`GOI_URL=tcp://127.0.0.1:4554` saves repeating `--url`.

## 3. Connect an AI agent

Over HTTP, point the MCP client at `http://127.0.0.1:4555/mcp`
(streamable HTTP). Claude Code:

```sh
claude mcp add --transport http goi http://127.0.0.1:4555/mcp
```

Over stdio, let the agent start the bridge, which forwards every call to
the running server:

```sh
claude mcp add goi -- goi mcp --url tcp://127.0.0.1:4554
```

Then the agent's loop is: `fetch` → do the work → `ack` (or `nack` to
retry, `extend` for more time). See `goi docs mcp` and `goi docs tools`.

## 4. Programs

Go programs use the client library `github.com/hop-/goi/client`
(`client.Dial`, `Publish`, `Fetch`, `Delivery.Ack`, `Consume`). Other
languages speak the wire protocol: `goi docs protocol`.
