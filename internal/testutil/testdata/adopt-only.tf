terraform {
  required_providers {
    k0rdent = {
      source  = "k0rdent/k0rdent"
      version = "~> 0.2.0"
    }
  }
}

variable "adopt_only" {
  type    = bool
  default = false
}

variable "cluster_id" {
  type = string
}

variable "region" {
  type    = string
  default = null
}

variable "project" {
  type    = string
  default = null
}

variable "create_token" {
  type      = string
  ephemeral = true
}

resource "k0rdent_kubernetes_cluster" "test" {
  id                = var.cluster_id
  region            = var.region
  project           = var.project
  cluster_type      = "/v1/regions/us-texas-1/compute/cluster-types/gpu-training"
  adopt_only        = var.adopt_only
  create_token      = var.create_token
  on_create_timeout = "keep"
  display_name      = "acceptance"
  node_pool = {
    "gpu-workers" = { node_count = 2 }
  }
  timeouts {
    create = "3h"
  }
  lifecycle {
    postcondition {
      condition     = var.adopt_only || self.state == "active"
      error_message = "The cluster isn't active."
    }
  }
}
