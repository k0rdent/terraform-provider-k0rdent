# ADR 5: Preserve Terraform plan and state consistency

Status: Accepted

## Context

Terraform requires an apply's result to match the values its plan knew. An omitted field, a null, an empty value, an unknown configuration value and prior state each mean something different, and a direct decode of the API's answer loses that.

## Decision

Model Terraform null and unknown values separately from API zero values. Keep prior state only when the answer carries no information. Plan a value as unknown when a later apply can change it. Keep identity, import and state history aligned with each resource's Terraform model.

## Rejected alternatives

Blanket reuse of prior state, treating every omitted field as removed, eager defaults for older objects and replacing state with the answer unconditionally. They cause inconsistent applies or perpetual diffs.

## Consequences

Mapping code holds explicit empty-value rules. Unit and acceptance tests cover null, empty, unknown, refresh, import and older-state cases.

Governed code: [state_history.go](../../internal/provider/state_history.go), [plan_known.go](../../internal/provider/plan_known.go), [model.go](../../internal/provider/model.go) and [resource_project.go](../../internal/provider/resource_project.go).
