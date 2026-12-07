# Testing goi

## Automated tests

Run everything from the repository root.

```bash
go test -race ./...                                   # all tests (about 30 s)
go test -race -short ./...                            # without the e2e package's binary build
go test -race -run TestR11 ./internal/broker/         # one rule's tests
make lint                                             # build, gofmt, vet, staticcheck, go mod tidy -diff
make cover                                            # tests with the per-package coverage gate
```

Tests use only the standard `testing` package, temporary directories,
`STORAGE=memory` or a temporary `ROOT_DIR`, and port 0 or free ports, so
nothing binds goi's default ports. Time-dependent broker behaviour runs on
one fake clock, `internal/testutil/fakeclock` (a leaf package that imports
only the standard library, so the broker, server, MCP and SQLite tests all
use it; no sleeps for deadlines, long polls or retention). Tests wait for
state rather than real time: a long poll is "parked" once its fake-clock
timer is armed (`clk.WaitTimers(t, n)`); the client's scripted fake server
reports each frame its script read (`onWire`), so client tests act once a
request is on the wire; and the CLI server tests wait for the listeners'
"listening" log lines.

## Test layers

- **Unit tests** in every package: config resolution (flag > env > default),
  the CLI through `execute()` (exit codes, `Error:` output, help texts),
  the broker's delivery rules (R-1–R-22, named `TestR<n>…`), wire framing
  and handshake, server sessions, the client, the MCP tools and docs.
- **Storage conformance:** `internal/store/storetest` is one suite every
  `broker.Store` must pass; `internal/store/memory` and
  `internal/store/sqlite` run it. The SQLite store adds its own tests for
  the format check and migrations (R-29), the data-directory lock (R-30),
  transaction rollback, and close/reopen durability (R-12).
