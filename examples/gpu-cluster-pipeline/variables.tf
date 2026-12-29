variable "endpoint" {
  type        = string
  description = "Base URL of the platform API, without /v1. Null uses the provider's default or K0RDENT_ENDPOINT."
  default     = null
}

variable "region" {
  type        = string
  description = "Region of the existing project."
  nullable    = false
}

variable "project" {
  type        = string
  description = "ID of the existing project."
  nullable    = false
}

variable "api_version" {
  type        = string
  description = "Deployed API version supplied by the platform operator."
  nullable    = false
}

variable "cluster_id" {
  type        = string
  description = "ID to give the cluster in the project."
  nullable    = false
}

variable "cluster_type_id" {
  type        = string
  description = "ID of a Kubernetes ClusterType with system CPU and GPU worker pools."
  nullable    = false
}

variable "cluster_type_version_id" {
  type        = string
  description = "UUID of the exact ClusterType version to bind."
  nullable    = false
}

variable "system_pool_id" {
  type        = string
  description = "ID of the amd64 worker pool that runs system workloads."
  nullable    = false
}

variable "worker_pools" {
  type = map(object({
    node_count = number
    labels     = optional(map(string))
    taints = optional(list(object({
      key    = string
      value  = optional(string)
      effect = string
    })))
  }))
  description = "Node count, labels and taints for every worker pool, keyed by pool ID. Leave labels or taints out to keep the ClusterType's defaults."
  nullable    = false

  validation {
    condition = alltrue([
      for pool in values(var.worker_pools) :
      try(pool.node_count >= 0 && floor(pool.node_count) == pool.node_count, false)
    ])
    error_message = "Every worker pool needs a nonnegative whole-number node_count."
  }
}
