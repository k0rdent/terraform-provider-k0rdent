---
page_title: "ClusterType upgrades"
subcategory: "Operations"
description: |-
  Check what a deployment supports before changing a cluster's pinned ClusterType version.
---

# ClusterType upgrades

The API v1.3.2 contract
declares `upgradeCluster` and marks it "Not yet applied: declared ahead of its implementation."
Ask your platform operator whether the deployed build supports it before
planning an in-place upgrade. See the [support matrix](support-matrix.md)
for release pairings tested on hardware.

## What the API declares

`POST /v1/regions/{region}/projects/{project}/compute/clusters/{id}/upgrade`
accepts a cluster in settled `active` state. Each call targets the immediate
next `available` version of the same ClusterType. The optional
`clusterTypeVersionId` selects that version explicitly. If omitted, the API
chooses it, skipping draft and deprecated versions. A target must carry
Kubernetes configuration. A later target takes one call per available version.

The request dispatches an asynchronous workflow that applies the target
ClusterDeployment configuration and cluster template. During the upgrade the
cluster reports `updating`. On success it returns to `active` bound to the
target version. On failure it settles in `failed` with the previous version
still bound. The operation rejects a retry from `failed` with HTTP 409.
The declared workflow preserves node counts, reservations and network topology.
Hosted control planes follow the same workflow and keep their HCPConfig settings.

## Upgrade refusals in API v1.3.2

- An upgrade that changes the cluster template returns HTTP 422 if a pool
  still uses a label or taint key reserved on its machines. The error names
  the pool and key. Set that pool's `labels` or `taints` in `node_pool`,
  whichever carries the key, to a set without it, such as `{}` or `[]`, and
  apply that change. Then retry the upgrade. See
  [Pool labels and taints](../resources/kubernetes_cluster.md#pool-labels-and-taints).
- An upgrade returns HTTP 409 with reason `CONFLICT_STATE` while a node
  replacement on a standalone control plane is incomplete. Ask your platform
  operator to add the replacement node, then retry the upgrade.

## What to do in Terraform

On a deployment that implements the operation, pin the next available version
of the same ClusterType with Kubernetes configuration. Review the plan, keep
counts within the target pool bounds and apply. The resource reference describes
how the provider handles multiple steps and interrupted upgrades.
[Cluster resource version changes](../resources/kubernetes_cluster.md#required)

When the platform advances an owned cluster in place, refresh reports the
actual binding in `cluster_type_resolved` and its Kubernetes version in
`kubernetes_version`. With the same declared version pin, plan warns and
schedules no version change. Older state may lack evidence of the original
pin. In that case, plan warns and waits for an explicit pin edit before
attempting an upgrade.

Set `cluster_type` to the observed binding to adopt it as the declared pin,
or choose a later available version to upgrade. An explicitly lower pin
still fails at apply. A normal `terraform destroy` can delete the cluster
with that configuration. If an older configuration sets
`ignore_changes = [cluster_type]`, remove that setting to let Terraform act
on later pin edits.

On a deployment where the operation is unavailable, keep the existing cluster
on its pinned version. To move to another version, create a separate cluster
at the target version with a different cluster ID and its own Terraform state.
Move workloads and data before destroying the old cluster. In API v1.3.1, `createCluster` can bind a new
cluster directly to an available version. Check quota for both clusters before
running them together.

Choose a ClusterType that already defines every worker pool you expect to use.
Set each pool's initial count within its catalog bounds. The `scaleCluster` operation can
resize an eligible pool already on the cluster. The API has no operation to
add or remove a pool on that cluster. If you need a different pool set, choose
a ClusterType with those pools when creating the replacement cluster.
