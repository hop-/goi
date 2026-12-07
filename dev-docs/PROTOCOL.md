# Wire protocol, server sessions and the Go client

goi's program-facing protocol (v1): protobuf frames over one bidirectional byte stream, on QUIC or
TCP (plain or TLS). Schema in `proto/goi/v1/`, framing and handshake in `internal/wire/`, the
server side in `internal/server/`, the client in `client/`. See [PROJECT.md](PROJECT.md) for the
big picture and [BROKER.md](BROKER.md) for what requests do. User-facing summary:
`goi docs protocol` (`internal/docs/topics/protocol.md`).

## Transports (`internal/server`)

| Transport | Listener | Notes |
| --- | --- | --- |
| QUIC (UDP) | `NewQUICListener(addr, tlsConf, idleTimeout, h, log)` (`quic.go`) | ALPN `goi/1` (`wire.ALPN`); one bidirectional stream per connection carries every frame; always TLS — without `TLS_CERT`/`TLS_KEY` the app uses `SelfSignedCert` (`cert.go`) |
| TCP | `NewTCPListener(addr, tlsConf, h, log)` (`tcp.go`) | TLS when a config is given, plaintext otherwise; `Transport()` is `tls` or `tcp` |

Both bind in `Listen(ctx)`, accept in `Serve(ctx)` with backoff on temporary errors
(`conn.go` `nextBackoff`), run each connection's `ConnHandler.Handle` in its own goroutine under
`recover()` (`serveConn`: a panic ends only that connection, R-27), and close every open
connection when the context ends (`connSet.closeAll`).

- **Closes linger on every transport**, so the last frames (GoAway) reach the peer instead of a
  reset: a QUIC connection close lingers 1 s; a TCP/TLS connection is a `tcpConn` whose `Close`
  half-closes (`closeWriteAndLinger`, `tcp.go`: TLS sends close_notify, then the TCP FIN), reads
  and discards until the peer closes, and is bounded by `closeLinger` (1 s, a timer closes the raw
  socket). A connection that can't half-close, or whose CloseWrite fails, closes at once. The
  listener tracks the raw TCP conn (`rawConn`), so its shutdown close is a hard one.
- **Lifecycle:** a second `Listen` fails with "already listening"; `Close` during `Serve` makes
  `Serve` return nil; teardown close errors other than `net.ErrClosed` are logged at DEBUG
  (`logCloseError`).

## Framing (`internal/wire/frame.go`, R-23)

- Frame = 4-byte big-endian length `n` + `n` bytes of `goiv1.Frame`. `n = 0` → `ErrEmptyFrame`;
  `n > maxFrameBytes` → `ErrFrameTooLarge` before any allocation; bad protobuf →
  `ErrMalformedFrame` (nesting capped at 32).
- `MaxFrameBytes(maxMessageBytes)` = `4 × MAX_MESSAGE_BYTES + 64 KiB`.
- `ReadFrame`, `DecodeFrame`, `AppendFrame`, `WriteFrame`. `FuzzFrameDecode` fuzzes decoding.

`Frame` has `request_id` (field 1) and a `oneof body`. Field-number ranges are fixed in
`frame.proto`: 2–15 connection and control messages (`Hello`, `Welcome`, `Error`, `Ping`, `Pong`,
`GoAway`, `Cancel` = 8; 9–15 free), 16–63 requests, 64–127 responses, 128+ reserved. Field numbers
are never reused.

## Handshake (`internal/wire/handshake.go`, R-28)

