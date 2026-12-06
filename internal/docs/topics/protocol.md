---
name: protocol
title: Wire protocol
summary: Transports, framing, handshake, requests and errors of the QUIC and TCP protocol that programs speak
---
# Wire protocol

Programs talk to goi over one framed, multiplexed stream per connection.
The Go client library (`github.com/hop-/goi/client`) implements it; the
schema is `proto/goi/v1/*.proto` (package `goi.v1`).

## Transports

| URL | Transport |
| --- | --- |
| `quic://host:4554` | QUIC (UDP), always TLS, ALPN `goi/1` |
| `tls://host:4554` | TCP with TLS (server started with `TLS_CERT`/`TLS_KEY`) |
| `tcp://host:4554` | Plaintext TCP |

There is no fallback between transports. Clients verify the server
certificate unless told otherwise (`--ca-file`, or `--insecure` for
development).

## Framing

Every frame is a 4-byte big-endian length followed by that many bytes of
a protobuf `goi.v1.Frame`. A length of 0 is invalid; a frame larger than
`MAX_MESSAGE_BYTES × 4 + 64 KiB` closes the connection. Each frame has a
`request_id` chosen by the client and a body: one request, one response,
`Error`, `Ping`, `Pong`, `GoAway` or `Cancel`. Responses echo their request's id and
may arrive in any order; up to `MAX_INFLIGHT_REQUESTS` (64) requests run
at once per connection.

## Handshake

The first frame must be `Hello{protocol_version: 1, client_name,
client_version, auth_token, compressions}`. The server answers
`Welcome{protocol_version, server_version, session_id, compression,
max_message_bytes, max_frame_bytes, idle_timeout_ms}`, or
`Error{unsupported_protocol, supported_versions}` and closes. The
handshake must finish within 10 s. `auth_token` is reserved (no server
checks it yet); compression is `none`.

## Keepalive and shutdown

Either side may `Ping`; the other answers `Pong`. The server closes a
connection that sends nothing for `IDLE_TIMEOUT` (60 s). On shutdown the
server sends `GoAway{shutting_down}`, answers long polls empty, finishes
requests in flight for up to 10 s, then closes; clients then fail new
requests with `unavailable`.

## Requests

| Request | Response |
| --- | --- |
| `Publish{topic, messages[{headers, payload}]}` | `PublishResult{offsets}` |
| `Fetch{topic, group, max, wait_ms, start, max_bytes}` | `FetchResult{deliveries}` |
| `Ack{topic, group, items[{offset, delivery_count}]}` | `AckResult{acked, not_pending}` |
| `Nack{topic, group, items, delay_ms, dead_letter}` | `NackResult{nacked, not_pending}` |
| `Extend{topic, group, items}` | `ExtendResult{extended, not_pending}` |
| `Peek{topic, from_offset, max, max_bytes}` | `PeekResult{messages}` |
| `ListTopics`, `TopicStats{topic}` | `TopicList`, `TopicStatsResult` |
| `ListGroups{topic}`, `GroupStats{topic, group}` | `GroupList`, `GroupStatsResult` |
| `CreateTopic`, `UpdateTopic`, `DeleteTopic`, `PurgeTopic` | `TopicInfo` or `Empty` |
| `ResetGroup`, `DeleteGroup`, `ReplayDLQ` | `GroupInfo`, `Empty`, `ReplayResult{count}` |

A `Delivery` is `{topic, offset, published_at, headers, payload,
delivery_count, ack_deadline}`; times are Unix milliseconds. The rules
behind each request are in `goi docs concepts`.

`max_bytes` bounds a Fetch or Peek result in bytes (0 means the server's
`MAX_FETCH_BYTES`; the smaller of the two applies); at least one message is
always returned.

## Cancel

`Cancel{request_id}` (sent with frame `request_id` 0, never answered) ends
a running request; an unknown or finished id is ignored. A cancelled
Fetch answers `Error{cancelled}`, and any deliveries it had already
recorded go back to the group at once without using up an attempt. Other
requests are cancelled best effort: they may still complete. The Go
client sends Cancel when a call's context ends, and gives back (nacks) a
fetch result that arrives after it gave up.

## Errors

A failed request is answered with `Error{code, message, details}`. The
codes are the same as the MCP tools' (`goi docs errors`), and messages
read "action: cause", such as `fetch: topic "x" not found`.
