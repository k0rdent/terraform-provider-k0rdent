---
page_title: "What happens to resources during an apply"
subcategory: "Operations"
description: |-
  Why a resource can survive an interrupted apply and when Terraform replaces it.
---

# What happens to resources during an apply

The platform can accept a create before Terraform records it in state.
If the runner stops in that gap, the object may already exist or still
be provisioning. Terraform can plan another create because its state
has no record of the first one.

## Upgrading from 0.1.x

Review [provider and platform migrations](compatibility.md) before changing versions.
Save a copy of your state with `terraform state pull`, update your provider
version constraint to allow 0.2.0, then run `terraform init -upgrade` and
review `terraform plan`. Use the same backend and workspace. With OpenTofu,
use `tofu` for these commands.

The provider upgrades older state as it reads it. Refresh can fill in new
read-only fields such as the cluster or instance group `uid`. You don't need
to import resources that are already in state. Keep the state copy if you
need to roll back to 0.1.x, which may be unable to read upgraded state.

Before the first refresh with 0.2.0, confirm that this workspace still
owns each cluster. Version 0.1.0 saved the cluster UID but did not save
a digest of the create token. If someone changed only the token tag,
the first refresh can accept that value for the same UID. A later apply
can rename or delete the cluster.

If ownership is unclear, stop and check with the other workspace owners.
Once you confirm ownership, review `terraform plan -refresh-only` and
run `terraform apply -refresh-only` to save the ownership information.
If the provider warns that the token or receipt changed, resolve the
conflict before you apply any resource changes.

If a cluster was replaced under the same ID, compare the live UID with
the UID saved in state before you destroy. Run `terraform plan -refresh-only`
and look for the warning that names both UIDs. Refresh keeps the original
UID, so a normal plan can show no changes. A plain `terraform destroy`
checks the UID again. If it still differs, the provider warns with both
UIDs and removes only the old state entry. Terraform counts that entry
as destroyed. The replacement cluster stays untouched.

