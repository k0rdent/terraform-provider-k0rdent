# Find this ID in the k0rdent_networks inventory after the cluster exists.
# Choose the network that carries the pod subnets.
variable "cluster_network_id" {
  description = "ID of the cluster network whose subnet CIDRs the rules permit."
  type        = string
}

data "k0rdent_subnets" "pods" {
  # If this apply creates the cluster, add depends_on for its resource.
  network = var.cluster_network_id
}

resource "k0rdent_security_group" "from_pods" {
  id = "from-pods"

  # One ingress rule per CIDR. `ingress.value` is the current CIDR.
  dynamic "ingress" {
    for_each = data.k0rdent_subnets.pods.cidrs
    content {
      action             = "permit"
      protocol           = "tcp"
      source_prefix      = ingress.value
      destination_prefix = "0.0.0.0/0"

      destination_port_range = "443"
    }
  }
}
