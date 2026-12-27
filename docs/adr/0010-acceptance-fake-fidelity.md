# ADR 10: Make the acceptance fake disagree with the provider when necessary

Status: Accepted

## Context

A fake built from the provider's assumptions agrees with the provider's mistakes. The acceptance tests run against the fake in `internal/tools/fakeapi`, so a field the real API answers and the fake doesn't is a field no test ever reads.

## Decision

Model the contract and recorded platform behavior independently of the answer the provider wants. Refuse unknown request fields, and answer an unrouted path as the API gateway does. Make state transitions deterministic and let tests control time and incomplete operations. Check the fake against the real API: `fakedrift` records both sides' answer shapes and fails on any difference not in `ci/fake-drift-accepted.json`. The real-API run writes `ci/real-api/record.json`, and CI fails a change to the fake, its spec or the API version until a new run records it.

## Rejected alternatives

Echoing the request as truth, sharing provider mapping code with the fake and accepting unknown fields. Each makes a test confirm its own assumptions.

## Consequences

The fake needs its own tests and fixtures, and each accepted difference needs a reason. Acceptance runs cover refusals and transitions a request-echoing fake would miss. A response status counts as established behavior only once a real-API run has recorded it.

Governed code: [fakeapi](../../internal/tools/fakeapi/), [fakedrift](../../internal/tools/fakedrift/), [realapi](../../internal/realapi/), [acceptance](../../internal/acceptance/) and [TESTING.md](../../TESTING.md).