- **Test seams:** `internal/cmd` tests pass a `seams` struct (the server's
  shutdown hook, the utils commands' SQLite open) through `runWith` and
  `startServerWith` instead of swapping package variables; with
  `sqlite.Options.Format` the open can present today's file as the previous
  format, so `TestUtilsVerifyNeedsUpgrade` checks that `goi utils verify`
  reports "needs upgrade", exits 1 and changes no byte.
- **Concurrency stress:** `TestR38ReleaseStress` (`internal/broker`) runs
  `ReleaseDeliveries`, Fetch, Ack and expiry redelivery of the same offsets
  together under `-race` in well under a second: no offset is handed out
  twice per clock epoch and each final delivery count equals its attempts.
  Stress tests in the merge checks stay at a few seconds at most.
- **End to end:** `internal/app` runs the whole server in process over QUIC,
  TCP, TLS and MCP HTTP; `internal/mcpserver/remote` runs one MCP scenario
  through both backends (R-31); `internal/cmd` drives `goi client`,
  `goi mcp` and `goi utils` against live test servers.
- **Real process (`test/e2e`):** `TestMain` builds the `goi` binary with the
  test's own Go toolchain and runs it as a separate process:
  - the **kill test** (`TestR12KillLosesNoAcknowledgedPublish`) SIGKILLs a
    server under load and checks that every acknowledged publish and ack
    survives the restart;
  - `TestSIGTERMExitsZero` sends a real SIGTERM and checks exit 0 within
    10 s (what `docker stop` relies on);
  - `TestSecondSignalEndsSlowShutdown` builds a second binary with
    `-tags goi_e2e`, whose test-only hook (`internal/cmd/slowstop_e2e.go`)
    blocks at the end of the server's shutdown, inside the command, and
    checks that a second SIGTERM kills the process. The hook leaves signal
    handling alone, so the test fails if `execute` stops restoring the
    default handler after the first signal.

  The package needs no build tag; `-short` skips the builds and these tests.
- **Examples:** `examples/producer` and `examples/consumer` have smoke
  tests (`main_test.go`) that run each program's `run` against an
  in-process server over TCP, TLS and QUIC: publish, consume with acks and
  a redelivery, flag and connection errors.
- **Fuzz targets:** `FuzzFrameDecode` (`internal/wire`) and `FuzzSession`
  (`internal/server`). Their seeds and committed crashers run in every
  `go test`; CI fuzzes each for 30 s. Longer fuzzing is a manual step (see
  [Longer runs](#longer-runs)).

  ```bash
  go test -run '^$' -fuzz '^FuzzFrameDecode$' -fuzztime 30s ./internal/wire
  go test -run '^$' -fuzz '^FuzzSession$' -fuzztime 30s ./internal/server
  ```
- **Compatibility fixtures:** `TestCompatFixtures` opens each
  `internal/store/sqlite/testdata/compat/<version>/` database written by a
  release and checks it reads as recorded. `v0.1.0/` is the first fixture;
  every release commits its own before it is tagged (see that directory's
  README and dev-docs).
- **Benchmarks:** `BenchmarkPublish` and `BenchmarkFetchAck` in
  `internal/store/sqlite` (`go test -run '^$' -bench . ./internal/store/sqlite`).
  No thresholds are set.
- **Coverage gate:** every package must reach 80% statement coverage
  (`make cover`, `scripts/coverage-gate.sh`); generated `api/goi/v1`,
  `examples/*` and the `main` package are excluded.
- **Scripts and pins (`scripts/`):** Go tests run `coverage-gate.sh`
  through `sh` (floor, exclusions, parsing, usage errors), and
  `TestToolPinsMatch` fails when a tool version pinned in the Makefile
  (staticcheck, buf, actionlint) drifts from `test.yml`.
- **Rule map check:** `test/rules` fails when a rule below has no test
  that names it, when a test names a rule that isn't listed, or when the
  table names a test that doesn't exist. Its own self-tests
  (`TestCheckRuleMap`, `checker_test.go`) run the checker on small fake
  trees, one per kind of mismatch. The scan only sees that a test mentions
  a rule; the table below is the curated map of the tests that prove it.

## CI

`.github/workflows/test.yml` runs on every pull request and push to
`master`: lint (build, gofmt, vet, staticcheck, `go mod tidy -diff`),
`go test -race ./...` on the `go.mod` Go version and the current stable Go,
the coverage gate, `buf lint` with a check that `api/goi/v1` is up to date,
30 s of each fuzz target, and `actionlint` (pinned v1.7.12, `make actionlint`)
on every workflow. These merge checks are all of CI: there is no scheduled
run. `docker.yml` builds and smoke-tests the image on `v*` tags and
on pull requests that touch it, and on tags publishes it to Docker Hub.

### Longer runs

Nothing runs the long fuzzing or a stress loop automatically. Run them by
hand before a release, or after a change to the wire format, the session
loop or the broker's locking:

```bash
# Each fuzz target for 5 minutes (or longer); a failing input is written to
# the package's testdata/fuzz/ directory, so commit it as a regression seed.
go test -run '^$' -fuzz '^FuzzFrameDecode$' -fuzztime 5m ./internal/wire
go test -run '^$' -fuzz '^FuzzSession$' -fuzztime 5m ./internal/server

# The whole suite repeated under the race detector.
go test -race -count=20 -timeout 80m ./...
```

`go test -list '^Fuzz' ./...` lists the fuzz targets, if new ones are added.

To lint the workflows with shellcheck on their `run:` scripts too, as CI's
runners do, use actionlint's image (or install shellcheck):

```bash
docker run --rm -v "$PWD:/repo" --workdir /repo rhysd/actionlint:1.7.12
```

## Rule → test map

Every rule of the v1 spec (R-1–R-37) and plan 019's R-38–R-39 is named by at least one test, in the
test's name (`TestR11…`) or a `// R-n` comment. The list of rule IDs below
is the repository's copy of the spec's; `test/rules` checks it against the
tests. When the spec gains a rule, add its row here and a test that names
it.

| Rule | Subject | Tests (package: names) |
| --- | --- | --- |
| R-1 | Fan-out to every group | `internal/broker`: `TestR1FanOut` |
| R-2 | Sharing within a group | `internal/broker`: `TestR2Sharing`, `TestR2SharingConcurrent` |
| R-3 | Fetch order (expired first) | `internal/broker`: `TestR3ExpiredMessageGone`, `TestR3FetchOrder` |
| R-4 | Deadline and delivery count | `internal/broker`: `TestR4DeadlineAndDeliveryCount` |
| R-5 | Ack (with delivery attempt) | `client`: `TestDeliveryAttempts`; `internal/broker`: `TestR5Ack`, `TestR5LateAckAfterRedelivery`, `TestR5R6R7MatchAttempt`; `internal/mcpserver`: `TestSettle` |
| R-6 | Nack | `internal/broker`: `TestR5R6R7MatchAttempt`, `TestR6Nack` |
| R-7 | Extend | `client`: `TestDeliveryAttempts`; `internal/broker`: `TestR5R6R7MatchAttempt`, `TestR7Extend`, `TestR7ExtendEarlierDeadlineWakesWaiters`; `internal/mcpserver`: `TestSettle` |
| R-8 | Dead letter | `internal/broker`: `TestR11WakesOnDeadLetter`, `TestR17DLQNames`, `TestR8DeadLetterAtomic`, `TestR8DeadLetterMaxDeliver`, `TestR8NoDeadLetterWhenUnlimited`; `internal/store/sqlite`: `TestRollbackApplyGroupChange` |
| R-9 | Group creation and start | `internal/broker`: `TestDeleteGroup`, `TestR9GroupStart` |
| R-10 | Retention | `internal/broker`: `TestR10RetentionMaxAge`, `TestR10RetentionMaxMessages`, `TestR10RetentionSkipsAndErrors`, `TestR10RunAppliesRetentionOnInterval`, `TestR3ExpiredMessageGone` |
| R-11 | Long poll | `internal/broker`: `TestR11CancelRacingTimeout`, `TestR11ContextCancel`, `TestR11TimeoutThenCancelledFinalLook`, `TestR11DeleteAndPurgeWakeWaiters`, `TestR11EmptyAfterWait`, `TestR11FinalLookError`, `TestR11NoStoreCallsWhileWaiting`, `TestR11NoStorePolling`, `TestR11OtherGroupsExpiry`, `TestR11ReturnsAtOnceWhenAvailable`, `TestR11WaitZero`, `TestR11WakesOnDeadLetter`, `TestR11WakesOnDeadlineExpiry`, `TestR11WakesOnNack`, `TestR11WakesOnPublish`, `TestR11WakesOnReplay`, `TestR11WakesOnReset`, `TestR7ExtendEarlierDeadlineWakesWaiters` |
| R-12 | Durability | `internal/broker`: `TestR12CommittedBeforeReturn`; `internal/store/sqlite`: `TestCloseIdempotentThenUnavailable`, `TestR12CloseReopenKeepsState`, `TestRollbackAppendBatch`, `TestUncommittedWriteAbsentAfterReopen`; `test/e2e`: `TestR12KillLosesNoAcknowledgedPublish` |
| R-13 | At-least-once delivery | `internal/broker`: `TestR13AtLeastOnce` |
| R-14 | Purge | `internal/broker`: `TestR14Purge` |
| R-15 | Reset group | `internal/broker`: `TestR11WakesOnReset`, `TestR15Reset` |
| R-16 | Replay DLQ | `internal/broker`: `TestR11WakesOnReplay`, `TestR16ReplayDLQ`; `internal/store/sqlite`: `TestRollbackReplayDLQ` |
| R-17 | Names | `internal/broker`: `TestR17DLQNames`, `TestR17Names` |
| R-18 | Auto-create topics | `internal/broker`: `TestR17DLQNames`, `TestR18AutoCreate` |
| R-19 | Topic settings | `internal/broker`: `TestR19TopicSettings` |
| R-20 | Message size | `internal/broker`: `TestR20PublishLimits` |
| R-21 | Fetch bounds | `internal/broker`: `TestPeek`, `TestR21FetchBounds` |
| R-22 | Delete topic | `internal/broker`: `TestR11DeleteAndPurgeWakeWaiters`, `TestR22DeleteTopicKeepsDLQ` |
| R-23 | Framing | `internal/server`: `TestR27BadFramesCloseOnlyThatConnection`; `internal/wire`: `FuzzFrameDecode`, `TestR23MaxFrameBytes`, `TestR23OversizedLengthDoesNotAllocate`, `TestR23ReadFrameRejects`, `TestWriteFrame` |
| R-24 | Multiplexing (one request may wait beyond `MAX_INFLIGHT_REQUESTS` while Ping and Cancel are still read; a second over-limit request stops the reader) | `client`: `TestConcurrentUseAndKeepalive`, `TestOutOfOrderResponses`; `internal/server`: `TestR24ConcurrentRequests`, `TestR24InflightLimitStopsReading`, `TestR24OutOfOrderResponses`, `TestR24SecondWaitingRequestStopsReading`; `internal/wire`: `TestWriteFrame` |
| R-25 | Keepalive and idle timeout | `client`: `TestConcurrentUseAndKeepalive`, `TestPingPong`; `internal/server`: `TestR25ClientNeverReads`, `TestR25IdleTimeout`, `TestR25PingPong` |
| R-26 | Shutdown (GoAway) | `client`: `TestGoAway`; `internal/app`: `TestTwoPhaseShutdown`, `TestWireProtocolEndToEnd`; `internal/mcpserver`: `TestDrainEndsLongPoll`; `internal/server`: `TestR26ShutdownDeadline`, `TestR26ShutdownGoAway`; `internal/wire`: `TestGoAwayFrame` |
| R-27 | Robustness | `internal/server`: `FuzzSession`, `TestPanicIsolated`, `TestR27BadFramesCloseOnlyThatConnection`, `TestR27NonRequestFrames`, `TestR27RequestPanicIsolated`; `internal/wire`: `FuzzFrameDecode`, `TestR27DeepNestingRejected`, `TestUnknownBodyCase` |
| R-28 | Handshake and protocol version | `client`: `TestDialBadHandshakeAnswer`, `TestUnsupportedProtocol`; `internal/server`: `TestR28HandshakeOverTheWire`; `internal/wire`: `TestR28ClientHandshake`, `TestR28ServerHandshake`, `TestR28VersionsAndCompression` |
| R-29 | Storage format and migrations | `internal/app`: `TestSQLiteIncompatibleStore`, `TestSQLiteStoreFromRootDir`; `internal/cmd`: `TestUtilsVerifyIncompatibleFile`, `TestUtilsVerifyNeedsUpgrade`; `internal/store/sqlite`: `TestCompatFixtures`, `TestFormatMigration`, `TestReadMessagesChunks` |
| R-30 | Data-directory lock | `internal/app`: `TestSQLiteStoreFromRootDir`; `internal/cmd`: `TestServerDefaultSQLite`, `TestUtilsLockHeld`; `internal/store/sqlite`: `TestLock` |
| R-31 | One tool set for both MCP transports | `internal/mcpserver/remote`: `TestBackendsAgree`; `internal/mcpserver`: `TestServeIO` |
| R-32 | Payload encoding | `internal/cmd`: `TestClientPublishFetchSettle`; `internal/mcpserver`: `TestPayloadEncoding`; `internal/payload`: `TestEncodeDecode` |
| R-33 | MCP result bounds | `internal/mcpserver/remote`: `TestBridgeFetchBound`; `internal/mcpserver`: `TestDefaultMax`, `TestFetchGivesBackOverflow`, `TestResultBytes` |
| R-34 | MCP `[code]` errors | `internal/mcpserver`: `TestToolErrors` |
| R-35 | MCP self-description | `internal/mcpserver`: `TestDocsResources` |
| R-36 | Bind failure exits 1 | `internal/app`: `TestBindFailureStopsOthers`; `internal/cmd`: `TestServerBindFailureExits1`; `internal/server`: `TestQUICPortReleasedOnShutdown` |
| R-37 | `goi version` | `internal/cmd`: `TestGetVersion`, `TestVersionJSON` |
| R-38 | Fetch cancellation (`Cancel` frame, attempt-restoring release, client cancel and late release) | `internal/broker`: `TestR38ReleaseDeliveries`, `TestR38ReleasePersistsOnEveryStore`, `TestR38ReleaseStress`; `internal/server`: `TestR38CancelWaitingFetch`, `TestR38CancelUnknownIgnored`, `TestR38CancelAfterCommitReleases`, `TestR38ReleaseFailureLogged`, `TestR38TrackReusedID`, `TestR38CancelRequestWaitingForSlot`, `FuzzSession`; `client`: `TestR38FetchCancelEndToEnd`, `TestR38ConsumeStopDuringLongPoll`, `TestR38LateFetchResultReleased`, `TestR38AbandonRacesAnswer`, `TestR38RequestZeroErrorIgnored`, `TestR38CancelFlushedBeforeShutdown`, `TestR38LateReleaseEndToEnd` |
| R-39 | `max_bytes` on Fetch and Peek | `internal/broker`: `TestR39ByteBound`; `internal/server`: `TestR39MaxBytesOverTheWire`; `client`: `TestR39MaxBytesOptions`, `TestR39MaxBytesBoundsResults`; `internal/mcpserver/remote`: `TestBridgeOneBoundedCall`, `TestBridgeFetchBound`; `internal/cmd`: `TestMCPBridgeMaxResultBytes` |
