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
  endpoint    = var.endpoint
  region      = var.region
  project     = var.project
  api_version = var.api_version
}

data "k0rdent_cluster_type_version" "pinned" {
  cluster_type = var.cluster_type_id
  version_id   = var.cluster_type_version_id
}

locals {
  catalog_workers = {
    for pool in data.k0rdent_cluster_type_version.pinned.node_pools :
    pool.id => pool if pool.role == "worker"
  }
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
  mismatched_labels = [
    for id, pool in local.named_workers : id
    if tomap(coalesce(pool.labels, {})) != var.worker_pools[id].labels
  ]
  mismatched_taints = [
    for id, pool in local.named_workers : id
    if toset(coalesce(pool.taints, [])) != var.worker_pools[id].taints
  ]
}

resource "k0rdent_kubernetes_cluster" "pipeline" {
  id           = var.cluster_id
  cluster_type = data.k0rdent_cluster_type_version.pinned.self_link

  node_pool = {
    for id, pool in var.worker_pools : id => { node_count = pool.node_count }
  }

  lifecycle {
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
    precondition {
      condition     = length(local.mismatched_labels) == 0
      error_message = "Expected labels must match the platform presets. Check pools: ${join(", ", local.mismatched_labels)}."
    }
    precondition {
      condition     = length(local.mismatched_taints) == 0
      error_message = "Expected taints must match the platform presets. Check pools: ${join(", ", local.mismatched_taints)}."
    }
  }
}
