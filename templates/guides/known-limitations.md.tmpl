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

### 3. An id you leave out is generated during the apply

On a resource where `id` is optional, leaving it out makes the provider
generate one during the apply: `tf-` and 16 hex digits. The plan shows it as
known after apply.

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
`allow_replace = true`. Naming a pool the group lacks fails the plan.

### 6. A file store's capacity isn't a hard limit

`capacity_gib` can only grow, and the plan refuses a shrink. But storage
can use more than the capacity, and the API doesn't report how much a store
holds.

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
| `k0rdent_vpc_peering` | This side's lifecycle state and resolved VPC endpoints. Use a platform receipt to verify connectivity across the peering. |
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

For ordinary GET, HEAD, PUT and DELETE requests the provider can retry a
502, 503, 504 or dropped connection. It reports a refused connection at
once. It retries a token request the same way, since a second one changes
nothing on the platform. It also retries a token request that gets no answer
within 30 seconds or a success answer that isn't complete JSON. It reports a
refused credential at once. It retries a 503 on other writes only when the API guarantees that
nothing changed, as for a VPC peering create while its VPC is busy. It
doesn't resend a cluster scale, upgrade or cancellation after a 503.

Across resources, the provider checks the live object's identity and ownership
before writes to an existing object and before retrying them. If a create
loses its reply, the provider can look up the requested ID. A matching name
alone doesn't prove ownership.

Some 409 conflicts clear while the provider waits.

- A cluster or instance group create can retry `CONFLICT_VERSION` after
  checking that the ID is still free. Busy operations can also delay a
  scale, a file store update or a networking change while the resource
  or a dependency settles.
- After a DELETE returns 409, the provider checks whether the object is
  gone or already deleting. It can wait out a busy operation and retry
  the delete. If the next read shows an active object with no reason
  to retry, it reports the original refusal.
- A file store destroy can retry detaching consumers while the store is
  busy. If deletion returns `CONFLICT_IN_USE` while the detach settles,
  the provider retries when the store is active and has no consumer grants.

**Response size.** The provider reads up to 32 MiB per platform API
response, measured after HTTP decompression. If a response is too large, the
error names the operation. Individual credential downloads can have a smaller
limit.

**Plan and refresh time.** See [performance](performance.md). The supported
limit is 1,000 resources in one configuration.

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

If it already happened, [import](import.md) each resource the run
created, then keep it or destroy it.

## A run killed during a create

A run killed after the platform accepts a create and before Terraform saves
state leaves the object on the platform.

- A killed run can also leave a local `terraform.tfstate` empty, so the next plan
  creates every object again and a destroy finds nothing to destroy. If that
  file is 0 bytes, copy `terraform.tfstate.backup` over it before you run
  anything else, then plan and [import](import.md) any object the backup misses.
  A first apply leaves no backup, so import every object it created.
- With `id` set and no durable `create_token`, the next apply can fail with
  "already exists" and give an import command when it identifies a candidate.
  A new random token can also fail proof and produce that advice.
