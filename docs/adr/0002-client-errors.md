# ADR 2: Keep the hand-written client error surface narrow

Status: Accepted

## Context

Callers need the response status, request ids and contract details of a failed call. A separate error type for each operation would copy API knowledge into the client and make diagnostic policy harder to review.

## Decision

Keep `APIError` as the only hand-written error type in the generated-client layer, and keep the response information there. Turn status codes and contract details into Terraform diagnostics in the provider.

The provider keeps the platform's status, reason, message and request ID when an API error is wrapped by a wait. It shows the structured request ID on its own line and removes the inline copy from wrapped transport errors. It supplies general recovery guidance when the caller has no operation-specific next step. A status can have different meanings for different resources, so resource code decides what a refusal means for that operation.

A 404 establishes absence only when it carries the service's error envelope. A gateway, router or region guard can answer 404 before the service saw the request. Treating that as a deletion would discard live Terraform state or end a destroy without sending its DELETE.

A token-mint error means the resource request was never sent. The provider treats 401 and 403 from the token endpoint as credential refusals and keeps other mint failures separate. Refused mints count against the default ten requests per credential per minute. A throttle with `Retry-After` is the token endpoint's credential limit. A mint throttle without it is the gateway's shared client-address limit.

## Rejected alternatives

Per-operation error types, and provider-specific interpretation inside the client. Both copy operation knowledge into a second place and make policy harder to audit.

## Consequences

The provider owns diagnostic wording and recovery decisions. Callers inspect structured error details instead of matching message text.

Governed code: [error.go](../../internal/k0rdent/error.go) and [apierr.go](../../internal/provider/apierr.go).
