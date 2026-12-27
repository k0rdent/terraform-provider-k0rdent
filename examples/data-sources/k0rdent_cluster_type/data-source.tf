data "k0rdent_cluster_type" "gpu" {
  id = "gpu-training"
}

output "cluster_settings" {
  description = "Kubernetes settings from the current catalog entry."
  value = {
    kubernetes_version       = data.k0rdent_cluster_type.gpu.kubernetes_version
    control_plane_type       = data.k0rdent_cluster_type.gpu.control_plane_type
    k0s_network_provider     = data.k0rdent_cluster_type.gpu.k0s_network_provider
    network_operator_profile = data.k0rdent_cluster_type.gpu.network_operator_profile
  }
}
