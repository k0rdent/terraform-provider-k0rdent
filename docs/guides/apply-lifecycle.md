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
owns each object in its state. If ownership is unclear, stop and check with
the other workspace owners. Then review `terraform plan -refresh-only` and
run `terraform apply -refresh-only`. That saves each object's UID, which is
what ties the state to the object from then on.

If another object now has the ID of one in state, the refresh drops the old
row, warns with both UIDs and sends the other object nothing. The plan then
shows a create, and [apply refuses it](#when-the-state-has-no-row) unless the
configuration shows that the object is its own. A `terraform destroy` finds
nothing to delete and leaves the other object alone. It ends without that
warning, because Terraform doesn't show a refresh's warnings there. With
`-refresh=false`, the destroy checks the UID itself and warns with both UIDs.

For an unattended pipeline that destroys a cluster after a lost runner, add
the [recovery module](import.md#recover-a-cluster-after-a-lost-runner). Set a
unique `create_token` before the first create and keep it with the deployment
inputs. Apply the module with `adopt_only = true` before you plan and apply the
destroy. If the cluster with this token exists but has no state entry, that
apply records it and sends nothing. If there is no such cluster, the apply
creates nothing and the destroy has nothing to delete. It needs the original
cluster ID, region, project and token, and no import.

Growing a worker pool from zero needs a platform with API v1.3.2 or later.
After a resize, apply reads the cluster again. If the platform finished the change but
the pool has fewer nodes than planned, or is missing, the apply fails and names
the pool. State keeps the count the platform has, so the next plan shows the
growth again. API v1.3.1 can reject a resize with HTTP 422 if the pool has no
bound reservation.

If a resize fails after an earlier change such as a rename, that change can
still take effect. Check the live cluster and run a fresh plan before retrying.

Project destroy now checks that the project is empty. Destroy its tenant
resources first, or set `delete_nonempty_projects = true` in the provider
to submit the delete when the provider detects holdings. On API v1.3.2,
registered file stores must be fully removed first.

## When a create stops waiting

A Kubernetes cluster, instance group, network, subnet, security group, VPC
peering or file store create waits for the platform to finish the object.
When that wait stops early, the provider never cancels or deletes the object.
What Terraform records depends on how the wait stopped.

The provider keeps a stopped create only with a verified UID. That's the UID
in the platform's answer to the create, or one from a read that shows this
create made the object. With a `create_token`, the platform has to have accepted
this run's create. For a cluster, an HTTP 201 whose body can't be read is enough,
if a read then finds the cluster with the token. If no answer arrives and a read
finds the object, the provider treats it as
[an object of an earlier run](#changes-during-takeover). An apply
that stops before it has finished with that object saves no row, also with
`on_create_timeout = "keep"`. The next apply finds the object again. An object
whose [create failed](#when-the-object-has-failed) does get a row.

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
  `on_create_timeout`. For a cluster with a `create_token`, no row is recorded,
  and the next apply takes the cluster over by that token.
- **The run was interrupted while the platform was answering the create.**
  The provider waits up to 5 seconds for the answer to the request it already
  sent, and sends no other create. If that answer names the UID, the row is
  kept the same way.
- **A second interrupt or SIGTERM arrived before Terraform finished stopping.**
  Terraform exits at once, so an object can be left with no row at any of
  these points. OpenTofu 1.13.13 can need a third. GNU `timeout`
  directly in front of `terraform` sends it two SIGTERMs, so add
  `--foreground`, which sends one. Leave `--foreground` off when `timeout`
  runs a script, because then only the script gets the signal and Terraform
  keeps running.
- **The run was interrupted before the provider verified a UID**, and no
  answer arrived in those 5 seconds. Nothing ties a row to this create, so
  the provider records none. The next apply finds the object under its `id`.
  It takes the object over with the same `create_token`, or tells you which
  `adopt_uid` line to add.
- **The create already reported `failed`.** An interrupt or timeout doesn't
  keep it as unfinished, even when the failure came in the platform's answer
  to the create or in the read back that verified its UID, before any wait
  read. By default the apply fails and Terraform taints the row. A cluster under
  `on_create_timeout = "keep"` instead warns and records `state = "failed"`
  without taint. Either way, the [next plan replaces
  it](#when-the-object-has-failed).
- **The wait reached `timeouts.create`.** By default the create returns an
  error and Terraform taints the row, so a plain apply plans its
  replacement. To keep the object, run `terraform untaint '<address>'`, then
  `terraform apply`. With `on_create_timeout = "keep"`, a timeout is kept
  the way an interrupt is, and the apply exits 0 with a warning. If your
  pipeline needs a ready object, add a `self.state == "active"`
  postcondition.
- **A read failed while the create waited**, for example with an HTTP 500.
  Nothing is cancelled or deleted. The create returns an error that says
  Terraform taints the row and gives the `terraform untaint '<address>'` step
  that keeps the object. A cluster under `on_create_timeout = "keep"` is
  recorded untainted with a warning instead.
- **The provider couldn't get an access token** to keep reading the object,
  after the retries in [Behavior under load](known-limitations.md#behavior-under-load).
  Nothing is cancelled or deleted. The create returns an error that says
  Terraform taints the row and gives the `terraform untaint '<address>'` step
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
warns that the unfinished create is being torn down. An apply that has to
finish the create or change the object fails without a write. For a cluster, an
apply with `adopt_only = true` succeeds and sends nothing.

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

## How the provider identifies objects

An `id` names an object only while the object exists. Someone can delete it and
make another one with the same `id`. The platform also gives every object a
UID, which it never uses again. The provider goes by the UID.

### When the state has a row

A row belongs to the one object whose UID it records. Before each update and
each delete, the provider reads the object and compares the UID. If another
object has the `id` by then, the provider sends nothing. The create token isn't
checked again once the row exists.

### When the state has no row

Before a create, the provider reads what the platform has under the `id`. If
there's nothing, it sends the create. If there's an object, it sends no create.
It takes the object over if one of these shows that it's yours:

| What shows it | Works for |
| --- | --- |
| The object's create token tag equals `create_token` | Clusters, networks, subnets, security groups and VPC peerings |
| The `id` is the one derived from `create_token` | File stores and projects that leave out `id`. They have no tags |
| The object's UID equals `adopt_uid` | Every resource that creates an object. A webhook subscription takes its `id` there |

One proof is enough. `adopt_uid` counts only for an object that the provider
finds. If the name is free, the apply sends a create, also with `adopt_uid` set.
A webhook subscription is different. If the one in `adopt_uid` is gone, turned
off, or has another `url` or `event_types`, the apply refuses and creates nothing.

Without one of these, the plan warns and the apply fails with "already exists".
The provider sends no write request and saves no state entry. If no other
address, configuration, or workspace manages the object, add the line from the
message and apply again:

```hcl
adopt_uid = "2b7e1c52-6a0f-4d0b-9f3e-5c1d2a7b8e90"
```

You can remove `adopt_uid` once the object is in state. The plan then shows an
update that sends nothing.

`adopt_uid` doesn't help if `create_token` is set and the object carries a
different token. If this configuration made the object with an earlier token,
set `create_token` back to that one. If the token isn't one you set, leave
`create_token` out and set `adopt_uid`. Every cluster, network, subnet,
security group and VPC peering that was made without a `create_token` carries
a token the provider made up. For a cluster, you can add `create_token` again
after that apply, and the next apply writes it to the cluster.

An object that the platform made for itself, such as a cluster's own network,
is never taken over. You can [import](import.md) it to track it.

### Changes during takeover

The apply waits until the object is ready. If the object is being deleted, the
apply waits until it's gone and creates a new one. It then sends the changes
that are still open, such as a new size, version, display name or tag, and
saves the row last.

- A setting that can't change in place has to match. Otherwise the apply
  names it, changes nothing and records nothing. Set it back and apply again.
  Subnets and VPC peerings can't change at all, so every setting has to match.
- If you omit a setting or all blocks of a given name, the object keeps the
  existing values if the API can change it in place. The takeover sends
  nothing for it, and the next plan shows any difference. For example, a
  network's `display_name` and a security group's `ingress` rules stay until
  you apply that plan.
- A setting you leave out that can't change in place is refused by name if it
  would make the next plan replace the object, such as the `display_name` of a
  subnet. A value the platform chose, such as a network's `mtu`, is recorded.
- Inside a rule, a file store grant, or an SSH user that you configure, a part
  you leave out has its usual meaning. A rule without a port range matches any
  port.
- Tags from the provider's `default_tags` count as configured.
- The provider removes nodes during takeover only if the plan showed the
  reduction. The plan names the pools with their old and new counts, also in
  `takeover_shrink`. If the cluster changes after the plan, the apply stops
  before it sends anything. Plan again and check the counts.
- If the takeover stops before the provider records the object, the error says
  that no row was saved. Nothing is tainted and nothing is deleted. Apply
  again with the same configuration. A webhook subscription's secret is
  [rotated again](import.md#take-over-a-webhook-subscription) then.
- If the object's create failed, the apply records the object and fails. See
  [When the object has failed](#when-the-object-has-failed).

### Choose a create token

Use a unique token for each object across all states and workspaces. Generate
it before the first apply and save it with the object's configuration, for
example in your pipeline's deployment record. Include `each.key` with
`for_each` or `count.index` with `count`. Keep the same token, scope and parent
on every retry. Use a fresh token for each new object, also after a destroy.

A cluster always needs an `id`. A network, subnet, security group, VPC
peering, file store, or project can leave out `id` when it has a
`create_token`. The provider then derives the same ID from the token on every
retry. If you omit both `id` and `create_token`, the provider generates a random ID. If a run is
killed before it saves state, the next one can't find that object and makes
another. Nothing tracks the first one then. If the platform accepted the create, apply again with the same
`create_token` to recover the object. With only an `id`, the next apply
stops at the object and gives the `adopt_uid` line that takes it over.

An instance group and a webhook subscription have no `create_token`. After a
lost state, they need `adopt_uid`.

An API client that replaces an object's tags can remove the create token tag or
write another one. State still holds the UID, so updates and deletes go on
working. The next apply writes a cluster's configured token back. For a
network, security group, subnet or VPC peering it doesn't. If that state is
lost, the token no longer finds the object. Use `adopt_uid` then.

### When the object has failed

The platform can still bring a failed cluster back, so an apply first waits for
up to 2 minutes after the failed operation ended.

- The create of this run failed. The apply fails and Terraform taints the
  row. The next plan replaces the object.
- A cluster's create failed and the row isn't tainted, as with
  `on_create_timeout = "keep"`. The next normal plan replaces the cluster. A
  create that was cancelled counts as failed too. `on_failed = "keep"` prevents
  the replacement.
- There is no row, and the object of an earlier run has failed. The apply
  sends it nothing and fails. If the platform shows that the create is what
  failed, state records the object, and the next plan replaces it. For a
  cluster that was in use before, follow
  [Keep a failed cluster](import.md#keep-a-failed-cluster) first. Otherwise
  the provider can't tell a failed create from a failed change to an object
  that worked before. It records nothing and replaces nothing, and the error
  says what to do. It also doesn't send a cluster's `security_groups` then,
  because the platform reports a failed cluster `active` after any group change,
  even if the cluster was never built. If an apply ends within those 2 minutes,
  it records no cluster, and the next apply looks again.
- The replacement has `create_before_destroy` and keeps the `id` and the
  `create_token`. Its create finds the same failed object, and the apply fails
  the same way each time. Remove `create_before_destroy`, and the next apply
  deletes the object first.
- A later change to an object in state failed. The object isn't replaced. If
  Terraform sent a `security_groups` change and state recorded it, the next plan
  sends it again. Otherwise the apply fails with the platform's reason.
- A network, subnet, VPC peering, or instance group in state is failed, for
  example right after an import. The plan warns and lists an update of `state`.
  If the object is still failed when the apply reads it, the apply sends nothing
  and fails. `terraform destroy` works. A change that the platform accepts for a
  failed network or instance group, such as a new `display_name`, is still sent
  and recorded, but that apply fails too.

What the platform shows depends on the resource. For a cluster it's the stages
of the last operation, which the platform keeps for a limited time. Once they're
gone, it's a last operation that began when the cluster was created. For a file
store the `failed` state is enough, and for a subnet it's the missing `cidr`.
For an instance group it takes the operation that state recorded for its
create. A network, security group, or VPC peering shows nothing, so one that
this state doesn't hold is never replaced by itself.

`on_failed = "keep"` on a cluster records a failed cluster of an earlier run as
it is. To record a failed cluster only before teardown, use the
[import guide's adopt-only flow](import.md#recover-a-cluster-after-a-lost-runner).

`terraform untaint` clears Terraform's taint only. It doesn't stop a replacement
that the provider plans because the create failed:

- For a cluster, set `on_failed = "keep"` first, then untaint it, and check the
  plan. See [Keep a failed cluster](import.md#keep-a-failed-cluster).
- A subnet, file store, or instance group whose create provably failed is
  replaced by the next apply, also without a taint. There's no setting that
  keeps it.
- A failed network, security group, or VPC peering stays after an untaint.

### When a failed create left a cluster that may be in use

A create can end in an error although the cluster is or was `active`. It
failed after it was ready, a later read of it failed, it finished after the
platform had reported a failure, or another operation, such as a security group
change, made it `active`. Terraform marks the row tainted, and `doubtful_create`
has the cluster's UID.

The next plan still shows a replacement and warns that the cluster may be in
use. Its apply deletes nothing. It ends in an error and keeps the row. Do one of
these:

- To keep the cluster, set `on_failed = "keep"`, run
  `terraform untaint '<address>'`, and apply again. Leave `on_failed = "keep"`
  set for as long as the cluster is `failed`.
- To delete it and create a new one, set `allow_replace = true` and apply again.
  Then remove `allow_replace`.

`terraform destroy` deletes the cluster without either step. So does an apply
after you remove the resource from the configuration or change its `for_each`
key without a `moved` block.

The next update in place clears `doubtful_create`. Until then an apply after
`terraform taint` ends in the same error.

If the configuration also has a new `id`, the plan doesn't warn. The apply ends
in the same error before it creates anything. To keep the cluster, set `id` back
first.

With `create_before_destroy`, the create comes first:

- With the same `id`, it finds the same cluster. It takes the cluster over if
  it's `active`, and nothing is deleted. To replace the cluster, remove
  `create_before_destroy` first.
- With a new `id`, the apply creates the new cluster, keeps the old one and ends
  in the error "may be in use, and the next apply deletes it". The next apply deletes the old
  cluster without repeating that error. To keep it, follow the recovery steps
  in the error before applying again.

If the last apply saved the cluster as `failed` and it recovered since, an apply
with `-refresh=false` ends in the error "isn't `failed` any more". Plan again
without `-refresh=false`. For a cluster whose create failed under v0.1.0, that
error is "This resource needs a refresh before it's replaced".

Two cases aren't covered. With `create_before_destroy`, the same `id` and a
cluster that isn't `active`, the apply fails and leaves two rows for the cluster,
and only one of them has `doubtful_create`. A later apply that replaces the
cluster can then delete it. The error says "may be in use, and the next apply can
delete it" and how to keep the cluster. And a cluster that this state never saw
`active` counts as a failed create, unless the platform shows that its create
finished. The next apply replaces it.

### When a replacement needs a name that's taken

Changing `id` replaces the object. If the plan knows the new `id` and another
object already has it, the plan warns. The apply then fails before it deletes
anything, and your object and its row stay. It goes on only if `create_token`
or `adopt_uid` shows that the other object is yours too.

If the object with the new ID is yours, it must match the configuration before
the old object is deleted. If it can't be taken over as it is, for example a
file store with another `share_type`, the apply names the reason and keeps the
old object. The same goes for an object that's still changing, that can't be
read, or that changed after the plan. Plan again once it's ready.

The warning doesn't stop `terraform destroy` while the changed `id` is in the
configuration.

### When a VPC peering already exists

The platform allows one peering from a VPC to the same `remote_vpc`. The plan
lists the peerings under `vpc` and warns if one already has that direction, also
under another `id`. The message gives the `id` line first, and the `adopt_uid`
line that takes the peering over if no other address, configuration, or workspace
manages it. The plan can't check whether another VPC already uses the same `id`,
because the API has no project-wide peering list, so apply then fails with a
conflict.

### Recover an interrupted instance group replacement

If the runner stops during a replacement, the platform can create the new group
before Terraform saves its UID. The old and new groups can have the same ID.
The next apply then says that the group already exists.

Check the region, project, and UID against the replacement operation, and
confirm that no other workspace manages the group. If you can't tell, stop
before you change anything. If the group is yours, add the `adopt_uid` line from
the message and apply. If the address still appears in state with another UID,
the next refresh drops that row first.

### When a tainted object is kept

An object with `create_before_destroy` and an unchanged `create_token` isn't
replaced, whether it's tainted or you use `-replace`. The replacement is created first, finds the object by its token
and takes it over. Nothing is deleted, the taint is gone, and the apply exits 0
with the warning "The replacement adopted the same object".

To get a new object, do one of these before you apply:

- If the ID comes from `create_token`, set a new token.
- If you set `id`, set a new `id` and a new token. With a new token alone, the
  apply fails with "already exists" and sends nothing, because the old object
  still has the name.
- Remove `create_before_destroy`. The apply then deletes the tainted object and
  creates a new one, also under the same ID and token.

Terraform calls the old copy deposed until it's gone from state. If a run stops
between the two halves, both copies stay in state. See
[a stopped `create_before_destroy` replacement](known-limitations.md#a-create_before_destroy-replacement-that-was-stopped)
before you apply again.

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

The platform can change a file store's capacity in place. A store's share
type determines which class of storage the platform provisions at creation.
Changing the share type therefore requires replacement.
By default, replacement deletes the old store and its data before creating an empty one.
The `lifecycle` block's `create_before_destroy = true` setting reverses that
order when the replacement has a distinct destination ID.
If the ID is derived from `create_token`, that takes a fresh token. See [replacing a derived
ID](known-limitations.md#replacing-a-derived-id-with-refresh-skipped).

By default, the provider blocks replacements it marks for a file store at
plan time to protect stored data. Setting `allow_replace = true` lets an apply
replace the store. The `lifecycle` block's `replace_triggered_by` setting and
Terraform's `-replace` option bypass the `allow_replace` guard independently
of provider-marked attribute changes. The
[`k0rdent_file_store` reference](../resources/file_store.md) lists the changes
that require replacement and the limits on changing scope.
