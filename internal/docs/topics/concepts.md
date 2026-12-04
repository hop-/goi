---
name: concepts
title: Concepts and delivery rules
summary: Topics, offsets, consumer groups, deliveries, acks, retries, dead letters, retention and limits
---
# Concepts and delivery rules

## Topics and messages

- A **topic** is an append-only log. Each message gets the next
  **offset**, starting at 1; offset 0 means "none".
- A **message** has an offset, a server publish time, string headers and
  a byte payload. It never changes once published.
- Publishing to a missing topic creates it with the default settings
  when `AUTO_CREATE_TOPICS` is on (the default); otherwise it fails with
  `not_found`. Fetching never creates a topic.
- Names (topics and groups) are 1-200 characters of letters, digits,
  `.`, `_` and `-`, starting with a letter or digit. Names ending in
  `.dlq` can't be created directly.

## Consumer groups and deliveries

- A **group** is a named cursor over one topic. Every group gets every
  message (fan-out); the consumers of one group share the messages, and a
  message is in flight to at most one of them at a time.
- A group is created by its first fetch, starting at the topic's
  **earliest** available message (default) or at the **latest** (only new
  messages). An existing group ignores the start option.
- A **fetch** first hands out **expired** in-flight messages (lowest
  offset first), then new ones in offset order. First deliveries are in
  offset order; redeliveries may come out of order.
- Each delivery gets an **ack deadline** (now + the topic's `ack_wait`)
  and a **delivery count** (1 for the first attempt, then 2, 3, ...).
- A fetch with a wait returns as soon as a message is available, or
  empty when the wait (at most 30 s) runs out.

## Settling a delivery

Settle each delivery before its deadline, naming its offset and its
delivery count:

- **ack**: done; the message won't come back to this group.
- **nack**: give it back; it is delivered again after an optional delay,
  or moved to the DLQ at once with `dead_letter`.
- **extend**: still working; the deadline restarts (a full `ack_wait`
  from now) without counting a new attempt.

An item whose delivery count is older than the current attempt (the
message was already redelivered), or whose offset isn't in flight, is
reported as **not pending** and changes nothing, so a slow consumer can't
settle someone else's retry. A delivery count of 0 matches any attempt.

## Retries, dead letters and the guarantee

- A message not settled before its deadline is delivered again, up to
  the topic's `max_deliver` attempts (0 = unlimited). When it would be
  delivered once more, it moves instead to the dead-letter topic
  `<topic>.dlq`, with headers `goi-dlq-topic`, `goi-dlq-offset`,
  `goi-dlq-group` and `goi-dlq-reason` (`max_deliver` or `nack`) added. A
  `.dlq` topic has no DLQ of its own.
- `replay_dlq` moves DLQ messages back to their topic as new messages,
  with their original headers and `goi-replayed-from`.
- Delivery is **at-least-once** for every message still within
  retention. Duplicates happen (late acks, crashes between work and ack),
  so make the work idempotent.
- A publish is answered only after it is stored; group changes are
  stored before the answer. After a restart, in-flight messages whose
  deadline passed are delivered again.

## Topic settings and retention

| Setting | Default | Meaning |
| --- | --- | --- |
| `max_age` | `DEFAULT_MAX_AGE` (168h) | Messages older than this are deleted; 0 keeps them forever |
| `max_messages` | 0 | The oldest messages beyond this count are deleted; 0 = no cap |
| `ack_wait` | `DEFAULT_ACK_WAIT` (30s) | Time to settle a delivery, 1s-12h |
| `max_deliver` | `DEFAULT_MAX_DELIVER` (5) | Attempts before the DLQ; 0 = unlimited |

Retention runs every `RETENTION_INTERVAL` and ignores groups: a message
that is too old is gone even if no group has read it. Groups behind the
earliest message jump forward to it.

## Admin operations

- **purge**: delete every message; every group moves to the topic's next
  offset with nothing in flight.
- **reset group**: move a group to `earliest`, `latest`, an offset, or a
  time (the first message published at or after it), dropping its
  in-flight messages.
- **delete topic**: removes the topic, its messages and groups (not its
  `.dlq`). **delete group** removes one group.

## Limits

- A message (payload + headers) is at most `MAX_MESSAGE_BYTES` (1 MiB). A
  publish batch holds at most 1,000 messages and 4 × `MAX_MESSAGE_BYTES`.
- A fetch or peek returns 1-1,000 messages and stops at
  `MAX_FETCH_BYTES` (4 MiB), always returning at least one available
  message.