For an unattended pipeline that destroys a cluster after a lost runner, add
the [recovery module](import.md#recover-a-cluster-after-a-lost-runner). Set a
unique `create_token` before the first create and keep it with the deployment
inputs. The module uses `on_create_timeout = "keep"`. If a matching cluster
exists but has no state entry, `adopt_only = true` requires an `import`
block even when the cluster is active. The module supplies that block, using the original cluster ID,
region, project and token for recovery. Apply in adopt-only mode before
planning and applying the destroy. If the cluster is absent, the recovery
apply creates nothing. If you wrap an existing resource with the module's
`for_each`, use the guide's `moved` block to keep its state at the new address.

Ask your platform operator for the full API version, including the patch
number. Set `api_version` on the provider or use `K0RDENT_API_VERSION` as
a fallback. With provider v0.2.0, an empty worker pool can grow on API
v1.3.2-rc.1 and later supported 1.3.x builds. The guard applies on the 1.3 line
before v1.3.2-rc.1 and on v1.4.0 development builds before v1.4.0-dev.10.
Confirm that both compute and the workflow worker support growth from zero.
The live cluster can omit an idle pool listed in the ClusterType.

On those versions, or if the version is missing or invalid, Terraform warns
when you plan to grow a pool whose count is zero or missing from state.
Apply checks the live count. If the platform reports zero or omits the
pool, the provider stops before sending the scale request. A missing count
doesn't prove the pool is empty. Even with a positive count, API v1.3.1 can
reject the request with HTTP 422 if the pool has no bound reservation.

If the count disappears after an earlier change such as a rename, that
change can still take effect.
Check the live cluster and run a fresh plan before retrying.

On an affected API version, set a positive `node_count` when creating the cluster. If you need to
replace a cluster to grow an empty pool, plan for downtime and move your
workloads first. Replacing the cluster destroys it and its workloads.

Project destroy now checks that the project is empty. Destroy its tenant
resources first, or set `delete_nonempty_projects = true` in the provider
to submit the delete when the provider detects holdings. On API v1.3.2,
registered file stores must be fully removed first.

If you replace an active webhook subscription with `create_before_destroy`,
use a different URL for the replacement or remove that lifecycle setting
and allow a brief pause in deliveries. The provider refuses a create when
an active subscription in the organization has the same URL and event types.

## When a create stops waiting

A Kubernetes cluster, instance group, network, subnet, security group, VPC
peering or file store create waits for the platform to finish the object.
When that wait stops early, the provider never cancels or deletes the object.
What Terraform records depends on how the wait stopped.

The provider keeps a stopped create only with a verified UID. Verified means
one of the proofs it already trusts for a create that finishes:

- the UID in the platform's answer to the create
- a read back of the requested ID that shows this create made it, by its
  create token, by the ID derived from that token and scope, or by the random
  ID this apply generated, and for a cluster by its create receipt too
- a claim by a durable `create_token`, as the next section describes

- **The run was interrupted**, by Ctrl-C, a CI cancel or SIGTERM, after the
  provider verified the UID. It doesn't matter whether the signal reaches only
  Terraform or its whole process group. The create returns a warning, not an error, so
  Terraform keeps the row untainted with its UID and `state = "creating"`, or
  the last state it read. Terraform still exits nonzero with
  `execution halted`. While the create is unfinished, the next plan proposes
  `0 to add, 1 to change`, and that apply waits for the same object without
  sending another create. If the create settles first, the next plan's
  refresh records it and that plan can be empty. Either way, the plan after
  the object settles is empty.
- **The run was interrupted after the platform reported the object
  `active`**, while the provider read it back. The row is kept the same way,
  with `state` unset until the next refresh confirms readiness. If that read
  already returned a failure, a teardown or another object before the
  interrupt, the create acts on it as a finished read would. So does a
  complete error answer to that read, such as a 403 or 404, that arrived as
  the run stopped. Another object is the identity error under any
  `on_create_timeout`. With a durable `create_token` no row is recorded,
  and the next apply claims the cluster by that token.
- **The run was interrupted while the platform was answering the create.**
  The provider waits up to 5 seconds for the answer to the request it already
  sent, and sends no other create. If that answer names the UID, the row is
  kept the same way.
- **A second interrupt or SIGTERM arrived before Terraform finished stopping.**
  Terraform exits at once, so an object can be left with no row at any of
  these points. OpenTofu 1.13.11 can need a third. GNU `timeout`
  directly in front of `terraform` sends it two SIGTERMs, so add
  `--foreground`, which sends one. Leave `--foreground` off when `timeout`
  runs a script, because then only the script gets the signal and Terraform
  keeps running.
- **The run was interrupted before the provider verified a UID**, and no
  answer arrived in those 5 seconds. Nothing ties a row to this create, so
  the provider either records none or returns the error that taints it. The
  error says how to check the object and import it.
- **The create already reported `failed`.** An interrupt or timeout doesn't
  keep it as unfinished, even when the failure came in the platform's answer
  to the create or in the read back that verified its UID, before any wait
  read. It takes the path a failed read takes. By default that's the error
  that taints the row. A cluster under `on_create_timeout = "keep"` instead
  warns and records `state = "failed"`.
- **The wait reached `timeouts.create`.** By default the create returns an
  error and Terraform taints the row, so a plain apply plans its
  replacement. To keep the object, run `terraform untaint <address>`, then
  `terraform apply`. With `on_create_timeout = "keep"`, a timeout is kept
  the way an interrupt is, and the apply exits 0 with a warning. If your
  pipeline needs a ready object, add a `self.state == "active"`
  postcondition.
- **A read failed while the create waited**, for example with an HTTP 500.
  Nothing is cancelled or deleted. The create returns an error that says
  Terraform taints the row and gives the `terraform untaint <address>` step
  that keeps the object. A cluster under `on_create_timeout = "keep"` is
  recorded untainted with a warning instead.
- **The provider couldn't get an access token** to keep reading the object,
  after the retries in [Behavior under load](known-limitations.md#behavior-under-load).
  Nothing is cancelled or deleted. The create returns an error that says
  Terraform taints the row and gives the `terraform untaint <address>` step
  that keeps the object. A cluster under `on_create_timeout = "keep"` is
  recorded untainted with a warning instead.

Under `keep`, a cluster's wait ends a little before `timeouts.create`. It
keeps a tenth of the time left when the wait began, at most 10 seconds, to
read the cluster's Kubernetes version and VPC for the kept row. A cluster that
would have become ready inside that reserve is kept as `creating`, and the
next apply waits for it. The timeout warning says the wait ended early.

You can run `terraform destroy` on a kept row. If that destroy is interrupted
or times out after the platform accepted the delete, run it again. It waits
for the same delete and doesn't send another. Until the object is gone, a plan
warns that the unfinished create is being torn down, and an apply fails
without a write.

A kept row records what the provider already read about the object, so an
immediate `terraform plan -refresh-only` is usually empty. It can still show
what would need a read the stop doesn't allow:

- after an interrupt, a cluster's `kubernetes_version` and `vpc`
- after a timeout under `keep`, a cluster's `kubernetes_version` or `vpc`
  when reading it inside the reserve fails, for example when the VPC lookup
  outlasts it. The apply warns and names the fields left for the next refresh.
- an instance group's `vpc`
- a subnet's `ip_version`, which Terraform requires the create to keep as
  planned while the platform reports none until the subnet is allocated
- after an interrupted read back, `state`

## How the provider recognizes an earlier create

A resource ID names an object within its scope. An object with that ID
could also have come from another configuration or the console. The create
token lets the provider match the object to an earlier create request.

### How a durable token identifies an earlier create

A Kubernetes cluster, network, or security group can recover without import
when a retry reuses the original `create_token`. Use the original scope, parent and
token tag. The provider verifies the UID returned by the platform across
reads and checks applicable claim inputs. The token alone cannot establish
the original UID after state loss. A cluster also needs the original ID.
A cluster retry requires each node pool the configuration names to have the
same count on the platform. A pool it leaves out must have the default count
from the ClusterType version the cluster is bound to, which is what the create
gives it. That pool stays unmanaged. If the pools differ, or that version can't
be read, the retry is refused. Verify and import the cluster before changing
its size.
Without an explicit ID, a network or security group derives the same ID
on retry. Subnets, VPC peerings, file stores and projects also derive a
repeatable ID with a token but require import after state loss.
Use a unique token for each object across all states and workspaces. Generate
it before the first apply and save it with the object's configuration, for
example in your pipeline's deployment record. Include `each.key` with
`for_each` or `count.index` with `count`, then keep the same token, scope, and
parent on retry.
An already failed cluster needs `on_create_timeout = "keep"` on a normal
retry before the provider can record it. A retry without it refuses the
cluster before writing state. To record a failed cluster only before teardown,
use the [import guide's adopt-only flow](import.md#recover-a-cluster-after-a-lost-runner).

Without a shared `create_token`, two configurations get different random
tokens for the same object and can't claim it in separate Terraform states.
Different IDs within the same scope let the two states manage separate objects.

### Why some retries need an import

When a new Create finds an existing object after state loss, check its identity.
An explicit `id` without durable create proof needs import.
A cluster, network or security group with a missing or different token tag
also needs import. Subnets, VPC peerings, file stores and projects require
import for both explicit and derived IDs. Instance groups have no durable
`create_token`. An active webhook with an identical URL and event set also
needs import. An inactive twin is filtered out.

An explicit ID lookup can give import instructions. A derived ID match can
produce a warning, or the provider can refuse an ID it already holds. If
Terraform tainted the object that holds the ID, the plan only warns, so
`terraform destroy` still works.
Apply can still refuse the create. For an accepted create held in state,
verify the object first. If Terraform tainted that row and you want to keep it,
run `terraform untaint <address>` before applying. Recovery of a
generated ID requires a retained, verifiable row. A new Create without
an ID or token can generate a different ID and leave a duplicate.

A VPC peering plan lists
peerings under `vpc` and also warns when one has the same `remote_vpc`
direction under another ID. A refreshed ID already remembered by this provider
can be refused outright. The plan can't check whether another VPC already uses the same `id`,
because the API has no project-wide peering list, so apply then fails with a
conflict. The [import guide](import.md) covers how to adopt an existing object
when a retry needs an import.

### Recover an interrupted instance group replacement

If the runner stops during replacement, the platform can create the new
group before Terraform saves its UID. A retry may report that the group
already exists. The old and new groups can have the same ID.

Check the region, project and group UID against the replacement operation.
Confirm that no other workspace manages the group. If you cannot verify
ownership, stop before importing or deleting anything.

If the replacement belongs to this workspace and its resource address is
absent from state, [import the instance group](../resources/instance_group.md#import).
Run `terraform plan` and check for another replacement before applying.
If the address still appears in state, compare the recorded UID with the
live UID before changing state.

### When Terraform already has the UID

If Terraform saved the cluster's platform UID, a later apply can wait for
that same cluster. The UID identifies one object even if another object
later takes the same name. The [import guide](import.md#recover-a-cluster-after-a-lost-runner)
covers recovery after runner loss and explains how recovery can record a
cluster before a separate destroy.

### When a create receipt disappears

The provider records a create receipt for some clusters, networks and
security groups. If the platform stops returning a receipt that Terraform
recorded, the provider refuses to delete the object and keeps it in state.
A missing receipt alone cannot show that another deployment took ownership.

Applying with provider v0.1.0 also removes the receipt. If that happened after
a rollback, follow
[Roll back to v0.1.0 with create tokens](upgrade-to-1-0.md#roll-back-to-v010-with-create-tokens).

Check the object's UID and ownership with the platform operator. If the
platform reports the original receipt again, run a fresh destroy plan and
review it before applying. A saved plan can become stale after a transfer.

A replacement can claim the same object and write a new receipt. If the
provider reads a different nonempty receipt during cleanup, it drops the
old copy from state without deleting the object. Confirm that the intended
deployment still manages the live object.

### When something else replaces an object's tags

The provider keeps its create token in a tag on each cluster, network and
security group. The platform replaces the whole tag map when a client sends
tags, so a script that leaves that tag out removes it.

If the UID still matches, refresh records what the platform reports and warns
that the tag is gone. The plan then shows every change made outside Terraform.
An update in place is refused, because the provider can't confirm that this
state owns the object. Don't replace the object until you know who owns it. A
replacement can delete it or take it over.

Replacing a tainted object is refused too if its row has a
`create_token_digest`. State from an earlier version has none until the first
refresh. That refresh records whatever token the object holds at the time. If another
deployment wrote its token to a tainted object before then, a replacement can
still delete that object, so check who owns it first.

First check that no other deployment manages the object. If one does, leave the
object alone and remove it from this state with `terraform state rm <address>`.
Otherwise record the new tags with a fresh import. If a cluster's configuration
sets `adopt_only = true`, remove that first. Use the object's own address and
the import ID that the message names, as in this example:

```shell
terraform state rm k0rdent_security_group.web
terraform import k0rdent_security_group.web us-texas-1/demo/web
terraform plan
```

The next apply repairs the changes and the tags.

Don't start with these steps if Terraform calls the object deposed, as it does
when `create_before_destroy` made a replacement and couldn't delete the old
object. `terraform state rm` also removes the replacement's row. If nothing
else uses the old object, delete it outside Terraform and apply again. If
another deployment owns it, remove the rows, then import the replacement by its
own ID.

If the object carries another create token or receipt, or only its receipt is
gone, another deployment may have claimed it. State keeps its earlier values
and the plan doesn't show other changes to the object. The warning says so. To
see them, compare `terraform state show <address>` with the object on the
platform.

### Check dependent resources before you resume a create

If you resume creating a network, file store or instance group without
editing it, the provider keeps the `self_link` from the refreshed state
when the plan has the same URL. If the URL changes or disappears while
the provider waits, apply stops. Review the new URL in a fresh plan
before you apply changes to dependent resources.

If the platform hasn't returned a URL yet, or you edit the resource
during recovery, the plan can show `self_link` as `(known after apply)`.
For example, if a file store description comes from another resource,
Terraform may need to wait until apply to learn whether the description
changed. If only a timeout or `allow_replace` is unknown, the plan keeps
the refreshed URL. An unknown `allow_replace` cannot authorize replacement.

A resource that uses the URL as a replacement trigger can show a
delete and create even if the URL stays the same.

Check the plan for replacements before you apply it. If you only need the
resource name and the receiving field accepts an ID, use `id`. A different
object can reuse that name. Keep the URL where a field requires a URL.

If an existing trigger uses the URL, switching it to an ID changes the
trigger value and can itself cause replacement. Review that change in a
separate plan.

## Why some changes replace an object

The API can change a network's display name in place. A network's fabric,
a subnet's address pool and a project's region are fixed at creation.
Changing any of those needs a new object. For those resources, the provider
blocks a plan that requires replacement unless `allow_replace` is true.
The [network](../resources/network.md), [subnet](../resources/subnet.md)
and [project](../resources/project.md) references list the changes that require replacement.

If the current version of an unpinned `cluster_type` has changed, a `-replace`
plan for a cluster or instance group can succeed with pool counts that fail
the bounds check at apply.

The platform can increase a file store's capacity in place. A store's share
type determines which class of storage the platform provisions at creation.
Changing the share type therefore requires replacement.
By default, replacement deletes the old store and its data before creating an empty one.
The `lifecycle` block's `create_before_destroy = true` setting reverses that
order when the replacement has a distinct destination ID.
Use a fresh token when replacing an object with an ID derived from
`create_token`, in either order. Keep refresh enabled. Reusing the ID can
cause a claim, an import warning or a refusal when the ID is already held.
See [replacing a derived ID with refresh
skipped](known-limitations.md#replacing-a-derived-id-with-refresh-skipped).

By default, the provider blocks replacements it marks for a file store at
plan time to protect stored data. Setting `allow_replace = true` lets an apply
replace the store. The `lifecycle` block's `replace_triggered_by` setting and
Terraform's `-replace` option bypass the `allow_replace` guard independently
of provider-marked attribute changes. The
[`k0rdent_file_store` reference](../resources/file_store.md) lists the changes
that require replacement and the limits on changing scope.
