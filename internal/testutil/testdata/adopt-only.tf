terraform {
  required_providers {
    k0rdent = {
      source  = "k0rdent/k0rdent"
      version = "~> 0.2.0"
    }
  }
}

provider "k0rdent" {
  adopt_only = var.adopt_only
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

data "k0rdent_kubernetes_clusters" "recovery" {
  count   = var.adopt_only ? 1 : 0
  id      = var.cluster_id
  region  = var.region
  project = var.project
}

locals {
  adoptees = var.adopt_only ? {
    for cluster in data.k0rdent_kubernetes_clusters.recovery[0].clusters : cluster.id => cluster
    } : {
    (var.cluster_id) = {
      id      = var.cluster_id
      region  = var.region
      project = var.project
    }
  }
}

import {
  for_each = var.adopt_only ? local.adoptees : {}
  to       = k0rdent_kubernetes_cluster.test[each.key]
  identity = {
    id      = each.key
    region  = each.value.region
    project = each.value.project
  }
}

resource "k0rdent_kubernetes_cluster" "test" {
  for_each          = local.adoptees
  id                = each.key
  region            = each.value.region
  project           = each.value.project
  cluster_type      = "/v1/regions/us-texas-1/compute/cluster-types/gpu-training"
  adopt_only        = var.adopt_only
  create_token      = var.create_token
  on_create_timeout = "keep"
  display_name      = var.adopt_only ? null : "acceptance"
  node_pool = {
    "gpu-workers" = { node_count = 2 }
  }
  timeouts {
    create = "10m"
  }
  lifecycle {
    postcondition {
      condition     = var.adopt_only || self.state == "active"
      error_message = "The cluster isn't active."
    }
  }
}
