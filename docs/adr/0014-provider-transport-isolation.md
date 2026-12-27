# ADR 14: Isolate each provider's HTTP transport

Status: Accepted

## Context

A configured provider sends lifecycle requests and token mints through Go's HTTP transport. Other clients in the same process can close the default pool's idle connections while a provider request is acquiring one. Go may surface that failure for a non-replayable write.

## Decision

Give each configured provider and acceptance harness its own connection pool. Clone Go's default transport to preserve its proxy, dial, TLS and keep-alive settings. If a process has replaced the default with a transport that cannot be cloned, build a fresh pool with Go's defaults. Tests compare the fallback and exercise closing the shared pool during provider activity. A wrapper missing its base transport reports an error where it handles that case.

Keep configuration free of network probes. The first API operation can mint its bearer token, and the authorization client shares that token and in-flight mint. A configure-time probe would spend a round trip and part of the mint quota before a resource needs it.

Wrap logging inside rate-limit handling so a retried request appears as a separate logged call. Inspect the final response for a project-region mismatch after any retry. Match its escaped request path suffix using the generated operation route. Endpoint base paths can precede that route, and an escaped slash cannot split one parameter. Inspect up to one MiB of the refusal body, then replay the captured bytes and any read error. For a matching reason, the configured client's project lookup can supply the region in the diagnostic.

## Rejected alternatives

Sharing the process-wide connection pool allows unrelated code to interrupt provider requests. Recreating route templates by hand makes diagnostics drift when the API contract moves.

Governed code: [provider.go](../../internal/provider/provider.go), [transport.go](../../internal/provider/transport.go), [shared transport tests](../../internal/provider/shared_transport_internal_test.go) and [region mismatch tests](../../internal/provider/region_mismatch_internal_test.go).
