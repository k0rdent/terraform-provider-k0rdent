output "uid" {
  description = "Platform UID of the cluster."
  value       = k0rdent_kubernetes_cluster.pipeline.uid
}

output "api_endpoint" {
  description = "Kubernetes API URL, null until the platform reports it."
  value       = k0rdent_kubernetes_cluster.pipeline.api_endpoint
}

output "cluster_ca_certificate" {
  description = "PEM CA bundle from the cluster endpoint, null when the platform omits it."
  value       = k0rdent_kubernetes_cluster.pipeline.cluster_ca_certificate
}
