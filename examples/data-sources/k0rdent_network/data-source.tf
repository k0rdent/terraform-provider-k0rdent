# One network by name, including networks a cluster made for itself, which
# the resource can't manage.

data "k0rdent_network" "training" {
  id = "training-fabric"
}

# The VLAN id the network was created with. The API reports "auto" as written.
output "vlan" {
  description = "VLAN setting returned for the EVPN network, which can remain \"auto\" after import."
  value       = data.k0rdent_network.training.vlan_id
}

# Warn if a cluster made this network, since then it can't be managed.
check "network_is_ours_to_manage" {
  assert {
    condition     = data.k0rdent_network.training.cluster_id == null
    error_message = "Cluster ${coalesce(data.k0rdent_network.training.cluster_id, "unknown")} provisioned training-fabric. The k0rdent_network resource can't manage cluster-owned networks."
  }
}
