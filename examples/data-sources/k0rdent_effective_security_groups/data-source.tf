# The cluster is the one from the k0rdent_kubernetes_cluster resource example.
#
# The cluster's merged desired security groups, its own and its VPCs',
# in the order the fabric is asked to apply them.
data "k0rdent_effective_security_groups" "training" {
  object_kind = "cluster"
  object_id   = k0rdent_kubernetes_cluster.training.id
}

# For each VPC id, the merged desired groups and where each was bound.
# For a vpc query, an empty list means no direct binding on that VPC.
# Cluster and instance_group queries can include inherited owner groups.
output "desired_group_bindings" {
  description = "Merged desired security groups for each VPC and where each was bound."
  value = {
    for v in data.k0rdent_effective_security_groups.training.vpcs :
    v.id => [for g in v.security_groups : "${g.id} (bound by ${g.source} ${g.source_id})"]
  }
}
