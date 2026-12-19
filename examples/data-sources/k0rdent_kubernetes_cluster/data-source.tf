# Read a cluster another configuration owns, without managing it.

data "k0rdent_kubernetes_cluster" "training" {
  id = "ml-training"

  # Both default to the provider's scope. Name them to read a cluster in
  # another region or project.
  # region  = "us-texas-1"
  # project = "cp-production"
}

# Health, control plane state and the current operation are only here, not on
# the resource.
output "is_degraded" {
  description = "True for health other than reported healthy, including null or unknown."
  value       = data.k0rdent_kubernetes_cluster.training.health_state != "healthy"
}

# An upgrade's progress, or null when none is running. try() gives null when
# there's no operation.
output "upgrade" {
  description = "Cluster upgrade state and its reported progress."
  value = data.k0rdent_kubernetes_cluster.training.upgrade_target_version_id == null ? null : {
    target        = data.k0rdent_kubernetes_cluster.training.upgrade_target_version_id
    stage         = try(data.k0rdent_kubernetes_cluster.training.operation.current_stage, null)
    percent       = try(data.k0rdent_kubernetes_cluster.training.operation.percent_complete, null)
    started_at    = try(data.k0rdent_kubernetes_cluster.training.operation.started_at, null)
    control_plane = data.k0rdent_kubernetes_cluster.training.control_plane_message
  }
}

# Warn in the plan if the cluster isn't active. A check doesn't stop the run.
# coalesce() fills in text for a null state or message.
check "cluster_is_up" {
  assert {
    condition     = data.k0rdent_kubernetes_cluster.training.state == "active"
    error_message = "Cluster ml-training is ${coalesce(data.k0rdent_kubernetes_cluster.training.state, "in no reported state")}: ${coalesce(data.k0rdent_kubernetes_cluster.training.state_message, "no reason given")}."
  }
}

# The API server URL and its PEM CA bundle. The bundle is null on hosted
# control planes and until the platform reports one.
output "api_endpoint" {
  description = "Kubernetes API address reported by the cluster."
  value       = data.k0rdent_kubernetes_cluster.training.api_endpoint
}

output "cluster_ca_certificate" {
  description = "PEM certificate bundle for the cluster's API server."
  value       = data.k0rdent_kubernetes_cluster.training.cluster_ca_certificate
}
