---
name: config
title: Configuration
summary: Every flag and environment variable with its default, the precedence (flag > env > default), and value formats
---
# Configuration

goi has no configuration file. Settings come from flags and environment
variables: **a flag wins over an environment variable, which wins over the
built-in default.** An empty variable (`STORAGE=`) counts as unset. A
malformed value stops the command with exit status 1 and an error naming
the variable.

## Server (`goi` and `goi app`)

<!-- generated:server -->
Rules checked at start:

- `TLS_CERT` and `TLS_KEY` are set together or not at all. Without them,
  QUIC uses an in-memory self-signed certificate (a WARN is logged) and
  TCP is plaintext.
- At least one of `TCP`, `QUIC` and `MCP_HTTP` is on.
- If any enabled listener can't bind its port, the server stops the others
  and exits 1.

## Clients (`goi client`, `goi mcp`)

<!-- generated:client -->
## Value formats

- **Booleans:** `true`/`false` (also `1`/`0`, `t`/`f`). A boolean flag
  alone means true: `--mcp-admin`.
- **Durations:** Go syntax, such as `30s`, `5m`, `168h`, `1h30m`.
- **Sizes:** a number with an optional unit: `B`, `KiB`, `MiB`, `GiB`,
  `TiB` (powers of 1024) or `KB`, `MB`, `GB`, `TB` (powers of 1000), case
  insensitive, such as `1MiB` or `512KB`. A fraction is allowed when the
  result is a whole number of bytes (`1.5KiB`); negative sizes are
  rejected.
