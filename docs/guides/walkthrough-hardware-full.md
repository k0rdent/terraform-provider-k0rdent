---
page_title: "Deploy the full tenant configuration on real hardware"
subcategory: "Walkthroughs"
description: |-
  Choose which tenant resources to deploy and check the result with the scorecard.
---

# Deploy the full tenant configuration on real hardware

Use this configuration after the [hardware walkthrough](walkthrough-hardware.md). Keep the endpoint and credential set in your shell.

## Every tenant resource in one apply

Choose the switches for the resources you want to test on your platform.

`full/` builds everything a tenant can
in one apply. Inputs are in `variables.tf`, resources in `main.tf`, and
results in `outputs.tf`.

By default it makes:

- a network with a /28 subnet each for `nodes` and `storage`
- a security group with a rule for each service and each range in
  `allowed_cidrs`
- a cluster behind that group, with your users on every node
- the group on the cluster's VPC, before the VPC's default group
- a webhook

It takes what `cluster/` takes, plus:

- `allowed_cidrs`, the ranges you connect from, such as
  `["203.0.113.0/24"]`. `0.0.0.0/0` is refused.
- `webhook_url`, where cluster events go.
- The webhook's signing secret, from your shell, never a file. Every command
  needs it while `webhook` is on, `destroy` included, so set it once for the
  session. This makes a random one:

```sh
export TF_VAR_webhook_secret=$(openssl rand -hex 32)
```
The other inputs have defaults, listed commented out in `terraform.tfvars`.
With `environment = "prod"`, a destroy waits for a running operation instead
of cancelling it.

The `build` block in `terraform.tfvars` turns each part on or off:

| Switch | Default | What it makes | What it needs |
| --- | --- | --- | --- |
| `cluster` | on | The cluster itself | A cluster type with a worker pool, and hardware for its control plane and workers. Turn it off to run the hosts and storage alone |
| `network` | on | A network and a subnet per purpose | An address pool that isn't routable |
| `security_group` | on | A group on the cluster | A cluster type whose nodes sit on a `nico` VPC |
| `vpc_security_groups` | on | The same group on every VPC this makes, before the VPC's default group | `security_group` |
| `webhook` | on | A subscription to cluster events | `webhook_url` and the secret |
| `instance_group` | off | Bare hosts with your users on them: at least one in the cluster type's first worker pool, and each other pool at its default size | A free host for each of them, so two on a type with a one-node control-plane pool |
| `file_store` | off | 100 GiB of shared storage the host can mount | A share type in the region |
| `vpc_peering` | off | The cluster's VPC peered with the host's | `instance_group` and `cluster` |
| `own_project` | off | A new project, deleted last | `organization`, and `organizations-admin` on it |

- `terraform output scorecard` shows a line for each: what it made, or the
  switch that turns it on. It also shows what the platform reports back, such
  as quota and webhook deliveries.
- `nodes/` works with this cluster too, since it's also
  `<prefix>-walkthrough`.
- On the `nico` fabric, traffic that no rule permits is denied, in both
  directions. Rules the operator sets for the site are checked first, so a
  site permit or deny wins over the group. The `kubernetes_api` output gives
  an `nc` test to run from inside and outside `allowed_cidrs`.
- From API v1.3.0-rc.3 a VPC's default group lets nothing out of the VPC.
  So the groups in `full/` and `network/` list what nodes reach out to: DNS, NTP,
  HTTP, HTTPS, the Kubernetes API on 6443 and konnectivity on 8132, and NFS
  in `full/`. Each is a `tcp` or `udp` rule with a destination port and no
  source port, the only shape whose replies the `nico` fabric lets back in.
  A cluster type can use other ports for those two, such as 30443 and 30132
  for a `NodePort` control plane. Add those, or anything else your nodes
  reach, to `egress_out` in `main.tf`.
- Ingress rules are stateless, so each service you let in also gets an
  egress rule for its replies, from its own port.
