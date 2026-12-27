terraform {
  required_version = ">= 1.11"
  required_providers {
    k0rdent = {
      source = "k0rdent/k0rdent"
    }
  }
}

variable "cluster_type" {
  type = string
}

variable "enable_peering" {
  type    = bool
  default = false
}

data "k0rdent_cluster_type" "chosen" {
  id = var.cluster_type
}

resource "k0rdent_kubernetes_cluster" "owner" {
  for_each     = toset(["left", "right"])
  id           = "real-api-peering-${each.key}"
  cluster_type = data.k0rdent_cluster_type.chosen.self_link
  node_pool    = { for p in data.k0rdent_cluster_type.chosen.node_pools : p.id => { node_count = coalesce(p.node_count_min, 0) } }
}

data "k0rdent_vpc" "owner" {
  for_each = k0rdent_kubernetes_cluster.owner
  id       = each.value.vpc

  lifecycle {
    postcondition {
      condition     = self.state == "active"
      error_message = "The peering owner must have an active VPC."
    }
  }
}

resource "k0rdent_vpc_peering" "test" {
  count      = var.enable_peering ? 1 : 0
  id         = "real-api-peering"
  vpc        = data.k0rdent_vpc.owner["left"].id
  remote_vpc = data.k0rdent_vpc.owner["right"].id

  lifecycle {
    precondition {
      condition     = data.k0rdent_vpc.owner["left"].id != data.k0rdent_vpc.owner["right"].id
      error_message = "The owners must have different VPCs."
    }
    postcondition {
      condition     = self.state == "active"
      error_message = "The API must return an active peering."
    }
  }
}
