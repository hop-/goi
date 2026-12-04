---
name: errors
title: Error codes
summary: The error codes of tool errors and wire errors, what each means, and what to do
---
# Error codes

Every MCP tool error text starts with one of these codes in brackets,
then the action, the cause and a hint:
`[not_found] fetch: topic "x" not found (hint: ...)`. Wire protocol
errors carry the same codes in `Error.code`, and `goi client` prints them
as `Error: [code] message`.

<!-- generated:errors -->
