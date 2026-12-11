# ADR 5: Preserve Terraform plan and state consistency

Status: Accepted

## Context

Terraform requires an apply's result to match the values its plan knew. An omitted field, a null, an empty value, an unknown configuration value and prior state each mean something different, and a direct decode of the API's answer loses that.

## Decision

Model Terraform null and unknown values separately from API zero values. Keep prior state only when the answer carries no information. Plan a value as unknown when a later apply can change it. Use the same Terraform model for each resource's identity, import and state history.

## Mapping and imports

Keep a configured value when the API resolves it to another value for an immutable field. For example, an automatic VLAN keeps its configured `auto` and exposes the returned VLAN setting separately, which can remain `"auto"` after import. This prevents refresh from turning resolution into a replacement. Preserve unordered collections as sets and canonicalize timestamps to UTC. For the DHCP flag, an omitted platform value represents the same off state as Terraform's default.

Scoped imports accept a bare ID with configured scope or a fully qualified ID with region and project. Subnet IDs are scoped to a network and peering IDs to a VPC, so their import forms also name the parent. Validate all import path fields because import values bypass schema validation. Repeat an imported object's scope in configuration when the provider defaults differ. See the [import guide](../guides/import.md).

## Resource identity

Terraform 1.12 and later stores a typed identity alongside state. A named identity import and its string ID form project to the same resource state. Scope omitted from either form comes from the provider block, and the same validation applies to explicit values before any part becomes a request path segment.

Identity attributes come from state attributes with the same names and types. Changing one of them replaces the object, so copying them keeps the identity stable for the live object as the framework requires. Resource operations defer synchronization so early returns still carry the identity when enough state exists. A read that removes a missing resource supplies the prior state so Terraform still receives its identity. Older rows can have a null region or project, so those fields fall back to the provider's scope. The provider leaves identity untouched if any required part remains null or unknown, because a partial identity would be rejected when the remaining fields arrive.

## Rejected alternatives

Blanket reuse of prior state, treating every omitted field as removed, eager defaults for older objects and replacing state with the answer unconditionally. They cause inconsistent applies or perpetual diffs.

## Consequences

Mapping code holds explicit empty-value rules. Unit and acceptance tests cover null, empty, unknown, refresh, import and older-state cases.

Governed code: [state_history.go](../../internal/provider/state_history.go), [plan_known.go](../../internal/provider/plan_known.go), [model.go](../../internal/provider/model.go) and [resource_project.go](../../internal/provider/resource_project.go).
