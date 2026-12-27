# ADR 8: Admit lifecycle changes before writing

Status: Accepted

## Context

Some platform changes need a replacement, a cancel, a wait or a refusal. Applying a mixed plan before checking those rules can leave only part of the requested change applied. Terraform shows a replacement only as "must be replaced" in a plan an automated pipeline may never show a person.

## Decision

Check replacement and operation admission before the first write. On a resource that holds tenant data or runs tenant workloads, fail a plan that would replace it unless the configuration sets `allow_replace = true`. State each kind's replace and refuse rules once, in the acceptance replace-invariant suite, and plan every way into them through real Terraform. Keep a cancel action separate from a destroy. Keep a tainted resource's destroy settings and object identity. Fail closed when the safety of an operation is unknown.

## Rejected alternatives

Partial updates followed by a refusal, replacement on every change, cancel as the only recovery and optimistic writes for unknown values. They hide consequences or discard recoverable state.

## Consequences

Planning carries lifecycle policy beside value validation. Resource tests need mixed changes, busy objects, failed objects and repeated lifecycle operations.

Governed code: [replace_guard.go](../../internal/provider/replace_guard.go), [admit.go](../../internal/provider/admit.go), [cluster_destroy_busy.go](../../internal/provider/cluster_destroy_busy.go), [cluster_failed.go](../../internal/provider/cluster_failed.go), [action_cluster_cancel_operation.go](../../internal/provider/action_cluster_cancel_operation.go), [replace_invariants_test.go](../../internal/acceptance/replace_invariants_test.go) and [replace_invariants_kinds_test.go](../../internal/acceptance/replace_invariants_kinds_test.go).