- The client's first frame is `Hello{protocol_version, client_name, client_version, auth_token,
  compressions[]}`; the server answers `Welcome{protocol_version, server_version, session_id,
  compression, max_message_bytes, max_frame_bytes, idle_timeout_ms}` or
  `Error{unsupported_protocol, supported_versions}` and closes. Any other first frame →
  `invalid_argument` and close. Timeout `HandshakeTimeout` (10 s).
- `SupportedProtocolVersions` = `[1]`; `Supports(v)`. Compression: `NegotiateCompression` picks
  the first offered that the server supports; only `none` exists (`SupportedCompressions`).
- `ServerHandshake(s, maxFrameBytes, welcome)` and `ClientHandshake(s, hello, maxFrameBytes)`.
- `auth_token` becomes the session's `broker.Principal` (`WithPrincipal`); `AllowAll` ignores it.

## Requests (`proto/goi/v1/broker.proto`)

| Request | Response | Broker method |
| --- | --- | --- |
| `Publish{topic, messages}` | `PublishResult{offsets}` | `Publish` |
| `Fetch{topic, group, max, wait_ms, start, max_bytes}` | `FetchResult{deliveries}` | `Fetch` |
| `Ack` / `Nack{…, delay_ms, dead_letter}` / `Extend` with `items[{offset, delivery_count}]` | `…Result{acked/nacked/extended, not_pending}` | `Ack`, `Nack`, `Extend` |
| `Peek{topic, from_offset, max, max_bytes}` | `PeekResult{messages}` | `Peek` |
| `ListTopics`, `TopicStats`, `ListGroups`, `GroupStats` | `TopicList`, `TopicStatsResult`, `GroupList`, `GroupStatsResult` | same names |
| `CreateTopic`, `UpdateTopic`, `DeleteTopic`, `PurgeTopic`, `ResetGroup`, `DeleteGroup`, `ReplayDLQ` | `TopicInfo`, `Empty`, `GroupInfo`, `ReplayResult{count}` | same names (always available on the wire; MCP gates them) |

Headers are `goiv1.Headers` (a map); times are Unix milliseconds.

**Byte bound (R-39):** `Fetch.max_bytes` (field 6) and `Peek.max_bytes` (field 4), uint64, 0 =
`MAX_FETCH_BYTES`. The broker bounds the result by `min(max_bytes, MAX_FETCH_BYTES)` and always
returns at least one message (`Broker.byteBound`); a value beyond int64 means the server's bound.

## Cancel (R-38)

`Cancel{request_id}` is a control frame (frame `request_id` 0) that ends a running request. It is
never answered; an unknown or finished `request_id` is ignored.

- The session tracks every running request (`session.track`, the `cancels` map); Cancel ends its
  context with cause `errCancelRequested`. Only a Fetch gets a poll context for its wait.
- **A waiting Fetch** ends and answers `Error{cancelled}`. Deliveries the broker recorded before it
  saw the cancel are first released with `Broker.ReleaseDeliveries` (not a wire request;
  attempt-scoped, under the topic lock: delivery_count − 1 and deadline = now, so no attempt is
  spent), on a `WithoutCancel` context bounded by 5 s; a failure is logged at WARN.
- **Any other request** (Publish, Ack, admin) is cancelled best effort: it runs with the ended
  context, so it answers normally if it got past its commit and `Error{cancelled}` if the broker
  or store saw the cancel first. The client has already forgotten the request (below), so it
  treats the outcome as unknown, like a request on a dropped connection.
- A request still waiting for an in-flight slot (R-24, below) answers `cancelled` without running.
- An older server rejects Cancel with a request-0 `Error`; the client ignores such errors.

## Errors (`internal/wire/errors.go`)

`Error{code, message, details}`. `CodeOf(err)` maps broker sentinels to `goiv1.ErrorCode`
(`not_found`, `already_exists`, `invalid_name`, `invalid_argument`, `limit_exceeded`,
`permission_denied`, `unsupported_protocol`, `unavailable`, `cancelled`, `internal`); `CodeText`
and `ParseCode` convert to and from the strings. `wire.Error` unwraps to the matching sentinel, so
`errors.Is(err, broker.ErrNotFound)` works across the wire. `ErrUnsupportedProtocol` is the wire's
own sentinel.

## Server sessions (`internal/server/session.go`, `requests.go`)

`SessionHandler{Broker, MaxMessageBytes, IdleTimeout, MaxInflight, ServerVersion, Log}` is the
app's `ConnHandler`; `server.Broker` (`requests.go`) is the interface it consumes.

- After the handshake, a reader loop decodes frames; each request runs in its own goroutine,
  bounded by `MaxInflight` (`MAX_INFLIGHT_REQUESTS`, 64) (R-24). At the limit, one more request
  waits for a slot on its own goroutine (`waitForSlot`) while the reader goes on reading, so Ping
  and Cancel frames are still handled; the next request after it waits for that one to start, and
  only then does the reader stop. So one request may wait beyond the limit, and a Cancel behind a
  second over-limit request is read only when a slot frees.
- One writer goroutine per connection writes every frame, with `IDLE_TIMEOUT` write deadlines
  (`Conn.SetWriteDeadline`), so frames never interleave.
- `Ping` → `Pong`; no frame for `IDLE_TIMEOUT` (60 s) → `GoAway{idle_timeout}` and close (R-25).
- Non-request frames from the client (a second Hello, a response type) → `Error` or close (R-27);
  a panic in a request handler is recovered, answered as `internal`, and ends only that
  connection (`serveRequest`).
- `Shutdown(ctx)` (R-26): `GoAway{shutting_down}` on every session, waiting fetches return empty,
  in-flight requests finish within `DrainTimeout` (8 s), then the app closes the listeners.
- `FuzzSession` (`fuzz_test.go`) feeds arbitrary bytes to a session over an in-memory pipe.

## Go client (`client/`)

Public API, safe for concurrent use; one connection multiplexes every request.

| File | Contents |
| --- | --- |
| `dial.go` | `Dial` URL parsing (`quic://`, `tls://`, `tcp://`; `DefaultPort` 4554), options `WithName`, `WithAuthToken`, `WithTLSConfig`, `WithCAFile`, `WithInsecureSkipVerify`, `WithLogger` (`*slog.Logger`, default `slog.Default`); no fallback between transports; TLS verified by default |
| `client.go` | `Dial`, `Close` (= `Shutdown` with 10 s), `Shutdown(ctx)`, `ServerVersion`, `SessionID`, `MaxMessageBytes`; reader and writer goroutines, request IDs, keepalive, GoAway handling |
| `requests.go` | `Publish`, `Fetch`, `Ack`/`Nack`/`Extend` (low-level `[]AckItem`), `Peek`, stats, admin; `Delivery.Ack/Nack/DeadLetter/Extend` send their own `DeliveryCount` |
| `consume.go` | `Consume(ctx, topic, group, handler, ConsumeOptions)`: fetch loop, `Concurrency` handlers, nil → ack, error → nack after `NackDelay`; returns nil when ctx ends |
| `types.go` | `Message`, `StoredMessage`, `Start`, options, results, stats |
| `errors.go` | `*client.Error{Code, Message}`; re-exported sentinels (`ErrNotFound`, `ErrUnavailable`, …) plus `ErrClosed`, `ErrNotPending`, `ErrProtocol`, `ErrUnsupportedProtocol` |

