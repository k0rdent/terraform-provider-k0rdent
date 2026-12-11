# ADR 3: Keep lifecycle policy in the provider

Status: Accepted

## Context

A create or update can span platform transitions, throttling, refused writes, lost responses and process timeouts. A transport-wide retry or a client-owned wait lacks the resource context needed to judge whether another attempt is safe or whether the object is making progress.

## Decision

Keep waits, settle polling, retry policy, 404 interpretation and conflict recovery in provider resource code. Keep the client request-scoped and free of package-level mutation. Retry only a response whose contract and resource state show another attempt can help. Bound every wait by the operation's timeout.

## Rejected alternatives

Transport-wide 409 retries, treating every 404 as gone, client-owned lifecycle loops and package-level caches. A response without resource context can't establish idempotency or progress.

## Consequences

Each resource carries its own retry and wait decisions, and tests cover throttling, busy objects, lost responses and interrupted waits. The client stays free of retry loops.

Governed code: [config.go](../../internal/provider/config.go), [busy_conflict.go](../../internal/provider/busy_conflict.go), [settle.go](../../internal/provider/settle.go), [wait.go](../../internal/provider/wait.go) and [retry.go](../../internal/provider/retry.go).
