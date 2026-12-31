# Replace each `k0rdent_instance_group.trainers` reference with your instance
# group resource address. The worker lookup uses the cluster from the
# `k0rdent_kubernetes_cluster` resource example.
#
# The hosts one instance group holds, and a file store grant narrowed to one
# host's Ethernet interface.
data "k0rdent_instances" "trainers" {
  instance_group = k0rdent_instance_group.trainers.id
}

locals {
  # Ethernet MAC addresses by instance ID. `compact()` drops null and empty
  # addresses, and `sort()` orders the remaining address strings.
  ethernet_macs = {
    for i in data.k0rdent_instances.trainers.instances : i.id => sort(compact([
      for nic in i.network_interfaces : nic.mac_address if nic.type == "ethernet"
    ]))
  }
}

resource "k0rdent_file_store" "datasets" {
  id           = "datasets"
  share_type   = "general"
  capacity_gib = 1024

  consumers = {
    (k0rdent_instance_group.trainers.id) = {
      type = "instanceGroup"
      network = {
        type = "ethernet"
        # Use the first sorted Ethernet MAC for the first host in `ids`.
        # The group must have a host, and that host must have an Ethernet MAC.
        mac_address = local.ethernet_macs[data.k0rdent_instances.trainers.ids[0]][0]
      }
    }
  }
}

# Only the group's running hosts.
data "k0rdent_instances" "trainers_running" {
  instance_group = k0rdent_instance_group.trainers.id
  state          = "running"
}

# Use the cluster UID to distinguish clusters that reused an ID.
data "k0rdent_instances" "workers" {
  cluster_uid = k0rdent_kubernetes_cluster.training.uid
  node_pool   = "gpu-workers"
  state       = "running"
}

output "worker_inventory" {
  description = "Running hosts in the selected pool, keyed by instance ID."
  value = {
    for host in data.k0rdent_instances.workers.instances : host.id => {
      server_slug   = host.server_slug
      node_pool     = host.node_pool
      node_pool_uid = host.node_pool_uid
    }
  }
}
