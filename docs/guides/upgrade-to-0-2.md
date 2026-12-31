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

## Finish on v0.1.0 first

Do this in every workspace while it still uses v0.1.0:

1. Make sure no run is in progress, and that the platform has finished the
   last change.
2. Run `terraform apply -refresh-only`. If a cancelled run lost an object's
   UID, this records the UID of the object that has the ID now. It also reads the
   current revision of a file store. Check first
   [who owns the object](#check-the-owner-before-the-refresh) if a v0.1.0 run was
   stopped while it changed something.
3. Run `terraform plan`. Continue when it shows no changes. If it shows an
   edit you want, apply it with v0.1.0 and repeat from step 2.

If the plan proposes creating an object that should already exist, a cancelled
run may have left it out of state. v0.1.0 only warns that the object exists
for clusters and instance groups, so check every create in the plan yourself.
Before you upgrade, restore the last good state backup or [import](import.md)
the object with v0.1.0. Then repeat from step 2.

### Check the owner before the refresh

v0.1.0 doesn't compare the object with state in step 2, and it doesn't warn. If
someone deleted your object after the stopped run and made another with the same
ID, v0.1.0 treats the replacement as the original object. The next destroy
deletes the replacement. `terraform state show` doesn't tell you whether an
entry lost its UID.

For each object that the stopped run was changing, look at when the platform's
object was created. If that was after the stopped run, or if you can't tell whose
object it is, don't refresh with v0.1.0. If it isn't yours, run
`terraform state rm '<address>'`. Otherwise upgrade without steps 2 and 3 for that
workspace. v0.2.0 compares the object with state and
[warns before it takes
it](#recover-a-missing-uid-after-an-interrupted-v010-change).

### Creates without an `id`

These steps can't find a cancelled create of a resource without an `id`.
The plan proposes creating a new object without listing the one the
interrupted run created. Look on the platform for objects whose ID starts with
`tf-` and that no state holds. Another deployment may have lost its state.
Check the object's creation time and ask the project's other users to confirm
that the interrupted apply made it. If you can't confirm that, leave it alone.
Once you've confirmed it, import the object if you want to keep it or delete
it if you don't.

If you upgraded without these steps, see
[how to recover a missing
UID](#recover-a-missing-uid-after-an-interrupted-v010-change).

## Change the version

Set the provider constraint to `~> 0.2.0`, run `terraform init -upgrade`,
and review the lock file. Run a fresh plan after making the changes below.
Check for unexpected creates, deletes and replacements before applying.

## `provider`

The first plan with v0.2.0 can replace a failed object that v0.1.0 left alone. An
apply over a failed object that stays now fails. So an unattended pipeline can
delete an object right after the upgrade, though nobody changed its configuration.

### Steps for failed objects

Do this in each workspace before you change the version:

1. Run `terraform apply -refresh-only` with v0.1.0, as in
   [finish on v0.1.0 first](#finish-on-v010-first). It records which objects are
   `failed`.
2. List the failed objects. Each address with a `state` line below it has failed.

   ```sh
   terraform show -no-color | grep -E '^# |^ +state += "failed"'
   ```

3. For a cluster that has to stay, set `on_failed = "keep"` as shown below and
   apply it with v0.1.0, which knows the setting too. If the cluster is tainted,
   run `terraform untaint '<address>'` before that apply.
4. No setting keeps a failed file store, or a failed subnet without a `cidr`. If
   one has to stay, take its resource out of the configuration and run
   `terraform state rm '<address>'`. The object then stays on the platform, and
   Terraform no longer manages it.
5. A failed network, VPC peering, instance group or subnet with a `cidr` from
   v0.1.0 isn't replaced. Its applies fail until the platform repairs it or you
   replace it with `terraform apply -replace='<address>'`.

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

## Clusters and worker pools

Growing a worker pool from zero needs a platform with API v1.3.2 or later.
Change `node_count` and apply. If the platform finishes the change without the
new nodes, the apply fails and names the pool. State keeps the count the
platform has, and the next plan shows the growth again.

### Omitted values in the first plan

Before the first apply, these omitted settings are unknown, so they can't drive
`count` or `for_each`: `sudo` and `display_name` in `ssh_access`, `display_name`
and `description` of a subnet, and `evpn.dhcp_enabled`, `infiniband.index0`, and
`infiniband.ip_over_ib` of a network. Use the input variable that sets the
field instead.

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

### Recover a missing UID after an interrupted v0.1.0 change

v0.1.0 loses the object's recorded UID when a pipeline sends SIGTERM to
Terraform and the provider together during a change. SIGKILL can do the same.
v0.2.0 can recover such a row in the next plan, apply, or destroy.

The provider reads the object under the row's ID and compares it with
everything the row recorded that can't change in place, such as the VPC, the
cluster type or the share type. For security groups, it also checks the saved
ingress and egress rules. If it all matches, the provider records the
object's UID and warns "Took the object under this ID for the one in state".
Read that warning before you apply. If someone deleted your object after the
stopped run and made another with the same ID and the same settings, the
provider can't tell the two apart.

v0.1.0 recorded no creation time or version that could tell them apart either.
The provider names the settings that can change in place and aren't as state
recorded them, for example a display name. If a value is neither in state nor in
the configuration, the plan warns "The object under this ID may not be yours".
With `ignore_changes` on that setting, the plan only names it.
A plan with `-refresh=false` can't compare anything, so make one with a refresh
before you apply or destroy.

If something differs, or the object has a create token that v0.1.0 doesn't
write, the provider doesn't change or delete it and gives the reason. If the
object is yours, run `terraform state rm '<address>'` and [import](import.md) it.
If it isn't, only run `terraform state rm '<address>'`.

A few cases need more. See
[state that v0.1.0 left without a UID](known-limitations.md#state-that-v010-left-without-a-uid).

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
Deprovisioning destroys the workloads running on those hosts. Wait until the
`k0rdent_instances` data source reports each one as `not_provisioned`.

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
  run `terraform apply -replace='<address>'`.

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

## File store grants to one network interface

Both instance data sources now sort a host's `network_interfaces` and their IP
addresses. The v0.1.0 example of `k0rdent_instances` took the first Ethernet
interface. After upgrading, that expression selects the lowest MAC address.
The current example also selects the lowest address and skips empty addresses.

Check the first plan after upgrading if you use the v0.1.0 expression:

- If the interface you granted has the host's lowest MAC address, the plan shows no
  change.
- If it doesn't, the plan shows an in-place update of the file store that moves
  the grant to the interface with the lowest address. The old interface then loses
  its access. To keep the grant where it is, set `mac_address` to the value it has
  now, as `terraform state show` prints it.

## New plan warnings

These warnings can appear with a configuration that v0.1.0 planned without
them. They don't change the plan or stop an apply.

- "The plan doesn't check the cluster's create token": a cluster sets
  `create_token`, and state from v0.1.0 doesn't record the cluster's token yet.
  It appears with `-refresh=false` only. That plan doesn't write a new token,
  unless it replaces the cluster. Plan again with the refresh on.
- "Unrestricted security group rule": a rule permits all protocols from any
  source to any destination. It appears on every plan until you limit the
  rule's prefixes or protocol.
- "A stopped create may have left a network here", or another kind: v0.1.0 may
  have made this object without saving it. It appears when the plan creates an
  object of that kind. See
  [state that v0.1.0 left without a UID](known-limitations.md#state-that-v010-left-without-a-uid).
- "The cluster's create token tag will be written": a cluster sets
  `create_token`, and the platform's cluster carries another one, such as the
  one v0.1.0 made up. The apply writes the configured token as its last change.

## Network warnings

A security group plan warns when an ingress and an egress rule share a name.
Give the rules distinct names before applying. When the platform reports a
failed VPC peering, resource and data source refreshes expose its state and
warn with the available platform detail.

## Recovery without an import

v0.2.0 recovers most lost creates in the next apply. You don't have to change
existing resources for this, but these steps help later:

- Give each cluster, network, subnet, security group, VPC peering, file store,
  or project a unique `create_token`, and keep the token outside Terraform
  state. For a cluster that's already in state, the next apply writes the
  token to it. The other kinds keep the token they were made with, so there
  the token helps only for new objects.
- If an apply says that an object already exists and the object is yours, add
  the `adopt_uid` line from the message instead of importing. See
  [Recover a create after a lost runner](import.md#recover-a-create-after-a-lost-runner).
  An object that the platform made for itself still needs an import.
- Add a `moved` block from the old address to the new one when you rename a
  resource. Without one, the object can be deleted, also when it has a
  `create_token`. Don't apply a plan that still destroys or replaces it. See
  [Two addresses for one object](known-limitations.md#two-addresses-for-one-object).

If another object has reused the ID, a refresh drops
the old row and says so. It doesn't take the new object over.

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
