# ADR 1: Keep generated API types and operations canonical

Status: Accepted

## Context

The provider needs request and response models that track the k0rdent API contract. Hand-written copies drift from required fields, paging parameters and response behavior.

## Decision

Use the client generated in `internal/k0rdent/` from its spec and `spec/operations.txt` as the canonical API surface. Transform values at the Terraform model boundary instead of redeclaring API models. Change the generated client through its spec, templates and generator configuration, never by editing a `.gen.go` file.

## Terraform values at the client boundary

A nil request pointer preserves an omitted Terraform value. A non-nil pointer preserves an explicit empty string, map or list through JSON serialization. Allocate anonymous generated fields and slice elements from their generated types so custom JSON tags and field names stay in sync. Convert generated integer widths to Terraform's integer representation at this boundary.

## Rejected alternatives

Hand-written duplicates of API request and response types, direct edits to generated files and undocumented mirror structs. Each creates a second source of API truth.

## Consequences

A contract change needs a review of the Terraform mappings and tests. Generated required-pointer fields need nil handling. The provider keeps conversion code instead of its own API model. `make client-check` fails when the committed client differs from a fresh generate, and a unit test fails when the client holds an operation the provider no longer calls.

Governed code: [internal/k0rdent](../../internal/k0rdent/), [model.go](../../internal/provider/model.go), [provider.go](../../internal/provider/provider.go) and [client_operations_internal_test.go](../../internal/provider/client_operations_internal_test.go).
