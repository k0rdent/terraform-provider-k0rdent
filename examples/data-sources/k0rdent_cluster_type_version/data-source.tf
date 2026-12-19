# Copy the version_id from k0rdent_cluster_type_versions.
data "k0rdent_cluster_type_version" "training" {
  cluster_type = "gpu-training"
  version_id   = "22222222-2222-2222-2222-222222222222"

  lifecycle {
    postcondition {
      condition     = self.status == "available"
      error_message = "Choose an available version before creating a cluster."
    }
  }
}

output "worker_pools" {
  description = "Every worker pool in the pinned version, keyed by pool ID."
  value = {
    for pool in data.k0rdent_cluster_type_version.training.node_pools : pool.id => {
      role               = pool.role
      machine_type       = pool.machine_type
      node_count_min     = pool.node_count_min
      node_count_default = pool.node_count_default
      node_count_max     = pool.node_count_max
    } if pool.role == "worker"
  }
}
