# ADR 4: Resolve uncertain creates through ownership evidence

Status: Accepted

## Context

A transport failure can leave a create's outcome unknown. Another create sent without an ownership check can duplicate an object or adopt one made elsewhere. The platform makes a create safe to repeat only when it names its id: a second create with the same id answers 409 and makes nothing. An id can also be reused after its object is deleted.

A run can stop at any request. What it saved until then has to be right for the next run, which may be a plain apply or a destroy without anybody watching.

## Decision

For a resource that accepts an `id`, every create names it. It's the configured ID, or one derived from `create_token`. With neither, the provider makes up a random one for this create, as v0.1.0 did. Within the run, that ID finds the object after a lost answer. A webhook has a server-assigned UUID. The platform allows two with the same URL and events, so the plan only warns about a match. A create whose answer is lost is sent again only if the list shows no match that it didn't show before the first send.

1. A row belongs to one UID. Every write and every delete checks it first. The create token isn't checked again after that. If another UID has the id, the row goes and nothing is sent. A plan that deletes a cluster warns if its tag holds a token this row didn't write. That isn't a refusal, because a killed run of the same configuration can leave the same evidence as another deployment's claim.
2. An object that state doesn't hold is taken over only with proof. That's the exact `create_token` in its tag, the ID derived from the token for a kind without tags, or its UID in `adopt_uid`. If `create_token` is set and the object carries another token, `adopt_uid` doesn't help.
3. A takeover saves its row last. It first waits for the object and sends the changes that are still open. If anything stops it, there's an error and no row, so nothing is tainted, and the next plain apply does it again. The exception is an object whose create provably failed. It gets a row, so that rule 5 applies. A setting that can't change in place has to match, and the refusal names it.
4. A create of this run that's interrupted, or that times out with `on_create_timeout = "keep"`, saves an untainted row that isn't ready. The next apply waits for the same object. Without `keep`, a timeout taints the row.
5. An object whose create provably failed or was cancelled is replaced by the next normal plan. Without proof nothing is replaced, and the error says so.
6. `adopt_only` on a cluster sends nothing and doesn't fail when there's nothing to record. It records this configuration's cluster or an empty row.
7. What the platform shows about an object warns at plan and refuses at apply. `terraform destroy` makes a normal plan first, so an error there would block it.

### IDs derived from a create token

Network, subnet, security group, VPC peering, file store, and project can omit `id` and supply `create_token`. Their ID is `tf-` and the first 16 hex digits of SHA-256 over the project scope, region, resource type and token, in that order. Each UTF-8 value is prefixed by its byte length as an unsigned varint. A project's organization is its scope. A retry derives the same ID, checks it before POST, and uses the conflict read if another request wins the race.

A file store and a project have no tags, so the derived ID is itself the proof. Before the object exists, only the holder of the token can compute it. Networks, subnets, security groups and VPC peerings have a tag, and there the tag has to match.

### What the evidence can't show

A create token is a tag that anyone who can read the object can copy. Two configurations that set the same token count as one deployment. The [cluster create request](../../internal/k0rdent/types.gen.go#L4914) accepts an API-server audit policy. The [cluster read response](../../internal/k0rdent/types.gen.go#L4670) omits it, so a takeover can't compare it.

The API's delete takes no UID, so an object that's replaced between the last check and the delete can be deleted in its place. No provider can close that gap.

## Rejected alternatives

Blind create retries, adoption by display name and immediate failure after a lost response. They can duplicate, capture or strand resources.

A second tag that each takeover rewrites, so that an older copy of the state loses the object. A run that was stopped after it wrote the tag and before it saved state left an object that no state could change or delete. The UID ties a row to its object without a write.

Refusing a create that has neither `id` nor `create_token`. The next run can't compute a random ID after a lost state, so it makes a second object. But the platform takes such a create, v0.1.0 did too, and whoever needs the recovery can set either one.

A row saved before the takeover is finished. Terraform taints it when the apply fails, and the next apply deletes a healthy object.

Reservation files that let provider processes take turns. They need a private directory on every runner, and don't help between two runs.

## Consequences

Each row keeps its object's uid in private state and in its `uid` attribute. Terraform plans the replacement of a tainted object with no private data, so the delete half reads the attribute. A row with neither uid is refused, since taking the live object's uid could delete another object under a reused ID. [v0.1.0 could leave such a row](../design/shared-lifecycle.md#object-identity), and the provider recovers it by comparing the object with everything the row recorded.

An object whose create carried no token needs one manual step after a lost state, the `adopt_uid` line. The plan and the refused apply give it.

Provider aliases run in separate processes and can't see each other's rows. One token in two aliases can put one object at two addresses.

With `create_before_destroy` and an unchanged token, the replacement takes the same object over. A run that's stopped between the two halves leaves two rows with one UID. If the next plan may have planned the old copy before it saw the new row, it adds an update of a computed attribute to the new row. Terraform then plans the new row before it deletes the old copy, and that delete finds the new row and sends nothing. A plan with `-refresh=false` can miss the second row, and an old row at an address of its own has no such order. Both only get a warning.

`internal/ownership` holds the decisions as a table: every kind, row, live state, proof and command, with the end it has to reach. A test runs every cell.

Governed code: [create_found.go](../../internal/provider/create_found.go), [create_proof.go](../../internal/provider/create_proof.go), [create_transfer.go](../../internal/provider/create_transfer.go), [create_finish.go](../../internal/provider/create_finish.go), [planned_ids.go](../../internal/provider/planned_ids.go), [own_object.go](../../internal/provider/own_object.go) and [table.go](../../internal/ownership/table.go).
