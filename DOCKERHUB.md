# goi

A lightweight message queue in one Go binary. Producers publish to topics,
consumer groups fetch and ack with at-least-once delivery, programs speak a
protobuf protocol over QUIC or TCP (optionally TLS), AI agents use the
built-in [MCP (Model Context Protocol)](https://modelcontextprotocol.io)
server, and messages are stored in SQLite.

- Source and full documentation: <https://github.com/hop-/goi>
- Small static image: distroless, no shell, runs as the non-root user
  `65532`
- Platforms: `linux/amd64`, `linux/arm64`

## Quick start

```bash
docker run -d --name goi \
  -p 4554:4554/tcp -p 4554:4554/udp -p 4555:4555/tcp \
  -v goi-data:/data hovhannespalyan/goi
```

- `4554/tcp`: the wire protocol over TCP (TLS when `TLS_CERT` and
  `TLS_KEY` are set), URL `tcp://host:4554` or `tls://host:4554`
- `4554/udp`: the wire protocol over QUIC, URL `quic://host:4554`
- `4555/tcp`: MCP over streamable HTTP at `http://host:4555/mcp`, and
  `GET /healthz`

**goi has no authentication yet.** The image listens on every interface of
the container (`HOST=0.0.0.0`), so publish the ports only on localhost or a
trusted network (`-p 127.0.0.1:4554:4554/tcp ...`). Without `TLS_CERT` and
`TLS_KEY`, QUIC uses an in-memory self-signed certificate (clients need
`--ca-file` or `--insecure`) and TCP is plaintext.

The image's own binary is also the client:

```bash
docker exec goi goi client publish orders "hello" --url tcp://127.0.0.1:4554
docker exec goi goi client fetch orders billing --ack --url tcp://127.0.0.1:4554
```

Connect an AI agent over HTTP:

```bash
claude mcp add --transport http goi http://127.0.0.1:4555/mcp
```

## Supported tags

| Tag | Meaning |
| --- | --- |
| `latest` | The newest release |
| `X.Y` (e.g. `0.1`) | The newest patch release of `X.Y` |
| `X.Y.Z` (e.g. `0.1.0`) | One exact release; never changes |

Pin `X.Y.Z` in production. Each image carries SBOM and provenance
attestations (`docker buildx imagetools inspect hovhannespalyan/goi:<tag>`
shows them).

## Configuration

Configure the container with environment variables. The most used ones:

| Variable | Image default | Meaning |
| --- | --- | --- |
| `HOST` | `0.0.0.0` | Listen host of every listener inside the container |
| `TCP`, `TCP_PORT` | `true`, `4554` | The TCP listener (TLS with `TLS_CERT`/`TLS_KEY`) |
| `QUIC`, `QUIC_PORT` | `true`, `4554` | The QUIC listener (UDP) |
| `MCP_HTTP`, `MCP_PORT` | `true`, `4555` | MCP over HTTP at `/mcp`, with `/healthz` |
| `MCP_ADMIN` | `false` | Register the MCP admin tools (create, update, delete, purge, reset, replay) |
| `TLS_CERT`, `TLS_KEY` | none | PEM certificate and key files (mount them); set both or neither |
| `ROOT_DIR` | `/data` | Data directory (`goi.db`). Keep it at `/data`, the volume |
| `STORAGE` | `sqlite` | `sqlite`, or `memory` (data lost on restart) |
| `LOG_LEVEL`, `LOG_FORMAT` | `info`, `text` | `debug`/`info`/`warn`/`error`; `text`/`json` |
| `MAX_MESSAGE_BYTES` | `1MiB` | Largest message (payload and headers) |
| `MAX_FETCH_BYTES` | `4MiB` | Byte cap on one fetch result (at least one message is returned) |
| `DEFAULT_MAX_AGE` | `168h` | Retention age of new topics; `0` = forever |
| `DEFAULT_ACK_WAIT` | `30s` | Ack deadline of new topics |
| `DEFAULT_MAX_DELIVER` | `5` | Delivery attempts before a message goes to `<topic>.dlq`; `0` = unlimited |
| `AUTO_CREATE_TOPICS` | `true` | Create a missing topic on publish |
| `IDLE_TIMEOUT` | `1m` | Close a connection that sent no frame for this long |

`docker run --rm hovhannespalyan/goi docs config` prints every setting.
Arguments after the image name go to `goi`, and flags win over environment
variables. Prefer environment variables for `MCP_HTTP`, `MCP_PORT`,
`TLS_CERT` and `TLS_KEY`: the healthcheck reads them, not the flags.

```bash
docker run --rm hovhannespalyan/goi version --json
docker run --rm hovhannespalyan/goi docs quickstart
```

## Data volume and permissions

The image declares the volume `/data`, owned by UID/GID `65532`.

- **Named volumes** (`-v goi-data:/data`) inherit that ownership and work
  as they are.
- **Bind mounts** (`-v /srv/goi:/data`) keep the host directory's owner.
  Give it to 65532 first (`sudo chown 65532:65532 /srv/goi`), or run the
  container as the directory's owner (`--user "$(id -u):$(id -g)"`).

A data directory is locked by the process using it: a second goi container
on the same volume exits with *"data directory is in use by another goi
process"*.

`docker stop` sends SIGTERM: goi tells connected clients it is going away,
lets requests in flight finish, closes the store and exits 0. A second
SIGTERM during a slow shutdown ends the process at once.

## Healthcheck

The image has a built-in `HEALTHCHECK` that runs `goi healthcheck`. It
probes `GET http://127.0.0.1:$MCP_PORT/healthz` (`https://` when
`TLS_CERT` and `TLS_KEY` are set, without verifying the certificate), which
answers `200 {"status":"ok","version":"…"}` while the server runs and `503`
while it shuts down. With
`MCP_HTTP=false` there is nothing to probe and the check always passes.

```bash
docker inspect -f '{{.State.Health.Status}}' goi   # starting, healthy, unhealthy
curl http://localhost:4555/healthz
```

## Docker Compose

```yaml
services:
  goi:
    image: hovhannespalyan/goi:latest
    ports:
      - "127.0.0.1:4554:4554/tcp"
      - "127.0.0.1:4554:4554/udp"
      - "127.0.0.1:4555:4555/tcp"
    volumes:
      - goi-data:/data
    restart: unless-stopped

volumes:
  goi-data:
```

Other services in the same Compose project reach it at `tcp://goi:4554`,
`quic://goi:4554` and `http://goi:4555/mcp`.

## License

MIT
