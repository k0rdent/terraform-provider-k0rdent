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
