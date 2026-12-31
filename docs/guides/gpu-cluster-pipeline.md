---
page_title: "GPU cluster pipeline"
subcategory: "Walkthroughs"
description: |-
  Pin a cluster type version and configure GPU worker pools.
---

# GPU cluster pipeline

This example creates a Kubernetes cluster in an existing project. It pins one
ClusterType version and sets the count for every worker pool, including pools
that start empty. The ClusterType supplies the control plane, hardware, image
and worker registration settings.

Save the [configuration files](#example-files) together in one directory.
Check the
[support matrix](support-matrix.md) before choosing a CLI or relying
on behavior that needs a particular platform build.

## Choose a ClusterType version

Use provider 0.2.x for `uid`, `api_endpoint`, and
`cluster_ca_certificate`. Give the
runner access to the provider through the registry or a Terraform provider
mirror. Set the service account credential in the runner's environment.
[Provider installation](install.md) · [Pipeline authentication](authentication.md)

Choose an available Kubernetes ClusterType version with an amd64 system worker
pool, a GPU worker pool and defaults for any control-plane pools. Use
`k0rdent_cluster_type_versions` to find the version UUID and
`k0rdent_cluster_type_version` to inspect its pool IDs, roles, machine type
references, count bounds and preset scheduling metadata. Confirm the hardware,
architecture and provisioning image behind each machine type with the platform
operator. The catalog returns a reference to the MachineType. The MachineType
pins the hardware and provisioning configuration.
In API v1.3.1, `getClusterTypeVersion` reports the pool machine types.
[Version data source](../data-sources/cluster_type_version.md)

## Set the variables

From this directory, save a `terraform.tfvars` file with the following shape.
Replace the example endpoint, region, project, ClusterType ID, version UUID
and pool IDs with values from your deployment.

```hcl
endpoint                = "https://api.example.com"
region                  = "region-1"
project                 = "training"
cluster_id              = "training-cluster"
cluster_type_id         = "mixed-compute"
cluster_type_version_id = "11111111-1111-4111-8111-111111111111"
system_pool_id          = "system-cpu"

worker_pools = {
  system-cpu = {
    node_count = 3
    labels     = { "workload.example.com/pool" = "system" }
  }
  gpu = {
    node_count = 1
    labels     = { "workload.example.com/pool" = "gpu" }
    taints = [{
      key    = "workload.example.com/pool"
      value  = "gpu"
      effect = "NoSchedule"
    }]
  }
  general-cpu = {
    node_count = 0
  }
}
```

Include every worker pool from the pinned version. Use zero for an idle pool
if its bounds and future scale needs allow it. Otherwise use at least its
catalog minimum. The example requires at least two nodes in the system pool.
Use three if the pool's bounds and available capacity allow it. A GPU worker
pool can start at zero and grow later on a platform with API v1.3.2 or later.
[Scale from zero](../resources/kubernetes_cluster.md#known-platform-limitations)

Set `labels` and `taints` to replace the pool's whole default set. Omit either
field when you create the cluster to keep the ClusterType's defaults. If you
set `taints` and omit them later, the pool loses its taints. Setting either
field needs API v1.3.2 or later. Keys can have a DNS prefix, such as `example.com/pool`, or none, such
as `dedicated`. For a taint without a value, omit `value`.
[Worker pool labels and taints](worker-pool-metadata.md)

Omit `endpoint` to use the provider's usual endpoint resolution. Credentials go
in the environment.

## Plan and create

This example assumes the runner keeps its state. If your pipeline needs to
destroy a cluster after a runner loses its state, use the
[recovery module](import.md#recover-a-cluster-after-a-lost-runner)
from the first apply. Keep a unique `create_token` for that deployment. A token
generated after the runner fails cannot prove which cluster the runner created.

```sh
terraform init
terraform plan
terraform apply
```

The example's plan checks for missing worker pools, unrecognized pool IDs, and
counts outside the pinned ClusterType's bounds. Label or taint keys with
invalid syntax fail validation, including during destroy planning.

Reserved keys fail the plan for a new cluster. For an in-place edit, a forced
replacement (`-replace`), or a tainted cluster, the plan warns about reserved
keys and apply rejects them. For a forced replacement or a tainted cluster,
apply stops before deleting the existing cluster.

Terraform sends each worker pool's count and the labels and taints you set.
The platform uses its defaults for the control plane.

The example needs the pinned ClusterType version to plan a create or an edit.
If that catalog read fails during `terraform destroy`, the run warns and can
still delete the cluster.

The apply exposes the cluster's `uid`, `api_endpoint` and
`cluster_ca_certificate`. The CA is PEM when the platform supplies it. A
hosted control plane reports no CA through the cluster endpoint. Get its trust
bundle from the kubeconfig when that bundle is present. Terraform omits null
root outputs.
In API v1.3.1, `getCluster` reports the control-plane endpoint when available.
[Kubeconfig access](../ephemeral-resources/cluster_kubeconfig.md)

## Schedule workloads

The platform registers workers with their pool's labels and taints.
Worker labels require a ClusterTemplate built with the `cluster-nico` chart
0.11.2 or later. Use those labels in a Pod's `nodeSelector` to choose a pool,
and add tolerations for the taints on that pool. A toleration permits
scheduling on a tainted node. The selector constrains where the Pod can land.
For the example GPU pool above, a Pod spec would include the following fields.
In API v1.3.1, `getClusterTypeVersion` reports the labels and taints that
worker nodes register with.

```yaml
nodeSelector:
  workload.example.com/pool: gpu
tolerations:
  - key: workload.example.com/pool
    operator: Equal
    value: gpu
    effect: NoSchedule
```

Request the GPU resource advertised by the cluster in the container's
resource limits. For system workloads, select the system pool's label
and `kubernetes.io/arch: amd64`. Tolerate any applicable system pool taints.
Check that the expected GPU resource appears in the worker nodes' capacity
before scheduling GPU workloads. Ask the platform operator which GPU setup
the selected image provides.

Check the Kubernetes Nodes themselves to see their current labels and taints. On API v1.3.2,
Terraform refresh reads each worker pool's own labels and taints. When Terraform
creates a cluster, the API copies the ClusterType defaults into each pool.
Upgrades keep the pool's own values. On API v1.3.1, refresh reads the worker pool
labels and taints from the bound ClusterType version, so an upgrade can change
them. If the API reports a pool without labels or taints, the corresponding
attribute is null.

Instance and pool IDs identify infrastructure inventory. The API doesn't
map them to Kubernetes Node UIDs.
In API v1.3.1, `getCluster` reports pool counts and `listInstances` reports
the pool for each instance.

## Change capacity or version

To grow or shrink a pool, change its `node_count` in the variables and run
`terraform plan` and `terraform apply` again. Keep the same pool IDs. The
platform chooses which machines to remove during shrink. Use zero only where
the API allows it. An idle pool stays in the catalog even if the live cluster
omits it. A resize can't add or remove a pool definition.

Growing a pool from zero needs a platform with API v1.3.2 or later.
API v1.3.1 can reject a resize with HTTP 422 if the pool has no bound reservation.
In API v1.3.1, `scaleCluster` takes absolute counts for existing pools.

To move the cluster to a newer version, set
`cluster_type_version_id` to the next available version of the same
ClusterType. Choose a version with Kubernetes configuration and keep the
worker counts within the bounds of both versions.
Check the plan for an in-place update before applying. The upgrade guide says
what the platform does and which clusters it may not upgrade yet.
[ClusterType upgrades](cluster-type-upgrades.md)

When you're finished with the cluster, run `terraform destroy` with the same
variables and state.

## Example files

Save `main.tf`, `variables.tf` and `outputs.tf` in the same directory.

### `examples/gpu-cluster-pipeline/main.tf`

```terraform
terraform {
  required_version = ">= 1.3"

  required_providers {
    k0rdent = {
      source  = "k0rdent/k0rdent"
      version = "~> 0.2.0"
    }
  }
}

provider "k0rdent" {
  endpoint = var.endpoint
  region   = var.region
  project  = var.project
}

data "k0rdent_cluster_type_version" "pinned" {
  for_each = toset(regexall("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$", lower(var.cluster_type_version_id)))

  cluster_type      = var.cluster_type_id
  version_id        = each.key
  allow_unavailable = true
}

locals {
  catalog_workers = merge([
    for version in data.k0rdent_cluster_type_version.pinned : {
      for pool in coalesce(version.node_pools, []) : pool.id => pool if pool.role == "worker"
    }
  ]...)
  configured_workers = toset(keys(var.worker_pools))
  catalog_worker_ids = toset(keys(local.catalog_workers))
  missing_workers    = setsubtract(local.catalog_worker_ids, local.configured_workers)
  unknown_workers    = setsubtract(local.configured_workers, local.catalog_worker_ids)
  named_workers = {
    for id in setintersection(local.catalog_worker_ids, local.configured_workers) :
    id => local.catalog_workers[id]
  }
  out_of_bounds = [
    for id, pool in local.named_workers : id
    if var.worker_pools[id].node_count < coalesce(pool.node_count_min, 0) ||
    (pool.node_count_max == null ? false : var.worker_pools[id].node_count > pool.node_count_max)
  ]
}

resource "k0rdent_kubernetes_cluster" "pipeline" {
  id           = var.cluster_id
  cluster_type = "/v1/regions/${var.region}/compute/cluster-types/${var.cluster_type_id}/versions/${lower(var.cluster_type_version_id)}"

  node_pool = {
    for id, pool in var.worker_pools : id => {
      node_count = pool.node_count
      # Null keeps the ClusterType's defaults. The provider checks the rest.
      labels = pool.labels
      taints = pool.taints
    }
  }

  lifecycle {
    precondition {
      condition     = anytrue([for version in data.k0rdent_cluster_type_version.pinned : version.self_link != null])
      error_message = "Can't resolve ClusterType ${var.cluster_type_id} version ${var.cluster_type_version_id}. Check that cluster_type_version_id is an existing version UUID for this ClusterType and that the provider credential can read the catalog."
    }
    precondition {
      condition     = length(local.missing_workers) == 0
      error_message = "Set an explicit node_count for every worker pool. Missing pools: ${join(", ", sort(tolist(local.missing_workers)))}."
    }
    precondition {
      condition     = length(local.unknown_workers) == 0
      error_message = "Use worker pool IDs from the pinned ClusterType version. Unknown worker pools: ${join(", ", sort(tolist(local.unknown_workers)))}."
    }
    precondition {
      condition     = contains(local.catalog_worker_ids, var.system_pool_id) && try(var.worker_pools[var.system_pool_id].node_count >= 2, false)
      error_message = "Set system_pool_id to a worker pool and configure at least two nodes for it."
    }
    precondition {
      condition     = length(local.out_of_bounds) == 0
      error_message = "Use counts within the pinned ClusterType version's bounds. Check pools: ${join(", ", local.out_of_bounds)}."
    }
  }
}
```

### `examples/gpu-cluster-pipeline/outputs.tf`

```terraform
output "uid" {
  description = "Platform UID of the cluster."
  value       = k0rdent_kubernetes_cluster.pipeline.uid
}

output "api_endpoint" {
  description = "Kubernetes API URL, null until the platform reports it."
  value       = k0rdent_kubernetes_cluster.pipeline.api_endpoint
}

output "cluster_ca_certificate" {
  description = "PEM CA bundle from the cluster endpoint, null when the platform omits it."
  value       = k0rdent_kubernetes_cluster.pipeline.cluster_ca_certificate
}
```

### `examples/gpu-cluster-pipeline/variables.tf`

```terraform
variable "endpoint" {
  type        = string
  description = "Base URL of the platform API, without /v1. Null uses the provider's default or K0RDENT_ENDPOINT."
  default     = null
}

variable "region" {
  type        = string
  description = "Region of the existing project."
  nullable    = false
}

variable "project" {
  type        = string
  description = "ID of the existing project."
  nullable    = false
}

variable "cluster_id" {
  type        = string
  description = "ID to give the cluster in the project."
  nullable    = false
}

variable "cluster_type_id" {
  type        = string
  description = "ID of a Kubernetes ClusterType with system CPU and GPU worker pools."
  nullable    = false
}

variable "cluster_type_version_id" {
  type        = string
  description = "UUID of the exact ClusterType version to bind."
  nullable    = false
}

variable "system_pool_id" {
  type        = string
  description = "ID of the amd64 worker pool that runs system workloads."
  nullable    = false
}

variable "worker_pools" {
  type = map(object({
    node_count = number
    labels     = optional(map(string))
    taints = optional(list(object({
      key    = string
      value  = optional(string)
      effect = string
    })))
  }))
  description = "Node count, labels and taints for every worker pool, keyed by pool ID. Leave labels or taints out to keep the ClusterType's defaults."
  nullable    = false

  validation {
    condition = alltrue([
      for pool in values(var.worker_pools) :
      try(pool.node_count >= 0 && floor(pool.node_count) == pool.node_count, false)
    ])
    error_message = "Every worker pool needs a nonnegative whole-number node_count."
  }
}
```
