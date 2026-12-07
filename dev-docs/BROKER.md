# Broker — delivery semantics

`internal/broker` implements goi's delivery, topic and limit rules (R-1–R-22) over a `Store`. It
has no network code: `internal/server` (wire protocol) and `internal/mcpserver` (MCP) call its
methods. See [PROJECT.md](PROJECT.md) for where it sits. The full rule texts are in the plan's
spec (outside the repo); [TESTING.md](../TESTING.md) maps each rule to its tests, and
`goi docs concepts` (`internal/docs/topics/concepts.md`) is the user-facing summary.

## Files

| File | Contents |
| --- | --- |
| `broker.go` | `Broker`, `New(store, clock, auth, Options)`, `Options`/`DefaultOptions`, limits `MaxWait` (30 s), `MaxBatchSize` and `MaxFetchMessages` (1000), per-topic state (`acquire`/`acquireExisting`/`release`, `lockTopic`/`lockExisting`, `signal`), `validateSettings` |
| `delivery.go` | `Publish`, `Fetch` (`checkFetch`, `fetchOnce`), `Ack`, `Nack`, `Extend`, `ReleaseDeliveries` (`checkPending`, `lockGroup` → `lockedGroup`) |
| `wait.go` | Long polls: topic notifier `wait`, `fetchWait` |
| `admin.go` | `CreateTopic`, `UpdateTopic`, `DeleteTopic`, `PurgeTopic`, `ResetGroup`, `DeleteGroup`, `ReplayDLQ`, `Peek`, `ListTopics`, `TopicStats`, `ListGroups`, `GroupStats` |
| `retention.go` | `Run(ctx)` (retention loop on the caller's goroutine), `retain` |
| `store.go` | `Store` interface, `GroupChange`, `RetentionResult` |
| `types.go` | `TopicSettings`, `SettingsUpdate`, `NewMessage`, `Message`, `Delivery`, `AckItem`, `AnyAttempt`, `FetchRequest`, `NackRequest`, results, `Start`, `ResetTarget` |
| `errors.go` | Sentinels, `Code(err)` → spec §4.5 code strings, names (`ValidateName`, `IsDLQ`, `DLQSuffix`) |
| `auth.go` | `Action`, `Resource`, `Principal`, `WithPrincipal`, `Authorizer`, `AllowAll` |
| `clock.go` | `Clock` (`Now`, `After`), `SystemClock`; tests use the fake clock in `internal/testutil/fakeclock` |

## Model

- **Topic:** append-only log; offsets from 1 (`next_offset`). Settings per topic (R-19):
  `max_age` (168 h, 0 = forever), `max_messages` (0 = no cap), `ack_wait` (30 s, 1 s–12 h),
  `max_deliver` (5, 0 = unlimited). Names match `^[A-Za-z0-9][A-Za-z0-9._-]{0,199}$` (R-17).
- **Group:** a cursor (`next_offset`) plus `pending`: offset → `PendingEntry{DeliveryCount,
  Deadline}`. Created by its first fetch at the earliest available offset or, with
  `StartLatest`, at the topic's next offset (R-9).
- **Dead-letter topic:** `<topic>.dlq`, created on first use, `max_deliver` forced to 0, never
  created directly, not deleted with its topic (R-8, R-17, R-22). Dead letters carry
  `goi-dlq-topic`, `goi-dlq-offset`, `goi-dlq-group`, `goi-dlq-reason` (`max_deliver` or
  `nack`); `ReplayDLQ` restores the original headers and adds `goi-replayed-from` (R-16).

## Delivery rules in code

- **Publish** (`delivery.go`): authorize, validate name and batch (≤ 1000 messages, each ≤
  `MaxMessageBytes`, batch ≤ 4× that — R-20), `Store.Append`, then `signal` waiting fetches.
  The append comes first; only on `ErrNotFound` does it auto-create the topic if allowed
  (`createForPublish`; R-18, never a `.dlq`) and retry once. Returns after the commit (R-12).
- **Fetch:** `fetchOnce` takes the topic lock, reads the group, hands out expired pending
  messages first (lowest offset), then new ones from `next_offset` (R-3), each with
  `deadline = now + ack_wait` and `delivery_count + 1` (R-4). An expired message at
  `max_deliver` is dead-lettered instead (R-8). Bounds: `max` 1–1000 and `MaxFetchBytes`, or
  `FetchRequest.MaxBytes` (the wire's `max_bytes`, R-39, and MCP), bounded by `MaxFetchBytes`,
  always at least one message (R-21). All changes go to one `Store.ApplyGroupChange`.
- **Long poll** (`wait.go`, R-11): `fetchWait` takes the topic's notifier before each attempt (so
  a publish between check and wait is never missed), then waits for a signal (publish, nack,
  reset, replay, delete, purge), the group's earliest pending deadline (clock timer), the wait
  (capped at `MaxWait`), or ctx. It never polls the store.
- **Ack / Nack / Extend** (`lockedGroup`): items are `AckItem{Offset, DeliveryCount}`; an item
  matches when the offset is pending and `DeliveryCount` is 0 (any attempt; `AnyAttempt(offsets...)` builds such items) or the current
  attempt. Non-matching items are returned in `NotPending`, not as an error (R-5). Nack makes the
  message due after `Delay`, or dead-letters it with `DeadLetter` (R-6); Extend resets the
  deadline to now + `ack_wait` without changing the count (R-7), and wakes waiters if the deadline
  moved earlier. Each op runs `checkPending` (authorize, names), its own checks, then
  `lockGroup` → `*lockedGroup` (`match`, `commit`, `unlock`).
- **ReleaseDeliveries** (R-38, not a wire request): the server's give-back of deliveries a
  cancelled Fetch recorded. Attempt-scoped like Ack; each matching entry gets delivery_count − 1
  and deadline = now, so it is due at once and no attempt is spent. A released **first** delivery
  stays pending with delivery_count 0 (the cursor is already past it): `GroupStats` counts such
  an entry as pending and expired although it was never handed out.
- **Retention** (`Run`, R-10): every `RetentionInterval` on the clock, `Store.ApplyRetention`
  per topic with a limit; dropped pending entries are logged at WARN; a failure on one topic is
  logged and the loop continues.
- **Admin:** purge resets every group to the next offset (R-14); reset takes earliest, latest,
  an offset or a time (R-15); delete topic keeps the DLQ (R-22).

## Concurrency

- Every public method is safe for concurrent use. Group-state changes of one topic are
  serialized by the topic's lock; reads (peek, stats) don't take it.
- Per-topic state (`topicState`: lock + close-and-replace notifier channel) is
  reference-counted and exists only while a call holds it, so the map is bounded by the calls in
  progress whatever names clients send. `acquireExisting`/`lockExisting` check that the topic
  exists before allocating state when no call holds it, so an unknown topic fails `not_found`
  without leaving state behind (fetch waits, pending ops, topic and group admin, ReplayDLQ);
  retention uses `lockTopic`.
- One topic read per call: `acquireExisting` returns its pre-lock read (`topicRead`), and
  `topicInfo` reuses it under the lock while the broker-wide `topicWrites` counter (bumped by
  `UpdateTopic`, `DeleteTopic`, `PurgeTopic` via `topicWritten`) is unchanged; otherwise it reads
  again, so a topic updated or deleted between the read and the lock is seen (`TestF026…`).
- `ComputeGroupStats(g, counts, now)` (exported, pure) derives ack floor, pending, expired and
  lag; `GroupStats` and `goi utils stats` both use it.
- `b.now()` truncates to milliseconds, the precision stores keep.
- `Run` starts no goroutines; the app runs it on its own goroutine until shutdown.

## Store contract (`store.go`)

`Store` is what a storage engine implements; `storetest.Run(t, newStore)` is its conformance
suite (`internal/store/storetest`), run by the memory and SQLite stores.

- Every method is atomic. Multi-table changes are single calls: `ApplyGroupChange` (next
  offset, pending set/remove, dead letters appended to the DLQ topic it creates with
  `DLQSettings`), `ApplyRetention`, `PurgeTopic`, `ResetGroup`, `ReplayDLQ` (with a `rewrite`
  callback for the headers).
- Errors wrap broker sentinels (`ErrNotFound`, `ErrAlreadyExists`, `ErrInvalidArgument`); names
  and settings arrive validated; returned values never alias store state.
- `ReadRange(topic, from, limit, maxBytes)` honours the byte bound using `Message.Size`;
  `Counts` gives message count, bytes and offset range for stats.

## Errors

Sentinels in `errors.go`: `ErrNotFound`, `ErrAlreadyExists`, `ErrInvalidName`,
`ErrInvalidArgument`, `ErrLimitExceeded`, `ErrPermissionDenied`, `ErrUnavailable`,
`ErrInternal`. `Code(err)` maps them (and `context.Canceled` or `DeadlineExceeded` → `cancelled`) to the code strings
`not_found`, `already_exists`, `invalid_name`, `invalid_argument`, `limit_exceeded`,
`permission_denied`, `unavailable`, `cancelled`, `internal`. `internal/wire/errors.go` maps the
same set to `goiv1.ErrorCode` (plus `unsupported_protocol`); the client and MCP reuse them.
Methods wrap errors as `<op>: topic "x": <sentinel>: detail`.

## Auth seam

`Authorizer.Authorize(ctx, Principal, Action, Resource)` is called first in every public
request method (`authorize`). Actions: `publish`; `consume` (fetch, ack, nack, extend); `read`
(peek, list, stats); `admin` (topic/group management, replay). The principal travels in the
context (`WithPrincipal`; the session sets it from `Hello.auth_token`). The only implementation
is `AllowAll` (the default for a nil authorizer); a denying fake in the tests proves every method
consults it (AC-10).

## Changing the broker

- A new rule or behaviour: implement it here, add a `storetest` case if the store contract
  changes, and name the rule in the test (`TestR<n>…` or `// R-n`) — `test/rules` checks the map.
- A new store operation: add it to `Store`, both stores, and `storetest`; keep it one call (one
  transaction).
- Time: use `b.clock`, never `time.Now`/`time.After`, so tests stay sleep-free.
