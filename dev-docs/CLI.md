# CLI and configuration

`goi` is a cobra CLI (`internal/cmd`); `main.go` calls `cmd.Execute()`. Configuration is
environment variables plus flags, no config files (`internal/config`). See
[PROJECT.md](PROJECT.md) for the architecture; users read `goi --help` and `goi docs`.

## Conventions (`internal/cmd/root.go`)

- `execute(ctx, args, env, stdout, stderr) int` runs the command line and returns the exit code,
  so tests call it directly (`cmd_test.go`); `Execute()` exits with it.
- Every command uses `RunE`; an error prints once as `Error: <message>` to stderr, exit 1.
  `SilenceUsage` is set once arguments are valid.
- SIGINT and SIGTERM cancel the command context (`signal.NotifyContext`); after the first signal
  the default handling is restored (`context.AfterFunc(ctx, stop)`), so a second one kills the
  process.
- Every help text has an Examples section; the root `Long` text points agents to `goi docs`.
- `Version` is set with `-ldflags "-X github.com/hop-/goi/internal/cmd.Version=vX.Y.Z"`; else
  the module version from build info (unless `(devel)`), else `v0.0.0-dev` (R-37, `version.go`).

## Commands

| Command | File | Notes |
| --- | --- | --- |
| `goi`, `goi app` | `app.go` | Run the server (`app.New` + `Run`); server-scope flags |
| `goi version [--json]` | `version.go` | `{"version","go","storageFormat","wireProtocol","mcpProtocol"}`; never opens storage |
| `goi docs [topic] [--all] [--format md\|json]` | `docs.go` | Embedded topics; unknown topic → exit 1 with the list |
| `goi healthcheck [--url]` | `healthcheck.go` | GET `/healthz`, 3 s timeout, exit 0 on 200; MCP HTTP off and no `--url` → note, exit 0; HTTPS on loopback skips verification |
| `goi mcp` | `mcp.go` | stdio MCP bridge ([MCP.md](MCP.md#stdio-bridge-goi-mcp-internalcmdmcpgo)) |
| `goi client publish TOPIC [DATA\|-] [--header k=v]…` | `client.go` | Prints the offset |
| `goi client fetch TOPIC GROUP [--max] [--wait] [--ack] [--start]` | `client.go` | Text or `--format json`; prints `settle as OFFSET:ATTEMPT` |
| `goi client ack\|nack\|extend TOPIC GROUP OFFSET[:ATTEMPT]…` | `client.go` | `nack --delay --dead-letter`; no `:ATTEMPT` = any attempt |
| `goi client peek TOPIC [--from] [--max]` | `client.go` | Read without consuming |
| `goi client topics list\|stats\|create\|update\|delete\|purge` | `client.go` | Admin and inspection |
| `goi client groups list\|stats\|reset\|delete` | `client.go` | `reset --to earliest\|latest\|OFFSET\|TIME` |
| `goi client replay-dlq TOPIC [--max]` | `client.go` | Move dead letters back |
| `goi utils stats [-R dir] [-f text\|json]` | `utils.go` | Offline counts and sizes from `goi.db` (`NoCreate` and `NoUpgrade`: a previous-format file fails "needs upgrade"; takes the lock; hint to `goi client … stats` when a server holds it); figures from `broker.ComputeGroupStats` |
| `goi utils verify [-R dir] [-f text\|json]` | `utils.go` | Offline `Store.Verify`; exit 1 on problems |

`client` subcommands share persistent flags `--url` (`GOI_URL`, default `quic://127.0.0.1:4554`),
`--ca-file` (`GOI_CA_FILE`), `--insecure` (`GOI_INSECURE`), `--timeout`. Output formatting and
payload printing (text or base64, `internal/payload`) are in `client_output.go`; `dialHint` adds
hints to connection errors.

## Configuration (`internal/config`)

| File | Contents |
| --- | --- |
| `config.go` | `Config` struct, `Default(home)`, `Load(env)`, `Validate()` (cross-setting rules: at least one listener, TLS cert and key together, ranges) |
| `settings.go` | `settings` table (`Setting{Env, Flag, Short, Description, Scope, DocDefault, value}`), `RegisterFlags(fs, cfg, scope)`, `RegisterFlagsFor(fs, cfg, envs...)`, the markdown/JSON tables for `goi docs config` |
| `bytesize.go` | `ByteSize` (`1MiB`, `512KB`, plain bytes) |

Precedence is **flag > environment variable > default**: `Load` applies the environment to the
defaults, then flags are registered with the loaded values as their defaults. Empty variables
count as unset; a malformed value aborts with exit 1 naming the variable. Durations use Go
syntax.

| Env | Flag | Default | Scope |
| --- | --- | --- | --- |
| `HOST` | `--host` | `127.0.0.1` | server |
| `TCP` / `TCP_PORT` | `--tcp` / `--tcp-port` | `true` / `4554` | server |
| `QUIC` / `QUIC_PORT` | `--quic` / `--quic-port` | `true` / `4554` (UDP) | server |
| `MCP_HTTP` / `MCP_PORT` | `--mcp-http` / `--mcp-port` | `true` / `4555` | server |
| `MCP_ADMIN` | `--mcp-admin` | `false` | server, `goi mcp` |
| `TLS_CERT` / `TLS_KEY` | `--tls-cert` / `--tls-key` | none | server |
| `ROOT_DIR` | `-R`, `--root` | `~/.goi` | server, `utils` |
| `STORAGE` | `--storage` | `sqlite` (`memory`) | server |
| `LOG_LEVEL` / `LOG_FORMAT` | `--log-level` / `--log-format` | `info` / `text` | server, `goi mcp` |
| `MAX_MESSAGE_BYTES` | `--max-message-bytes` | `1MiB` | server |
| `MAX_FETCH_BYTES` | `--max-fetch-bytes` | `4MiB` | server |
| `MCP_MAX_RESULT_BYTES` | `--mcp-max-result-bytes` | `1MiB` | server, `goi mcp` |
| `DEFAULT_MAX_AGE` / `DEFAULT_ACK_WAIT` / `DEFAULT_MAX_DELIVER` | same names | `168h` / `30s` / `5` | server |
| `AUTO_CREATE_TOPICS` | `--auto-create-topics` | `true` | server |
| `RETENTION_INTERVAL` | `--retention-interval` | `1m` | server |
| `IDLE_TIMEOUT` | `--idle-timeout` | `60s` | server |
| `MAX_INFLIGHT_REQUESTS` | `--max-inflight-requests` | `64` | server |
| `GOI_URL`, `GOI_CA_FILE`, `GOI_INSECURE` | `--url`, `--ca-file`, `--insecure` | see above | `client`, `goi mcp` |

`goi docs config` prints the authoritative list, generated from the table.

## Agent docs topics (`internal/docs`)

`goi docs` serves the embedded `internal/docs/topics/*.md` (front matter `name`, `title`,
`summary`): `overview`, `quickstart`, `concepts`, `protocol`, `mcp`, `tools`, `config`,
`errors` (`docs.Names`). `config` tables are generated from the settings table; `tools` and
`errors` carry markers (`ToolsMarker`, `ErrorsMarker`) that `mcpserver.DocsTopics` replaces with
content generated from the tool definitions and error codes. The same topics are MCP resources
`goi://docs/<topic>`.

## Adding a command or setting

- **Command:** a `newXCmd` in its own file, added in `newRootCmd`; `RunE`, `Args`, an Examples
  section, `cmd.SilenceUsage = true` once arguments are valid; test it through `execute`.
- **Setting:** a field in `Config` with its default in `Default`, a row in `settings` with the
  right `Scope`, validation in `Validate` if it spans settings; wire it in `internal/app` (or
  the command). `goi docs config` and the flags follow automatically; `TestConfigTopicGenerated`
  (`internal/docs`) checks the generated tables.
- **Docs topic:** add `topics/<name>.md` with front matter and its name to `docs.Names`.
