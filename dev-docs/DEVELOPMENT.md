# Development guide

How to build, test, change and release goi. Read [PROJECT.md](PROJECT.md) first.

## Prerequisites

- Go 1.27 or later (`go.mod`: `go 1.27`; CI also runs the current stable Go).
- Docker, only for the image (`Dockerfile`).
- Nothing else: buf and staticcheck run through `go run` at pinned versions.

## Quick start

```bash
go build ./...
go test -race ./...                  # everything, incl. test/e2e (builds the binary)
make lint                            # build, gofmt, vet, staticcheck, go mod tidy -diff
make cover                           # race tests with coverage + per-package 80% gate
go run . --storage memory            # a throwaway server on 127.0.0.1:4554 / :4555
go run ./examples/producer -n 5 && go run ./examples/consumer -n 5
```

## Rules

- `ctx context.Context` first, never stored in a struct. Every goroutine has an exit path
  (context, closed channel or WaitGroup) and is joined on shutdown. One exception: the MCP
  bridge's `runDial` goroutine, which `remote.Backend.Close` cancels but doesn't wait for (see
  [MCP.md](MCP.md#stdio-bridge-goi-mcp-internalcmdmcpgo)).
- Check every error; wrap with `%w`; return the broker sentinels (`internal/broker/errors.go`) so
  transports map them with `errors.Is`. No panics in library code.
- Accept interfaces, return concrete types; interfaces live where they are consumed
  (`server.Broker` in `internal/server`, `mcpserver.Backend`, `app.Listener`/`Drainer`).
- Time in the broker comes from its `Clock`; tests use the fake clock in
  `internal/testutil/fakeclock` instead of sleeping.
- Logging is `log/slog` with attributes (`topic`, `group`, `offset`, `session`, `remote`,
  `transport`). In `goi mcp`, stdout is the MCP channel: log to stderr only.
- CLI conventions: `RunE`, `Error:` once, Examples in every help (see [CLI.md](CLI.md)).
- Format with `gofmt`; lint with `go vet` and staticcheck v0.8.2 (`make lint`; CI runs the same
  command — change both together). Suppress a finding only with `//lint:ignore <check> <reason>`.
- Dependencies: only with a reason; prefer the standard library. Run `go mod tidy`.
- Proto: never reuse a field number; regenerate with `make proto` and commit `api/goi/v1`.
- Commit messages describe the change; no tool attribution lines.

## Key patterns

| Change | Where | See |
| --- | --- | --- |
| A delivery rule or broker behaviour | `internal/broker`, `storetest` if the contract changes | [BROKER.md](BROKER.md#changing-the-broker) |
| A wire request | `proto/goi/v1`, `make proto`, `internal/server/requests.go`, `client/requests.go`, `goi client` | [PROTOCOL.md](PROTOCOL.md#changing-the-protocol) |
| An MCP tool | `internal/mcpserver/tools.go`, `handlers.go`, both backends | [MCP.md](MCP.md#adding-or-changing-a-tool) |
| A command or setting | `internal/cmd`, `internal/config/settings.go` | [CLI.md](CLI.md#adding-a-command-or-setting) |
| The storage format | `internal/store/sqlite` schema, migration, `FormatVersion` | [STORAGE.md](STORAGE.md#changing-the-storage-format) |
| Agent docs | `internal/docs/topics/*.md` | [CLI.md](CLI.md#agent-docs-topics-internaldocs) |

Compatibility markers that must change together with incompatible changes:
`wire.SupportedProtocolVersions` (wire), `sqlite.FormatVersion` + a migration (storage), the MCP
protocol from the SDK. `goi version --json` reports all three.

## Testing

[TESTING.md](../TESTING.md) is the full description; in short:

- Unit tests in every package; `storetest.Run` conformance for both stores; in-process end-to-end
  tests in `internal/app`, `internal/cmd`, `internal/mcpserver/remote`.
- `test/e2e` builds the binary with the test's own toolchain (`runtime.GOROOT()`) and runs it:
  SIGKILL durability (`TestR12KillLosesNoAcknowledgedPublish`), SIGTERM exit 0
  (`TestSIGTERMExitsZero`), and a second SIGTERM ending a slow shutdown
  (`TestSecondSignalEndsSlowShutdown`, which builds a second binary with `-tags goi_e2e`: that tag
  compiles `internal/cmd/slowstop_e2e.go`, which sets `e2eShutdownHook` at init; `defaultSeams`
  passes it as `seams.shutdownHook` to `runServer` (`app.go`), which calls it at the end of a
  signal-started shutdown to block; the hook leaves signal handling alone, so only `execute`'s
  `context.AfterFunc(ctx, stop)` lets the second signal through; normal builds have no hook).
  `-short` skips the build and these tests.
- Test seams are passed, not swapped: `internal/cmd` builds its tree from a `seams` struct
  (shutdown hook, SQLite open) through `executeWith`/`newRootCmd`; tests use `runWith` and
  `startServerWith`, so no package variable changes and `t.Parallel` stays possible.
- Timing: tests wait for state, not for real time. Long polls run on the one fake clock,
  `internal/testutil/fakeclock` (stdlib only, so `internal/server` tests can use it too);
  `clk.WaitTimers(t, n)` waits until the poll is parked (its timer armed) before the test acts.
  The client's scripted fake server reports each frame its script read (`onWire`), so client
  tests wait for a request to be on the wire instead of sleeping.
- Fuzz: `FuzzFrameDecode` (`internal/wire`), `FuzzSession` (`internal/server`); seeds run in
  `go test`, CI fuzzes 30 s each. Longer fuzzing and a race stress loop are manual
  (`go test -run '^$' -fuzz '^FuzzSession$' -fuzztime 5m ./internal/server`, likewise
  `FuzzFrameDecode` in `./internal/wire`; `go test -race -count=20 ./...`; see TESTING.md, "Longer
  runs").
- **Rule map:** every spec rule R-1–R-39 must be named by a test (`TestR<n>…` or a `// R-n`
  comment) and listed in TESTING.md's table; `test/rules` (`TestRuleMap`) fails otherwise, and
  when the table names a test that doesn't exist.
- Coverage: `make cover` → `scripts/coverage-gate.sh` (≥ 80% per package; `api/goi/v1`,
  `examples/*` and `main` excluded; packages without statements skipped).
- Tests use only `testing`, temp dirs, `STORAGE=memory` or a temp `ROOT_DIR`, port 0 or
  `testutil.FreeTCPPort`, `MCP_HTTP=false` unless the test is about MCP HTTP. Always run with
  `-race`.

## CI (`.github/workflows/`)

| Workflow | Trigger | Jobs |
| --- | --- | --- |
| `test.yml` | PRs, pushes to `master`, manual | actionlint (v1.7.12) on every workflow; lint; `go test -race` on min and stable Go plus a `CGO_ENABLED=0` build; coverage gate; buf lint + generated code up to date; 30 s of each fuzz target |
| `docker.yml` | `v*` tags; manual (`workflow_dispatch` with a tag); PRs touching the image inputs | tag check, compat-fixture check (releases), hadolint, build `linux/amd64` with `VERSION`, smoke test; releases then push `hovhannespalyan/goi` multi-arch and sync `DOCKERHUB.md` |

CI is these merge checks only; there are no scheduled runs. The Makefile targets (`lint`, `test`,
`cover`, `proto-check`, `actionlint`) run the same commands as CI; change both together.
`scripts/toolpins_test.go` (`TestToolPinsMatch`, part of `go test ./...`) fails when a tool
version pinned in the Makefile (staticcheck, buf, actionlint) differs from `test.yml`'s.

## Releasing

Releases are git tags `vX.Y.Z` (optional `-prerelease`). The first, `v0.1.0`, is published on
Docker Hub as `hovhannespalyan/goi`; its compatibility fixture is committed.

**One-time setup:** add the repository secrets `DOCKERHUB_USERNAME` and `DOCKERHUB_TOKEN` (a
Docker Hub access token with Read, Write, Delete scope) under Settings → Secrets and variables →
Actions. PR runs never use them.

1. **Before tagging:** `test` is green on the release commit, and the long fuzzing and race
   stress (TESTING.md, "Longer runs") pass locally on it. Update the README and `DOCKERHUB.md`
   if user-visible behaviour changed.
2. **Compatibility fixture (every release, before the tag):** on the release commit, generate the
   fixture with `go run ./internal/store/sqlite/compatgen -out
   internal/store/sqlite/testdata/compat/vX.Y.Z -version vX.Y.Z`, run `TestCompatFixtures`, and
   commit it (exact steps in that directory's `README.md`; `.gitignore` lets its `*.db` through).
   Never edit or regenerate an existing fixture.
3. **Tag and push** `vX.Y.Z`. `docker.yml` then:
   - validates the tag and fails if `internal/store/sqlite/testdata/compat/<tag>/` is missing;
   - lints the `Dockerfile` (hadolint 2.12.0 via `docker run`, command and exit code echoed);
   - builds `linux/amd64` with `VERSION=<tag>` (stamped into `cmd.Version`);
   - smoke-tests the image without secrets: user `65532:65532`; the container becomes healthy
     (Docker `HEALTHCHECK` = `goi healthcheck`); `goi healthcheck` via `docker exec`;
     `GET /healthz`; `version --json` reports the tag; `docker stop -t 15` exits 0 in under 15 s.
   - **publishes** (tags and `workflow_dispatch` only): checks the secrets, logs in to Docker Hub,
     builds and pushes `hovhannespalyan/goi:{X.Y.Z, X.Y, latest}` for `linux/amd64,linux/arm64`
     with provenance (`mode=max`) and SBOM, then syncs `DOCKERHUB.md` to the Docker Hub overview.
4. **Republish** an existing tag (a failed push, a changed overview): run `docker` from the
   Actions tab (`workflow_dispatch`) with the tag; the tag must contain this workflow and its
   fixture. A Dockerfile without `--build-arg VERSION` reports `v0.0.0-dev`.

Local image check (what the smoke test does):

```bash
docker build --build-arg VERSION=v0.0.0-test -t goi:test .
docker run --rm goi:test version --json          # "version": "v0.0.0-test"
docker run -d --name goi-smoke goi:test && sleep 15 && docker inspect -f '{{.State.Health.Status}}' goi-smoke
docker stop -t 15 goi-smoke && docker inspect -f '{{.State.ExitCode}}' goi-smoke   # 0
docker rm goi-smoke
```

**Image maintenance:** the `golang:1.27` builder and `gcr.io/distroless/static-debian12:nonroot`
base are pinned by digest (comments name the tags); bump them together with `go.mod`'s Go version.
The workflow's actions are pinned to major tags; the hadolint image to a full version (`v2.12.0`).

## Format changes

- **Wire:** additive fields within the reserved ranges are compatible; anything else needs a new
  protocol version (handshake negotiates it, R-28).
- **Storage:** new `FormatVersion`, a migration from the previous version, and all committed
  fixtures still passing ([STORAGE.md](STORAGE.md#changing-the-storage-format)).
- **MCP:** tool names, inputs and outputs are part of the agent contract; the generated `tools`
  topic shows the change.

## Known limitations

- No authentication: `broker.AllowAll` and the pass-through MCP `Auth` hook are seams only. Bind
  to a trusted network (the Docker image listens on `0.0.0.0`).
- Compression: only `none`. One QUIC stream per connection. No metrics export.
- The data-directory lock is a no-op (with a WARN) on platforms without flock (Windows).
- `goi mcp` cancels requests still in flight when stdin closes (SDK behaviour).
- Releases publish only `hovhannespalyan/goi` images; there are no prebuilt binaries
  (`go install` or `make build`).
