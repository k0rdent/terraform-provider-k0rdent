# ADR 8: Admit lifecycle changes before writing

Status: Accepted

## Context

Some platform changes need a replacement, a cancel, a wait or a refusal. Applying a mixed plan before checking those rules can leave only part of the requested change applied. Terraform shows a replacement only as "must be replaced" in a plan an automated pipeline may never show a person.

## Decision

Check replacement and operation admission before the first write. On a resource that holds tenant data or runs tenant workloads, fail a plan that would replace it unless the configuration sets `allow_replace = true`. A cluster's confirmed failed-create recovery path is the exception when its UID, create execution and completion evidence still match the recorded create. State each kind's replace and refuse rules once, in the acceptance replace-invariant suite, and plan every way into them through real Terraform. Keep a cancel action separate from a destroy. Keep a tainted resource's destroy settings and object identity. Fail closed when the safety of an operation is unknown.

## Validate platform inputs before apply

Check the contract's identifier patterns, limits and formats in schema validation before a user approves writes. Organization and project identifiers need the same path validation as regional scope because project operations also use identifiers as URL segments. Validate timeouts as positive durations so an invalid override cannot fall back silently. A network prefix must have its host bits cleared. Ports use digit-only values and inclusive ranges in increasing order. An EVPN VLAN ID must meet both the digit pattern and the platform's enforced range. Tests compare schema validation to the pinned contract.

Validate cluster type references as supplied to create. A pinned version needs a UUID because upgrades send its identifier separately. Report a malformed reference through the form validator, then check the version on a well-formed reference. Descriptive wrappers retain the framework validation while giving registry readers the constraint in direct language.

When the recorded ownership marker identifies a platform-owned object, destroy stops tracking the object and warns that it still exists. The tenant API cannot delete it, and treating that refusal as a Terraform failure would prevent the user from removing the object from state. Some ownership fields use any set value, such as a cluster ID. Others identify an explicit owner kind.

## Rejected alternatives

Partial updates followed by a refusal, replacement on every change, cancel as the only recovery and optimistic writes for unknown values. They hide consequences or discard recoverable state.

## Consequences

Planning carries lifecycle policy beside value validation. Resource tests need mixed changes, busy objects, failed objects and repeated lifecycle operations.

Governed code: [replace_guard.go](../../internal/provider/replace_guard.go), [admit.go](../../internal/provider/admit.go), [cluster_destroy_busy.go](../../internal/provider/cluster_destroy_busy.go), [cluster_failed.go](../../internal/provider/cluster_failed.go), [action_cluster_cancel_operation.go](../../internal/provider/action_cluster_cancel_operation.go), [replace_invariants_test.go](../../internal/acceptance/replace_invariants_test.go) and [replace_invariants_kinds_test.go](../../internal/acceptance/replace_invariants_kinds_test.go).
