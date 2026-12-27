# ADR 2: Keep the hand-written client error surface narrow

Status: Accepted

## Context

Callers need the response status, request ids and contract details of a failed call. A separate error type for each operation would copy API knowledge into the client and make diagnostic policy harder to review.

## Decision

Keep `APIError` as the only hand-written error type in the generated-client layer, and keep the response information there. Turn status codes and contract details into Terraform diagnostics in the provider.

## Rejected alternatives

Per-operation error types, and provider-specific interpretation inside the client. Both copy operation knowledge into a second place and make policy harder to audit.

## Consequences

The provider owns diagnostic wording and recovery decisions. Callers inspect structured error details instead of matching message text.

Governed code: [error.go](../../internal/k0rdent/error.go) and [apierr.go](../../internal/provider/apierr.go).