- With `vpc_security_groups` on, each VPC gets this group and then the
  VPC's default group, which permits traffic between the VPC's subnets.
  This group comes first, so its denies also apply between nodes. That's
  why `full/` adds a deny for each service from anywhere else, except the
  Kubernetes API port. A list
  without the default would replace it. The default's id is random, so
  `full/` finds it as the group in the VPC's own `security_groups` whose
  `owner_kind` is `vpc`, and stops with an error if it can't.
- A security group change can take a few minutes to reach the nodes.

## Plan, apply and destroy

Save the input files below and the [resource and output files](walkthrough-hardware-full-reference.md) relative to the walkthrough directory. Enter the full configuration directory. Set the inputs and switches before following the [plan and cleanup sequence](walkthrough-hardware.md#10-more-to-try).

## Input files

### `examples/walkthrough/full/terraform.tfvars`

```terraform
# The only file you edit. Fill these in from what look printed. Everything
# else has a default, in variables.tf, that you can override here.

prefix       = "" # yours, such as your username. Every name starts with it
environment  = "dev"
region       = "" # a region from look
project      = "" # a project id from look. Left empty with build.own_project
organization = "" # an organization id from look. Only for build.own_project
cluster_type = "" # a cluster type look listed under that region

ssh_public_key_file = "~/.ssh/id_ed25519.pub" # your own public key, for ops on every node
allowed_cidrs       = []                      # where you connect from, such as ["203.0.113.0/24", "198.51.100.0/25"]
webhook_url         = ""                      # where cluster events go, such as https://hooks.example.com/k0rdent

# Optional. Uncomment to change the default.
# test_purpose           = ""                           # a scripted run fills it in, so what it leaves says it is a test
# address_pool           = ""                           # a pool that isn't routable. Empty takes the first active one
# subnets                = { nodes = 28, storage = 28 } # a subnet per purpose, and its prefix length
# worker_counts          = { workers = 1 }              # hosts per worker pool, on the cluster and the hosts. Left out, each starts at its floor
# cluster_type_version   = ""                           # a version id from the cluster_type output, to pin it
# webhook_secret_version = 2                            # one more, with a new TF_VAR_webhook_secret, rotates the webhook's secret
# quota_checks           = false                        # skip the organization and quota reads, for a credential scoped to a project
# ingress_services = {
#   ssh      = { protocol = "tcp", port = "22" }
#   kube-api = { protocol = "tcp", port = "6443" }
#   ping     = { protocol = "icmp" }
# }
# ssh_users = {
#   ops = { sudo = true }
#   ci  = { public_key_files = ["~/.ssh/ci.pub"] }
# }

# What to build. Turn on what your landscape supports, and off what it
# doesn't. The scorecard output lists both.
build = {
  cluster             = true  # the cluster itself. Turn off to run the hosts and storage alone
  network             = true  # a network and a subnet per purpose. Needs an address pool that isn't routable
  security_group      = true  # a group on the cluster. Needs nodes on a nico-backed VPC
  vpc_security_groups = true  # the same group on every VPC this makes, before its default group. Needs security_group too
  webhook             = true  # cluster events to webhook_url. Needs TF_VAR_webhook_secret
  instance_group      = false # bare hosts for every pool on the cluster type. Needs real hardware
  file_store          = false # 100 GiB of shared storage. Needs a share type in the region
  vpc_peering         = false # the cluster's VPC to the hosts' and back. Needs instance_group
  own_project         = false # a project of its own. Needs organizations-admin on the organization
}
```

### `examples/walkthrough/full/variables.tf`

```terraform
# Every input full/ takes. Set them in terraform.tfvars, next to this file.
# A wrong value stops the plan with a message saying what to set. In the
# checks, alltrue([for ...]) means every entry has to pass.

variable "build" {
  type = object({
    cluster             = optional(bool, true)
    network             = optional(bool, true)
    security_group      = optional(bool, true)
    vpc_security_groups = optional(bool, true)
    webhook             = optional(bool, true)
    instance_group      = optional(bool, false)
    file_store          = optional(bool, false)
    vpc_peering         = optional(bool, false)
    own_project         = optional(bool, false)
  })
  description = "What to build. Each one is explained in terraform.tfvars."
  default     = {}

  validation {
    condition     = !var.build.vpc_security_groups || var.build.security_group
    error_message = "build.vpc_security_groups binds the security group to the VPCs this makes, so it needs build.security_group = true too."
  }

  validation {
    condition     = !var.build.vpc_peering || var.build.instance_group
    error_message = "build.vpc_peering peers the cluster's VPC with the instance group's, so it needs build.instance_group = true too."
  }

  validation {
    condition     = !var.build.vpc_peering || var.build.cluster
    error_message = "build.vpc_peering peers the cluster's VPC with the instance group's, so it needs build.cluster = true too."
  }
}

# ---------------------------------------------------------------------------
# Who and where
# ---------------------------------------------------------------------------

variable "prefix" {
  type        = string
  description = "Starts every name here, so two people running the walkthrough don't collide. Your own, such as your username."

  validation {
    condition     = can(regex("^[a-z]([-a-z0-9]{0,30}[a-z0-9])?$", var.prefix))
    error_message = "Set prefix in terraform.tfvars to something of your own, such as your username: lower-case letters, digits and hyphens."
  }
}

variable "environment" {
  type        = string
  description = "Which stage this is, such as dev or prod. It goes in every tag and description, and prod makes a destroy wait for a running operation rather than cancel it."
  default     = "dev"

  validation {
    condition     = can(regex("^[a-z][a-z0-9]{0,15}$", var.environment))
    error_message = "Set environment to a short lower-case word, such as dev, test or prod."
  }
}

variable "test_purpose" {
  type        = string
  description = "Says a scripted run, not a person, built this, in every display name and description. The real-API hardware check sets it to \"Terraform provider automated test\", so what a killed run leaves reads as safe to delete. Empty for a walkthrough by hand."
  default     = ""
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
  description = "A project id from look. Not used with build.own_project."
  default     = ""

  validation {
    condition     = var.build.own_project || var.project != ""
    error_message = "Set project in terraform.tfvars to a project id from look, or set build.own_project = true and organization."
  }
}

variable "organization" {
  type        = string
  description = "An organization id from look. Only used with build.own_project."
  default     = ""

  validation {
    condition     = !var.build.own_project || var.organization != ""
    error_message = "Set organization in terraform.tfvars to an organization id from look. build.own_project creates the project in it."
  }
}

variable "quota_checks" {
  type        = bool
  description = "Read the organization's status, and the project's and the organization's quota, and warn when either is over. These need an organizations role on the organization, so set false for a credential scoped to a project."
  default     = true
}

# ---------------------------------------------------------------------------
# The cluster
# ---------------------------------------------------------------------------

variable "cluster_type" {
  type        = string
  description = "A cluster type from look, in that region."

  validation {
    condition     = var.cluster_type != ""
    error_message = "Set cluster_type in terraform.tfvars to a cluster type look listed under your region."
  }
}

variable "cluster_type_version" {
  type        = string
  description = "A version id of cluster_type to pin. Empty takes the type's current version."
  default     = ""

  validation {
    condition     = var.cluster_type_version == "" || can(regex("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$", var.cluster_type_version))
    error_message = "Set cluster_type_version to a version id, a lower-case UUID from the cluster_type output, or leave it empty for the current version."
  }
}

variable "worker_counts" {
  type        = map(number)
  description = "Hosts per worker pool, keyed by pool id, on the cluster and on the instance group's hosts. A pool left out starts at the smallest count the cluster type allows."
  default     = {}

  validation {
    condition     = alltrue([for n in values(var.worker_counts) : n >= 0 && floor(n) == n])
    error_message = "Each worker_counts value is a whole number of nodes, 0 or more."
  }
}

variable "ssh_public_key_file" {
  type        = string
  description = "Your SSH public key. Every user in ssh_users without keys of its own gets it."

  validation {
    condition     = try(fileexists(pathexpand(var.ssh_public_key_file)), false)
    error_message = "Set ssh_public_key_file in terraform.tfvars to your own public key, such as ~/.ssh/id_ed25519.pub."
  }
}

# Set when nodes are built, so changing this later replaces the cluster,
# which the plan refuses without allow_replace.
variable "ssh_users" {
  type = map(object({
    public_key_files = optional(list(string), [])
    sudo             = optional(bool, false)
  }))
  description = "Linux users put on every node, control plane and workers, and on every host. Keyed by username."
  default = {
    ops = { sudo = true }
  }

  validation {
    condition     = length(var.ssh_users) >= 1 && length(var.ssh_users) <= 32
    error_message = "ssh_users needs 1 to 32 users."
  }

  validation {
    condition     = alltrue([for u in keys(var.ssh_users) : can(regex("^[a-z_][a-z0-9_-]{0,31}$", u))])
    error_message = "Each ssh_users key is a Linux username: a lower-case letter or underscore, then up to 31 lower-case letters, digits, underscores or hyphens."
  }

  validation {
    condition     = alltrue(flatten([for u in values(var.ssh_users) : [for f in u.public_key_files : try(fileexists(pathexpand(f)), false)]]))
    error_message = "Every file in ssh_users' public_key_files has to exist. Leave public_key_files out to use ssh_public_key_file."
  }
}

# ---------------------------------------------------------------------------
# Networking
# ---------------------------------------------------------------------------

variable "address_pool" {
  type        = string
  description = "The address pool subnets come from. Empty takes the first active one that isn't routable."
  default     = ""

  validation {
    condition     = var.address_pool == "" || can(regex("^[a-z]([-a-z0-9]*[a-z0-9])?$", var.address_pool))
    error_message = "Set address_pool to a pool id from look, or leave it empty."
  }
}

variable "subnets" {
  type        = map(number)
  description = "One subnet per purpose, keyed by purpose, each the prefix length to ask for. The pool's limits win where they differ."
  default = {
    nodes   = 28
    storage = 28
  }

  validation {
    condition     = alltrue([for k in keys(var.subnets) : can(regex("^[a-z][a-z0-9]{0,15}$", k))])
    error_message = "Each subnets key is a short lower-case word, such as nodes or storage."
  }

  validation {
    condition     = alltrue([for n in values(var.subnets) : n >= 8 && n <= 32 && floor(n) == n])
    error_message = "Each subnets value is a prefix length from 8 to 32, such as 28 for 16 addresses."
  }
}

variable "allowed_cidrs" {
  type        = list(string)
  description = "The ranges the security group lets ingress_services in from, such as your office and your VPN."
  default     = []

  validation {
    condition     = !var.build.security_group || length(var.allowed_cidrs) > 0
    error_message = "Set allowed_cidrs in terraform.tfvars to the ranges you connect from, such as [\"203.0.113.0/24\"], or set build.security_group = false."
  }

  validation {
    condition     = alltrue([for c in var.allowed_cidrs : can(cidrhost(c, 0)) && !strcontains(c, ":") && try(cidrsubnet(c, 0, 0) == c, false)])
    error_message = "Each allowed_cidrs entry is an IPv4 range with the host bits zero, such as 203.0.113.0/24."
  }

  validation {
    condition     = !contains(var.allowed_cidrs, "0.0.0.0/0")
    error_message = "0.0.0.0/0 in allowed_cidrs opens every service to the internet. Name the ranges you connect from."
  }

  validation {
    condition     = length(distinct(var.allowed_cidrs)) == length(var.allowed_cidrs)
    error_message = "allowed_cidrs lists a range twice."
  }
}

variable "ingress_services" {
  type = map(object({
    protocol = string
    port     = optional(string)
  }))
  description = "What allowed_cidrs may reach, keyed by name. One rule per service and range."
  default = {
    ssh      = { protocol = "tcp", port = "22" }
    kube-api = { protocol = "tcp", port = "6443" }
    ping     = { protocol = "icmp" }
  }

  validation {
    condition     = alltrue([for s in values(var.ingress_services) : contains(["tcp", "udp", "icmp"], s.protocol)])
    error_message = "Each ingress_services protocol is tcp, udp or icmp."
  }

  validation {
    condition = alltrue([
      for s in values(var.ingress_services) :
      contains(["tcp", "udp"], s.protocol) ? can(regex("^[1-9][0-9]{0,4}(-[1-9][0-9]{0,4})?$", s.port)) : s.port == null
    ])
    error_message = "A tcp or udp service needs a port, such as \"22\" or \"8000-8080\". An icmp one takes none."
  }

  validation {
    condition = alltrue([
      for s in values(var.ingress_services) :
      try(tonumber(split("-", s.port)[0]) < tonumber(split("-", s.port)[1]), true)
    ])
    error_message = "A port range runs low to high, and a single port is written alone: \"22\", not \"22-22\"."
  }

  # The platform refuses a group past 256 rules, ingress and egress together.
  validation {
    condition     = length(var.ingress_services) * (length(var.allowed_cidrs) + 1) + length([for s in values(var.ingress_services) : s if s.port != "6443"]) + length(local.egress_out) <= 256
    error_message = "The security group would hold more than the 256 rules a group can: a permit for each service and range, a reply rule for each service, a deny for each service but 6443, and the outbound rules. Use fewer ingress_services or allowed_cidrs."
  }
}

# ---------------------------------------------------------------------------
# Events and automation
# ---------------------------------------------------------------------------

variable "webhook_url" {
  type        = string
  description = "Where the platform sends cluster events."
  default     = ""

  validation {
    condition     = !var.build.webhook || can(regex("^https?://[^/]+", var.webhook_url))
    error_message = "Set webhook_url in terraform.tfvars to an http or https URL that receives events, or set build.webhook = false."
  }
}

variable "webhook_events" {
  type        = set(string)
  description = "The event types the webhook gets."
  default = [
    "io.k0rdent.workflow.cluster.create.v1",
    "io.k0rdent.workflow.cluster.create.failed.v1",
  ]

  validation {
    condition     = length(var.webhook_events) > 0
    error_message = "webhook_events needs at least one event type. Every event is what an empty list would mean, and that's rarely wanted."
  }

  validation {
    condition     = alltrue([for e in var.webhook_events : can(regex("^[a-z0-9]+(\\.[a-z0-9_]+){2,}$", e))])
    error_message = "Each webhook_events entry is dotted lower case with three segments or more, such as io.k0rdent.workflow.cluster.create.v1."
  }
}

# Not in terraform.tfvars: a secret belongs in your shell, never in a file.
# Ephemeral and write-only, so it never reaches state or a plan.
variable "webhook_secret" {
  type        = string
  description = "The webhook's signing secret, from TF_VAR_webhook_secret."
  default     = null
  sensitive   = true
  ephemeral   = true

  validation {
    condition     = !var.build.webhook || try(length(var.webhook_secret) >= 32, false)
    error_message = "Export the webhook's signing secret first, 32 characters or more: export TF_VAR_webhook_secret=$(openssl rand -hex 32). Or set build.webhook = false."
  }
}

variable "webhook_secret_version" {
  type        = number
  description = "Raise it by one, with a new TF_VAR_webhook_secret, to rotate the webhook's secret in place."
  default     = 1

  validation {
    condition     = var.webhook_secret_version >= 1
    error_message = "webhook_secret_version starts at 1."
  }
}

# ---------------------------------------------------------------------------
# Storage
# ---------------------------------------------------------------------------

variable "file_store" {
  type = object({
    share_type   = optional(string, "")
    capacity_gib = optional(number, 100)
    mount_path   = optional(string, "/mnt/shared")
  })
  description = "The file store build.file_store makes. An empty share_type takes the first active one."
  default     = {}

  validation {
    condition     = var.file_store.capacity_gib >= 1 && floor(var.file_store.capacity_gib) == var.file_store.capacity_gib
    error_message = "file_store.capacity_gib is a whole number of GiB, 1 or more. It can grow later, never shrink."
  }

  validation {
    condition     = startswith(var.file_store.mount_path, "/")
    error_message = "file_store.mount_path is an absolute path, such as /mnt/shared."
  }
}
```
