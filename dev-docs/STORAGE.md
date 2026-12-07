# Storage

goi stores everything through the `broker.Store` interface ([BROKER.md](BROKER.md#store-contract-storego)).
Two implementations exist: `internal/store/sqlite` (default, `STORAGE=sqlite`) and
`internal/store/memory` (`STORAGE=memory`, tests; data is lost on exit, the app logs a WARN). Both
pass `storetest.Run` (`internal/store/storetest`). See [PROJECT.md](PROJECT.md) for context.

## SQLite store (`internal/store/sqlite`)

One file, `<ROOT_DIR>/goi.db` (`FileName`), on the pure-Go driver `modernc.org/sqlite`
(v1.64.0), so `CGO_ENABLED=0` builds work.

| File | Contents |
| --- | --- |
| `sqlite.go` | `Open(ctx, dir, Options)`, `Store`, `Close`; DSNs, pools, pragmas |
| `schema.go` | `schema`: the format-1 DDL |
| `format.go` | `FormatVersion`, `ApplicationID`, `ErrIncompatibleStore`, `ErrNoDatabase`, `ErrNeedsUpgrade`, `Format`/`Migration`, `buildFormat`, `checkFormat` |
| `lock.go`, `lock_flock.go`, `lock_other.go` | `LockFileName` (`goi.lock`), `ErrDataDirInUse`, `dirLock` (flock on linux/darwin/BSD; a WARN no-op elsewhere) |
| `topics.go`, `messages.go`, `groups.go`, `retention.go` | The `broker.Store` methods; `retention.go` also keeps the per-topic count bound (`capBound`) |
| `verify.go` | `Store.Verify` → `VerifyReport` (backs `goi utils verify`) |
| `compatgen/main.go` | Compatibility fixture generator |
| `testdata/compat/` | Released-format fixtures (`v0.1.0/`, the first) and their README |

### Connections and pragmas

- Every connection gets `journal_mode(WAL)`, `foreign_keys(1)`, `busy_timeout(5000)`,
  `synchronous(FULL)` through DSN `_pragma` parameters, so each pooled connection has them.
- **Writer:** a pool of exactly one connection, `_txlock=immediate`; every state-changing
  `Store` method is one transaction on it (so `ApplyGroupChange`, `ReplayDLQ`, retention are
  atomic, R-8/R-12/R-16).
- **Readers:** a separate pool (`Options.MaxReaders`, default max(4, GOMAXPROCS)) with
  `query_only(1)`; reads run in read transactions and see one committed state.
- `Options.NoCreate` makes `Open` fail with `ErrNoDatabase` instead of creating a file (used by
  the offline `goi utils` commands). Paths containing `?` are rejected (DSN syntax).

### Schema (format 1, `schema.go`)

```
topics   (id PK, name UNIQUE, created_at, next_offset, max_age_ms, max_messages,
          ack_wait_ms, max_deliver)                                    STRICT
messages (topic_id → topics ON DELETE CASCADE, "offset", published_at, headers BLOB,
          payload BLOB, size, PK (topic_id, offset))                   STRICT, WITHOUT ROWID
          index messages_published (topic_id, published_at)
groups   (id PK, topic_id → topics CASCADE, name, created_at, next_offset,
          UNIQUE (topic_id, name))                                     STRICT
pending  (group_id → groups CASCADE, "offset", delivery_count, deadline,
          PK (group_id, offset))                                       STRICT, WITHOUT ROWID
          index pending_deadline (group_id, deadline)
```

Times are Unix milliseconds. Headers are a deterministic protobuf `goiv1.Headers`. `size`
(payload + headers, `broker.Message.Size`) lets byte bounds and `Counts` work without decoding.

## Format check and migrations (R-29, `format.go`)

`checkFormat` runs on a probe connection **before** WAL is enabled (journal mode is persistent;
a foreign file must stay untouched), in one write transaction:

| File | Result |
| --- | --- |
| New or empty | Schema created; `application_id` = `0x676f6921` ("goi!"), `user_version` = `FormatVersion` (or `ErrNoDatabase` with `NoCreate`) |
| `user_version` = `FormatVersion` | Opens |
| One behind, with a registered migration | Migration runs in the transaction, `user_version` set last (or `ErrNeedsUpgrade`, file unchanged, with `NoUpgrade`) |
| Newer, too old, other `application_id`, not SQLite | `ErrIncompatibleStore` with a message naming the versions |

`buildFormat` (`Format{Version: FormatVersion, Migrations}`) has no migrations yet (format 1 is
the first). The package's tests swap it to exercise the migration path (`TestFormatMigration`);
other packages' tests pass `Options.Format` instead, as `goi utils verify`'s needs-upgrade test
does through the cmd `openSQLite` seam (`TestUtilsVerifyNeedsUpgrade`).

**Count-cap bound (`retention.go`):** the store remembers per topic, in memory, the message count
a retention pass learned at a next offset (`capBound`), so a topic within `max_messages` only
because of interior offset gaps skips the cut query until enough is published (`capScans`
counts those queries for tests). `keepCap` runs after the pass commits and `DeleteTopic` forgets
the bound in its transaction; that is safe because the broker serializes both under the topic's
lock, and `createdAt` tells a recreated topic apart.

## Data-directory lock (R-30)

`Close` stops new calls (they fail with `ErrUnavailable`), blocks until running calls return
(calls register through `enter`), then closes both pools and releases the lock; it doesn't cancel
running calls, so cancel their contexts first. `write`/`read` defer a rollback after `BeginTx`, so
a panic leaves no open transaction.

`Open` takes an exclusive flock on `<ROOT_DIR>/goi.lock` and holds it until `Close`; a second
server, or `goi utils` while the server runs, gets `ErrDataDirInUse` (the CLI adds a hint to use
`goi client topics stats`). On platforms without flock the lock is a no-op with a WARN.

## Verify (`verify.go`)

`Store.Verify(ctx)` checks `PRAGMA integrity_check`, `PRAGMA foreign_key_check`, and offset
invariants (group `next_offset` ≤ topic `next_offset`; pending offsets < group `next_offset`;
message offsets < topic `next_offset`), listing at most 100 problems (`Omitted` counts the rest).
`goi utils verify` (and `goi utils stats`) open with `NoCreate` and `NoUpgrade`, so the format check is read-only
(`query_only`, deferred transaction): a previous-format file is reported as needing an upgrade and
left untouched. It exits 1 on any problem.

## Compatibility fixtures

`TestCompatFixtures` (`compat_test.go`) opens each `testdata/compat/<version>/data/goi.db` with
the current code (through migrations), checks it reads exactly `expected.json`, takes a write and
reopens. `compatgen` writes a fixture using only `sqlite.Open`, `Close` and `broker.Store`
methods. `v0.1.0/` is the first fixture. **Every release commits its fixture before it is tagged**
(the Docker workflow fails a tag without one) — steps in
`internal/store/sqlite/testdata/compat/README.md` and [DEVELOPMENT.md](DEVELOPMENT.md#releasing).
Never edit or regenerate an existing fixture.

## Changing the storage format

1. Change `schema` for new databases and write a `Migration{From: N, Migrate}` that upgrades
   format N in the open's transaction; add it to `buildFormat.Migrations`.
2. Bump `FormatVersion` (reported by `goi version --json` as `storageFormat`).
3. Keep every committed fixture passing `TestCompatFixtures`; a fixture that can no longer be read
   is a compatibility break to handle (migration or a clear `ErrIncompatibleStore`), not a fixture
   to update.
4. Update `storetest` if the `Store` contract changes, and run the memory store against it too.
5. The next release adds its own fixture.

## Memory store (`internal/store/memory`)

`memory.New()`: maps guarded by one mutex, same semantics as SQLite (it passes `storetest`),
nothing persisted. Used by most broker and server tests and by `STORAGE=memory`.

## Durability tests

- `TestR12CloseReopenKeepsState`, `TestUncommittedWriteAbsentAfterReopen` (SQLite store).
- `rollback_test.go`: SQLite triggers fail a statement mid-transaction to prove each mutation
  rolls back whole.
- `test/e2e` `TestR12KillLosesNoAcknowledgedPublish`: SIGKILL under load, restart, check every
  acknowledged publish and ack.
- `BenchmarkPublish`, `BenchmarkFetchAck` (`bench_test.go`).
