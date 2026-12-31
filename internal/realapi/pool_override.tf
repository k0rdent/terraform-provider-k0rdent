resource "k0rdent_kubernetes_cluster" "this" {
  node_pool = merge(local.cluster_node_pool, {
    for id, count in var.pool_check_counts : id => { node_count = count }
    }, {
    for id, value in var.pool_check_labels : id => {
      node_count = var.pool_check_counts[id]
      labels     = merge(local.pool_check_defaults[id].labels, { "walkthrough.example.com/pool" = value })
      taints = concat(
        [for t in local.pool_check_defaults[id].taints : t if t.key != "walkthrough.example.com/pool" || t.effect != "PreferNoSchedule"],
        [{ key = "walkthrough.example.com/pool", value = value, effect = "PreferNoSchedule" }],
        id == var.pool_check_startup_pool ? [{ key = "walkthrough.example.com/startup", value = "pending", effect = "PreferNoSchedule" }] : []
      )
    }
  })
}