Behaviour worth knowing:

- Keepalive: the client pings every `IDLE_TIMEOUT/3` (from `Welcome`) and answers server pings;
  no frame for `IDLE_TIMEOUT` means the connection is lost.
- `GoAway`: new calls fail with `ErrUnavailable`; the client closes once outstanding answers
  arrive.
- `Shutdown(ctx)` half-closes the stream (long polls end early, empty), waits for answers, then
  closes; no sleeps. It waits for hand-offs in a `select` with ctx (a stalled writer can't hold
  it), and the connection closes once: only the closing call gets the close error
  (`closeConnection`). The half-close waits at most `releaseGrace` (500 ms, timer armed only when
  a fetch was abandoned) for abandoned fetches' answers so they can be given back; an answer with
  deliveries also holds it until its call takes it (`receiving`), so abandon's race path gives
  back first. A close_notify failure the half-close already saw (peer gone) isn't Shutdown's
  error (`halfCloseErr`).
- **Cancel (R-38):** when a call's ctx ends after its request was sent, the client queues a
  `Cancel` (never blocking or dropped; flushed before Shutdown's half-close) and forgets the
  request. A FetchResult that still arrives for it is given back with a Nack (delay 0, each
  delivery's count); that path spends an attempt, unlike the server-side release. The give-back is
  accepted while the client is closing, but not after the server's GoAway (the server has stopped
  reading, R-26). An answer after Shutdown's half-close can't be sent: it is logged at Warn
  (`WithLogger`; topic, group, deliveries) and the deliveries wait for their ack wait.
  Abandoned-fetch entries expire after the fetch's wait plus `abandonedGrace` (30 s; the
  per-client `lateGrace` field), a lost connection stops their timers, and an expiry during
  Shutdown releases the half-close.
- `Client.Done()` closes when the connection ends. `Dial` builds the TLS config first (a bad CA
  file is `invalid_argument`) and returns one "dial <url>" error when ctx ends in the handshake,
  after waiting for the stream close it started.
- `Consume` asks for at most `min(free slots, MaxFetchMessages)` per fetch; a server returning
  more is `ErrProtocol`, and the excess is nacked in Nack-sized batches.
- `Delivery.Ack` on a redelivered message's old attempt returns `ErrNotPending`.

`goi client …` (`internal/cmd/client.go`) and `goi mcp` (`internal/mcpserver/remote`) are both
built on this package.

## Changing the protocol

1. Edit `proto/goi/v1/*.proto` within the field-number ranges; never reuse a number (add
   `reserved`). Run `make proto` and commit `api/goi/v1` (CI `proto` job runs `make proto-check`).
2. Map the new request in `internal/server/requests.go` (and `server.Broker` if a broker method is
   new), add the client method in `client/requests.go`, and a `goi client` command if useful.
3. Incompatible changes need a new protocol version in `wire.SupportedProtocolVersions`
   (`goi version --json` reports it) and the handshake test.
4. Keep `FuzzFrameDecode`/`FuzzSession` seeds passing; add a seed for the new body.
