---
name: overview
title: goi overview
summary: What goi is, its delivery model, how to run it, and where to read more
---
# goi overview

goi is a lightweight message queue manager in a single Go binary.
Producers publish messages to **topics**; consumers fetch them through
**consumer groups** and acknowledge each one. Programs talk to goi over
QUIC or TCP (optionally TLS) with a protobuf protocol; AI agents talk to
it over MCP.

## Delivery model

- A **topic** is an append-only log. Every message gets the next offset,
  starting at 1.
- A **group** is a named cursor over one topic. Every group sees every
  message; the consumers of one group share them.
- A fetched message is **in flight** until it is acked. If it isn't acked
  before its deadline, it is delivered again, up to the topic's
  `max_deliver` attempts; then it moves to the dead-letter topic
  `<topic>.dlq`.
- Delivery is **at-least-once** for every message still within retention
  (by age and by count). Consumers must tolerate duplicates.

## Running

```sh
goi                      # QUIC and TCP on 127.0.0.1:4554, MCP on :4555, data in ~/.goi
goi --storage memory     # no data directory; everything is lost on exit
goi version --json       # version and protocol/format versions
```

Settings come from flags and environment variables (flag > environment
variable > default); see `goi docs config`. SIGINT or SIGTERM stops the
server cleanly.

## More topics

Run `goi docs` for the list of topics and `goi docs <topic>` to read one:
`quickstart` to get going, `concepts` for the delivery rules, `protocol`
for the wire protocol, `mcp` and `tools` for AI agents, `config` for the
settings, `errors` for the error codes.
