---
page_title: "Importing an existing estate"
subcategory: "Operations"
description: |-
  Adopting resources built through the console or the API, and what cannot be
  imported.
---

# Importing an existing estate

Every managed resource can be imported, so you can adopt anything built in the
console or through the API without rebuilding it. The provider doesn't claim
ownership, so you can keep using the API alongside it.

## Retry an interrupted create

Set `create_token` before the first apply to make recovery possible later.
If a runner then stops before it saves state, run `terraform plan` again
with the same configuration and token. A cluster needs its original `id`
and `create_token` on retry. Networks and security groups can also recover
without import with the original token, using an explicit or derived ID.
An explicit `id` without durable create proof needs import.
Subnets, VPC peerings, file stores, and projects require import when an
interrupted create leaves an existing object. Their derived IDs still let
the provider find that object and give its import command.
An already failed cluster needs `on_create_timeout = "keep"` on a normal
retry before the provider can record it. A retry without it refuses the
cluster before writing state.

Give each object a different `create_token` across all states and
workspaces. Include a deployment identifier when reusing a module, and
`each.key` with `for_each` or `count.index` with `count`. See
[Recover a create after a lost runner](#recover-a-create-after-a-lost-runner).

If the plan lists a replacement, it obeys the resource's lifecycle settings.
By default, apply deletes the existing resource before creating another.
The `lifecycle` block's `create_before_destroy = true` setting reverses that
order when the replacement has a distinct destination ID. For a file store,
either order deletes the old store's data.
For a derived ID, change `create_token` before replacing the object, for
example by adding a revision. Use a new token with either replacement order.
An instance group has no durable `create_token`. If a plan finds an object
with the same ID and cannot establish ownership, follow its import guidance.
A VPC peering plan also checks for the same `remote_vpc` direction
under `vpc`, including when its planned `id` is unknown. The plan can't check
whether another VPC already uses the same `id`, because the API has no
project-wide peering list, so apply then fails with a conflict. Check which
state manages the resource before importing it.

## Three ways to import

On Terraform 1.12 and later, an `import` block can name the resource by
identity:

```hcl
import {
  to = k0rdent_kubernetes_cluster.training
  identity = {
    region  = "us-texas-1"
    project = "cp-production"
    id      = "ml-training"
  }
}
```

- `region` and `project` are optional and default to the provider's.
- Some resources need more. A subnet adds `network`, a peering adds `vpc`, a
  security group binding takes only `vpc`, and a project takes
  `organization_id` and `id`. Each resource's page lists its identity.
- In OpenTofu 1.12 and 1.13, use literals in `identity` or pass values
  through the import block's `for_each`. The [recovery module](#recover-a-cluster-after-a-lost-runner)
  uses `each.key` for the cluster ID and reads the region and project from
  `each.value`. OpenTofu can evaluate a direct reference to a variable or
  data source before its value is available. If the plan reports
  `Invalid import identity argument`, use a string `id` instead.

On Terraform 1.5 and later, an `import` block can take a string id:

```hcl
import {
  to = k0rdent_kubernetes_cluster.training
  id = "us-texas-1/cp-production/ml-training"
}
```

On any version, use the command:

```bash
terraform import k0rdent_kubernetes_cluster.training us-texas-1/cp-production/ml-training
```

Prefer the `import` block: the adoption shows up in the plan for review. All
three give the same state.

## Import ids

The short form uses the provider's region and project:

```bash
terraform import k0rdent_kubernetes_cluster.training ml-training
```

The long form names them:

```bash
terraform import k0rdent_kubernetes_cluster.training us-texas-1/cp-production/ml-training
```

If you use the long form, or an identity with `region` or `project`, set the
same `region` and `project` in the resource block. Otherwise the next plan
replaces the resource. The plan warns you when this applies.

Each resource's page lists its import forms.

## After the import, run a plan

If your configuration matches what the platform has, the plan is empty.

Some values only the configuration knows, so the plan after an import shows an
in-place update for them. None of these is a replacement, and the apply
changes nothing on the platform:

- A cluster's `node_pool`, when you name only some pools. The import
  adopts every pool. Naming every pool, or leaving `node_pool` out, plans
  clean.
- An InfiniBand network's requested `pkey`. The import records the
  allocated value.
- A subnet's `allocate_gateway` on a pool that isn't routable.
- A `cluster_type` pinned to the newest available version. The import
  records the unversioned reference (the cluster type's `self_link`) when the
  cluster is on the newest version, and the pinned version otherwise.
  `cluster_type_resolved` always holds the bound version.
- A tag set both in `tags` and in the provider's `default_tags`, to the
  same value. The import gives it to the defaults.
- `allow_replace` and `timeouts`, which never reach the platform.
- SSH keys written in a user's `ssh_public_keys`, on a cluster or an
  instance group. The platform returns key references only. Import checks the
  configured keys against those references before it records the keys. See the
  SSH key import steps below. Write the keys in `ssh_public_keys_wo` instead and
  the plan is empty.

`ssh_public_keys_wo` is write-only, so it needs Terraform 1.11 or OpenTofu
1.11 or later.

The provider checks the configured keys, in either attribute, against the
keys on the nodes. After a create it has the keys it sent. After an import it
reads each key's fingerprint from the platform. A different key plans a
replacement, since the platform sets keys only when nodes are made.

Reading a fingerprint needs `credentials.metadata.read` bound in the
resource's project. Resources the account creates need nothing, since the
provider checks them against the keys it sent. A binding across the
organization doesn't reach its projects, because the platform passes only
compute roles down. So an organization-scoped account, such as the one the
walkthrough uses, needs the role bound in each project it imports into.

The narrowest role holds only that permission, and can't read a credential's
secret or change one. An organization admin creates it once, with
`POST /v1/regions/global/organizations/<org>/iam/roles`:

```json
{
  "id": "ssh-key-reader",
  "displayName": "SSH key reader",
  "permissions": ["credentials.metadata.read"],
  "scopes": ["project"]
}
```

Then binds it in each project, with
`POST /v1/regions/global/organizations/<org>/iam/policies`:

```json
{
  "role": "ssh-key-reader",
  "principal": { "type": "serviceAccount", "id": "<service account id>" },
  "scope": { "type": "project", "resource": "<project>" }
}
```

The built-in `credentials-admin` also has the permission, but it can change
and revoke credentials too.

Without it:

- The import warns that it can't check the keys.
- A plan that sets keys warns and shows an update. The apply stops with an
  error and changes nothing.
- Leaving the keys out plans clean. `ssh_access` keeps the platform's users
  and keys.
- A destroy runs as usual.

A key whose credential is revoked in the console warns on every plan. Revoking
can't take a key off nodes that are running, so they still accept it. To
remove it, change the key, which replaces the resource.

A security group binding that holds only its VPC's default group imports as
`security_groups = []`. Write it that way to plan clean. Naming the default
group plans an update that sends the same group again.

One import does change the platform. A webhook subscription's signing secret
can't be read back. If your configuration sets `secret_wo` and
`secret_wo_version`, the first apply rotates the subscription to that secret.
It keeps its id and queued events, and with the default `rotation_overlap` the
old secret keeps working for 24 hours. Leave the secret out to plan clean.

## Generate the configuration

```bash
terraform plan -generate-config-out=generated.tf
```

This writes a configuration from what the import finds, including every node
pool and the returned VLAN setting, which can remain `"auto"` after import.
Edit it down rather than writing from scratch.

## What can't be imported

- Data sources. They only read, and have no state.
- The `k0rdent_cluster_kubeconfig` ephemeral resource. Ephemeral
  resources are never saved to state.
- Anything the provider doesn't manage, such as VPCs, node pools on their
  own, cluster types, machine types, address pools, servers and reservations.
  See the known limitations page.

## Recover a create after a lost runner

Generate a unique token for each object before the first apply. Save it with
that object's configuration in a durable place, such as the pipeline record
that stores the deployment's inputs. A token generated by `random_uuid` and
stored only in Terraform state is lost with that state. Preserve the same
token for every retry.

If two instances derive the same ID on the same endpoint in one Terraform
or OpenTofu run, the provider reports the resource type and shared ID.
Terraform can report the duplicate while planning if both aliased providers are
still running. In OpenTofu, a duplicate that passes planning is refused only at
apply. Plan-time refusal depends on whether the provider processes overlap.
During apply, providers launched by the same CLI share a reservation. If that store
can't open, every derived create is refused, including across aliases. The error names
the cause instead of silently using process-local reservations. Give each instance its own token,
for example by including `each.key` or `count.index`.

Keep the original `create_token`, scope and parent when retrying an interrupted
network, subnet, security group, VPC peering, file store or project create. If
you omitted `id`, the provider derives the same ID from those configuration
inputs on every retry. A network or security group needs an exact match of
the platform's create-token tag and a platform UID to recover without import.
For a subnet, VPC peering, file store, or project, apply refuses the existing
object and gives its import command. The platform cannot update tags on an
existing subnet or VPC peering, and file stores and projects have no tag field.
If the create response is lost but the apply is still running, it can recover
an object under the random ID it generated for that request once the platform
returns the object's UID.

A network or security group recovery applies supported edits in place before
saving state. Restore changed create-only settings and retry. When neither
`id` nor `create_token` was set, locate the original object and import it
before applying again.

An NVLink network bound to a `partition` the configuration leaves out isn't
adopted, nor is an InfiniBand network with no `partition` whose PKey reads back
different from the configured `pkey`. The apply fails with "already exists"
and records nothing. Import that object instead. The `nico` backend ignores a
requested PKey but requires `partition`, so with `partition` set a different
PKey is adopted and the apply warns with it. A setting the API gives no
default, such as an EVPN network's `mtu` or `dns_servers`, is adopted as the
platform reports it, and the apply warns with its value.

If an active webhook subscription with the same URL and event types is outside
Terraform state, confirm it belongs to this configuration before importing its
UUID. After an interrupted create, the provider can recover the subscription
only if the accepted response supplied its UUID. Otherwise, verify the
subscription and import it before applying again. To replace a subscription
Terraform already manages, see the
[webhook resource guide](../resources/webhook_subscription.md).

## Recover a cluster after a lost runner

A runner can die after the platform accepts a create and before Terraform saves
state. [What happens during an apply](apply-lifecycle.md) explains why a retry
can adopt the same cluster. Apply again with the same `create_token`. The
provider checks the original token, scope and applicable claim inputs, and
verifies the returned UID across reads. A token cannot identify a lost UID.
A settled claim transfers its create receipt before returning success. Before transfer, an unsettled claim leaves no new state row. Retry after settlement.
After a possible transfer, verify the retained UID and proposed receipt first. Supported edits follow recovery.
If you changed a create-only setting
such as `ssh_access` or chose a different ClusterType, restore the original
setting and apply again.
A configuration that leaves out `security_groups`, `ssh_access` or
`storage_ceiling_gib` asks for none, so a cluster that has some isn't adopted.
The apply fails with "already exists" and records nothing. So does a cluster
on a platform without the SSH access listing. Import that cluster instead.
An already failed cluster needs `on_create_timeout = "keep"` on a normal
retry before the provider can record it. To record a failed cluster only before
teardown, set `adopt_only = true` and use the flow below.
A delete flow can adopt before destroy without creating an
absent cluster, with no query commands, extra workspaces, import commands or
state edits.

**Module requirement.** Each create token must belong to exactly one state
in one backend and workspace. Generate the token outside Terraform before
the first create. Keep one state per cluster and reuse that token only for
that cluster in its original state. Import reads the live UID and receipt.
It cannot tell whether another state already holds them. If two states
use the same token for the same cluster, both states can delete the cluster.

This module uses import identities and requires Terraform 1.12 or later
or OpenTofu 1.12 or later. If you already configure the provider, add the
`adopt_only` setting to that block. Keep the provider block in place even
if the resource is removed. Use this provider configuration for every
managed resource in the recovery state. Terraform routes changes for other
providers and aliases to those configurations, outside this guard.

```hcl
terraform {
  required_providers {
    k0rdent = {
      source  = "k0rdent/k0rdent"
      version = "~> 0.2.0"
    }
  }
}

provider "k0rdent" {
  adopt_only = var.adopt_only
}

variable "adopt_only" {
  type    = bool
  default = false
}

variable "cluster_id" {
  type = string
}

variable "region" {
  type    = string
  default = null
}

variable "project" {
  type    = string
  default = null
}

variable "create_token" {
  type      = string
  ephemeral = true
}

data "k0rdent_kubernetes_clusters" "recovery" {
  count   = var.adopt_only ? 1 : 0
  id      = var.cluster_id
  region  = var.region
  project = var.project
}

locals {
  adoptees = var.adopt_only ? {
    for cluster in data.k0rdent_kubernetes_clusters.recovery[0].clusters : cluster.id => cluster
    } : {
    (var.cluster_id) = {
      id      = var.cluster_id
      region  = var.region
      project = var.project
    }
  }
}

import {
  for_each = var.adopt_only ? local.adoptees : {}
  to       = k0rdent_kubernetes_cluster.test[each.key]
  identity = {
    id      = each.key
    region  = each.value.region
    project = each.value.project
  }
}

resource "k0rdent_kubernetes_cluster" "test" {
  for_each          = local.adoptees
  id                = each.key
  region            = each.value.region
  project           = each.value.project
  cluster_type      = "/v1/regions/us-texas-1/compute/cluster-types/gpu-training"
  adopt_only        = var.adopt_only
  create_token      = var.create_token
  on_create_timeout = "keep"
  display_name      = var.adopt_only ? null : "acceptance"
  node_pool = {
    "gpu-workers" = { node_count = 2 }
  }
  timeouts {
    create = "10m"
  }
  lifecycle {
    postcondition {
      condition     = var.adopt_only || self.state == "active"
      error_message = "The cluster isn't active."
    }
  }
}
```

`on_create_timeout = "keep"` lets the provider record the UID and the last
observed state without taint. The postcondition fails a normal apply if the
cluster isn't active. It allows explicit import of a failed cluster before teardown.

When upgrading from v0.1.0, first apply the original singleton resource
with `adopt_only = false`, `on_create_timeout = "keep"` and the new
`create_token`. This normal update writes the token to the existing UID.
Then switch to the keyed resource in the same state. For each singleton
address, include a `moved` block with the original address and the literal
cluster ID as the key. Update references to the keyed address too.

```hcl
moved {
  from = k0rdent_kubernetes_cluster.test
  to   = k0rdent_kubernetes_cluster.test["ml-training"]
}
```

Set `on_create_timeout = "keep"` from the first create. Enabling it later
does not clear an existing taint. A replacement could delete the cluster
before a direct create fails. The provider rejects that plan.

Unattended recovery requires a backend or runner controller that automatically
reclaims a dead runner's lock after confirming the runner has stopped.
Keep locking enabled and use the original backend, workspace, ID, region,
project and ephemeral token.

For the adoption plan and apply, set `adopt_only = true`. The variable
controls both the cluster and the provider. The cluster checks ownership
and keeps the observed values. The provider rejects any create, delete or
replacement at plan time, including a delete when a key disappears from
`for_each` or the resource block is removed. Terraform sends no resource
configuration for a delete, so the provider uses its own setting.

For the separate destroy run after successful adoption, set
`adopt_only = false` on the destroy plan itself. No intervening apply is
needed. A destroy with adoption enabled also fails if it would delete
anything.

The lookup returns at most one cluster. No match means both `for_each` maps
are empty. With empty state the apply does nothing. If state still holds
a live cluster at an omitted address, the plan fails instead of deleting it.
The provider looks up the cluster by ID in the configured region and project.
It requires an exact create token match and records the returned UID and
ownership evidence through the import block. A same-named cluster with a
missing or different token fails adoption. The adopt-only apply sends no
platform writes and skips the wait for a failed or still-creating cluster.
Before each cancel or delete, the provider reads the cluster again and
checks its ID, recorded UID, region, project, token and create receipt.
The pipeline needs no manual steps. Destroy cancels a create that's still
running before removing the cluster.

The adopt-only plan keeps observed values and warns when configured inputs
differ. For example, pinning an earlier `cluster_type` version still allows
adoption. When adapting the module, leave any optional attribute that the
platform doesn't report unset during adoption.

If provenance changes between a saved plan and its apply, the import completes
before the apply refuses it. No create or delete is sent. The failed apply
leaves the imported row for the old UID in state. The next plain plan leaves that row in place and
refuses the changed provenance. `terraform destroy` refuses it too and sends no
delete or cancel.

The token is checked only by the managed resource, where it's write-only and
never enters plan or state. Keep it outside those files and use the same
value when applying the saved plan. Setting `adopt_only` back to `false`
keeps the same resource address, so it doesn't replace the adopted cluster
and ordinary creates still work.

## Retry a cluster create after a timeout

If a run is interrupted while waiting for an accepted create with a verified
UID, state keeps that UID without taint, with or without a `create_token`.
After a timeout, `on_create_timeout = "keep"` does the same. Without it, a
timeout taints the row, even with a token. Terraform can exit with
`execution halted` even when it saves state.
A refused create or an unsettled claim can leave no state row. An unfinished
claim saves no new row before transfer.
Retry that claim with the original token after settlement.

If the platform returns HTTP 201 but the receipt is unreadable, the platform
has accepted the create. The provider looks up the cluster by ID. If that
lookup returns 404, the provider stops without sending another create.
Check the cluster in the same project and region before retrying. A 404
at this point does not rule out a cluster that appears later.

If the first request gets no response, a retry can return 409 because the
first request succeeded. A conflict alone does not prove ownership. With
`keep`, the provider can retain the original UID after it verifies the
create token, any required ownership receipt and an active cluster with
that UID. If the final read returns another UID, the create returns the
identity error under any `on_create_timeout`, even when the run is then
interrupted. With a durable `create_token`, state records no cluster, and
the next apply reads the ID first and claims the cluster only if it carries
that token. Without one, state keeps the verified UID and Terraform taints
the row. The error says how to keep it.

For an accepted create, `keep` can retain a verified UID after an unreadable response.
Without a durable token, the provider can keep the UID from the create response.
A readback that answers no UID warns and records no failure. One that
answers another UID returns the identity error, as above. After a sparse create response, conflicting identity leaves no new row.
A final 404 clears the row with or without a durable token. A full response and a matching poll can preserve the original UID on a later mismatch. Check the platform before retrying. If the last observation was `active`, the provider leaves
`state` unset until refresh confirms readiness. While the create remains
unsettled, a saved plan schedules an in-place update. Apply waits on the
recorded UID. Use an active-state postcondition to fail a normal apply
until the cluster is ready. With an existing untainted row, an adopt-only apply can skip that wait.

A create kept after a timeout or unconfirmed read can fail later.
While evidence is pending, a normal `on_failed = "wait"` plan schedules an
in-place update for a non-cancelled failed create. Apply waits through the
failure window measured from `completedAt`, then warns and records a
confirmed failure. If the timeout ends first, nothing is deleted.
Once recorded, the next normal plan can immediately propose replacement
only if the original non-cancelled execution, UID, operation completion time
and `failed` state still match. A saved retry rechecks them before deleting.
Missing execution ID or completion time means ordinary recovery without
automatic replacement. Cancellation, `on_failed = "keep"` and adopt-only
plans prevent automatic replacement.

If a retry claims a cluster after a lost runner and finds that its create
failed, it can retain the UID and report the failure. Automatic replacement
requires proof linking the operation to the original create request. Check the recovered UID before using a normal destroy plan
to remove that cluster. Once deletion succeeds, a separate apply can
create a cluster with the same configuration.

If the cluster reports `active` and its original create execution reports
`succeeded`, the provider stops treating that execution as pending.
A later `failed` response for the same execution cannot justify automatic
replacement. Check the cluster UID and operation history before retrying.
An `active` response alone does not confirm which operation succeeded.

An active cluster with no remaining changes or ownership work needs no
update. A legacy pending receipt can require another apply to rotate it
even on a failed or cancelled cluster. Rotation waits while updating.

Without `keep`, a failed create returns an error even when `create_token` is
set. Terraform taints the row and keeps its UID and `failed` state. A normal
retry plans to replace it. To remove it without creating again, plan a destroy
directly. The adopt-only flow uses a row without taint. Set `keep` before
the first create to retain that row on failure. An adopt-only plan refuses
a tainted replacement even if you enable `keep` later.

## Adopt many at once

On Terraform 1.14 and later, `terraform query` finds what exists and writes
the configuration to adopt it. Each managed resource has a list resource of
the same name. Put `list` blocks in a file ending `.tfquery.hcl`, next to the
configuration with the provider block:

```hcl
# adopt.tfquery.hcl
list "k0rdent_kubernetes_cluster" "found" {
  provider = k0rdent
}

list "k0rdent_file_store" "found" {
  provider = k0rdent
}

list "k0rdent_security_group" "found" {
  provider = k0rdent
}
```

Then write an `import` and a `resource` block for each one found, and plan:

```bash
terraform query -generate-config-out=adopted.tf
terraform plan
```

The plan shows each object as an import with no changes. Review `adopted.tf`
for the values listed under "After the import, run a plan".

Options on each `list` block:

- `config` narrows the search. A project-scoped list uses the provider's
  project unless `config` names another.
- `limit` defaults to 100. A list cut short says so.
- `include_resource = true` shows each object's full attributes.
- Networks, subnets and security groups the platform made itself, such as a
  VPC's default group, are skipped unless `include_platform_owned = true`.
- Objects being deleted, or that can't be read, are skipped. The ones that
  can't be read are named in a warning.

Each list resource's page lists its filters.

To import several clusters without `terraform query`, use the same map
for the resource and the import. Each key is a cluster ID in the provider's
region and project. Replace the example values with the cluster type
links for your existing clusters. Check the plan for replacements before
you apply.

```hcl
locals {
  clusters = {
    ml-training  = "/v1/regions/us-texas-1/compute/cluster-types/gpu-training"
    ml-inference = "/v1/regions/us-texas-1/compute/cluster-types/gpu-inference"
  }
}

resource "k0rdent_kubernetes_cluster" "adopted" {
  for_each     = local.clusters
  id           = each.key
  cluster_type = each.value
}

import {
  for_each = local.clusters
  to       = k0rdent_kubernetes_cluster.adopted[each.key]
  id       = each.key
}
```
