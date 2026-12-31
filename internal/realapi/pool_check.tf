variable "pool_check_counts" {
  type = map(number)
}

variable "pool_check_labels" {
  type = map(string)
}

variable "pool_check_startup_pool" {
  type    = string
  default = ""
}

variable "pool_check_source_defaults" {
  type = map(object({
    labels = map(string)
    taints = list(object({ key = string, value = string, effect = string }))
  }))
  default = null
}

locals {
  pool_check_catalog_defaults = {
    for p in local.worker_pools : p.id => {
      labels = {
        for key, value in coalesce(p.labels, {}) : key => value
        if(!can(regex("^(cluster\\.x-k8s\\.io/|topology\\.cluster\\.x-k8s\\.io/|machine-template-hash$|ufo\\.mirantis\\.com/networkbundle$)", key))
          && (!can(regex("^([^/]*\\.)?(kubernetes\\.io|k8s\\.io)/", key))
        || can(regex("^([^/]*\\.)?(kubelet|node)\\.kubernetes\\.io/|^(kubernetes\\.io/(hostname|os|arch)|beta\\.kubernetes\\.io/(os|arch|instance-type)|topology\\.kubernetes\\.io/(zone|region)|failure-domain\\.beta\\.kubernetes\\.io/(zone|region))$", key))))
      }
      taints = [
        for t in coalesce(p.taints, []) : t
        if t.key == "node.kubernetes.io/out-of-service" || !can(regex("^(node\\.kubernetes\\.io/|node\\.cloudprovider\\.kubernetes\\.io/|node-role\\.kubernetes\\.io/master$|node\\.cluster\\.x-k8s\\.io/(uninitialized|outdated-revision)$)", t.key))
      ]
    } if contains(keys(var.pool_check_labels), p.id)
  }
  pool_check_defaults = var.pool_check_source_defaults == null ? local.pool_check_catalog_defaults : var.pool_check_source_defaults
}

output "pool_check_defaults" {
  value = local.pool_check_defaults
}
