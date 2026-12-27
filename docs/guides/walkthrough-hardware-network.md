---
page_title: "Build a standalone network on real hardware"
subcategory: "Walkthroughs"
description: |-
  Apply the network configuration without provisioning a cluster.
---

# Build a standalone network on real hardware

Use the run folder, endpoint and credential from the [hardware walkthrough](walkthrough-hardware.md).
Use its inventory to find a region, a project and a nonroutable address pool.

## Networking on its own

Choose the network directory when you need to check these resources without a cluster.

`network/` makes a network, a
subnet, and a security group that lets in SSH, the Kubernetes API and ping
from `allowed_cidr`, the range you connect from, and lets out what nodes
need. No cluster, so it takes seconds.

- It takes `prefix`, `region`, `project` and `allowed_cidr`.
- The subnet is a /28 from the region's first active address pool that isn't
  routable. A region without one stops the plan and says so.
- The outputs show the VLAN, the subnet's CIDR and the group's rules.

## Plan, apply and destroy

Save the files below relative to the walkthrough directory. Enter the network directory and fill in its variables.
Follow the [plan and cleanup sequence](walkthrough-hardware.md#10-more-to-try) to check the outputs and remove the network.

## Network files

### `examples/walkthrough/network/main.tf`

```terraform
# Tenant networking on its own: a network, a subnet in it, and a security
# group that lets SSH and the Kubernetes API in from one range. No cluster, so
# it costs nothing to run and takes seconds. Set the values in
# terraform.tfvars, next to this file.

variable "prefix" {
  type        = string
  description = "Starts every name here, so two people running the walkthrough don't collide. Your own, such as your username."

  validation {
    condition     = can(regex("^[a-z]([-a-z0-9]{0,30}[a-z0-9])?$", var.prefix))
    error_message = "Set prefix in terraform.tfvars to something of your own, such as your username: lower-case letters, digits and hyphens."
  }
}

variable "region" {
  type        = string
  description = "A region from look."

  validation {
    condition     = var.region != ""
    error_message = "Set region in terraform.tfvars to a region from look."
  }
}

variable "project" {
  type        = string
  description = "A project id from look."

  validation {
    condition     = var.project != ""
    error_message = "Set project in terraform.tfvars to a project id from look."
  }
}

variable "allowed_cidr" {
  type        = string
  description = "The range SSH and the Kubernetes API are let in from, such as your office or VPN."

  validation {
    condition     = can(cidrnetmask(var.allowed_cidr)) && try(cidrsubnet(var.allowed_cidr, 0, 0) == var.allowed_cidr, false)
    error_message = "Set allowed_cidr in terraform.tfvars to the range you connect from, such as 203.0.113.0/24, with the host bits zero."
  }
}

locals {
  name = "${var.prefix}-walkthrough"
}

terraform {
  # The network uses a lifecycle precondition.
  required_version = ">= 1.2"

  required_providers {
    k0rdent = {
      source  = "k0rdent/k0rdent"
      version = "~> 0.2.0"
    }
  }
}

# The endpoint and the credential come from K0RDENT_* in the environment.
# See setup.sh.
provider "k0rdent" {
  region = var.region
}

# Read first, so a wrong id stops the plan before anything is created.
data "k0rdent_project" "this" {
  id = var.project
}

# Subnets come from an address pool. Use an active pool that isn't routable,
# since routable pools are small and kept for cluster endpoints.
data "k0rdent_address_pools" "active" {
  state = "active"
}

locals {
  pools = data.k0rdent_address_pools.active.address_pools
  # The first pool that isn't routable, else the first pool, else null. try()
  # takes the first of these that doesn't fail.
  pool = try([for p in local.pools : p if !p.routable][0], local.pools[0], null)

  # A /28 (16 addresses), or the nearest size the pool allows.
  prefix_length = local.pool == null ? 28 : min(max(28, local.pool.min_prefix_length), local.pool.max_prefix_length)
}

resource "k0rdent_network" "this" {
  id           = local.name
  project      = data.k0rdent_project.this.id
  display_name = "${var.prefix} walkthrough"

  # An Ethernet fabric. "auto" lets the platform pick the VLAN.
  evpn = {
    service_type = "l3vpn"
    vlan_id      = "auto"
  }
}

resource "k0rdent_subnet" "this" {
  id      = local.name
  project = data.k0rdent_project.this.id
  network = k0rdent_network.this.id

  # The platform picks the block from the pool. It's in the output.
  address_pool     = try(local.pool.self_link, null)
  prefix_length    = local.prefix_length
  allocate_gateway = try(local.pool.routable, false)

  lifecycle {
    # Fail the plan if there's no pool to use.
    precondition {
      condition     = local.pool != null
      error_message = "Region ${var.region} has no active address pool, so no subnet can be made. Ask whoever runs the landscape for one."
    }
  }
}

# Rules match first to last, and the nico fabric denies what no rule
# permits. The VPC's default group is checked after this group and permits
# traffic between the VPC's subnets, so the denies keep SSH and ping closed
# between nodes too. 6443 has no deny, so nodes can still reach each other's
# Kubernetes API.
resource "k0rdent_security_group" "this" {
  id           = local.name
  project      = data.k0rdent_project.this.id
  display_name = "${var.prefix} walkthrough"
  description  = "SSH and the Kubernetes API from ${var.allowed_cidr}."

  ingress {
    name                   = "ssh"
    action                 = "permit"
    protocol               = "tcp"
    source_prefix          = var.allowed_cidr
    destination_prefix     = "0.0.0.0/0"
    destination_port_range = "22"
  }

  ingress {
    name                   = "kubernetes-api"
    action                 = "permit"
    protocol               = "tcp"
    source_prefix          = var.allowed_cidr
    destination_prefix     = "0.0.0.0/0"
    destination_port_range = "6443"
  }

  ingress {
    name               = "ping"
    action             = "permit"
    protocol           = "icmp"
    source_prefix      = var.allowed_cidr
    destination_prefix = "0.0.0.0/0"
  }

  ingress {
    name                   = "ssh from anywhere else"
    action                 = "deny"
    protocol               = "tcp"
    source_prefix          = "0.0.0.0/0"
    destination_prefix     = "0.0.0.0/0"
    destination_port_range = "22"
  }

  ingress {
    name               = "ping from anywhere else"
    action             = "deny"
    protocol           = "icmp"
    source_prefix      = "0.0.0.0/0"
    destination_prefix = "0.0.0.0/0"
  }

  dynamic "egress" {
    for_each = local.egress_rules

    content {
      name                   = egress.value.name
      action                 = "permit"
      protocol               = egress.value.protocol
      source_prefix          = "0.0.0.0/0"
      destination_prefix     = "0.0.0.0/0"
      source_port_range      = try(egress.value.source_port, null)
      destination_port_range = try(egress.value.port, null)
    }
  }
}

locals {
  # What nodes reach out to. Each rule names a destination port and no source
  # port, the only shape whose replies the nico fabric lets back in, so no
  # "any" rule.
  egress_out = [
    { name = "dns", protocol = "udp", port = "53" },
    { name = "dns over tcp", protocol = "tcp", port = "53" },
    { name = "ntp", protocol = "udp", port = "123" },
    { name = "http", protocol = "tcp", port = "80" },
    { name = "https", protocol = "tcp", port = "443" },
    { name = "kubernetes api", protocol = "tcp", port = "6443" },
    { name = "konnectivity", protocol = "tcp", port = "8132" },
  ]

  # Ingress rules are stateless, so the services above need rules for their
  # replies.
  egress_replies = [
    { name = "ssh replies", protocol = "tcp", source_port = "22" },
    { name = "kubernetes-api replies", protocol = "tcp", source_port = "6443" },
    { name = "ping replies", protocol = "icmp" },
  ]

  egress_rules = concat(local.egress_out, local.egress_replies)
}

output "network" {
  description = "Network ID and the network settings this step provisioned."
  value = {
    id    = k0rdent_network.this.id
    type  = k0rdent_network.this.type
    state = k0rdent_network.this.state
    vlan  = "asked for ${k0rdent_network.this.evpn.vlan_id}, given ${k0rdent_network.this.evpn.vlan_id_resolved}"
  }
}

output "subnet" {
  description = "Subnet identity and its allocated address range."
  value = {
    id        = k0rdent_subnet.this.id
    cidr      = k0rdent_subnet.this.cidr
    gateway   = k0rdent_subnet.this.gateway
    state     = k0rdent_subnet.this.state
    from_pool = "${local.pool.id} (${join(", ", local.pool.prefixes)}, ${local.pool.routable ? "routable" : "not routable"})"
  }
}

output "security_group" {
  description = "Security-group identity and the rules the platform reports."
  value = {
    id    = k0rdent_security_group.this.id
    state = k0rdent_security_group.this.state
    # One line per rule, ingress then egress.
    rules = concat(
      [for r in k0rdent_security_group.this.ingress : "in:  ${r.action} ${r.protocol}${r.destination_port_range == null ? "" : " ${r.destination_port_range}"} from ${r.source_prefix} (${r.name})"],
      [for r in k0rdent_security_group.this.egress : "out: ${r.action} ${r.protocol}${r.destination_port_range == null ? "" : " ${r.destination_port_range}"}${r.source_port_range == null ? "" : " from port ${r.source_port_range}"} to ${r.destination_prefix} (${r.name})"],
    )
  }
}

output "next" {
  description = "How to attach this security group to a cluster."
  value       = "To filter a cluster with this group, set security_groups = [\"${k0rdent_security_group.this.id}\"] on it. The full/ directory does that."
}
```

### `examples/walkthrough/network/terraform.tfvars`

```terraform
# The only file you edit. Fill these in from what look printed.

prefix  = "" # yours, such as your username. Every name starts with it
region  = "" # a region from look
project = "" # a project id from look

allowed_cidr = "" # where you connect from, such as 203.0.113.0/24
```
