# Known limitations

Read this before your first large configuration. It covers:

- where a plan can't tell you exactly what the apply will do
- how the provider handles rate limits and errors
- what you still have to hardcode, and what can't be managed at all

## Where the plan can't predict the outcome

There are seven.

### 1. A cluster type reference may be resolved to a different string

`cluster_type` accepts an unversioned reference, and the platform pins it to
a version. The pinned one is in `cluster_type_resolved`, so there's no
perpetual diff, but the plan can't tell you which version you'll get. Pin the
version when it matters.

The reference can be a full URL or a path. Both are accepted.

### 2. A network's automatic VLAN id is chosen during the apply

With `evpn.vlan_id = "auto"`, the platform picks the VLAN. The plan shows
`"auto"`. API v1.3.0 reports the VLAN back as `"auto"`, as it was asked for,
and not the id it chose, so `vlan_id_resolved` stays null there. A platform
that reports the chosen id fills it in after the apply.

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

### 5. Changing an instance group's pools can replace the group

The API can only grow an instance group's pool. Growing one updates in place.
Shrinking one, or adding or removing a pool, replaces the whole group. The
plan says `# forced replacement`, but not why.

### 6. A file store's capacity isn't a hard limit

`capacity_gib` can only grow, and the plan refuses a shrink. But storage
can use more than the capacity, and the API doesn't report how much a store
holds.

### 7. Default timeouts are estimates

Every resource that waits has a `timeouts` block with a default. Hardware
build and teardown times vary, so set the block yourself where it matters.

## Behaviour under load

**Rate limits.** The platform answers 429 when you send too many requests.
The provider retries up to six times, on every request, including the token
request.

- With a `Retry-After` header, it waits at least that long, plus up to a
  second. If that would go past the operation's deadline, or past five
  minutes when there's none, it fails at once and says how long the platform
  asked it to wait.
- Without one, it waits a random time, up to 1 second at first and doubling
  each attempt up to 30 seconds. After the last attempt it reports the
  platform's reason.

The token request has a limit of its own. Terraform starts the provider once
for each provider block, aliases included, and each one that calls the
platform asks for one access token and reuses it until shortly before it
expires. A `terraform plan` takes up to one token per provider block, and so
does an `apply` with nothing to change. An `apply` that changes something, or
a `destroy`, takes up to two per provider block, because Terraform starts the
provider again to make the change. A run that outlasts its token takes
another. By default the platform gives a
credential 10 tokens a minute, and a refused request counts too, so runs that
use one credential and start in the same minute share those 10. Start them
further apart, or give pipelines that run at the same time credentials of
their own. A 429 on the token request says which limit it met, the
credential's or the gateway's for one client address, and how long the
platform asked to wait if it named a wait.

A 503 is retried the same way on a GET, PUT or DELETE, and on the few creates
and updates where the platform says a 503 changed nothing. The one you'll
meet is a VPC peering create while its VPC is busy.

A 502 or 504, or a connection that drops before an answer, is retried on a
GET, PUT or DELETE only. A refused connection is reported at once: nothing is
listening at `endpoint`.

A cluster is the exception, because its update and delete go by name and a
cluster made under the same name since could get the resend. Its update or
delete is sent again only after a read finds the same UID. After a 502, a 504
or a dropped connection, a destroy reads the cluster: gone or `deleting`
means the delete landed, and still `active` or `failed` under the same UID
means it didn't, so the delete goes again, up to three times in all. An
update asks for a new plan. A cluster's scale, upgrade or cancel isn't
resent after a 503, which there can mean it was acted on.

A resent DELETE can get a 409 if the first one already worked. So a destroy
that gets a 409 reads the resource first. If it's `deleting` or gone, the
destroy waits for it. Otherwise the 409 is reported. The security group and
the file store answer a repeated delete with 204.

Nothing else is retried. A 401, a 409 during a change, a 500, and any other
5xx on a create are reported at once.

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
about it. It's a Terraform bug, fixed in 1.16.5
([hashicorp/terraform#39287](https://github.com/hashicorp/terraform/pull/39287)).
Use 1.16.5 or later, or OpenTofu, which doesn't have it.

If it already happened, [import](guides/import.md) each resource the run
created, then keep it or destroy it.

## A run killed during a create

A run killed after it sends a create and before the create returns, such as
by `kill -9` or a lost CI runner, saves nothing to state. The object stays on
the platform.

- With `id` set, the next apply fails with "already exists" and gives the
  `terraform import` that takes the object back.
- With `id` left out, the next apply generates another id and creates a
  second object. The first has a `tf-` id other than the one
  `terraform state show` gives, and this resource's display name if it sets
  one. A data source such as `k0rdent_security_groups` lists them.
  [Import](guides/import.md) it to keep it or destroy it.

## A refused plan stops `terraform destroy` too

`terraform destroy` plans as if applying before it plans the delete, so a
refusal in that plan stops the destroy as well. These refusals happen at plan
on purpose: a replacement deletes the old object before it makes the new one,
so a refusal at apply would come after the delete.

- A change that replaces a cluster, instance group, file store, subnet,
  network or project, without `allow_replace = true`
- A smaller `capacity_gib` on a file store
- A `region` that isn't the project's
- An empty `security_groups` on a `k0rdent_vpc_security_groups` whose VPC has
  no default security group
- A network, subnet or security group whose `id` names one the platform made
  for a cluster, when this state doesn't hold it
- A changed cluster whose platform object has no provider create token, when
  its replacement doesn't set `allow_replace = true`
- A changed `cluster_type` that names another region

Set the configuration back to what's applied, or run
`terraform destroy -refresh=false`, which destroys from state as it is.

A changed `cluster_type` that isn't a valid ClusterType reference also refuses
the plan. Restore a valid reference or remove the resource block before running
`terraform destroy -refresh=false`, which doesn't bypass configuration
validation. `terraform state rm` also removes the cluster from state, but
leaves it running on the platform.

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
[`k0rdent_vpc`](data-sources/vpc.md) for the values a held read returns.

## Values you still have to hardcode

Some values can't be read with a tenant credential, so a configuration has to
write them as literals. The
[hardcoded values guide](guides/hardcoded-values.md) lists each one and what
has to change to remove it. In short:

- the hardware, GPU model and image behind a cluster type's machine types
- the fabric partitions a network names
- the organization for a first project, when using an API key
- zones, which no attribute takes

## What can't be managed at all

- **Network access to the Kubernetes API endpoint.** The API has no allowlist
  or source ranges.
- **VPCs.** The platform creates them from the cluster type. The provider
  reads them.
- **Service accounts, their keys, and the roles they hold.** The platform
  lets only a signed-in person create, change or delete them, and the
  provider signs in as a service account or with an API key. The
  `k0rdent_service_accounts` and `k0rdent_service_account_credentials` data
  sources can read them.
- **Node pools on their own.** A cluster's pools come from its cluster type.
  You can change a pool's size and metadata only.
- **Node labels and taints.** They're set in the cluster type by its
  operator. A cluster's `tags` don't reach the nodes.
- **The Kubernetes version, directly.** It comes from the cluster type
  version, and `kubernetes_version` is read-only.
  - Pinning `cluster_type` to a later version upgrades the cluster in place,
    one version per step.
  - An earlier version plans with a warning and fails the apply before it
    changes the cluster, since upgrades only go forward. So does any other
    version change the cluster can't take. `terraform destroy` still works.
  - A cluster left `failed` by an upgrade has to be fixed on the platform
    before it can be upgraded again.
