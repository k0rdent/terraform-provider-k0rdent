# ADR 3: Keep lifecycle policy in the provider

Status: Accepted

## Context

A create or update can span platform transitions, throttling, refused writes, lost responses and process timeouts. A transport-wide retry or a client-owned wait lacks the resource context needed to judge whether another attempt is safe or whether the object is making progress.

## Decision

Keep waits, settle polling, retry policy, 404 interpretation and conflict recovery in provider resource code. Keep the client request-scoped and free of package-level mutation. Retry only a response whose contract and resource state show another attempt can help. Bound every wait by the operation's timeout.

## Transport deferrals

A 429 is a deferral before the operation ran. A lost connection or ambiguous gateway failure may follow a write that took effect. A resource name can be reused, so a write to an object the provider has already identified can be resent only after a qualifying 429 or 503 and a fresh read confirms the same object. A delete is the exception: it's also resent after a dropped connection or a gateway 502 or 504, with the same retries and backoff as any idempotent request, once a fresh read shows the same object, not yet gone or deleting. When that read fails, the provider reports the deferral and the reason it could not confirm the write. The token mint and read requests bypass that write confirmation, since asking for confirmation during a mint could wait on the same token.

The transport retries a dropped connection or a gateway 502 or 504 on supported idempotent methods where the request can be replayed. It retries POST and PATCH on 503 only when the operation's contract explicitly permits that resend and `post503Decisions` allows it. The contract records those distinctions in prose, and a test checks that the handwritten list covers each operation and quotes its decision. Cluster creation can report a placement dependency that won't recover. Instance-group scale has its own short retry window, so a second transport window would multiply that wait.

Waiting can outlast the bearer that originally stamped the request. Before a permitted resend, the provider runs authentication on a probe. A probe can mint a fresh bearer when needed and captures the authenticated request before sending the operation itself. A token mint is sent normally, and the provider never interprets a resource 401 as a reason to retry because a revoked credential looks expired.

The transport honors a positive `Retry-After` in either seconds or HTTP-date form, with jitter only when the extra time fits. An elapsed date or zero delay uses the normal jittered backoff. The backoff ceilings for six retries span the platform's one-minute rate-limit window. When a requested delay would exceed the request deadline or the five-minute ceiling used in its absence, the diagnostic keeps the original platform error and request ID. The wait respects cancellation.

## Rejected alternatives

Transport-wide 409 retries, treating every 404 as gone, client-owned lifecycle loops and package-level caches. A response without resource context can't establish idempotency or progress.

## Consequences

Each resource carries its own retry and wait decisions, and tests cover throttling, busy objects, lost responses and interrupted waits. The client stays free of retry loops.

Governed code: [config.go](../../internal/provider/config.go), [busy_conflict.go](../../internal/provider/busy_conflict.go), [settle.go](../../internal/provider/settle.go), [wait.go](../../internal/provider/wait.go) and [retry.go](../../internal/provider/retry.go).
