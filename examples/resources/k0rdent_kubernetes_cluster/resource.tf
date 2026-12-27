variable "ops_public_key" {
  description = "SSH public key for the ops user, in authorized_keys format."
  type        = string
}

data "k0rdent_cluster_type" "gpu" {
  id = "gpu-training"
}

resource "k0rdent_kubernetes_cluster" "training" {
  id           = "training-01"
  cluster_type = data.k0rdent_cluster_type.gpu.self_link
  display_name = "Training cluster"

  node_pool = {
    gpu-workers = {
      node_count = 4
    }
  }

  # Merged with the provider's `default_tags` into `tags_all`. These win.
  tags = {
    team = "research"
  }

  # Set when nodes are built. Changing it replaces the cluster, which
  # needs `allow_replace = true`.
  ssh_access = [
    {
      username = "ops"
      sudo     = "ALL=(ALL) NOPASSWD:ALL"
    },
  ]
  # Write-only, so never stored, and an import plans clean. Needs Terraform
  # 1.11 or later.
  ssh_public_keys_wo = {
    ops = [trimspace(var.ops_public_key)]
  }

  timeouts {
    create = "45m"
  }
}

# Pinned to a version. Change `version_id` to a later one to upgrade in place.
# The update timeout covers the whole upgrade.
data "k0rdent_cluster_type_version" "inference" {
  cluster_type = "gpu-inference"
  version_id   = "aaaaaaaa-0000-4000-8000-000000000004"
}

resource "k0rdent_kubernetes_cluster" "inference" {
  id           = "inference-01"
  cluster_type = data.k0rdent_cluster_type_version.inference.self_link

  timeouts {
    update = "2h"
  }
}

# Security groups on the cluster, applied in list order. Leave
# `security_groups` out to leave them alone, or set `[]` to remove them all.
resource "k0rdent_security_group" "api" {
  id = "api-from-office"

  ingress {
    action             = "permit"
    protocol           = "tcp"
    source_prefix      = "203.0.113.0/24"
    destination_prefix = "0.0.0.0/0"

    destination_port_range = "6443"
  }
}

resource "k0rdent_kubernetes_cluster" "filtered" {
  id           = "filtered-01"
  cluster_type = data.k0rdent_cluster_type.gpu.self_link

  security_groups = [k0rdent_security_group.api.id]
}

# Distinct labels and taints for each worker pool, set at create and changed
# in place. This needs a region whose ClusterType lists `cpu-workers` and
# `gpu-workers` as worker pools. Leave either argument out to keep the
# ClusterType's defaults untouched. Removing `taints` after setting it removes
# the pool's taints. Removing `labels` leaves the labels as they are. The
# provider writes the pool's set on the platform. How Nodes take it is the
# ClusterType template's behavior.
data "k0rdent_cluster_type" "mixed" {
  id = "mixed-cpu-gpu"
}

resource "k0rdent_kubernetes_cluster" "shared" {
  id           = "shared-01"
  cluster_type = data.k0rdent_cluster_type.mixed.self_link

  node_pool = {
    cpu-workers = {
      node_count = 3
      labels     = { role = "system" }
      taints     = [{ key = "dedicated", value = "system", effect = "NoSchedule" }]
    }
    gpu-workers = {
      node_count = 2
      labels     = { role = "gpu" }
      taints = [
        { key = "dedicated", value = "gpu", effect = "NoSchedule" },
        # A controller removes this from each node once it's ready. The
        # pool's set keeps it for nodes that join later.
        { key = "example.com/startup", value = "pending", effect = "NoSchedule" },
      ]
    }
  }
}

# Every taint the pool has, ClusterType defaults and changes made another way
# included. `taints` holds only what the configuration writes.
output "gpu_worker_taints" {
  description = "The taints the GPU worker pool carries, as read back from the cluster."
  value       = k0rdent_kubernetes_cluster.shared.node_pool["gpu-workers"].effective_taints
}
