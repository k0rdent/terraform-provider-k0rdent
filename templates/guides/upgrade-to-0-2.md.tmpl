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

## Provider

A create of a network, subnet, security group, VPC peering, file store, or
project now needs an `id` or a `create_token`. v0.1.0 made up a random ID when
`id` was missing. If a run then stopped before it saved state, the next one
couldn't find the object and made a second one. v0.2.0 makes up no IDs. With
neither of the two set, the plan warns and the apply sends nothing. Every other
create in the same apply still goes ahead.

**Before**

```hcl
resource "k0rdent_network" "training" {
  evpn = { service_type = "l3vpn", vlan_id = "auto" }
}
```

**After**

```hcl
resource "k0rdent_network" "training" {
  id   = "training-fabric"
  evpn = { service_type = "l3vpn", vlan_id = "auto" }
}
```

Set `create_token` instead of `id` if the name doesn't matter. The provider
then derives the ID from the token, and a retry after a lost state finds the
object by it. See [choose a create token](apply-lifecycle.md#choose-a-create-token).

**State impact**

This affects new objects only. An object that's already in state keeps its ID
and plans no change. Don't add an `id` that differs from the one in state,
because that replaces the object. To write the ID down, copy it from
`terraform state show <address>`.

Replacing such an object needs a name for the new one. If the object is tainted
and the configuration has neither `id` nor `create_token`, the apply sends
nothing, and the object and its row stay. Set one of the two and apply again. To
keep an object that hasn't failed, run `terraform untaint <address>` instead.

## `provider`

The first plan with v0.2.0 can replace a failed object that v0.1.0 left alone. An
apply over a failed object that stays now fails. So an unattended pipeline can
delete an object right after the upgrade, though nobody changed its configuration.

### Steps for failed objects

Do this in each workspace before you change the version:

1. Run `terraform apply -refresh-only` with v0.1.0 to record which objects
   are `failed`.
2. List the failed objects. Each address with a `state` line below it has failed.

   ```sh
   terraform show -no-color | grep -E '^# |^ +state += "failed"'
   ```

3. For a cluster that has to stay, set `on_failed = "keep"` as shown below and
   apply it with v0.1.0, which knows the setting too. If the cluster is tainted,
   run `terraform untaint <address>` before that apply.
4. No setting keeps a failed file store, or a failed subnet without a `cidr`. If
   one has to stay, take its resource out of the configuration and run
   `terraform state rm <address>`. The object then stays on the platform, and
   Terraform no longer manages it.
5. A failed network, VPC peering, instance group or subnet with a `cidr` from
   v0.1.0 isn't replaced. Its applies fail until the platform repairs it or you
   replace it with `terraform apply -replace=<address>`.

Keep unattended applies paused until you've read the first plan with v0.2.0.
[Failed objects in state](#failed-objects-in-state) lists what the plan does with
each kind.

**Before**

```hcl
resource "k0rdent_kubernetes_cluster" "training" {
  id           = "training-01"
  cluster_type = var.cluster_type
}
```

**After**

```hcl
resource "k0rdent_kubernetes_cluster" "training" {
  id           = "training-01"
  cluster_type = var.cluster_type
  on_failed    = "keep"
}
```

**State impact**

State addresses stay the same. Setting `on_failed` changes only the state entry and
sends nothing to the platform. Without it, the replacement deletes the failed
cluster, and the new one has another UID.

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
enabled. A plan made while the cluster still runs an operation, such as a step
of a stopped upgrade, accepts what that operation does on the way to the
configured version and counts. The provider also stops a multi-step upgrade when the platform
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
enough matching hosts still requires replacement. One apply can release hosts
from a pool and grow another. It releases first.

If a scale or release fails or is interrupted, apply again. The provider waits
for a running operation, then sends only what's left. The singular and plural
instance data sources also expose the hardware inventory returned by the API.

## Failed objects in state

v0.1.0 could finish an apply over a failed object without an error. v0.2.0
doesn't, and it can replace the object. Before the upgrade, follow the
[steps for failed objects](#steps-for-failed-objects).

- **A cluster whose create failed, or was cancelled.** The plan replaces it if the
  platform still shows that the create is what failed, unless `on_failed` is
  `keep`. See [keep a failed cluster](import.md#keep-a-failed-cluster).
- **A file store, or a subnet of your own without a `cidr`.** Its create is what
  failed, so the plan replaces it. No setting keeps it.
- **An instance group.** The plan replaces it if v0.2.0 made the group and
  recorded the create that failed. Otherwise it stays.
- **A network, VPC peering, subnet with a `cidr`, or other instance group.**
  The plan lists an update of `state`, and the apply fails while the object is
  `failed`. An edit such as a new `display_name` on a network is still sent and
  recorded, but that apply fails too. To delete the object and create it again,
  run `terraform apply -replace=<address>`.

These replacements don't need `allow_replace`. The plan warns about each one and
names the UID it deletes.

## Subnet address pools

A new subnet's `address_pool` has to be the path of the pool. v0.2.0 checks that at
plan and refuses a full URL, a bare ID, a trailing slash, a query or a fragment. An
existing subnet that names the same pool another way stays as it is and plans no
change, so a plan of unchanged state doesn't show the problem. Change the
configuration before you replace or recreate such a subnet.

Use the `self_link` of the `k0rdent_address_pool` data source, for example
`address_pool = data.k0rdent_address_pool.tenant.self_link`. You can also write
the path itself, `/v1/regions/us-texas-1/networking/address-pools/tenant`. The
same path with `compute` instead of `networking` works too.

## New plan warnings

These warnings can appear with a configuration that v0.1.0 planned without
them. They don't change the plan or stop an apply.

- "Unrestricted security group rule": a rule permits all protocols from any
  source to any destination. It appears on every plan until you limit the
  rule's prefixes or protocol.

## Network warnings

A security group plan warns when an ingress and an egress rule share a name.
Give the rules distinct names before applying. When the platform reports a
failed VPC peering, resource and data source refreshes expose its state and
warn with the available platform detail.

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
