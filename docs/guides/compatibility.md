---
page_title: "Compatibility and upgrades"
subcategory: "Releases"
description: |-
  Check deprecations and migrate before upgrading the provider or platform.
---

# Compatibility and upgrades

Before upgrading the provider or the platform, check **NOTES** and
**BREAKING CHANGES** in the [release notes](release-notes.md). Match both the
kind and the name to your configuration. A data source and an ephemeral
resource can share a name and have different upgrade paths.

## Deprecation policy

The provider is in initial development (`0.y.z`) under items 4 and 5 of
[Semantic Versioning](https://semver.org/#semantic-versioning-specification-semver).
Before 1.0.0, a minor release may contain breaking changes. Each change
appears under **BREAKING CHANGES** in the release notes and has a migration
in a Registry upgrade guide. See [Upgrade from 0.1 to 0.2](upgrade-to-0-2.md)
for the 0.2 changes.

Set `version = "~> 0.2.0"` in `required_providers` to allow only 0.2.x.
[Terraform version constraints](https://developer.hashicorp.com/terraform/language/expressions/version-constraints#version-constraint-syntax)

### When the provider retires a feature

From 1.0.0 onward, breaking changes come only in a major release after a
deprecation. The deprecation must ship in a released version at least one minor release and
at least 90 days before the major release that removes the feature. When the
provider renames a feature, it supports both names until the next major
release. The old name follows the same notice period.

The registry page marks the feature **Deprecated**. The warning and the
**NOTES** entry name the removal version and explain what to use instead.
Terraform warns on each `validate` and `plan` that uses the deprecated feature.
Review queries and action invocations separately, since a normal plan can
miss them.

| Deprecated kind | What to check before upgrading |
| --- | --- |
| Managed resource | Follow the migration for existing state. Review the plan for unexpected deletes or replacements before applying. |
| Data source | Update the `data` block and every reference to its results, including outputs. |
| Ephemeral resource | Update the `ephemeral` block and the consumers of its values. Keep ephemeral values out of state. |
| List resource | Update the `list` blocks in your `.tfquery.hcl` files and review the results of `terraform query`. |
| Action | Check `action` blocks, `action_trigger` references and scripts that use `-invoke`. |
| Provider setting, attribute or nested block | Update the affected argument or block in each module. For a read-only attribute, update expressions that read it. |

The release that removes the feature lists it under **BREAKING CHANGES**.
The [v1.0.0 upgrade guide](upgrade-to-1-0.md) gives the migration steps
for the next major release.

### What counts as a breaking change

A provider change is breaking if you must edit a previously valid Terraform
configuration to keep an existing deployment working as expected.

- Removing a resource, data source, ephemeral resource, list resource,
  action, provider function, argument, attribute or block.
- Renaming an element and dropping its old name.
- Making an optional argument required, dropping the computed behavior of an
  attribute, tightening validation or changing a default.
- Introducing unexpected plan changes on upgrade.
- Changing the expected behavior of create, update or import.

The provider can add new features, optional arguments or read-only computed
attributes within a major version. It can also accept more values in
validation and fix behavior to match the published documentation.

### When the platform removes an operation or field

A deprecated feature keeps working until the next major version only while
the platform still supports it. If the platform removes an API operation or
field first, even a pinned provider can stop working against that deployment.
Check the API version with your platform operator and migrate before either
upgrade removes support. When the provider adopts the API change, it keeps
the deprecated schema through the scheduled major release and reports an
error with migration steps when the operation can no longer work. The
release that adopts the change lists it under **BREAKING CHANGES** and
updates the upgrade guide.

When an API response includes a valid `Deprecation` or `Sunset` date, the
provider warns once per API operation in the run. The warning says the
platform published a deprecation notice for the named operation and lists
the valid Deprecation and Sunset dates in UTC. It omits response `Link`
headers in Terraform diagnostics and in warnings logged at provider
shutdown. The pinned API specification (v1.3.2) doesn't advertise these
headers.

## Current deprecations

| Deprecated element | Removed in | Replacement |
| --- | --- | --- |
| [`data-source/k0rdent_cluster_kubeconfig`](../data-sources/cluster_kubeconfig.md) | v1.0.0 | Read credentials from the ephemeral resource and readiness from the cluster. |

### Kubeconfig metadata

The [`k0rdent_cluster_kubeconfig` data source](../data-sources/cluster_kubeconfig.md)
has two independent limits.

- **Platform API 1.4** removes kubeconfig records. The data source can no
  longer read them, even with an older provider.
- **Provider v1.0.0** removes the data source from its schema, even if your
  platform still serves those records.

Migrate before the first of those upgrades. The
[`k0rdent_cluster_kubeconfig` ephemeral resource](../ephemeral-resources/cluster_kubeconfig.md)
downloads the credentials. Use its `raw` attribute for the kubeconfig body.
Use a Terraform or OpenTofu version listed in the [support matrix](support-matrix.md#terraform-and-opentofu).
For cluster readiness, read `state` on the `k0rdent_kubernetes_cluster`
resource or data source and check for `active`.

The ephemeral resource can't select a stored record by `id` or report its
`issued_for`, `status` or `available` metadata. These fields have no replacement.
Remove references to them before removing the `data` block.

## Upgrading the provider and platform independently

Ask your platform operator for the deployed API version before upgrading either
product. The deployed API determines which operations are available.

| API behavior | Provider v0.1.0 | Provider v0.2.0 |
| --- | --- | --- |
| The API serves kubeconfig records | The data source reads the records. | The data source reads the records and warns that it is deprecated. |
| The API no longer serves kubeconfig records | The data source fails. | The data source fails with migration instructions on HTTP 404 or 410. |
| The download operation returns credentials | The ephemeral resource downloads them without reading records. | The ephemeral resource downloads them without reading records. |
| A download returns a temporary 404 for an active cluster | The ephemeral resource may read the old records for a failure reason. If the records are unavailable, it can still retry the download. | The ephemeral resource retries the download without reading the old records. |

If you upgrade the platform first, migrate the data source before the
upgrade. Pinning the provider cannot restore records the API no longer
serves. If you upgrade the provider first, use the warning to locate
affected modules while the platform still serves the records.

## Pin and downgrade

Keep a minor-series constraint in `required_providers` and commit
`.terraform.lock.hcl` to keep CI on its selected patch. Set an exact
version when you need to restore a specific earlier patch. Before upgrading, keep a
copy of the configuration, lock file and state. Terraform can upgrade the
stored resource format when it reads state. An older provider can then
refuse to read it. Follow [Pin and downgrade in the v1.0.0 upgrade guide](upgrade-to-1-0.md#pin-and-downgrade)
to reinstall the earlier version and recover compatible state.

Attributes added in a new version read as null until the first refresh.

`k0rdent_kubernetes_cluster` has an optional write-only `create_token` for
recovering an interrupted create. A fresh create plan shows
`+ create_token = (write-only attribute)` even when configuration omits it.
Plans for existing state don't change. The attribute needs Terraform or
OpenTofu 1.11 or later.

### Cluster version pins from v0.1.0

When v0.1.0 refreshed a cluster, it could store the live version in both
`cluster_type` and `cluster_type_resolved`, losing the previous pin. Until the
first apply records the configured pin, a version of the same cluster type
that's older than the live version is treated as drift. The plan warns
**Cluster version advanced outside Terraform**. The apply keeps the live
version, applies other planned edits such as a display name change, and
records the configured pin. Once the pin is recorded, changing it to an
earlier version than the live version fails at apply.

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
- On deployments that implement `upgradeCluster`, a later `available` version
  of the same cluster type upgrades it in place, one version per step.
  [Check deployment support before upgrading](cluster-type-upgrades.md).
- Naming an earlier version normally plans with a warning and fails the
  apply before sending any writes. See
  [cluster version pins from v0.1.0](#cluster-version-pins-from-v010) for the
  first apply after a v0.1.0 refresh.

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
  that still has clusters. API v1.3.2 also refuses deletion until registered
  file stores have been fully removed.
- An existing project needs no change if its configuration leaves
  `region` out. The first refresh reads its region. A project made before
  regions existed has none, and setting `region` on it fails the plan.
  The holdings check uses the project's own region. For a legacy project with
  no region, it checks every region that can hold projects instead of using the
  provider region. By default, destroy deletes the project when all of those
  checks find no holdings. It refuses the delete if anything remains or cannot
  be checked. `delete_nonempty_projects = true` is the explicit override that
  allows the provider to submit deletion even when the inventory is unavailable.
  The API still enforces its deletion requirements.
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
- To submit deletion when the provider finds holdings, set the override in the provider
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
  # After
  requested_nodes = 8
}

check "node_quota" {
  assert {
    # Compares with the limit only, so it misses nodes other clusters use.
    # Control-plane nodes count toward the quota too. A null limit passes.
    condition = alltrue([
      for scope in try(data.k0rdent_tenant_quota.org.dimensions["node_count"].scopes, []) :
      local.requested_nodes <= coalesce(scope.limit, local.requested_nodes)
    ])
    error_message = "The node quota is below ${local.requested_nodes}."
  }
}
```

Don't compute a node count from `headroom`. It leaves out the nodes the
cluster already uses, so the next apply can remove running workers. The
"Before" expression has the same problem. Compare the count with the limit.

Usage is in `dimensions["<name>"].scopes[*].used`, and is null when the
platform doesn't enforce that dimension.

### Kubeconfig body moved to the ephemeral resource

`download` and `raw` are gone from the `k0rdent_cluster_kubeconfig` data
source, because they saved a working credential in state. Read the body from
the ephemeral resource instead, which is never saved:

```hcl
ephemeral "k0rdent_cluster_kubeconfig" "training" {
  cluster_id = k0rdent_kubernetes_cluster.training.state != null ? k0rdent_kubernetes_cluster.training.id : null
}
```

Use the `state` check when you create the cluster and fetch its kubeconfig in
the same apply. It lets Terraform defer the kubeconfig request until the cluster exists.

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
