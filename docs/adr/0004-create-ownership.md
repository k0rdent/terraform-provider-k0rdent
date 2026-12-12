# ADR 4: Resolve uncertain creates through ownership evidence

Status: Accepted

## Context

A transport failure can leave a create's outcome unknown. Another create sent without an ownership check can duplicate an object or adopt one made elsewhere. The platform makes a create safe to repeat only when it names its id: a second create with the same id answers 409 and makes nothing. An id can also be reused after its object is deleted.

## Decision

For a resource that accepts an `id`, every create names it, generated in Create when the configuration sets none. Resolve a lost or refused answer by reading the object back and comparing ownership evidence before adopting it. Bind each row to the object's uid as soon as the platform names it, and drop a row whose id now holds another object rather than adopting it. Record the id for generated IDs and confirmed ownership paths so the next run can settle it. An unresolved create with a configured ID records nothing and refuses adoption. A webhook has a server-assigned UUID that an unanswered create can't recover, so its recovery lists subscriptions and uses list-and-import guidance.

A Kubernetes cluster or network with an explicit `id` can supply a write-only `create_token` before its first apply. A retry with that token records the existing object only when the token matches and the API returns a UID. This lets a retry recover the object when the runner lost its state before Terraform could save it. Without a `create_token`, every create sends a random token, so no later create can match it. That retry fails with "already exists" and gives the import command. So does a replacement whose create finds the object it replaces.

A cluster create can return HTTP 201 with an unreadable receipt. The provider uses a read to confirm the cluster's identity before saving it.

## Rejected alternatives

Blind create retries, adoption by display name and immediate failure after a lost response. They can duplicate, capture or strand resources.

## Consequences

Each row keeps its object's uid in private state. Tests simulate a lost response before, during and after the object is made.

Governed code: [create_converge.go](../../internal/provider/create_converge.go), [create_guard.go](../../internal/provider/create_guard.go), [own_object.go](../../internal/provider/own_object.go) and [create_finish_internal_test.go](../../internal/provider/create_finish_internal_test.go).
