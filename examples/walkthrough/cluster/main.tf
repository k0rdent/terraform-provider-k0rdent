# One Kubernetes cluster, in a project you already have, with your SSH key on
# every node. Set the values in terraform.tfvars, next to this file.

variable "prefix" {
  type        = string
  description = "Starts every name here, so two people running the walkthrough don't collide. Your own, such as your username."

  validation {
    condition     = can(regex("^[a-z]([-a-z0-9]{0,30}[a-z0-9])?$", var.prefix))
    error_message = "Set prefix in terraform.tfvars to something of your own, such as your username: lower-case letters, digits and hyphens."
  }
}

variable "region" {
  type        = string
  description = "A region from look."

  validation {
    condition     = var.region != ""
    error_message = "Set region in terraform.tfvars to a region from look."
  }
}

variable "project" {
  type        = string
  description = "A project id from look."

  validation {
    condition     = var.project != ""
    error_message = "Set project in terraform.tfvars to a project id from look."
  }
}

variable "cluster_type" {
  type        = string
  description = "A cluster type from look, in that region."

  validation {
    condition     = var.cluster_type != ""
    error_message = "Set cluster_type in terraform.tfvars to a cluster type look listed under your region."
  }
}

variable "ssh_public_key_file" {
  type        = string
  description = "Your SSH public key, put on every node for the user ops."

  validation {
    condition     = fileexists(pathexpand(var.ssh_public_key_file))
    error_message = "Set ssh_public_key_file in terraform.tfvars to your own public key, such as ~/.ssh/id_ed25519.pub."
  }
}

locals {
  name = "${var.prefix}-walkthrough"
}

terraform {
  # ssh_public_keys_wo is write-only, which needs 1.11.
  required_version = ">= 1.11"

  required_providers {
    k0rdent = {
      source  = "k0rdent/k0rdent"
      version = "~> 0.2.0"
    }
  }
}

# The endpoint and the credential come from K0RDENT_* in the environment.
# See setup.sh.
provider "k0rdent" {
  region = var.region
}

# Read first, so a wrong id stops the plan before anything is created.
data "k0rdent_project" "this" {
  id = var.project
}

data "k0rdent_cluster_type" "chosen" {
  id = var.cluster_type
}

data "k0rdent_cluster_types" "available" {
  status = "available"
}

locals {
  # The pools you can resize. Control-plane pools can't be.
  worker_pools = [for p in data.k0rdent_cluster_type.chosen.node_pools : p if p.role == "worker"]
  # The first of them. This works with any cluster type.
  workers = local.worker_pools[0]
}

resource "k0rdent_kubernetes_cluster" "walkthrough" {
  id           = local.name
  project      = data.k0rdent_project.this.id
  cluster_type = data.k0rdent_cluster_type.chosen.self_link
  display_name = "${var.prefix} walkthrough"

  # Start the pool as small as the cluster type allows. coalesce() gives 0
  # when the type sets no minimum.
  node_pool = {
    (local.workers.id) = {
      node_count = coalesce(local.workers.node_count_min, 0)
    }
  }

  # Set when nodes are built. Changing the key later replaces the cluster,
  # which needs `allow_replace = true` here. The key is write-only: sent on
  # the create and never stored, so an import of this cluster plans clean.
  ssh_access = [
    {
      username = "ops"
      sudo     = "ALL=(ALL) NOPASSWD:ALL"
    },
  ]
  ssh_public_keys_wo = {
    ops = [trimspace(file(pathexpand(var.ssh_public_key_file)))]
  }

  # A create or a delete waits up to 3 hours by default, as long as building
  # or freeing the hardware takes. No timeouts block here, so an import of
  # this cluster plans no changes.

  lifecycle {
    # Fail the plan if the cluster type isn't available in this region.
    precondition {
      condition     = contains([for ct in data.k0rdent_cluster_types.available.cluster_types : ct.id], var.cluster_type)
      error_message = "Cluster type ${var.cluster_type} isn't available in region ${var.region}. Run look again for the ones that are."
    }
  }
}

output "cluster" {
  description = "Cluster identity, Kubernetes version and reported state."
  value = {
    id                 = k0rdent_kubernetes_cluster.walkthrough.id
    state              = k0rdent_kubernetes_cluster.walkthrough.state
    kubernetes_version = k0rdent_kubernetes_cluster.walkthrough.kubernetes_version
    written            = k0rdent_kubernetes_cluster.walkthrough.cluster_type
    bound              = k0rdent_kubernetes_cluster.walkthrough.cluster_type_resolved
  }
}
