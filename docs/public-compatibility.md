# Compatibility and upgrades

What stays stable between versions, and how to migrate when something
changes.

## Deprecation policy

Anything the provider retires (a resource, data source, ephemeral resource,
list resource, action or attribute) is deprecated first, and keeps working
until the next major version.

- It warns on every validate and plan that uses it. The warning names
  what replaces it and the version that removes it, for example "Use
  `network_id` instead. `vpc_id` is removed in v1.0.0." The registry page
  marks it Deprecated.
- It's announced under NOTES in [`CHANGELOG.md`](../CHANGELOG.md).
- It keeps working until the next major version. Below 1.0, that's
  1.0.0.
- Its removal is a breaking change, listed under BREAKING CHANGES, with
  the migration on this page.

When the platform removes an operation or field, the provider can't keep it
working. That goes under BREAKING CHANGES in the next release, with a
migration here.

## Current deprecations

### Kubeconfig metadata

The `k0rdent_cluster_kubeconfig` data source stops working when the platform
moves to API 1.4, which removes kubeconfig records. It's removed from the
provider in v1.0.0.

- Move to `raw` on the `k0rdent_cluster_kubeconfig` ephemeral resource now for
  the kubeconfig.
- For readiness, use `state` on the `k0rdent_kubernetes_cluster` resource or
  data source. `active` means settled and usable.

There are no replacements for the data source's `id`, `issued_for`, `status`
or `available` attributes because the platform is removing the underlying
records.

## State upgrades

When a new version changes how a resource is stored in state, the provider
upgrades the state the first time Terraform reads it. There's nothing to run.

**You can't go back afterwards.** An older provider can't read the upgraded
state, and Terraform stops with "Resource instance managed by newer provider
version". To keep that option, save the state before upgrading:

```sh
terraform state pull > before-upgrade.tfstate
```

To go back, pin the older provider and restore the copy. `-force` is needed
because Terraform refuses to push an older state. Anything the newer provider
recorded since is lost.

```sh
terraform state push -force before-upgrade.tfstate
```

Attributes added in a new version read as null until the first refresh.

`k0rdent_kubernetes_cluster` has an optional write-only `create_token` for
recovering an interrupted create. A fresh create plan shows
`+ create_token = (write-only attribute)` even when configuration omits it.
Plans for existing state don't change. The attribute needs Terraform or
OpenTofu 1.11 or later.

## Import

Every resource imports by its id, or by parent and id for a subnet or a
peering:

```sh
terraform import k0rdent_kubernetes_cluster.example cluster-id
```

- On Terraform 1.12 and later, an `import` block can name the parts with
  `identity` instead.
- A `region/project/id` form imports from outside the provider's region and
  project. The resource block then has to set the same `region` and
  `project`, or the next plan replaces it.

The import id forms and the identity attributes are part of the stable
interface.

## Terraform and cluster types

- The [support matrix](support-matrix.md) lists the Terraform and OpenTofu
  versions CI tests.
- An unversioned `cluster_type` stays as written, and the version the
  platform picked is in `cluster_type_resolved`.
- Naming a different cluster type replaces the cluster.
- Naming a later `available` version of the same cluster type upgrades it in
  place, one version per step.
- Naming an earlier version plans with a warning and fails the apply, sending
  nothing, since upgrades only go forward.

## Migrations

### Projects locked to a region

Every project now belongs to one region, set when it's created.
`k0rdent_project` takes `region`:

```hcl
resource "k0rdent_project" "production" {
  organization_id = "org-ml-platform"
  region          = "us-texas-1" # leave out to use the provider's region
}
```

- A new project needs a region, on the resource or the provider. It has
  to be one listed in `project_region_ids` of the `k0rdent_regions` data
  source.
- Changing the region replaces the project. The provider asks for
  `allow_replace = true` first, and the platform refuses to delete a project
  that still has clusters.
- An existing project needs no change if its configuration leaves
  `region` out. The first refresh reads its region. A project made before
  regions existed has none, and setting `region` on it fails the plan.
  The holdings check uses the project's own region. For a legacy project with
  no region, it checks every region that can hold projects instead of using the
  provider region. By default, destroy deletes the project when all of those
  checks find no holdings. It refuses the delete if anything remains or cannot
  be checked. `delete_nonempty_projects = true` is the explicit override that
  allows deletion after the checks, including when the inventory is unavailable.
- Regional resources must be in their project's region. The platform
  refuses anything else with `409 PROJECT_REGION_MISMATCH`, and the provider
  catches it at plan where it can.
- `global` works as a region where the platform hosts projects in it.

### Destroying a project that still holds objects

A destroy of a `k0rdent_project` that still holds clusters, instance groups,
networks, security groups or file stores now fails, naming each one, and
doesn't delete the project. v0.1.0 named them in a warning and deleted it.
Deleting a project doesn't delete what it holds: the API keeps the objects
under the project's id, a project made again with that id gets them back, and
their quota isn't freed.

- A configuration that destroys only what it made needs no change when
  resource references or `depends_on` put its objects before the project in
  Terraform's graph. Objects already being deleted aren't counted. Missing
  graph dependencies can leave objects for the provider's refusal to name.
- The platform's own objects never stop the destroy. A VPC, its default
  security group and a cluster's own network go with their cluster or
  instance group. One whose owner is gone is given up to 3 minutes to go, as
  the platform may still be removing it, and is named in a warning if it's
  still there, since the tenant API can't delete it.
- Objects made elsewhere stop the destroy. Delete them, or import them
  into a configuration and destroy them there, then destroy again.
- To delete the project anyway, as v0.1.0 did, set it in the provider
  block. It's read when the destroy runs, so no apply is needed first:

```hcl
provider "k0rdent" {
  delete_nonempty_projects = true
}
```

`K0RDENT_DELETE_NONEMPTY_PROJECTS=true` does the same without editing the
configuration.

### Quota read reshaped

`limits`, `used` and `remaining` are gone from `k0rdent_tenant_quota`. Each
limit is now an entry in `dimensions`:

```hcl
locals {
  # Before
  requested_nodes = min(8, data.k0rdent_tenant_quota.org.remaining["node_count"])
}
```

```hcl
locals {
  # After. headroom is null when nothing limits the dimension, so coalesce()
  # falls back to 8.
  requested_nodes = min(8, coalesce(data.k0rdent_tenant_quota.org.dimensions["node_count"].headroom, 8))
}
```

Usage is in `dimensions["<name>"].scopes[*].used`, and is null when the
platform doesn't enforce that dimension.

### Kubeconfig body moved to the ephemeral resource

`download` and `raw` are gone from the `k0rdent_cluster_kubeconfig` data
source, because they saved a working credential in state. Read the body from
the ephemeral resource instead, which is never saved:

```hcl
ephemeral "k0rdent_cluster_kubeconfig" "training" {
  cluster_id = k0rdent_kubernetes_cluster.training.id
}
```

### Provider renamed from `k0rdentai`

Pre-release builds used `k0rdentai_kubernetes_cluster` and
`k0rdentai_instance_group`, installed as `retrospct/k0rdentai`.
`terraform state mv` can't move between the names. Do this instead.

First, move the state to this provider:

```sh
terraform state replace-provider registry.terraform.io/retrospct/k0rdentai registry.terraform.io/k0rdent/k0rdent
```

Then rename each resource block, and add a `moved` block for it:

```hcl
moved {
  from = k0rdentai_kubernetes_cluster.example
  to   = k0rdent_kubernetes_cluster.example
}
```

The next plan shows each resource as moved, with an in-place update for
`region` and `project`. If the state is lost, import the resource by its id
with the right region and project set.
