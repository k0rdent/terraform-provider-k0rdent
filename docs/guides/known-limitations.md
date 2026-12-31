---
page_title: "Known limitations"
subcategory: "Reference"
description: |-
  Review plan, apply and recovery limitations before deploying.
---

# Known limitations

Read this before your first large configuration. It covers:

- where a plan can't tell you exactly what the apply will do
- how the provider handles rate limits and errors
- what you still have to hardcode, and what can't be managed at all

## Where the plan can't predict the outcome

There are eight.

### 1. A cluster type reference may be resolved to a different string

`cluster_type` accepts an unversioned reference, and the platform pins it to
a version. The pinned one is in `cluster_type_resolved`, so there's no
perpetual diff, but the plan can't tell you which version you'll get. Pin the
version when it matters.

The reference can be a full URL or a path. Both are accepted.

### 2. A network's automatic VLAN id is chosen during the apply

With `evpn.vlan_id = "auto"`, the platform picks the VLAN. The API reports
the id as configured, so `vlan_id_resolved` reads `"auto"` too, and the id
the platform picked isn't readable through the provider.

### 3. An omitted `id` can remain unknown until apply

On a resource where `id` is optional, the provider derives one from
`create_token` when you leave it out: `tf-` and 16 hex digits. The plan shows
the ID if it knows the token, the region and the project. Otherwise it's known
after apply. With neither `id` nor `create_token`, the provider makes one up
during the apply: `tf-` and 20 hex digits. If the run is killed before it saves
state, no later run finds that object. Look on the platform for such an ID that
no state holds, and [take it over](import.md#recover-a-create-after-a-lost-runner)
or delete it.

A cluster and an instance group always need an `id`.

### 4. The platform fills in a cluster's other node pools

`node_pool` on a cluster only lists the pools you want to change. The
platform creates every pool the cluster type defines, with its default count
for any you don't name. The plan doesn't show those. They appear in state
after the apply, and aren't checked for drift.

To see the pool list before applying, read the cluster type with the
`k0rdent_cluster_type` data source.

Cluster creation on API v1.3.2 returns HTTP 422 if a cluster type's pool
defaults include a key reserved on the pool's machines. The error names the
pool and the label or taint key. Choose a cluster type version with valid pool
defaults, or ask your platform operator to publish a corrected version and
pin it.

### 5. Changing an instance group's pools can replace the group

`node_pool` lists the pools you manage. Removing an entry stops managing
that pool and leaves its hosts in place. When you add an entry for a pool
the group already has, the provider compares the requested size with the
live size. An equal size adopts the pool without a write. Growth scales
the pool in place. Shrinking a pool replaces the whole group and requires
`allow_replace = true`. Adding a pool the existing group lacks warns at plan
and fails at apply for an in-place update. If the same change shrinks a pool
Terraform already manages, the missing pool is an error at plan, including
during destroy planning.

### 6. A file store's capacity isn't a hard limit

Storage can use more than `capacity_gib`, and the API doesn't report how much
a store holds.

You can lower `capacity_gib`. The plan warns, and the apply sends the smaller
size in place. The platform refuses a size below what it measured. If it
hasn't measured how much the store holds, it may accept any smaller size.
Check what the store holds before you apply.

Apply refuses any decrease whose old and new sizes the plan didn't show. This
also applies when taking over a store. Plan again with a refresh and check both
sizes before you apply.

### 7. Default timeouts are estimates

Waiting resources use the [operation timeout defaults](performance.md#operation-timeout-defaults).
Set `timeouts` where your deployment needs a different wait.

### 8. Resuming a create can replace a dependent resource

When Terraform resumes creation of a network, instance group or file
store, the plan can show its `self_link` as known after apply. If you use
that link in `terraform_data.triggers_replace`, Terraform can plan to
replace the dependent resource even if the link ends up unchanged.

Review replacements before you apply. If you only need to track a change
in the resource name within the same project and region, use its `id`.
A replacement can reuse the same ID, so this won't detect every new
object.

## Outcomes first known at apply

The walkthrough plans track **10 managed resource kinds** with values that
depend on the submitted operation or its readback. A plan can still
show configured inputs and intended actions for those resources.

| Resource kind | Examples first known at apply |
| --- | --- |
| `k0rdent_file_store` | Lifecycle state, export locations and consumer status. |
| `k0rdent_instance_group` | Resolved ClusterType, instance group UID and owned VPC. |
| `k0rdent_kubernetes_cluster` | Bound ClusterType and its Kubernetes version for an unpinned create, API endpoint, CA certificate and owned VPC. |
| `k0rdent_network` | Lifecycle state and a platform-assigned EVPN VLAN ID. |
| `k0rdent_project` | Project status and the platform's self link. |
| `k0rdent_security_group` | Lifecycle state, ownership and the reported rule count. |
| `k0rdent_subnet` | Lifecycle state and network settings the platform derives, such as gateway. |
| `k0rdent_vpc_peering` | This side's lifecycle state and resolved VPC endpoints. The hardware release run checks connectivity on its own peering by reading an SSH banner on a private host address from a cluster node. For another peering, test connectivity from one VPC to the other. |
| `k0rdent_vpc_security_groups` | The attachment result and the security groups the VPC reports. |
| `k0rdent_webhook_subscription` | Subscription ID, timestamps and secret version. |

The count comes from the managed resource entries in the walkthrough's
plan fixtures. Reads that depend on these results can also be deferred to
apply. A cluster's reported lifecycle state, authenticated API readiness
and worker Nodes Ready are separate observations.

## Refreshing a rejected access token

When an API operation returns 401 for a token the provider minted, the
provider drops that token and shares a fresh mint across concurrent
requests. If it can resend a read, it does so once, and reports a second
401 to the caller. It reports a write's 401 without resending it.

## Behavior under load

**Rate limits.** The platform answers 429 when you send too many requests.
The provider retries up to six times, on every request, including the token
request. All attempts and waits for one request share its operation
deadline, or a five-minute budget if the operation has no deadline.

- With a `Retry-After` header, it waits at least that long, plus up to a
  second when the extra time fits. If the requested wait exceeds the time
  left, the provider reports how long the platform asked it to wait.
- Without one, it waits a random time, up to 1 second at first and doubling
  each attempt up to 30 seconds. After the last attempt it reports the
  platform's reason.

The token request has a limit of its own. Terraform starts the provider once
for each provider block, aliases included, and each one that calls the
platform asks for one access token and reuses it until shortly before it
expires. A `terraform plan` takes up to one token per provider block, and
so does an `apply` with nothing to change. An `apply` that changes something, or
a `destroy`, takes up to two per provider block, because Terraform starts the
provider again to make the change. A run that outlasts its token takes
another. By default the platform gives a
credential 10 tokens a minute, and a refused request counts too, so runs that
use one credential and start in the same minute share those 10. Start them
further apart, or give pipelines that run at the same time credentials of
their own. A token request's 429 with `Retry-After` gives the wait for the
token service's per-credential limit or, where enabled, its limit on failed
credential checks from one client address. The response is the same for both.
If runs from that address are getting credential refusals, fix the credentials
before retrying. A token 429 without that header is the gateway's own
per-address limit.

On Linux, when the provider can identify a `terraform plan` or `tofu plan`
command, resource and action lookups under each provider block share up to
six minutes to get an access token, including retries. If the endpoint stays
silent, the plan warns that it skipped checks. Check the endpoint and network,
then run `terraform plan` again. An apply uses the usual retries both when
it checks the planned changes again and when it sends them. If it can't
first sign in, it sends no resource changes.

For ordinary GET, HEAD, PUT, and DELETE requests, the provider can retry a
502, 503, 504, or a dropped connection. A destroy keeps trying through such an
outage for about ten minutes, or until its `delete` timeout if that's sooner.
A webhook subscription gets five minutes. Slow answers, and waits that the
platform asks for with `Retry-After`, can make both longer. Once one object has waited that long and no
delete of the same kind of object was answered since, the run's other objects of that kind only
try for one to two minutes each, longer with a `Retry-After`. In that time a cluster's
delete that got a 502, a 504, or no answer goes out seven times. Before that it goes out three
times in any case. Both need a `delete` timeout that allows it.
The provider reports a refused connection at once. It retries a token request
the same way, since a second one changes nothing on the platform. It also retries a token request that gets no answer
within 30 seconds or a success answer that isn't complete JSON. It reports a
refused credential at once. It retries a 503 on other writes only when the API guarantees that
nothing changed, as for a VPC peering create while its VPC is busy. It
doesn't resend a cluster scale, upgrade or cancellation after a 503.

Across resources, the provider reads the live object and checks its UID before
it writes to an existing object, and again before it retries the write. The
API's delete takes no UID. If someone deletes the object and makes another one
under the same `id` between that check and the delete, the delete can remove
the new one. If a create loses its reply, the provider looks up the requested
ID. A matching name alone doesn't prove that the object is yours.

Some 409 conflicts clear while the provider waits.

- A cluster or instance group create can retry `CONFLICT_VERSION` after
  checking that the ID is still free. Busy operations can also delay a
  scale, a file store update or a networking change while the resource
  or a dependency settles.
- After a DELETE returns 409, the provider checks whether the object is
  gone or already deleting. It can wait out a busy operation and retry
  the delete. For a cluster or instance group it also waits, within the
  delete timeout, while the object's credentials or a security group of
  its VPC are changing. If the next read shows an active object with no
  reason to retry, it reports the original refusal.
- A file store destroy can retry detaching consumers while the store is
  busy. If deletion returns `CONFLICT_IN_USE` while the detach settles,
  the provider retries when the store is active and has no consumer grants.

**Response size.** The provider reads up to 32 MiB per platform API
response, measured after HTTP decompression. If a response is too large, the
error names the operation. Individual credential downloads can have a smaller
limit.

**Plan and refresh time.** See [performance](performance.md). The supported
limit is 1,000 resources in one configuration.

## Growing one node pool and shrinking another in one apply

When a scale grows one pool and shrinks another at the same ClusterType
version, the provider grows first. Before sending the shrink, it checks that
the platform reports at least the requested number of nodes in each pool that
was meant to grow. If a pool is still short, the apply stops before sending
the shrink. Run `terraform plan` and `terraform apply` again once the platform
can add the nodes.

The provider checks the platform's node counts. If you need to verify that the
new Kubernetes nodes are Ready, grow the first pool in a separate apply.
Check that its nodes are Ready before applying the shrink.

During a ClusterType upgrade, the provider defers a shrink until after growth
where the version bounds allow it. A step can still require the shrink first.
For example, the next version may lower the maximum for one pool before a
later version raises the maximum for the other.

## Removing a security group and its last attachment

If a cluster or VPC binding used a reference to a security group, the apply
can attempt the group's delete before updating the attachment. The platform
then refuses the delete with `409 CONFLICT_IN_USE`.

Keep the security group in the configuration, remove its attachments and apply.
For example, remove it from the cluster's `security_groups` list. Then
remove the security group and apply again.

## A cluster replaced outside Terraform

If another tool deletes a cluster and creates a new one under the same ID, the
next refresh drops the old cluster from state and warns that the cluster is
another cluster now. The provider sends nothing to the new cluster. A
`terraform destroy` can then report no changes while the new cluster keeps
running, so run `terraform plan` before a destroy and look for the warning.

To remove the new cluster:

1. Check its UID and who owns it.
2. Add a temporary cluster resource block at an address of its own.
3. Run `terraform import '<recovery address>' '<id>'` with the cluster's import ID.
4. Run `terraform destroy -target='<recovery address>'`.
5. Remove the temporary block.

## A list read while objects are deleted

The platform pages its lists of projects, organizations, roles, service
accounts, service account credentials, cluster types, networks, subnets, VPCs,
address pools and security groups by position, and the provider reads each
500 at a time. An object deleted while a list is being read moves every later
object back one place, so the read can miss one. That needs more than 500
objects in the list, and the next read finds it.

## Terraform 1.16.0 to 1.16.4

A ctrl-C during an apply that's creating two or more resources can crash
Terraform 1.16.0 to 1.16.4 and leave the state file empty. What the apply
created stays on the platform, and neither the next apply nor a destroy knows
about it. It's a Terraform bug, fixed in 1.16.5.
Use 1.16.5 or later, or OpenTofu, which doesn't have it.

If it already happened, apply again. Objects with a `create_token` are found
by it. For the others, the apply gives the
[`adopt_uid` line](import.md#recover-a-create-after-a-lost-runner).

## A refresh-only plan that exits 2 without changes

With a data source in the configuration,
`terraform plan -refresh-only -detailed-exitcode` can exit 2 although it prints
"No changes". That's Terraform's behavior, not the provider's. Terraform 1.15.5,
1.16.7 and 1.17.3 do it even in a configuration that has only a
`terraform_remote_state` data source. OpenTofu 1.12.15 and 1.13.13 exit 0 there.

If a pipeline uses this command to find drift, let it read the changes that the
plan lists, and not only the exit code.

## State loss during a `create_token` change

Adding or changing `create_token` on an existing cluster writes the token to the
cluster as the last change of the update. A run that's killed around that write
needs no repair. State holds the cluster's UID, so the next apply and the next
destroy work with the old token and with the new one.

After state loss, recovery by `create_token` requires a match with the live
cluster's tag. If the state file is lost as well as
the run, the cluster can still hold the earlier token. The apply then fails and
says that the create token doesn't match. Apply with the earlier
`create_token`, then change it again. If the cluster had no token of yours,
leave `create_token` out and set
[`adopt_uid`](import.md#recover-a-create-after-a-lost-runner).

On a network, subnet, security group, VPC peering, file store, or project,
adding or changing `create_token` changes nothing on the platform. After a lost
state, such an object is found only by the token it was made with, or by
`adopt_uid`.

## A run killed during a create

A run killed after the platform accepts a create and before Terraform saves
state leaves the object on the platform. The next apply finds it:

- With the original `create_token`, scope, and parent, the apply takes the
  object over and records it.
- Otherwise the apply fails with "already exists" and gives the `adopt_uid`
  line that takes the object over. That's the case for instance groups, for
  webhook subscriptions, for a file store or project with an `id` of its own,
  and for anything without a `create_token`.

[How the provider identifies
objects](apply-lifecycle.md#how-the-provider-identifies-objects)
has the details. These limits are left:

- A killed run can also leave a local `terraform.tfstate` empty, so the next plan
  creates every object again and a destroy finds nothing to destroy. If that
  file is 0 bytes, copy `terraform.tfstate.backup` over it before you run
  anything else, then plan. A first apply leaves no backup. Apply again then,
  or for a teardown use
  [`adopt_only`](import.md#recover-a-cluster-after-a-lost-runner).
- `terraform destroy` without a state can't find anything, because Terraform
  doesn't call the provider for a resource without a row. Record a cluster with
  an `adopt_only` apply first. For the other resources, run a normal apply.
- If a run is killed while it waits for a failed cluster to be deleted during
  replacement, run `terraform apply` again. The apply waits for the earlier
  delete and then creates the replacement. To finish removing the failed
  cluster, run `terraform destroy`.
- If a run is killed while it replaces an object, state can still name the old
  object, or nothing. `terraform destroy` then leaves the new object, and can say
  "No objects need to be destroyed". Run `terraform plan` before the destroy. It
  warns that the object already exists. Take that object over first, with a normal
  apply if the plan says that the create token matches, or else with the
  `adopt_uid` line that it gives.
- The create token and the UID are visible to anyone who can read the object.
  Two states that use one token can both hold the object, and each can delete
  it. Give each object a unique token across all workspaces.
- A takeover can only compare settings the platform returns. For example, the
  API doesn't return a cluster's API-server audit policy.
- If the answer to a create with a `create_token` is lost, and a read then finds
  the object, the provider can't tell which run made it. It records the object
  only when it's ready. `on_create_timeout = "keep"` keeps no row there. The
  next apply finds the object by its token.
- A cluster takeover that lowers a `node_count` needs a plan that shows it. If
  `node_count` is known only during the apply, every apply stops with
  `Provider produced inconsistent final plan` and sends nothing. Give
  `node_count` a value that the plan knows.
- A new or replaced `k0rdent_vpc_security_groups` that names its VPC by a fixed
  ID can stop with `Provider produced inconsistent final plan` if the same apply
  replaces the cluster or instance group that owns the VPC. Terraform sends
  nothing for the binding, so the new VPC doesn't have the configured groups
  yet. Apply again to attach them. To avoid the error, refer to the owner's
  VPC attribute instead of writing out the ID.
- With `create_before_destroy`, a replacement of an object with a derived ID
  needs a new `create_token`. See
  [Replacing a derived ID](#replacing-a-derived-id-with-refresh-skipped).
- The organization can have two active webhooks with the same URL and event
  types. Your server then gets each event from both. The plan warns about a
  match, and a create after a lost state makes a second one. Use
  `adopt_uid` only after confirming that the match belongs to this
  configuration.

## Two addresses for one object

If two addresses in state hold one object, removing either address deletes it
for both. The provider refuses a plan that would lead there, with these
exceptions:

- **Two provider aliases.** A plan can warn that an object already exists at
  the requested ID. During apply, if the create finds that object by
  `create_token` and a plan from the same command shows that another alias
  keeps it, the provider refuses the takeover. A replacement whose destination
  is known checks the same thing before deleting its original object. The
  check uses the runner's private temporary directory. A targeted apply, a
  saved plan applied by another command, or an unavailable shared directory can
  hide the kept row and let both addresses take the same object. If both
  already hold it, a later plan can warn when it sees one address removed and
  the other kept. Applying that plan deletes the object for both addresses. A
  replacement can delete an object that two provider aliases hold. The plan
  warns or is refused when it sees the replacement and the address that stays.
  A targeted destroy can omit the address under the other alias and delete the
  object without a warning.
  A tainted replacement can also hide the old row and delete the object without
  a warning. Give each resource its own `id` and `create_token`. If both
  addresses already hold the object, run `terraform state rm '<address>'` for
  one address first, then give that address its own `id` and `create_token`.
- **Two states.** If two states use the same `create_token` for one `id`, both
  hold the same object, and a destroy or replacement in either state can delete
  it for both. The provider can't tell the second state from a run that recovers
  after its state was lost. The provider warns when it plans to delete or replace
  a cluster with evidence that `create_token` was set, including with `-refresh=false`.
  For a takeover with `adopt_uid` and no `create_token`, with or without
  `adopt_only`, the plan skips the sharing warning if the cluster's
  `terraform-provider-k0rdent/create-token` tag is absent, empty, or consists of
  `v2-` followed by exactly 32 lowercase hexadecimal digits (`0`–`9`, `a`–`f`)
  at takeover. A tag of 32 hexadecimal digits without the prefix triggers the
  warning. v0.1.0 generated these unprefixed tags when it created clusters.
  If a later refresh sees the tag change, the plan warns. With
  `-refresh=false`, the plan uses the last observation saved in state.
  The provider also warns if older state can't tell whether `create_token` was
  set. A replacement the CLI itself plans after taint or with `-replace` can be
  silent.
  Give each state its own `create_token` before its first apply. If two states
  already hold the object, take the block out of one configuration and run
  `terraform state rm '<address>'` there.

  Another state can also import your cluster and set its own `create_token`.
  If your state recorded the configured token it wrote, a destroy or replacement
  plan that sees the other token warns about it. In a destroy-first replacement
  after taint or `-replace`, the apply checks the cluster's live token against
  `create_token` and `owned_create_token_digest`. The second value records the
  token this state accepted or wrote, even when `create_token` was left out.
  A refresh updates `create_token_digest` to show the current tag and keeps
  the ownership digest. With `-refresh=false`, a plan uses the saved observation.
  If the live tag carries a different token, the apply refuses the delete and
  keeps the row. A matching configured token lets a run replace its own cluster
  after an earlier runner was killed. With `create_before_destroy`, the
  provider checks the old row's live token after it creates the replacement.
  Plan with refresh enabled. A plan with `-refresh=false` can miss the tag
  written by the interrupted run. Refresh helps identify the matching token
  when the apply creates multiple clusters with different tokens in the same
  project. A plan to delete that
  row can warn even if it was created without `create_token`. If the check
  refuses the delete, both rows stay in state. Later applies check the old
  row's token again, including the apply of a destroy plan. To leave the old
  cluster with the other deployment, run `terraform state rm '<address>'`.
  If the replacement still exists, run
  `terraform import '<address>' '<replacement-id>'` to manage it again.

  When the provider first confirms a v0.1.0 row during a refresh or update,
  it records the tag in `owned_create_token_digest` if it has the form of a
  generated token and matches any previously saved tag digest.
  Later refreshes keep the ownership digest, so a later claim with a
  different token is caught even if the new token has the same format.
  A claim made before this provider saved any digest can still be missed.
  v0.1.0 saved no digest, and the API gives only the current tag. A token
  another deployment set in the same format as the 32 hexadecimal digits
  v0.1.0 generated looks the same as the original token.
  Verify who owns the cluster before setting `allow_replace = true` to permit
  the replacement. With `create_before_destroy`, this permits the first delete
  when all cluster creates in the apply using this provider configuration opt
  in. A plain destroy of a cluster outside a replacement can still delete the
  cluster for both states.
  To leave it with the other state, remove the resource from the configuration
  and run `terraform state rm '<address>'`.
- **An `id` that's known only during the apply.** The plan can't compare it. If
  the token matches, the second address takes the object over. If both addresses
  stay in the configuration, the next plan says "Two addresses in state hold one
  object". It's a warning if the plan changes neither address, and
  `terraform destroy` then works. Otherwise the plan is refused, and so is a
  plain `terraform destroy`. `terraform destroy -refresh=false` works. The
  message has the steps that keep the object. If you only remove the newer address from the configuration,
  the plan either leaves the object to the address that stays or is refused
  with "This plan would delete an object that this address keeps" if the
  delete missed the kept row and the deleted row has a later takeover mark. Run
  `terraform state rm '<address>'` for the removed address, then apply again.
  `terraform destroy` can be refused the same way.
  `terraform destroy -refresh=false` works.

  When both rows have takeover marks, a later mark on the deleted row only
  triggers this refusal if its timestamp is at or before the current time. A
  future mark shows that the clocks disagree. The plan then warns about a
  delete that missed the kept row. If the plan says "This plan can delete an
  object with two takeover marks" and it
  destroys a different address, applying it will delete the object for both
  addresses. Take the removed address out of the state and plan again. If the
  plan only drops a deposed copy of the same address and updates the current
  copy in place, apply it to recover the stopped replacement.

  A stopped `create_before_destroy` replacement can also get the refusal if
  a fast runner's mark on the deposed copy is now in the past. The plan labels
  the old copy as a deposed object at the same address. Both copies stay in
  state. `terraform state rm` removes both copies, so verify the live object's
  UID and find its import ID in the resource's Import section first. Then back
  up the state, remove the address, and import the live object at that address:

  ```console
  terraform state pull > takeover.tfstate
  terraform state rm '<address>'
  terraform import '<address>' '<import-id>'
  terraform plan
  ```

  If you remove the older address, the provider can't tell that from a stopped
  `create_before_destroy` replacement. The plan can delete the object and only
  warns "This plan can delete an object that another address keeps". If it warns
  "This plan drops the older of two addresses for one object" instead, a saved file
  of that plan sends no delete, but the next plan can. In both cases, run
  `terraform state rm '<address>'` for the older address, which is the one that
  the plan destroys, and plan again. You can also do that before you remove it
  from the configuration.
- **A plan with `-target`.** It can miss the second address. If the address that
  `terraform destroy -target` removes depends on the other one, the plan warns
  "This plan deletes an object that two addresses hold". Otherwise there may be
  no warning.

A rename without a `moved` block is a delete at the old address and a create at
the new one. Terraform runs both at once, and either can come first, even when
both addresses have the same `create_token`:

- **The delete comes first.** This is the usual order. The object is gone, with
  its data and workloads. The apply can still succeed, because the create makes a
  new one. If it had already found the old one, it fails and
  the next apply makes a new one.
- **The takeover comes first.** The provider then never deletes the object for
  the old address. While the new address looks for the object or takes it over,
  the delete waits, for up to its own `delete` timeout, and then drops the old
  row. If the create fails at any time in that apply or the wait runs out, the
  delete fails with "is moving to another address" and keeps its row, so the
  apply fails too.

If the new address names the old object's UID in `adopt_uid` and reaches the
same provider configuration first, a refusal while the provider plans the
create again during apply also stops the delete and keeps the old address in
state. To delete the object after this refusal, restore the configuration the
old address had before the change, remove the new address, and run
`terraform destroy`. A failure before that plan reaches the provider, such as a
failed `precondition`, can still leave the object deleted. The delete can also
go first.

The plan warns that an object already has the ID, if the new `id` is known.
If the plan sees an address being removed or replaced and another address
names the same UID in `adopt_uid`, it warns or refuses the change when the new
ID or scope differs or is known only during apply. The plan needs a known
`adopt_uid` to connect the two addresses.

Don't run the same configuration again after "is moving to another address". The next plan is
refused if it would delete the object. It can also find that the new address has
the object, and then it only drops the old row. The error gives the steps that
keep the object in every case:

- If you renamed the resource and only the old address is in the state, add a
  `moved` block and plan again. Apply only if the plan doesn't destroy or replace
  the object.
- Otherwise run `terraform state rm` for the old address and apply. The new
  address takes the object over with its `create_token` or `adopt_uid`. If the
  addresses of a counted list pass their IDs on, first do that for every address
  whose ID the configuration now gives to another address.

`terraform destroy` plans the configuration first, so it's refused too until you
take one of these steps or remove the new address from the configuration.

Always add a `moved` block from the old address to the new one, and plan again.
If the plan still destroys or replaces an object that you want to keep, don't
apply it. Provider aliases in the same command coordinate through a private
directory under the runner's temporary directory.
When they can share it, the old address waits for a takeover that has started.
If the takeover succeeds, Terraform removes the old state entry and keeps the
object. On Unix, the provider uses only directories with mode `0700`. If it
can't use such a directory or runs in debug mode, a delete can still remove the object during or after takeover. A delete that starts before the
takeover can still remove the object. `moved` works between aliases too.

If both addresses have the object after a stopped move between aliases, take
the old address out of the configuration and run
`terraform state rm '<old address>'` before applying. When only the original
row is in state, use the `moved` block or restore the original resource block
before applying. That apply clears the stopped move from the row so you can
destroy or replace it later. On Linux, if the takeover ended without saving a
row, a plain `terraform destroy` can remove the original object directly.

If a replacement creates its new object first, Terraform can keep the old copy
in state while it waits to delete it. Run `terraform apply` with refresh, without
a saved plan or a target, to finish the replacement. If another address has the
old object, keep its resource block in the configuration for that apply. When
the provider sees that address keeping the object, it removes the old copy
without deleting the object. If the takeover was still running when the delete
stopped and the old copy still stays, add a resource block for the old object
under another provider alias and run `terraform import '<new address>' '<import ID>'`
using the import ID from that resource's documentation. Then run
`terraform apply` so the imported address keeps the object.

```terraform
moved {
  from = k0rdent_kubernetes_cluster.old
  to   = k0rdent_kubernetes_cluster.new
}
```

### A deposed object and an update of the same address

A deposed object is the old copy that a stopped `create_before_destroy`
replacement leaves in the state. If the plan destroys it and updates the same
address in place, the apply only drops the old copy, and the object stays. Two
things in that plan can still replace another resource, so read it first:

- A resource that names this whole address in `replace_triggered_by` is
  replaced, also if only `state`, `status` or `created_at` changes. Name the `id`
  of the address there instead.
- A data source with `depends_on` on this address is read during the apply instead of the plan.
  A resource that takes a value from it can be replaced.

### The plan still destroys the object with a `moved` block

Terraform ignores a `moved` block if the new address already has an entry in the
state. An apply that stopped during the rename can leave an entry without an
object, and `terraform state list` doesn't show it. The plan then still destroys
the object at the old address and creates it at the new one. Don't apply that
plan. If you removed the old address from the configuration, these steps keep
the object:

1. In the new block, keep the `id` of the object. Also keep the `create_token`
   that the old block had. If it had none, set `adopt_uid` to the object's UID.
2. Take the old address out of the state. This doesn't change the object:

   ```shell
   terraform state rm '<old address>'
   ```

3. Plan again. Apply only if the plan doesn't destroy or replace the object:

   ```shell
   terraform plan
   ```

If the old address stays in the configuration, don't follow these steps. Give the
new resource its own `id` and `create_token`, without `adopt_uid`.

In a pipeline, stop when the plan lists a delete you don't expect.

A counted list has the same problem when its elements shift. If you remove the
first ID from a list, each address takes the ID of the next one, and an object
can be deleted and created again. Use `for_each` with the ID as the key.

If addresses exchange their IDs, for example after you reverse a list, the plan
is refused with "This plan exchanges the IDs of existing resources". Nothing is
changed. The message gives the `terraform state mv` steps that exchange the
addresses and keep the objects. While that configuration is in place,
`terraform destroy` is refused too. `terraform destroy -refresh=false` works.
The plan can't see an exchange between two provider aliases, with an ID that's
known only during the apply, or outside a `-target`. With two aliases or a
`-target`, it warns that the object with the new ID already exists. Don't apply
that plan if another address gets the old ID. The steps below exchange them.

Terraform doesn't tell the provider which address a tainted row has. If one of
the rows is tainted, the plan is refused with "This plan may exchange the IDs of
existing resources". That can also happen without an exchange, when you add an
element to the front of a counted list whose first element is tainted. Don't run
`terraform untaint` first, because the next plan could then delete or replace
these objects. Give each address its earlier `id` and `create_token` again, and
put a new element at the end of the list. Terraform still replaces the tainted
object. To keep that one too, run `terraform untaint '<address>'` for it then, and
plan again.

On OpenTofu, a `removed` block with `destroy = false` for one of the rows gives the
same refusal. The message says which objects to move in the state first.

To exchange the objects of two addresses, keep the new configuration and move
the objects in the state, through an address that nothing uses. Then plan again:

    terraform state mv '<address 1>' '<unused address>'
    terraform state mv '<address 2>' '<address 1>'
    terraform state mv '<unused address>' '<address 2>'

Terraform still replaces an object that's tainted. To keep it, also run
`terraform untaint '<address>'` for its new address before you plan again.

With `-refresh=false`, the plan doesn't see the tainted row. If the new ID of a
replaced row already exists, the plan is refused with "This plan may exchange the
IDs of existing resources", and nothing is sent. Plan again without
`-refresh=false`. That plan gives the steps above. `terraform destroy
-refresh=false` doesn't plan the configuration, so it isn't refused.

If every row of the exchange is tainted, the plan isn't refused. Terraform
replaces every tainted object, as it does after the steps above. The provider
can't tell that plan from tainted rows that keep their IDs.

## A `create_before_destroy` replacement that was stopped

With `create_before_destroy` and an unchanged `create_token`, the replacement
takes the same object over. If the run stops before the old copy leaves state,
two rows hold the object. The next plan drops the old copy, and its apply leaves
the object alone. If the old copy is planned before the new row, for example
with `-parallelism=1` or for a subnet that waits for its parent, the plan also
updates `state`, `status` or `created_at` of the new row. This update sends
nothing. It makes Terraform look at the new row again before it drops the old
copy. The plan warns "This plan can delete an object that another address keeps" or
"This plan drops the older of two addresses for one object". Two things to look for:
- The update replaces a resource that names the whole address in
  `replace_triggered_by`. To avoid that, name the `id` of the address there.
- Terraform reads a data source with `depends_on` on the address only during the
  apply, as for any update. The plan can then replace a resource that takes a
  value from it. Check the plan for replacements before you apply it.

Two more cases can follow such a stop:

- `terraform destroy` can fail once and leave the object. Run it again.
- A delete that was planned with `-refresh=false` can fail with "Another address
  may hold the" object, and its row stays. Run the command again without
  `-refresh=false`. For a saved plan, make a new plan.

`terraform state rm` and a `removed` block take the old copy out of the state
together with the new row, and leave the object alone.

## Limits of `adopt_only`

- With `create_before_destroy`, an `adopt_only` apply over a tainted cluster
  needs `create_token` or `adopt_uid`. Without either, it fails and gives the
  `adopt_uid` line. Add the line before you apply again. Without it, the next
  plan shows a delete of the old copy, and that delete can go first and remove
  the cluster.
- With `create_before_destroy`, if an `adopt_only` apply over a tainted cluster
  also changes `id`, `region` or `project` to those of another cluster, that
  apply refuses to delete the old one, but the next apply deletes it. The plan
  warns about that delete, and `-auto-approve` doesn't wait for you to read it.
  To keep the cluster, follow the steps in the error or the warning before you
  apply again: run `terraform state rm '<address>'`, put the values back, and
  add the `adopt_uid` line.
- An `adopt_only` apply over a tainted row removes the row from state and
  records the cluster again. If the run stops in between, the row is gone and
  the cluster is untouched. The warning gives the `adopt_uid` line that takes
  it over.
- `adopt_only` has to be known when Terraform plans.

## Replacement when the new ID is in use

If you change `id` to a name that another object has, the plan warns and the
apply stops [before it deletes anything](apply-lifecycle.md#when-a-replacement-needs-a-name-thats-taken).
By default, a replacement deletes the old object first. Before that delete, the
provider compares the other object with the configuration. These cases remain:

- **The new `id` is known only during the apply.** The provider can't look under
  that name before the delete. The old object is deleted first, and the create can
  still be refused afterwards. The other object isn't touched. The plan warns
  about this. Use an `id` that the plan knows when you replace an object you can't
  lose. You can also set `create_before_destroy` if both objects can exist side by
  side.
- **Something the new object needs is known only during the apply.** Examples are
  an unknown `cluster_type`, `security_groups`, or `address_pool`. Terraform deletes
  the old object before it evaluates these, so a bad value leaves you with neither
  object. The plan warns and names each one. Set `create_before_destroy` with a new
  `id`, or apply what the values come from first. Terraform shows no such warning
  for a tainted object or for `-replace`.
- **The same apply creates something the new object needs.** Examples are a new
  security group, instance group, network, or VPC. If the configuration refers to
  the new one, such as `k0rdent_security_group.new.id`, Terraform creates it only
  after the delete. The delete waits 2 seconds for that create to start, then
  deletes the old object without it. A create that fails later leaves you with
  neither. The same can happen with `-parallelism=1`. If the configuration has the
  ID as text, both can start together. The delete then waits up to 30 seconds for a
  create that has started. If the new one isn't there by then, nothing is deleted
  and you apply again. If you can't lose the old object, apply what the new one
  needs first.
- **`create_token` is ephemeral and changes between the plan and the apply.** The
  provider learns the new token only after the delete, so the create can be
  refused with the old object gone. If the `id` is derived from the token, the
  apply stops with `Provider produced inconsistent final plan`, also after the
  delete. The plan warns when the new `id` comes from another token than the old
  one. Give both steps the same token, or set an `id`.
- **A setting is known only during the apply, or the other object is still
  changing.** The plan warns that it can't compare the two. The apply refuses and
  deletes nothing. Plan again once the object is ready and every setting is known.
- **The platform doesn't answer for something the new object needs.** If a read
  gets a 5xx or no answer, the apply stops and deletes nothing. Apply again once
  the platform answers. If it never does, put the changed arguments back to keep
  the old object, or run `terraform untaint '<address>'` if it's tainted. If the
  object that doesn't answer is in this state too, every plan that refreshes it
  fails. Take it out of the configuration and run
  `terraform state rm '<address>'` for it. That deletes nothing.
- **The other object changed after the plan.** The comparison holds for the object
  as the plan saw it. If a compared setting is different by then, the apply
  refuses, also if the object would still fit. It deletes nothing and asks for a
  new plan.

## State that v0.1.0 left without a UID

v0.2.0 [recovers this state by
itself](upgrade-to-0-2.md#recover-a-missing-uid-after-an-interrupted-v010-change),
except in these cases:

- **An interrupted create in v0.1.0** leaves no state for that resource. The
  next apply says that the object already exists. If the object is yours, add
  the `adopt_uid` line that the message gives.
- **A create without an `id`** left an object whose ID is `tf-` and 16 hex
  digits. The plan of a new network, subnet, security group, file store or
  project warns "A stopped create may have left" one, and gives the `id` and
  `adopt_uid` lines for up to five of them. If one belongs to this resource, set
  both lines and leave `create_token` out. Leave the object alone if this state
  or another one holds it. The provider can't see other states. For file stores and
  projects, it can also name an object whose ID was derived from another
  configuration's `create_token`.
- **A cancelled v0.1.0 run that emptied the state.** With OpenTofu, a run
  stopped by SIGTERM can save a state without the resource. SIGKILL can leave a
  local state file empty with either CLI. The next apply says that the object
  already exists. Restore the previous state, such as
  `terraform.tfstate.backup` or your backend's last version, or add the
  `adopt_uid` line if the object is yours.
- **A file store update with `-refresh=false`** can fail with HTTP 409 and "The
  file store was changed by something else". The stopped change had already
  moved the store to a new revision. Apply again without `-refresh=false`.
- **A tainted or replaced resource with `-refresh=false`** can fail with "This
  resource needs a refresh before it's replaced", because Terraform doesn't tell the provider
  which UID state recorded. Run the command again without `-refresh=false`.
- **A security group whose live rules differ from its saved rules** keeps its
  row without a UID. An apply that would change or delete it stops before sending
  a change. Run `terraform state rm '<address>'`. If you verified the group is
  yours, keep its resource block and run
  `terraform import '<address>' '<region>/<project>/<id>'`. Then plan again or
  run `terraform destroy`. To leave the live group in place, remove its resource
  block after forgetting the row.
- **A row that loses its UID during a v0.1.0 change after a downgrade** can
  point to an object that still holds a v0.2.0 create token. Without the UID,
  the provider refuses to change or delete the object. Verify that you own the
  live object, run `terraform state rm '<address>'`, then [import](import.md) it.

## A run cancelled while the platform is slow to answer

When you cancel a run during a cluster change, the provider gives each read that
records the change 2 seconds. A pipeline often kills a run that takes longer to
stop, and then Terraform saves no state at all. If the platform needs more time
to answer, state doesn't record what the change did.

- After a version upgrade, a scale, or a change to labels or taints, apply
  again. The refresh reads what the platform did, and the plan holds what's
  left. If a step of the upgrade is still running, the apply waits for it and
  goes on to the configured version. Keep the refresh on. With
  `-refresh=false`, the apply can stop and ask for a new plan. A saved plan
  from before the run was killed can't finish an upgrade that stopped between
  two versions either. State doesn't record the step that run started, so the
  apply can't tell it from somebody else's upgrade. It refuses with "Cluster
  binding changed since the plan". Make a new plan and apply that.
- After a `security_groups` change whose answer was lost, apply again too. If
  that change then failed, state can't tell that the groups are what failed, so
  the apply sends nothing and fails. Its error gives the API request that sends
  the groups again. Send it only if you know that the group change is what
  failed. The platform reports a failed cluster `active` after any group change,
  also if its create failed and it was never built. Then wait until the cluster is
  `active`, and plan again.

## Replacing a derived ID with refresh skipped

What a replacement does with an unchanged `create_token` depends on the order.
It's the same with `-replace`, with a changed setting and for a tainted object:

- The default order deletes the object and creates a new one under the same ID.
- With `create_before_destroy`, the object is
  [kept, not replaced](apply-lifecycle.md#when-a-tainted-object-is-kept). This
  also happens with `-refresh=false` and with a saved plan. If a setting changed
  that can't change in place, the apply fails and the object and its row stay.

Change `create_token` to get a new object under another ID.

## A refused plan stops `terraform destroy` too

`terraform destroy` plans as if applying before it plans the delete, so a
refusal in that plan stops the destroy as well. These refusals happen at plan
on purpose: a replacement deletes the old object before it makes the new one,
so a refusal at apply would come after the delete.

- A change that replaces a cluster, instance group, file store, subnet,
  network or project, without `allow_replace = true`
- A replacement of a cluster or instance group with `allow_replace = true`, if
  the new ClusterType doesn't allow the pool counts, labels, or taints, or a new
  SSH user has no keys
- A new `url` or `event_types` on a webhook subscription whose configuration
  has no `secret_wo`
- A `region` that isn't the project's
- A `cluster_type` that names another region
- A new address that reuses the `create_token` of an object the same provider
  configuration already read from state
- A new address whose configured `id` another address in the same region and
  project already uses, in state or in the same plan
- An empty `security_groups` on a `k0rdent_vpc_security_groups` whose VPC has
  no default security group
- Two addresses in state that [hold one object](#two-addresses-for-one-object)
- A change to a network, subnet, or security group that the platform made for a
  cluster
- A new or replaced subnet whose `address_pool` isn't one of the
  [accepted paths](../resources/subnet.md#required), or whose pool can't give
  `prefix_length`. If a subnet in state already holds that pool and size, a
  create plan can warn so that `terraform destroy` can still run. Apply checks
  the size before sending the subnet create request or deleting a subnet it
  must replace. Choose a size the pool gives, or a different pool, then run
  `terraform apply` again.

If the name is in use, the provider issues a warning during planning and still
allows a destroy. With `adopt_only = true` on a cluster, a change that needs
another cluster, such as a different `id`, only warns too. An apply refuses
it.

If two addresses refer to the same object, keep the address that should manage
it and remove the duplicate from state. For the other refusals, set the
configuration back to what's applied, or run
`terraform destroy -refresh=false`, which destroys from state as it is.

A `cluster_type` that isn't a ClusterType reference stops every command,
because Terraform validates the configuration first. `-refresh=false` doesn't
help there. Restore a valid reference, or remove the resource block and then
run the destroy.

A change that's made in place doesn't stop a destroy. The plan warns, and the
apply refuses the whole change before it sends anything for that object. On an
existing cluster or instance group, that covers:

- A pool count the ClusterType doesn't allow, or a pool it doesn't have
- A lower `storage_ceiling_gib`
- Pool labels or taints the cluster can't take, including a reserved key
- A `cluster_type` version the cluster can't move to

The same goes for a cluster whose create failed and for a tainted one, when the
replacement can't use those pool counts, labels, or taints. The apply then
deletes nothing and keeps the row. An instance group whose create failed or whose
row is tainted is also kept when the plan can see that the replacement counts
are out of bounds.

If you force a replacement with `-replace` or `replace_triggered_by`, the plan is
refused when the replacement can't use those pool counts, labels, or taints. The
delete would come before the create fails.

## A VPC read after an interrupted destroy

The platform can release a VPC with its cluster or instance group while the
owner is still being torn down. An interrupted destroy can then leave four
configuration shapes that stop the next plan:

- A `k0rdent_vpc` read whose `id` doesn't come from the owner's `vpc` and has
  no `depends_on` on the owner fails with "No such VPC".
- A value from the held read can fail a required argument, such as
  `one(security_groups)` feeding a security group's `id`.
- A plan with `-refresh=false` doesn't refresh the owner, so it can't establish
  the held read and fails with "No such VPC".
- State from an older provider can already hold `vpc = null` on the owner. An
  ordinary destroy retry then fails with "Missing Configuration for Required
  Attribute" because there's no prior VPC id to hold.

For any of these shapes, `terraform destroy -refresh=false` finishes the
teardown. Taking the read's `id` from the owner's `vpc` avoids the first failure. See
[`k0rdent_vpc`](../data-sources/vpc.md) for the values a held read returns.

## Values you still have to hardcode

Some values can't be read with a tenant credential, so a configuration has to
write them as literals. The
[hardcoded values guide](hardcoded-values.md) lists each one and what
has to change to remove it. In short:

- the hardware, GPU model and image behind a cluster type's machine types
- the fabric partitions a network names
- the organization for a first project, when using an API key
- zones, which no attribute takes

## What can't be managed at all

- Network access to the Kubernetes API endpoint. The pinned API contract
  exposes no tenant field for an endpoint allowlist or source ranges.
- VPCs. The platform creates them from the cluster type. The provider
  reads them.
- Service accounts, their keys, and the roles they hold. The platform
  lets only a signed-in person create, change or delete them, and the
  provider signs in as a service account or with an API key. The
  `k0rdent_service_accounts` and `k0rdent_service_account_credentials` data
  sources can read them.
- Node pools on their own. A cluster's pools come from its cluster type.
  You can resize existing worker pools within their configured bounds, subject
  to the deployment's [scale-from-zero limits](../resources/kubernetes_cluster.md#known-platform-limitations).
  The platform selects which nodes to remove when a pool shrinks.
- Labels and taints on a node. The cluster resource sets each worker pool's
  `labels` and `taints`, the set the platform keeps for the pool's nodes. See
  [Pool labels and taints](worker-pool-metadata.md).
  It reads and writes that set on the platform and never a Node, so Terraform
  can't detect changes on live nodes. A cluster's `tags` don't reach the
  nodes. After scaling or replacing nodes, run
  `kubectl describe node <node-name>` for each affected node. Check that
  the expected labels and persistent taints remain and that temporary
  taints have cleared once initialization finishes.
- The Kubernetes version, directly. It comes from the cluster type
  version, and `kubernetes_version` is read-only.
  - Pinning `cluster_type` to a later version upgrades the cluster in place,
    one version per step.
    [ClusterType upgrades](cluster-type-upgrades.md)
  - An earlier version plans with a warning and fails the apply before it
    changes the cluster, since upgrades only go forward. So does any other
    version change the cluster can't take. `terraform destroy` still works.
  - A cluster left `failed` by an upgrade has to be fixed on the platform
    before it can be upgraded again.
