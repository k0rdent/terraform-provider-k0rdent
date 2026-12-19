# Choose a ClusterType version by number, even if several share a Kubernetes release.
data "k0rdent_cluster_type_versions" "training" {
  cluster_type = "gpu-training"
  status       = "available"
  version      = 2

  lifecycle {
    postcondition {
      condition     = length(self.versions) == 1
      error_message = "Expected one available version of the selected cluster type."
    }
  }
}

data "k0rdent_cluster_type_version" "selected" {
  cluster_type = data.k0rdent_cluster_type_versions.training.cluster_type
  version_id   = one(data.k0rdent_cluster_type_versions.training.versions).version_id
}

locals {
  worker_pools = {
    for pool in data.k0rdent_cluster_type_version.selected.node_pools :
    pool.id => pool if pool.role == "worker"
  }
}

output "worker_pools" {
  description = "Worker definitions and count bounds for this exact version."
  value       = local.worker_pools
}

# A missing worker pool ID stops the plan.
variable "worker_counts" {
  description = "Initial node counts keyed by worker pool ID. Choose a count within each pool's bounds."
  type        = map(number)
  default     = { gpu-workers = 2 }
}

resource "k0rdent_kubernetes_cluster" "pinned" {
  id           = "training-pinned"
  cluster_type = data.k0rdent_cluster_type_version.selected.self_link
  node_pool = {
    for id in keys(local.worker_pools) : id => { node_count = var.worker_counts[id] }
  }
}
