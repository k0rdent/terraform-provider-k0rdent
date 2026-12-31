# `chosen` is your k0rdent_cluster_type data source.
data "k0rdent_tenant_quota" "org" {
  organization_id = "org-example"
}

locals {
  gpu_workers = 8
}

# Warn if the pool can't fit the organization's quota. This doesn't check
# hardware is free. Don't compute `node_count` from `headroom`. It leaves out
# the nodes this cluster already uses, so the next apply can shrink the pool.
check "node_quota" {
  assert {
    # Compares with the limit only, so it misses nodes other clusters use.
    # Control-plane nodes count toward the quota too. A null limit passes.
    condition = alltrue([
      for scope in try(data.k0rdent_tenant_quota.org.dimensions["node_count"].scopes, []) :
      local.gpu_workers <= coalesce(scope.limit, local.gpu_workers)
    ])
    error_message = "The organization's node quota is below ${local.gpu_workers} workers."
  }
}

resource "k0rdent_kubernetes_cluster" "training" {
  id           = "training"
  cluster_type = data.k0rdent_cluster_type.chosen.self_link

  node_pool = {
    "gpu-workers" = {
      node_count = local.gpu_workers
    }
  }
}
