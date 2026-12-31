# ADR 3: Keep lifecycle policy in the provider

Status: Accepted

## Context

A create or update can span platform transitions, throttling, refused writes, lost responses and process timeouts. A transport-wide retry or a client-owned wait lacks the resource context needed to judge another attempt. It cannot tell whether a retry is safe or whether the object is making progress.

## Decision

Keep Terraform lifecycle decisions in provider resource code. These include settle polling, write retry policy, 404 interpretation and conflict recovery. The provider retries only when the operation's contract and resource state show that another attempt can help. Bound lifecycle waits by the operation's timeout.

### D4. Client retries

The SDK may retry GET and HEAD on transport errors or HTTP 429, 502, 503 and 504. Its bounded backoff honors Retry-After and stops when the request context ends. The SDK never retries writes. The provider continues to own the retry policy for each write. When the provider adopts the SDK, each read should have a single retry layer.

Credential download is the exception to ordinary read retries. It never uses a pooled connection, so `net/http` can't replay it after a reused connection fails before response headers. Owned HTTP pools route only this operation through a cloned HTTP/1.1 transport with keep-alives disabled and the same TLS and proxy settings. A custom `RoundTripper` without an HTTP pool receives the request with `Close` set and must not replay it.

## Transport deferrals

The API's `TooManyRequests` response describes a per-account limit the auth service applies "before any account lookup" and tells callers to honor `Retry-After` ([`openapi.yaml:17678`](../../internal/k0rdent/spec/openapi.yaml#L17678-L17697)). A qualifying 429 means the write didn't run, so the provider resends after `Retry-After` when the header is present. A lost connection or ambiguous gateway failure may follow a write that took effect. The provider resends a write to an object it has already identified only after a qualifying 429 or 503. Because a resource name can be reused, a fresh read must also confirm the same object first. A delete is the exception. The provider can also resend it after a dropped connection or a gateway 502 or 504. A fresh read must confirm the same object still exists and deletion has not begun. Transport handles 429 and 503 deferrals first. A destroy then outlasts an outage of up to ten minutes with growing pauses, because the next run would only send the same delete. Once one object has waited that long, the run's other objects try for about a minute more than the retries above, until a delete of the same kind of object is answered. One service can fail alone, so another kind's delete shows nothing about it. A read before the delete then gets a second request, because no delete goes out before that read has confirmed the object, and a cluster's lost delete goes out seven times. `maxDeleteAsks` bounds a cluster's deletes that are refused with a 409 to three, and a delete whose answer was lost counts as one of them. A cluster's delete whose answer a gateway or a dropped connection hides also gets three tries within its delete timeout, even past the ten minutes, because the transport doesn't resend it. When the transport's own confirmation read fails, the provider reports the deferral and the reason it could not confirm the write. The token mint and read requests bypass that write confirmation, since asking for confirmation during a mint could wait on the same token.

The transport retries a dropped connection or a gateway 502 or 504 on supported idempotent methods where the request can be replayed. It retries POST and PATCH on 503 only when the operation's contract explicitly permits that resend and `post503Decisions` allows it. The contract records those distinctions in prose, and a test checks that the handwritten list covers each operation and quotes its decision. Cluster creation can report a placement dependency that won't recover. Instance-group scale has its own short retry window, so a second transport window would multiply that wait.

The token mint is a POST that writes no object, so it follows the rule for reads. The transport retries it on 429, 502, 503, 504 and a dropped connection, and also when an attempt gets no answer within 30 seconds or a 200 body is cut off or isn't JSON. The transport returns HTTP 400, 401, 403, or 500 responses immediately. One mint serves every waiting operation, so one retry budget covers them all. An operation that gives up because its own deadline is near, or because it was cancelled, fails alone. The next waiting operation then mints, no sooner than the platform's `Retry-After`. The shared webhook subscription list follows the same rule. A plan goes on without a lookup that got no token, and warns that it didn't check the platform. Subscriptions that shared one failed list each get the warning. Apply does its own checks before a replacement deletes the old object, so a plan without lookups isn't refused. A refused mint counts against the credential's limit of ten a minute, and seven attempts stay under it. If the mint still fails during a create's wait, the create's error says that Terraform taints the row and how to keep the object.

Waiting can outlast the bearer that originally stamped the request. Before a permitted resend, the provider runs authentication on a probe. A probe can mint a fresh bearer when needed and captures the authenticated request before sending the operation itself. When an API operation answers 401, authentication drops the rejected cached bearer and shares a fresh mint across concurrent requests. The client resends a read once if it can recreate the request body, and returns a second 401 with the platform diagnostic. It returns a write's 401 without resending, so a write is resent only after the provider's ownership and resend checks.

The transport honors a positive `Retry-After` in either seconds or HTTP-date form, with jitter only when the extra time fits. An elapsed date or zero delay uses the normal jittered backoff. The backoff ceilings for six retries span the platform's one-minute rate-limit window. All attempts and waits share the request deadline, with a five-minute budget when the caller supplies none. The transport reads up to 64 KiB of a discarded response before closing it. If a requested delay exceeds the time left, the diagnostic keeps the original platform error and request ID. The wait respects cancellation.

## Rejected alternatives

Transport-wide 409 retries, treating every 404 as gone, client-owned lifecycle loops and package-level caches. A response without resource context can't establish idempotency or progress.

## Consequences

Each resource carries its own retry and wait decisions, and tests cover throttling, busy objects, lost responses and interrupted waits.

Governed code: [config.go](../../internal/provider/config.go), [busy_conflict.go](../../internal/provider/busy_conflict.go), [settle.go](../../internal/provider/settle.go), [wait.go](../../internal/provider/wait.go) and [retry.go](../../internal/provider/retry.go).
