variable "ops_public_key" {
  description = "SSH public key for the ops user, in authorized_keys format."
  type        = string
}

variable "worker_count" {
  description = "Set this to 3 when releasing one of the original four workers."
  type        = number
  default     = 4
}

variable "worker_ids_to_release" {
  description = "Provide the IDs of the deprovisioned workers to release in the same plan that lowers worker_count."
  type        = set(string)
  default     = []
}

data "k0rdent_cluster_type" "gpu" {
  id = "gpu-training"
}

resource "k0rdent_instance_group" "hosts" {
  id           = "training-01-hosts"
  cluster_type = data.k0rdent_cluster_type.gpu.self_link
  display_name = "Training hosts"

  node_pool = {
    gpu-workers = {
      size = var.worker_count
    }
  }

  release_instances = {
    gpu-workers = var.worker_ids_to_release
  }

  # Set when hosts are built. Changing it replaces the group, which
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
}
