---
name: mcp
title: MCP for AI agents
summary: The MCP endpoints (HTTP and the goi mcp stdio bridge), admin tools, payload encoding, result bounds and the agent loop
---
# MCP for AI agents

goi serves the Model Context Protocol in two ways, with the same tools
(`goi docs tools`) and the same resources (`goi://docs/<topic>`, one per
`goi docs` topic):

- **HTTP**, inside the server: streamable HTTP at
  `http://HOST:MCP_PORT/mcp` (default `http://127.0.0.1:4555/mcp`; HTTPS
  when `TLS_CERT`/`TLS_KEY` are set). It is stateless: every request
  stands alone, so no session needs to be kept. `GET /healthz` on the
  same port answers 200 while serving and 503 while shutting down. Turn
  it off with `MCP_HTTP=false`.
- **stdio**, with `goi mcp [--url URL]`: a bridge that the agent starts
  as a subprocess. It connects to a running server over the wire protocol
  (`--url`, `GOI_URL`, default `quic://127.0.0.1:4554`; `--ca-file`,
  `--insecure`) and never opens storage. Closing stdin ends it.

No token is needed yet. Example client configurations are in
`examples/agent-mcp-config/` of the goi repository.

## The agent loop

1. `fetch {topic, group}`: get up to 10 deliveries (wait up to 30 s with
   `wait_seconds`).
2. Do the work for each delivery.
3. `ack {topic, group, items: [{offset, delivery_count}]}` for each done
   delivery; `nack` to retry later (`delay_seconds`) or to dead-letter it
   (`dead_letter`); `extend` before `ack_deadline` when the work takes
   longer.

Pass back the `delivery_count` that `fetch` returned: if the message was
redelivered meanwhile, your late ack is reported in `not_pending` instead
of settling the newer attempt. Omitting it (0) settles any attempt.

## Admin tools

`create_topic`, `update_topic`, `delete_topic`, `purge_topic`,
`reset_group`, `delete_group` and `replay_dlq` are registered only when
`MCP_ADMIN` (`--mcp-admin`) is on: on the server for HTTP, on the
`goi mcp` command for stdio. They are off by default because there is no
authentication yet. Destructive tools carry `destructiveHint`.

## Payloads and durations

- Inputs take `payload` as a string with `encoding` `text` (default,
  UTF-8) or `base64` (binary data).
- Outputs return `payload` as text when it is valid UTF-8, else base64,
  with `encoding` saying which.
- `wait_seconds` and `delay_seconds` are whole seconds; topic settings
  (`max_age`, `ack_wait`) are Go duration strings such as `30s` or `168h`.
- Times in outputs are RFC 3339 UTC with milliseconds.

## Result bounds

- `fetch` and `peek` return at most `max` messages, **10 by default**
  (1-1,000). This differs from `goi client fetch`, whose default is 1:
  agents usually work in small batches.
- A result also stops at `MCP_MAX_RESULT_BYTES` (1 MiB) of message bytes
  (payload + headers), always holding at least one message. Fetch the
  rest with another call. Through `goi mcp` the server applies the cap
  (the wire `max_bytes`), so nothing is given back.
- `goi mcp` reconnects on the next call after it loses the server (a
  restart, say); the call that failed is not retried.

## Errors

A failed tool call is an MCP tool error (`isError: true`) whose text
starts with a code in brackets, then the action, the cause and a hint:
`[not_found] fetch: topic "x" not found (hint: ...)`. The codes are in
`goi docs errors`. Invalid arguments caught by the input schema are
reported by the MCP library without a code.
