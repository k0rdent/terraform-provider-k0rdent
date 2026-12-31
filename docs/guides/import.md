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

An import needs an import block or a command. After a lost state, you often
need neither. Apply again with the original `create_token`, or set `adopt_uid`.
See [Recover a create after a lost runner](#recover-a-create-after-a-lost-runner).

## Retry an interrupted create

Set `create_token` before the first apply to make recovery possible later. If a
runner then stops before it saves state, apply again with the same
configuration and token. The apply finds the object, finishes it and records
it. A cluster needs its original `id` and `create_token` on retry. Networks,
subnets, security groups, VPC peerings, file stores, and projects can also
leave out `id`, because the provider derives the same one from the token.

Without a `create_token`, the apply fails with "already exists" and gives the
`adopt_uid` line that takes the object over. A file store or project with an
`id` of its own needs that line too, because it has no tag that could carry the
token. So do instance groups and webhook subscriptions.

If the object has failed, see
[what the next apply does](apply-lifecycle.md#when-the-object-has-failed).

Give each object a different `create_token` across all states and
workspaces. Include a deployment identifier when reusing a module, and
`each.key` with `for_each` or `count.index` with `count`.

If the plan lists a replacement, it obeys the resource's lifecycle settings.
By default, apply deletes the existing resource before creating another.
The `lifecycle` block's `create_before_destroy = true` setting reverses that
order when the replacement has a distinct destination ID. For a file store,
either order deletes the old store's data.
For a derived ID, `create_before_destroy` needs a new `create_token`, for
example with a revision added. With the same token, it keeps the object.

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
  through the import block's `for_each`, for example `each.key` for the ID and
  `each.value.region` for the region. OpenTofu can evaluate a direct reference to a variable or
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
terraform import 'k0rdent_kubernetes_cluster.training' us-texas-1/cp-production/ml-training
```

Prefer the `import` block: the adoption shows up in the plan for review. All
three give the same state.

### After importing a failed object

An import loses the provider's record of a failed create. The platform may
report the same failure for an interrupted creation and a later edit. The
next plan can update the imported object in place or replace it, depending on
the resource and what the platform reports. For example, a security group's
next apply can resend its rules in place.

Run `terraform plan -out=import-review.tfplan`, then inspect it with
`terraform show import-review.tfplan`. Verify the object's ID, UID, and status
in the console or API. Review the planned changes and any replacement before
applying.

## Import ids

The short form uses the provider's region and project:

```bash
terraform import 'k0rdent_kubernetes_cluster.training' ml-training
```

The long form names them:

```bash
terraform import 'k0rdent_kubernetes_cluster.training' us-texas-1/cp-production/ml-training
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

Keep the original `create_token`, scope, and parent when retrying. The next
apply reads the object under the `id`. If the token shows that the object is
yours, the apply [takes it over](apply-lifecycle.md#changes-during-takeover)
and sends no create. This works for clusters, networks, subnets, security
groups, VPC peerings, file stores, and projects.

If a setting that can't change in place differs, the apply names it and changes
nothing. Set it back and apply again. A network's configured fabric settings,
such as an EVPN `mtu`, an InfiniBand `pkey` or a `partition`, have to match. The
ones you leave out are recorded as the platform reports them.

If nothing shows that the object is yours, the plan and the failed apply give
the line that takes it over. For an instance group, keep at least one pool in
`node_pool` and give each configured pool its current size. This example
recovers a group with two hosts in `gpu-workers`.

```hcl
resource "k0rdent_instance_group" "hosts" {
  id           = "training-01-hosts"
  cluster_type = var.cluster_type
  adopt_uid    = "2b7e1c52-6a0f-4d0b-9f3e-5c1d2a7b8e90"
  node_pool    = { gpu-workers = { size = 2 } }
}
```

First check that no other address, configuration, or workspace manages the object.
If the plan also destroys or replaces it at another address, don't apply that
plan. See [Two addresses for one object](known-limitations.md#two-addresses-for-one-object).
After the apply, you can remove the line. That plans an update that sends nothing.
These cases require additional steps beyond setting `adopt_uid`:

- The error says the create token doesn't match. Set `create_token` back to the
  token the object was made with. If you never set that token, leave
  `create_token` out and use `adopt_uid`.
- The instance group has more hosts than the configuration. Set
  `node_pool["<pool-id>"].size` to the current number for each pool you
  configure. Lower it in the next apply, with
  [`release_instances`](upgrade-to-0-2.md#instance-group-scaling). A cluster
  with more nodes needs no extra step. The plan shows the nodes that the
  takeover removes.
- A webhook subscription with the same URL and event types exists.
  [Take it over](#take-over-a-webhook-subscription) with its `id` and a secret.
- A VPC peering in the same direction has another `id`. The message gives both
  the `id` and the `adopt_uid` line. Set the `id` first. Add `adopt_uid` only if
  no other address, configuration, or workspace manages the peering.
- v0.1.0 made the object without an `id`. See
  [state that v0.1.0 left without a UID](known-limitations.md#state-that-v010-left-without-a-uid).

`adopt_uid` is a proof for an object that the apply finds. It doesn't stop a
create. If nothing has the `id`, the apply creates a new object, also with
`adopt_uid` set. If the object has another UID, but `create_token` shows that
it's yours, the apply takes it over. A webhook subscription is the exception. If
the one you name is gone, turned off, or has another `url` or `event_types`, the
apply refuses and creates nothing.

If two instances in one configuration get the same ID, the plan is refused and
names the resource type and the ID. Give each instance its own token, for
example by including `each.key` or `count.index`. The provider can't see this
[across two provider aliases](known-limitations.md#two-addresses-for-one-object).

## Take over a webhook subscription

The platform never shows a signing secret, so the takeover rotates the
subscription to the one you configure. Set `secret_wo` and `secret_wo_version`
together:

```hcl
resource "k0rdent_webhook_subscription" "events" {
  url               = "https://hooks.example.com/events"
  secret_wo         = var.webhook_signing_secret
  secret_wo_version = 1
  adopt_uid         = "5068ed1b-5ade-4838-b7f7-7eace37c69ad"
}
```

With the default `rotation_overlap`, the secret from before the rotation keeps
working for 24 hours. The platform keeps only one previous secret, and every
apply that takes the subscription over rotates again. If an apply stops before it
saves state, give the receivers the secret in `secret_wo` before you apply
again. You can also wait until the overlap has ended. The plan warns with that
time. Otherwise, receivers that still use the old secret refuse deliveries as
soon as you apply.

If the platform turns off the subscription during rotation, fix the receiver,
remove `adopt_uid`, and apply again. The error gives the commands to import and
remove the disabled subscription.

## Recover a cluster after a lost runner

A runner can die after the platform accepts a create and before Terraform saves
state. Apply again with the same `id`, scope and `create_token`. The apply finds
the cluster by its token, waits for it, sends the changes the configuration has
made since, and saves the row last. If the cluster doesn't settle in time, the
apply saves no row. Apply again.

If you changed a setting that can't change in place, such as `ssh_access` or
the ClusterType, the apply refuses it by name. Restore the original setting and
apply again. Settings you leave out, such as `security_groups`,
`storage_ceiling_gib` or a node pool, stay as they are on the cluster during the
takeover. The [next plan shows any
difference](apply-lifecycle.md#changes-during-takeover).
On a platform without the SSH access listing, the apply warns that it couldn't
compare `ssh_access`.

A teardown pipeline can record the cluster first and then destroy it. It never
creates a missing cluster, and it needs no lookup, extra workspace, import or
state edit. To record a failed cluster only before teardown, set
`adopt_only = true` and use the flow below.

**Module requirement.** Each create token must belong to exactly one state
in one backend and workspace. Generate the token outside Terraform before
the first create. Keep one state per cluster and reuse that token only for
that cluster in its original state. The provider can't tell whether another
state already holds the cluster. If two states hold the same cluster, both
states can delete the cluster. The create token doesn't prevent that, because
a state that has the cluster goes by its UID. Before another state takes a
cluster over, remove it from the first one with
`terraform state rm '<address>'`.

The module has an ephemeral variable and a write-only argument, so it requires
Terraform 1.11 or later or OpenTofu 1.11 or later.

```hcl
terraform {
  required_providers {
    k0rdent = {
      source  = "k0rdent/k0rdent"
      version = "~> 0.2.0"
    }
  }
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

resource "k0rdent_kubernetes_cluster" "test" {
  id                = var.cluster_id
  region            = var.region
  project           = var.project
  cluster_type      = "/v1/regions/us-texas-1/compute/cluster-types/gpu-training"
  adopt_only        = var.adopt_only
  create_token      = var.create_token
  on_create_timeout = "keep"
  display_name      = "acceptance"
  node_pool = {
    "gpu-workers" = { node_count = 2 }
  }
  timeouts {
    create = "3h"
  }
  lifecycle {
    postcondition {
      condition     = var.adopt_only || self.state == "active"
      error_message = "The cluster isn't active."
    }
  }
}
```

With `on_create_timeout = "keep"`, a create that takes too long stays in state
without taint, and the next apply waits for it. The recovery doesn't need this
setting. The postcondition fails a normal apply if the cluster isn't active.
With `adopt_only` it lets a failed or still-creating cluster pass, so that you
can record it before teardown.

Run the teardown in two steps. Use the original backend, workspace, ID, region,
project and token:

```sh
terraform apply -var adopt_only=true
terraform destroy -var adopt_only=true
```

The first step reads the cluster without modifying it or waiting for it to
become ready. What it records depends on what it finds under the ID:

- **A cluster with this create token.** State records the cluster's UID even
  if the cluster has failed or is still being created.
- **No cluster or no proof of ownership.** State gets a row whose
  `uid` is null, and the plan and the apply warn. The next refresh drops that
  row, and the destroy sends nothing.
- **A cluster this state already holds.** The row keeps its UID. If the row is
  tainted, the apply clears the taint and keeps the cluster.

If the provider can't read the cluster, the apply fails and state stays as it
was. Run it again. If the cluster is yours and has no create token, set
`adopt_uid` to its UID. A cluster with another token than `create_token` isn't
recorded while state is empty. Set `create_token` back to the token it was made
with.

The destroy works with either value of `adopt_only`, and with a saved plan.
Before each cancel or delete, the provider reads the cluster again and checks
its UID. Another cluster under the same ID gets nothing. Destroy cancels a
create that's still running before it removes the cluster. If the cluster is
already gone, the destroy ends without an error.

The adopt-only plan warns about each setting that differs from the cluster and
sends none of them. For example, an earlier `cluster_type` version doesn't stop
a teardown. The next plan without `adopt_only` shows the changes.

`adopt_only` on the cluster covers only the cluster. If the configuration has
other resources, the apply can still create, change, or delete those resources.
Check that the plan lists only the cluster before you apply it, or keep the cluster in a
configuration of its own.

If you rename the resource or add `for_each`, add a `moved` block from the old
address to the new one, and plan again. Without one, Terraform plans a delete at
the old address, and the cluster's own `adopt_only` doesn't stop that. If the
plan still destroys or replaces the cluster, don't apply it. See
[Two addresses for one object](known-limitations.md#two-addresses-for-one-object).

When upgrading from v0.1.0, first apply the resource with `adopt_only = false`
and the new `create_token`. This normal update writes the token to the existing
cluster. From then on, the teardown also works if the state is lost.

Unattended recovery requires a backend or runner controller that automatically
reclaims a dead runner's lock after confirming the runner has stopped. Keep
locking enabled.

The token is write-only and never enters plan or state. Keep it outside those
files and use the same value when applying the saved plan. Setting `adopt_only`
back to `false` keeps the same row, so it doesn't replace the cluster, and
ordinary creates still work.

## Retry a cluster create after a timeout

If a run is interrupted while waiting for an accepted create with a verified
UID, state keeps that UID without taint, with or without a `create_token`.
After a timeout, `on_create_timeout = "keep"` does the same. Without it, a
timeout taints the row, even with a token. Terraform can exit with
`execution halted` even when it saves state.
A refused create leaves no state row. Neither does an apply that finds the
object of an earlier run and can't finish it. Apply again with the same
`create_token` or `adopt_uid`. If the platform shows that the object's create
[failed](apply-lifecycle.md#when-the-object-has-failed), state records it, and
the next plan replaces it.

If the platform returns HTTP 201 but the answer is unreadable, the platform
has accepted the create. The provider looks up the cluster by ID. If that
lookup returns 404, the provider stops without sending another create.
Check the cluster in the same project and region before retrying. A 404
at this point does not rule out a cluster that appears later.

If the first request gets no response, a retry can return 409 because the
first request succeeded. A conflict alone does not prove ownership. With a
`create_token`, the provider then treats the cluster as one of an earlier run
and finishes it before it saves a row, also under `keep`. If the final read
returns another UID, the create returns the identity error under any
`on_create_timeout`, even when the run is then interrupted. With a
`create_token`, state records no cluster, and the next apply takes the cluster
over only if it carries that token. Without one, state keeps the verified UID
and Terraform taints the row. The error says how to keep it.

A readback that answers no UID warns and records no failure. One that
answers another UID returns the identity error, as above. A final 404 clears
the row. If the last observation was `active`, the provider leaves
`state` unset until refresh confirms readiness. While the create remains
unsettled, a saved plan schedules an in-place update. Apply waits on the
recorded UID. Use an active-state postcondition to fail a normal apply
until the cluster is ready. An adopt-only apply skips that wait.

A create kept after a timeout or unconfirmed read can fail later.
While evidence is pending, a normal `on_failed = "wait"` plan schedules an
in-place update for a failed create. Apply waits through the
failure window measured from the operation's completion time, then records a
confirmed failure and fails. If the timeout ends first, nothing is deleted.
The next normal plan then replaces the cluster. A create that was cancelled is
replaced the same way. A saved plan checks the failure again before it deletes
anything. `on_failed = "keep"` and adopt-only plans prevent the replacement.

The provider replaces a failed cluster only if something proves that its create
is what failed. That's the operation state recorded for the create, or the
create stages in the cluster's last operation. The platform keeps those stages
for a limited time. For a cluster of an earlier run that no state holds, a last
operation that began exactly when the cluster was created is proof too, after the
stages are gone. A later group or label change removes both. If every stage of
the create is `done` or `skipped`, the create finished, and the provider doesn't
replace the cluster. Without proof, the apply waits for the cluster to recover, then fails and says what to
do. Missing execution ID or completion time in the record leaves only the
stages.

If the cluster reports `active` and its original create execution reports
`succeeded`, the provider stops treating that execution as pending.
A later `failed` response for the same execution cannot justify automatic
replacement. Check the cluster UID and operation history before retrying.
It also doesn't replace a cluster on its own once a refresh or an apply of this
state has read it as `active`, whatever fails later. That memory is in the state.
If you lose the state or import the cluster, only the stages and the start time
count. A cluster that was in use can then look like a failed create, and the
warning or the error says how to keep it.

Without `keep`, a failed create returns an error even when `create_token` is
set. Terraform taints the row and keeps its UID and `failed` state. A normal
retry plans to replace it. To remove it without creating again, plan a destroy
directly. An apply with `adopt_only = true` clears the taint and keeps the
failed cluster as it is. To keep it with a normal apply, see
[Keep a failed cluster](#keep-a-failed-cluster).

## Keep a failed cluster

`terraform untaint` alone doesn't keep a cluster whose create failed. Without the
taint, the provider still plans to replace it. Work in this order:

1. Set `on_failed = "keep"` in the cluster's resource.
2. If the cluster is tainted, run `terraform untaint '<address>'`.
3. Run `terraform plan`. Continue only if it doesn't replace the cluster. The
   first plan lists an update in place that records `on_failed`.
4. Run `terraform apply`. It sends nothing to the platform if nothing else in the
   configuration changed.

Leave `on_failed = "keep"` in place for as long as you want the cluster. Without
it, the next plan can replace the cluster again.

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
