---
page_title: "Upgrade from 0.1 to 0.2"
subcategory: "Releases"
description: |-
  Migrate configurations and review state before upgrading to 0.2.
---

# Upgrade from 0.1 to 0.2

Review the [0.2 release notes](release-notes.md) and check the
[support matrix](support-matrix.md). Before changing the provider version,
save the configuration, lock file and a protected copy of state for each
workspace. Pause automated runs while upgrading. See
[pinning and rollback](upgrade-to-1-0.md#pin-and-downgrade).

Set the provider constraint to `~> 0.2.0`, run `terraform init -upgrade`,
and review the lock file. Run a fresh plan after making the changes below.
Check for unexpected creates, deletes and replacements before applying.

## `resource/k0rdent_kubernetes_cluster`

Set `api_version` or `K0RDENT_API_VERSION` to the full deployed version. Choose a positive `node_count` at creation for pools you expect to grow on a guarded API version.

With provider v0.2.0, an empty worker pool can grow on API v1.3.2-rc.1
and later supported 1.3.x builds. Among v1.3.2 prereleases, only builds
tagged `rc.N` with N at least 1 support growth. On earlier 1.3.x builds,
apply refuses growth when the live count is zero or missing. The same guard
applies on v1.4.0 development builds before v1.4.0-dev.10 and when the API
version is unknown or invalid. Ask the platform operator for the full deployed version. Use a
positive initial count on affected deployments. Check that the ClusterType
permits that count.

**Before**

```hcl
provider "k0rdent" {}

resource "k0rdent_kubernetes_cluster" "training" {
  id           = "training-01"
  cluster_type = var.cluster_type

  node_pool = {
    workers = { node_count = 0 }
  }
}
```

**After**

```hcl
provider "k0rdent" {
  api_version = "v1.3.1"
}

resource "k0rdent_kubernetes_cluster" "training" {
  id           = "training-01"
  cluster_type = var.cluster_type

  node_pool = {
    workers = { node_count = 1 }
  }
}
```

Set `api_version` to your deployment's version. The example shows an affected
build. You can also set `K0RDENT_API_VERSION` as a default for all provider
configurations.

**State impact**

State addresses and cluster identity stay the same. On an affected
deployment, changing the desired count on an existing empty pool still
fails at apply. Keep that pool at zero until the platform supports growing
it. The positive count in the example applies when creating a cluster.

### Saved plans and retries

A retry of a saved plan can skip an upgrade that already reached its target
and continue with the remaining changes. If the live binding moved to a
different version, a field that the plan edits changed, or an affected pool's
starting count was missing or changed, create a fresh plan with refresh
enabled. The provider also stops a multi-step upgrade when the platform
can't confirm which execution completed the current step.

An HTTP 403 with no reason or details can briefly interrupt the wait after a
cluster create, scale, update, upgrade or delete that the provider sent, or
after an instance group create or scale. The provider keeps polling through
such answers for up to 60 seconds in a row and sends the change once. If they
last longer, the apply fails with the platform's error and request ID. An
explicit permission denial, a refused write and a refresh still fail at once.

### Cluster version drift

When the platform advances a cluster within the same ClusterType, the provider
keeps an unchanged configured pin and warns about the newer binding.
A plan can still apply unrelated edits. Update the pin explicitly to request
a supported upgrade. For state last refreshed by v0.1.0, see
[cluster version pins](compatibility.md#cluster-version-pins-from-v010).

## Instance group scaling

To shrink an existing group in place, lower the affected `node_pool` counts
and set `release_instances` to the corresponding pool IDs and exact live
instance IDs. The IDs must be known at plan time.

Deprovision those hosts first. The platform refuses to release a host unless
its instance is `not_provisioned`. The provider has no operation for this.
Send the instance IDs in `instances` to the platform API operation
`POST /v1/regions/{region}/projects/{project}/compute/instance-groups/{id}/deprovision`.
This destroys what runs on those hosts. Wait until the `k0rdent_instances`
data source reports each one as `not_provisioned`.

Review the plan for the hosts it will release. A count decrease without
enough matching hosts still requires replacement. Apply growth and shrink in
separate runs.

If a scale is interrupted, retry after the group settles. The provider checks
the saved pool and host evidence before continuing a named release or
correcting a short pool ahead of sibling growth. The singular and plural
instance data sources also expose the hardware inventory returned by the API.

## New plan warnings

These warnings can appear with a configuration that v0.1.0 planned without
them. They don't change the plan or stop an apply.

- "Unrestricted security group rule": a rule permits all protocols from any
  source to any destination. It appears on every plan until you limit the
  rule's prefixes or protocol.
- "A retry after an interrupted create can create a second object": a new
  network, subnet, security group, VPC peering, file store or project sets
  neither `id` nor `create_token`. Set one of them to make a retry safe.
  Existing objects don't get this warning.

## Network warnings

A security group plan warns when an ingress and an egress rule share a name.
Give the rules distinct names before applying. When the platform reports a
failed VPC peering, resource and data source refreshes expose its state and
warn with the available platform detail.

## Create reservations in a shared directory

This affects resources that set `create_token` and leave out `id`. The provider
keeps private reservation files for them in the CLI data directory, which is
`.terraform` by default. On Linux and macOS, it stops if another user can
replace the path to that directory. That's the case when the working directory
or one of its parents is writable by its group or by everyone, as under
`umask 002` or in some CI containers, or when a user other than you or root
owns it.

Plan and apply then exit 1 with "Could not reserve the derived create ID".
Destroy exits 1 with "Could not check the derived create before deleting".
Nothing is created or deleted, and there's no fallback directory. The error
names the directory at fault. Fix it in one of two ways:

- Point `TF_DATA_DIR` at a private directory you own, then initialize it. Use
  the same value for every later command in the run.

  ```sh
  mkdir -m 700 "$HOME/.terraform-data-example"
  export TF_DATA_DIR="$HOME/.terraform-data-example"
  terraform init
  ```

- If you own the directory the error names and nobody else needs to write to
  it, remove their write access with `chmod go-w <directory>`.

See [credential access and storage](credential-reference.md#state-files-and-logs)
for the full path requirements, including Windows.

## `resource/k0rdent_project`

A destroy now stops if the project holds tenant objects or their inventory
is unavailable. Destroy the project's objects first. Where Terraform
manages both the object and the project, reference the project so Terraform
orders the deletes correctly. Remove unmanaged holdings separately.

**Before**

```hcl
resource "k0rdent_project" "training" {
  id              = "training"
  organization_id = var.organization_id
  region          = var.region
}

resource "k0rdent_kubernetes_cluster" "training" {
  id           = "training-01"
  cluster_type = var.cluster_type
  project      = "training"
}
```

**After**

```hcl
resource "k0rdent_project" "training" {
  id              = "training"
  organization_id = var.organization_id
  region          = var.region
}

resource "k0rdent_kubernetes_cluster" "training" {
  id           = "training-01"
  cluster_type = var.cluster_type
  project      = k0rdent_project.training.id
}
```

**State impact**

The reference changes the destroy order and keeps the same project ID and
state addresses. A refused project delete retains the project in state.
Use `delete_nonempty_projects = true` on the provider, or set
`K0RDENT_DELETE_NONEMPTY_PROJECTS=true`, only to delete the project
while leaving eligible holdings in the platform. The holdings still count
against quota under the same project ID. API v1.3.2 requires registered file
stores to be fully removed before the project can be deleted.

## `resource/k0rdent_webhook_subscription`

Creating a subscription now fails if the organization already has an
active subscription with the same URL and event types. For a replacement
that uses `create_before_destroy`, use a different URL and accept both
endpoints during the transition. A `create_before_destroy` replacement can keep both subscriptions active during this overlap. To reuse the URL, remove
`create_before_destroy` and allow a pause between deletion and creation.

**Before**

```hcl
resource "k0rdent_webhook_subscription" "events" {
  url               = "https://hooks.example.com/events"
  secret_wo         = var.webhook_signing_secret
  secret_wo_version = 1

  lifecycle {
    create_before_destroy = true
  }
}
```

**After**

```hcl
resource "k0rdent_webhook_subscription" "events" {
  url               = "https://hooks.example.com/events-next"
  secret_wo         = var.webhook_signing_secret
  secret_wo_version = 1

  lifecycle {
    create_before_destroy = true
  }
}
```

**State impact**

A refused create leaves the existing subscription in place. A completed
replacement records the new subscription ID at the same Terraform address
and deletes the old subscription. During overlap, a receiver can see a
delivery from both subscriptions. Check which endpoint receives deliveries
before retiring the old receiver.
