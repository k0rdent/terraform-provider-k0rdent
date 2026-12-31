# Share types differ between regions, so pick one by capability instead of
# hardcoding its id.
data "k0rdent_share_types" "available" {
  state = "active"
}

locals {
  performance_share_types = [
    for s in data.k0rdent_share_types.available.share_types :
    s.id if lookup(coalesce(s.capabilities, {}), "tier", "") == "performance"
  ]
}

# A store two hosts mount, keyed by address. Removing an entry detaches it.
resource "k0rdent_file_store" "datasets" {
  id           = "training-datasets"
  display_name = "Training datasets"
  share_type   = try(one(local.performance_share_types), null)

  # Changes in place, up or down. A lower value plans with a warning. The
  # platform may accept a size below what the store holds, so check that first.
  capacity_gib = 4096

  consumers = {
    "10.0.1.20" = { mount_path = "/mnt/datasets" }
    "10.0.1.21" = { mount_path = "/mnt/datasets" }
  }

  lifecycle {
    precondition {
      condition     = length(local.performance_share_types) == 1
      error_message = "Expected one active share type with tier = performance. Set share_type to the ID of an active class in this region."
    }
  }
}

# A store the hosts in an instance group mount, keyed by the group's id.
# Use the hosts resource from the instance group example.
# `network` says which fabric's addresses to grant.
resource "k0rdent_file_store" "checkpoints" {
  id           = "training-checkpoints"
  share_type   = "general"
  capacity_gib = 16384

  consumers = {
    # Parentheses make the key an expression, not the literal text.
    (k0rdent_instance_group.hosts.id) = {
      type       = "instanceGroup"
      mount_path = "/mnt/checkpoints"

      network = {
        type = "ethernet"
      }
    }
  }
}

# Where a tenant host mounts from.
output "checkpoint_mount" {
  description = "Server and export path used to mount the checkpoint store."
  value       = "${k0rdent_file_store.checkpoints.preferred_export_location.server}:${k0rdent_file_store.checkpoints.preferred_export_location.path}"
}

# The addresses each entry was granted, keyed by entry. If the group scales and
# the grant falls behind, the entry shows `failed` and the next plan resends it.
output "checkpoint_grants" {
  description = "Current consumer grants for the checkpoint store."
  value = {
    for ref, c in k0rdent_file_store.checkpoints.consumer_status :
    ref => c.resolved_addresses
  }
}