- A cluster, network, or security group can recover without import when the
  retry uses its original `create_token`, scope and parent. The provider checks the returned UID consistently across reads. A token alone cannot prove the original UID after state loss. Applicable claim
  checks must pass too. Clusters need their original explicit ID. Networks and
  security groups can recover explicit or derived IDs. Restore changed create-only settings before
  retrying.
  See [Recover a create after a lost runner](import.md#recover-a-create-after-a-lost-runner).
- Subnets, VPC peerings, file stores, and projects require import after an
  interrupted create leaves an object. The provider finds the same derived
  ID when given the same token and scope, then gives its import command
  without writing state. Subnet and VPC peering tags cannot be updated, and
  file stores and projects have no tag field. Recovery of a generated ID requires a retained, verifiable row.
- A replacement of an object with a derived ID needs a new `create_token`,
  for example by adding a revision. This applies to both create-before-destroy
  and destroy-first replacement. For a tainted object, the plan warns and the
  apply stops before it deletes or creates anything. The exception is a saved
  `create_before_destroy` plan for a network or security group, where the
  apply keeps the object and takes it over again. For an untainted object, the
  plan is refused. `terraform destroy` works on a tainted object as it is. If a
  destroy reports the refusal for an untainted one, restore the previous
  configuration or add `-refresh=false`.
- Two states that reuse a token for the same kind and scope can derive the
  same ID. With clusters, networks, and security groups, a second state can
  present the same token the provider would see after a lost runner.
  Terraform gives the provider no state identifier. A regular claim transfers
  the receipt before returning success, so a copy holding the previous receipt then loses permission to delete
  the object. Give each object a unique token across all workspaces.
- A `create_token` links a retry to its first create. The platform shows a
  cluster, network, or security group's create-token tag on reads. Subnets,
  VPC peerings, file stores, and projects carry no tag, so they show the ID
  derived from the token instead. Use a new token for each new object,
  including after a destroy. An adoption can only
  check settings the platform returns. For example, the API does not return
  a cluster's create-only API-server audit policy.
- With both `id` and `create_token` left out, the next apply can duplicate the object,
  though a same-direction peering can conflict instead. The first has a `tf-` id other than the one
  `terraform state show` gives, and this resource's display name if it sets
  one. A data source such as `k0rdent_security_groups` lists them.
  [Import](import.md) it to keep it or destroy it.
- A create stops if an active webhook has the same URL and event types.
  Terraform sends creates without the replaced subscription ID. For a
  `create_before_destroy` replacement, remove that setting and expect a brief
  delivery pause, or change `url` to overlap both subscriptions. Import a
  match only after confirming it belongs to this configuration and is outside
  Terraform state.

## Replacing a derived ID with refresh skipped

Keep refresh enabled and change `create_token` when you intend to replace a
resource whose ID the provider derives from that token.

Subnets, VPC peerings, file stores, and projects refuse to adopt the existing
object when a replacement reuses its ID. Clusters, networks, and security
groups can store a provider-managed receipt on the object. A regular claim transfers
its receipt before returning success, so cleanup with the previous receipt leaves the object
in place. A legacy pending receipt rotation can require another apply. Older objects that have no receipt can
still be deleted normally.

## A refused plan stops `terraform destroy` too

`terraform destroy` plans as if applying before it plans the delete, so a
refusal in that plan stops the destroy as well. These refusals happen at plan
on purpose: a replacement deletes the old object before it makes the new one,
so a refusal at apply would come after the delete.

- A change that replaces a cluster, instance group, file store, subnet,
  network or project, without `allow_replace = true`
- A smaller `capacity_gib` on a file store
- A new `url` or `event_types` on a webhook subscription whose configuration
  has no `secret_wo`
- A `region` that isn't the project's
- A new address that reuses the `create_token` of an object the same provider
  configuration already read from state
- A cluster, network or security group that sets `create_token` and whose
  configured `id` another address in the same region and project already uses,
  in state or in the same plan. With two provider configurations, or an `id`
  unknown until apply, the apply refuses the create instead. A saved plan
  can miss that case, and so can `-target`
- A replacement of an untainted object whose ID comes from its unchanged
  `create_token`
- An empty `security_groups` on a `k0rdent_vpc_security_groups` whose VPC has
  no default security group
- A network, subnet or security group whose `id` names one the platform made
  for a cluster, when this state doesn't hold it
- A planned cluster create, including replacement of a tainted import, when
  the ID is taken, the live cluster has no create token and the configuration
  sets neither `create_token` nor `allow_replace = true`

For a taken cluster ID, compare the live UID with the UID in state and
confirm this workspace owns the cluster before you untaint it or skip
refresh. If they match and the row is tainted, run
`terraform untaint <address>` and review `terraform plan -destroy`.
If the UIDs differ or ownership is unclear, stop and resolve ownership first.

For the other refusals, set the configuration back to what's applied, or run
`terraform destroy -refresh=false`, which destroys from state as it is.

A cluster's `cluster_type` version change is made in place, so its refusal
waits for the apply and doesn't stop a destroy.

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
  - On deployments that implement `upgradeCluster`, pinning `cluster_type` to
    a later version upgrades the cluster in place, one version per step.
    [ClusterType upgrades](cluster-type-upgrades.md)
  - An earlier version plans with a warning and fails the apply before it
    changes the cluster, since upgrades only go forward. So does any other
    version change the cluster can't take. `terraform destroy` still works.
  - A cluster left `failed` by an upgrade has to be fixed on the platform
    before it can be upgraded again.
