# MCP client configurations for goi

Claude Code style `.mcp.json` files for the two ways an AI agent can reach
goi. Copy one to your project's `.mcp.json` (or merge its `mcpServers`
entry), or register the server with `claude mcp add` as shown.

| File | Transport | Needs |
| --- | --- | --- |
| [`http.mcp.json`](http.mcp.json) | Streamable HTTP to the server's MCP endpoint | `goi` running with `MCP_HTTP` on (the default), port `4555` |
| [`stdio.mcp.json`](stdio.mcp.json) | stdio: the agent starts `goi mcp`, which forwards each call to the server | `goi` on `PATH` and a running server reachable at `--url` |

```sh
# HTTP
claude mcp add --transport http goi http://127.0.0.1:4555/mcp

# stdio
claude mcp add goi -- goi mcp --url tcp://127.0.0.1:4554
```

Notes:

- With `TLS_CERT`/`TLS_KEY` on the server, use `https://` for HTTP, and
  `tls://` or `quic://` with `--ca-file <ca.pem>` for stdio. The default
  `quic://` URL needs `--ca-file` or, for local development, `--insecure`,
  because the server's QUIC certificate is self-signed without TLS files.
- The admin tools (create, update, delete and purge topics, reset and
  delete groups, replay the DLQ) appear only with `MCP_ADMIN=true`: on the
  server for HTTP (`goi --mcp-admin`), in the bridge's environment or
  `--mcp-admin` for stdio.
- No token is needed yet. Run `goi docs mcp` for the agent loop and
  `goi docs tools` for every tool.
