# ADR 6: Make catalogs deterministic and page completely

Status: Accepted

## Context

Terraform list indexes and map keys must stay stable across refreshes. The API pages some lists by cursor and others by offset, each with its own completion rule, and sending both styles on one request is a 422.

## Decision

Read every list through one pager that reads every page and honors the operation's completion rule. Send one paging style per request. Sort a catalog by a stable provider key when the contract doesn't guarantee an order. Fail with a diagnostic, and return nothing, when a list can't be read to its end.

## Rejected alternatives

Single-page reads, parameters the contract doesn't support, Go map iteration order, sets for positional catalogs and partial reads. They can omit objects or produce unstable plans.

## Consequences

Every list operation needs pager coverage tied to its contract. A contract change can switch a list's paging style. Lists are bounded by a page limit, so a server that never ends a list fails the read instead of hanging it.

Governed code: [pages.go](../../internal/provider/pages.go), [list_calls.go](../../internal/provider/list_calls.go), [datasource_instances.go](../../internal/provider/datasource_instances.go) and [datasource_cluster_type_versions.go](../../internal/provider/datasource_cluster_type_versions.go).
