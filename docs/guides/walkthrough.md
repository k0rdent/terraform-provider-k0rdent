---
page_title: "Walkthrough on your laptop"
subcategory: "Walkthroughs"
description: |-
  Create and remove a simulated cluster on your laptop.
---

# Walkthrough on your laptop

Takes the provider from nothing to a cluster and back, against a local fake API. It uses a provider and fake API built from source.
An account, VPN and platform credential are unnecessary. The
[example configuration](#example-files) is included below.

For a real platform, use [the hardware walkthrough](walkthrough-hardware.md)
instead. Use the [local demo commands](local-demo.md) to run the fake and the
sample lifecycle with `make demo`.

The result is `terraform output scorecard`: one row per feature, filled in by
the run.

## What you need

Go 1.26.12 or newer, `terraform` or `tofu`, `curl` and `lsof`.
Get the source with the [source build steps](build-from-source.md#build-it).
Check prerequisites from the source directory with:

```sh
go run ./internal/tools/doctor
```

The command checks for `golangci-lint` for the lint checks. You can
continue the walkthrough without it.

## 1. Build the provider and start the fake

Paste this whole block from the repository root. It defines a function,
`k0rdent_fake_up`, and runs it. The function:

- builds the provider and the fake into your own cache directory
- writes a `terraform.rc` that points Terraform at that build
- stops any fake already on port 18901, then starts a new one and waits for it
- exports the endpoint, region, project and the fake's credential

It's safe to run again whenever you come back: run `k0rdent_fake_up`.

```sh
k0rdent_fake_up() {
  DEV="${XDG_CACHE_HOME:-$HOME/.cache}/k0rdent-dev"
  PORT=18901
  command -v lsof >/dev/null || { echo "lsof is needed to free the port" >&2; return 1; }

  mkdir -p "$DEV" && chmod 700 "$DEV" || return 1
  go build -o "$DEV/terraform-provider-k0rdent" . || return 1
  go build -o "$DEV/fakeapi" ./internal/tools/fakeapi || return 1

  cat > "$DEV/terraform.rc" <<EOF
provider_installation {
  dev_overrides { "k0rdent/k0rdent" = "$DEV" }
  direct {}
}
EOF

  for pid in $(lsof -ti "tcp:$PORT" -sTCP:LISTEN); do
    if ps -o comm= -p "$pid" | grep -q fakeapi; then
      kill "$pid"
    else
      echo "port $PORT is held by $(ps -o comm= -p "$pid"), not a fake. Stop it, or change PORT." >&2
      return 1
    fi
  done
  tries=0
  while lsof -ti "tcp:$PORT" -sTCP:LISTEN >/dev/null; do
    tries=$((tries + 1)); [ "$tries" -lt 50 ] || { echo "the old fake did not let go of port $PORT" >&2; return 1; }
    sleep 0.1
  done

  rm -f "$DEV/fake-secrets.env"
  "$DEV/fakeapi" -addr "127.0.0.1:$PORT" -secrets-file "$DEV/fake-secrets.env" >"$DEV/fakeapi.log" 2>&1 &
  tries=0
  until curl -s -o /dev/null "http://127.0.0.1:$PORT/"; do
    tries=$((tries + 1)); [ "$tries" -lt 50 ] || { echo "the fake did not answer; its log:" >&2; cat "$DEV/fakeapi.log" >&2; return 1; }
    sleep 0.2
  done
  echo "fake is up on http://127.0.0.1:$PORT (log: $DEV/fakeapi.log)"

  export TF_CLI_CONFIG_FILE="$DEV/terraform.rc"
  export K0RDENT_ENDPOINT="http://127.0.0.1:$PORT"
  export K0RDENT_REGION=us-texas-1
  export K0RDENT_PROJECT=demo
  . "$DEV/fake-secrets.env"
  export K0RDENT_CLIENT_ID="$FAKE_CLIENT_ID"
  export K0RDENT_CLIENT_SECRET="$FAKE_CLIENT_SECRET"
}
k0rdent_fake_up
```

- The fake makes a new credential each time it starts, in
  `fake-secrets.env`, which only you can read.
- Every `terraform` command warns that a provider override is in effect.
  That's expected: it's your build.
- **Don't run `terraform init`.** There's nothing to install.

| What you see | What to do |
| --- | --- |
| `Unable to open CLI configuration file`, then `Inconsistent dependency lock file` | The build is gone, or your shell points at an old one. Run `k0rdent_fake_up` |
| `port 18901 is held by ..., not a fake` | Stop that process, or change `PORT` in the block |
| A plan wants to recreate everything | Restarting the fake forgets its objects. From the demo directory, run `rm -f terraform.tfstate*` to start clean |

## 2. Set the variables

The run's settings go in `TF_VAR_` variables:

```sh
export TF_VAR_cluster_name=tf-walkthrough
export TF_VAR_capabilities='{vpc_and_subnets=true,security_groups=true,kubeconfig=true}'
```

Then pick one of these two, not both.

**A new project.** The run creates one, builds in it, and deletes it last.
The credential has to be scoped to the organization, with
`organizations-admin` on it: `organizations-member` can create a project but
not delete it.

```sh
export TF_VAR_organization_id=org-demo
```

**A project you already have.** A wrong id stops the plan before anything is
created.

```sh
export TF_VAR_project_id=demo
```

With neither, it uses `K0RDENT_PROJECT`. To switch later, destroy first:
moving a cluster to another project replaces it.

## 3. Apply

```sh
terraform -chdir=examples/live apply -auto-approve
```

## 4. Read the scorecard

```sh
terraform -chdir=examples/live output scorecard
terraform -chdir=examples/live output project
```

To scale the worker pool, export the `worker_nodes` value the scorecard gives
and apply again. The next steps then use the same value. The API version lets
the provider grow a pool that starts at zero.

```sh
export K0RDENT_API_VERSION=v1.3.2
export TF_VAR_worker_nodes=2
terraform -chdir=examples/live apply -auto-approve
```

## 5. Plan again

```sh
terraform -chdir=examples/live plan -detailed-exitcode
```

**Exit code 0 is the result you want.** 2 means the provider wants to change
something it just created, which is a bug.

In the `cluster_type_round_trip` output, `written` is what you asked for and
`returned` is the version the platform pinned. They differ, and the plan is
still empty.

## 6. Destroy

```sh
terraform -chdir=examples/live destroy -auto-approve
```

A project the run created goes last.

## Next

- Turn on more of the run with `TF_VAR_capabilities`. The hardware
  walkthrough lists what each part needs on a real platform.
- Run the same steps on real hardware with
  [the hardware walkthrough](walkthrough-hardware.md).

## Example files

Save each block at the path shown, relative to your working directory.

### `examples/live/main.tf`

```terraform
# The live configuration. `make live` runs Terraform against this directory,
# pointed at a real control plane: a local `kind` stack or a deployed
# landscape. It creates real resources and destroys them again.
#
# Unlike examples/demo, it keeps the provider's default timeouts, has no
# default region or project, has no instance group (that needs hardware), and
# reads the kubeconfig only behind a switch. Everything comes from the
# environment by default, so it runs with no `-var`.

terraform {
  # The kubeconfig example uses an ephemeral resource.
  required_version = ">= 1.10"

  required_providers {
    k0rdent = {
      source  = "k0rdent/k0rdent"
      version = "~> 0.2.0"
    }
  }
}

# Empty: endpoint, region and project come from K0RDENT_*.
provider "k0rdent" {}

# ---------------------------------------------------------------------------
# 0. Where the run builds
# ---------------------------------------------------------------------------
# Two variables pick the project:
#
#   organization_id set  The run creates its own project there (named
#                        `project_id` if set), and the destroy deletes it.
#                        Needs an organization-scoped credential.
#   project_id set       The run uses that existing project.
#   neither              The provider's project, from K0RDENT_PROJECT.
#
# Blocks below take `project = local.project`. Null means the provider's.

resource "k0rdent_project" "run" {
  # count = 1 or 0 turns the resource on or off.
  count = var.organization_id != null ? 1 : 0

  # Named after the run, so a leftover project says which run made it.
  id              = coalesce(var.project_id, "${var.cluster_name}-project")
  organization_id = var.organization_id

  display_name = "Terraform live test project"
  description  = "Created by examples/live for one run, with everything in it. Safe to delete."
}

data "k0rdent_project" "existing" {
  count = var.organization_id == null && var.project_id != null ? 1 : 0
  id    = var.project_id
}

# The project in use. [0] is the one instance when count is 1.
locals {
  project = var.organization_id != null ? k0rdent_project.run[0].id : var.project_id
}

# Warn if the existing project isn't active. try() covers a failed read.
check "project_is_usable" {
  assert {
    condition = (
      length(data.k0rdent_project.existing) == 0 ||
      try(data.k0rdent_project.existing[0].status, "") == "active"
    )
    error_message = "Project ${coalesce(var.project_id, "-")} is ${try(data.k0rdent_project.existing[0].status, "unreadable")}, so nothing can be built in it."
  }
}

# ---------------------------------------------------------------------------
# 1. Look up a cluster type
# ---------------------------------------------------------------------------
# The cluster types in the region. A cluster's `cluster_type` takes an
# entry's `self_link`.

data "k0rdent_cluster_types" "available" {}

# For the scorecard's regions row.
data "k0rdent_regions" "all" {}

# The list doesn't include node pools, so read the chosen one. coalesce()
# takes var.cluster_type_id, or the first type if that's null.
data "k0rdent_cluster_type" "chosen" {
  id = coalesce(var.cluster_type_id, data.k0rdent_cluster_types.available.cluster_types[0].id)
}

locals {
  # The pools you can resize. Control-plane pools can't be.
  worker_pools = [for p in data.k0rdent_cluster_type.chosen.node_pools : p if p.role == "worker"]
  # The first of them. This works with any cluster type.
  worker_pool = local.worker_pools[0]
  # The pool's minimum, or 0 if it sets none.
  worker_floor = coalesce(local.worker_pool.node_count_min, 0)
  # var.worker_nodes, or the minimum if that's null.
  worker_nodes = coalesce(var.worker_nodes, local.worker_floor)
}

# ---------------------------------------------------------------------------
# 2. Create a cluster
# ---------------------------------------------------------------------------

resource "k0rdent_kubernetes_cluster" "live" {
  id      = var.cluster_name
  project = local.project

  # The unversioned reference, unless `cluster_type_version` pins one.
  # make live creates on the oldest version, then sets the newest to
  # upgrade in place.
  cluster_type = var.cluster_type_version == null ? data.k0rdent_cluster_type.chosen.self_link : "${data.k0rdent_cluster_type.chosen.self_link}/versions/${var.cluster_type_version}"

  display_name = "Terraform live test cluster"
  description  = "Created by examples/live. Safe to delete."

  tags = {
    owner = "terraform-provider-live-test"
  }

  node_pool = {
    (local.worker_pool.id) = {
      node_count = local.worker_nodes
    }
  }
}

# ---------------------------------------------------------------------------
# 3. Networking
# ---------------------------------------------------------------------------
# Off unless `capabilities.vpc_and_subnets` is set, since it needs an
# AddressPool in the region.

data "k0rdent_address_pools" "all" {
  count = local.exercise.vpc_and_subnets ? 1 : 0
}

resource "k0rdent_network" "live" {
  count = local.exercise.vpc_and_subnets ? 1 : 0

  id           = "${var.cluster_name}-fabric"
  project      = local.project
  display_name = "Live check"

  evpn = {
    service_type = "l3vpn"

    # "auto" lets the platform pick. The next plan should still be empty.
    vlan_id = "auto"
  }
}

resource "k0rdent_subnet" "live" {
  count = local.exercise.vpc_and_subnets ? 1 : 0

  id      = "${var.cluster_name}-pods"
  project = local.project
  network = k0rdent_network.live[0].id

  # The region's first pool, at its smallest size.
  address_pool  = data.k0rdent_address_pools.all[0].address_pools[0].self_link
  prefix_length = data.k0rdent_address_pools.all[0].address_pools[0].max_prefix_length
}

# ---------------------------------------------------------------------------
# 4. Config lookup: the version catalogue
# ---------------------------------------------------------------------------
# The Kubernetes versions on offer come with the ClusterType's versions, so
# read its version history.

data "k0rdent_cluster_type_versions" "history" {
  count        = local.exercise.version_catalogue ? 1 : 0
  cluster_type = data.k0rdent_cluster_type.chosen.id
}

# ---------------------------------------------------------------------------
# 5. Cluster connection
# ---------------------------------------------------------------------------
# The kubeconfig is an ephemeral resource, so its token isn't saved to state.

ephemeral "k0rdent_cluster_kubeconfig" "live" {
  count = local.exercise.kubeconfig ? 1 : 0

  # Read the kubeconfig after the cluster exists. `id` is known at plan time,
  # but `state` isn't until the create has run.
  cluster_id = k0rdent_kubernetes_cluster.live.state != null ? k0rdent_kubernetes_cluster.live.id : null
  project    = local.project
}

# ---------------------------------------------------------------------------
# 6. Filter rules
# ---------------------------------------------------------------------------
# These filter node interfaces, not the Kubernetes API endpoint. Only a VPC on
# the `nico` backend takes security groups. `vpc_backends` shows each VPC's.

resource "k0rdent_security_group" "live" {
  count = local.exercise.security_groups ? 1 : 0

  id           = "${var.cluster_name}-filter"
  project      = local.project
  display_name = "Live check"

  ingress {
    name               = "allow-ssh-from-office"
    action             = "permit"
    protocol           = "tcp"
    source_prefix      = "203.0.113.0/24"
    destination_prefix = "0.0.0.0/0"

    destination_port_range = "22"
  }

  egress {
    action             = "permit"
    protocol           = "any"
    source_prefix      = "0.0.0.0/0"
    destination_prefix = "0.0.0.0/0"
  }
}

data "k0rdent_vpcs" "live" {
  count   = local.exercise.security_groups ? 1 : 0
  project = local.project
  # Read after the cluster, so its VPC is listed.
  depends_on = [k0rdent_kubernetes_cluster.live]
}

# ---------------------------------------------------------------------------
# Capability switches, one per capability the API supports
# ---------------------------------------------------------------------------
# One switch per capability a landscape may or may not support.

variable "capabilities" {
  type = object({
    vpc_and_subnets   = optional(bool, false)
    kubeconfig        = optional(bool, false)
    security_groups   = optional(bool, false)
    version_catalogue = optional(bool, true)
  })
  description = <<-EOT
    Which capabilities to exercise on this run.

      vpc_and_subnets    Networks and subnets. Needs an operator-authored
                         AddressPool in the region.
      kubeconfig         The ephemeral kubeconfig. Needs the landscape to
                         create one when the cluster becomes active. Off by
                         default.
      security_groups    Tenant filter rules. Needs a VPC on the `nico`
                         fabric backend.
      version_catalogue  The ClusterType version history. Needs nothing beyond
                         the catalog, so it is on by default.
  EOT
  default     = {}
}

locals {
  exercise = {
    vpc_and_subnets   = var.capabilities.vpc_and_subnets
    kubeconfig        = var.capabilities.kubeconfig
    security_groups   = var.capabilities.security_groups
    version_catalogue = var.capabilities.version_catalogue
  }
}

variable "organization_id" {
  type        = string
  description = <<-EOT
    Set it and the run creates its own project in this organization, and the
    destroy deletes it. Needs an organization-scoped credential. `make
    live-preflight` lists the organizations the credential can see. Section 0
    has the three ways to pick a project.
  EOT
  default     = null
}

variable "project_id" {
  type        = string
  description = "An existing project to build in. With `organization_id` set, the id to give the new one instead. Null with both null uses the provider's project."
  default     = null
}

variable "cluster_name" {
  type        = string
  description = "Cluster id. make live generates a unique one per run."
  default     = "tf-live"
}

variable "cluster_type_id" {
  type        = string
  description = "Which cluster type to use. Null picks the first in the catalog."
  default     = null
}

variable "cluster_type_version" {
  type        = string
  description = "Version id (a UUID) to pin `cluster_type` to. Null uses the unversioned reference, which binds the latest. make live sets it to run the upgrade step."
  default     = null
}

variable "worker_nodes" {
  type        = number
  description = <<-EOT
    Nodes in the cluster's worker pool. The scale step raises this.

    Null by default, which means the fewest the pool accepts: zero unless the
    cluster type sets a floor. Zero is not an accident: growing a pool from
    empty is a supported path that needs no node reservation, while resizing a
    pool that already holds nodes does. A landscape with no server inventory
    can do the first and not the second, so starting as low as the pool allows
    is what makes the scale step testable on the most landscapes.
  EOT
  default     = null
}

# ---------------------------------------------------------------------------
# Outputs
# ---------------------------------------------------------------------------

output "project" {
  description = "Where this run built, and whether it made the project itself."
  value = {
    id   = local.project
    from = var.organization_id != null ? "created by this run" : var.project_id != null ? "existing" : "the provider's project, K0RDENT_PROJECT"
  }
}

output "worker_nodes" {
  description = "Nodes the worker pool was given: `worker_nodes`, or the pool's floor when that's null."
  value       = local.worker_nodes
}

output "catalog" {
  description = "Every cluster type the region offers."
  value       = [for ct in data.k0rdent_cluster_types.available.cluster_types : "${ct.id} (${ct.display_name}, ${ct.status})"]
}

output "node_pools" {
  description = "Node pools on the chosen cluster type, with the counts they accept."
  value = [for p in data.k0rdent_cluster_type.chosen.node_pools :
    "${p.id}: ${p.role}, default ${coalesce(p.node_count_default, 0)}, max ${coalesce(p.node_count_max, 0)}"
  ]
}

output "cluster" {
  description = "What the platform reports for the cluster."
  value = {
    id         = k0rdent_kubernetes_cluster.live.id
    state      = k0rdent_kubernetes_cluster.live.state
    node_count = k0rdent_kubernetes_cluster.live.node_count
    node_pool  = k0rdent_kubernetes_cluster.live.node_pool
    self_link  = k0rdent_kubernetes_cluster.live.self_link
  }
}

# The CIDR the platform picked.
output "subnet_cidr" {
  description = "The block the platform allocated. Null unless capabilities.vpc_and_subnets is on."
  value       = local.exercise.vpc_and_subnets ? k0rdent_subnet.live[0].cidr : null
}

output "vlan_round_trip" {
  description = "What was written against what the platform reports. The API reports `vlan.id = \"auto\"` as written."
  value = local.exercise.vpc_and_subnets ? {
    written  = k0rdent_network.live[0].evpn.vlan_id
    resolved = k0rdent_network.live[0].evpn.vlan_id_resolved
  } : null
}

output "vpc_backends" {
  description = "Each VPC's fabric backend. Security groups need `nico`. Null unless capabilities.security_groups is on."
  value       = local.exercise.security_groups ? { for v in data.k0rdent_vpcs.live[0].vpcs : v.id => v.backend } : null
}

output "cluster_type_round_trip" {
  description = <<-EOT
    The hazard, made visible. `written` is what the configuration asked for;
    `returned` is what the platform bound. If they differ and a plan still
    reports no changes, the provider is handling the resolution. That is the
    single most valuable thing this run shows.
  EOT
  value = {
    written  = k0rdent_kubernetes_cluster.live.cluster_type
    returned = k0rdent_kubernetes_cluster.live.cluster_type_resolved
  }
}

# ---------------------------------------------------------------------------
# The scorecard
# ---------------------------------------------------------------------------
# One row per capability. "not exercised" means the switch was off, not that
# it failed.

output "scorecard" {
  description = "Each capability, answered by this run."
  value = {
    "VPC and subnets" = local.exercise.vpc_and_subnets ? format(
      "subnet created, CIDR %s allocated; the next plan reads it back and the destroy deletes it",
      k0rdent_subnet.live[0].cidr,
    ) : "not exercised: set capabilities.vpc_and_subnets, needs an AddressPool in the region"

    "Kubernetes cluster" = format(
      "yes. %s is %s, and the plan after this apply is what proves the round trip",
      k0rdent_kubernetes_cluster.live.id, k0rdent_kubernetes_cluster.live.state,
    )

    "Node pool scale" = local.worker_nodes > local.worker_floor ? format(
      "yes. pool %s at %d nodes, up from its floor of %d; make live raises it again and re-plans",
      local.worker_pool.id, local.worker_nodes, local.worker_floor,
      ) : format(
      "not exercised: the pool is at its floor of %d. Apply again with -var worker_nodes=%d to scale it%s",
      local.worker_floor, local.worker_floor + 1,
      local.worker_floor == 0 ? ". Set K0RDENT_API_VERSION to the platform's API version first, since growing an empty pool needs it" : "",
    )

    # An output can't hold an ephemeral value, so a successful apply is the
    # evidence.
    "Kubeconfig" = local.exercise.kubeconfig ? "yes once this apply succeeds, as an ephemeral resource" : "not exercised: set capabilities.kubeconfig"

    "Regions" = format(
      "yes. k0rdent_regions read %d: %s",
      length(data.k0rdent_regions.all.ids), join(", ", data.k0rdent_regions.all.ids),
    )

    "ClusterType versions" = local.exercise.version_catalogue ? format(
      "yes. %d versions of %s",
      length(data.k0rdent_cluster_type_versions.history[0].versions),
      data.k0rdent_cluster_type.chosen.id,
    ) : "not exercised: set capabilities.version_catalogue"

    "Security group" = local.exercise.security_groups ? format(
      "yes. security group %s filters node interfaces",
      k0rdent_security_group.live[0].id,
    ) : "not exercised: set capabilities.security_groups"
  }
}
```


### `examples/live/storage/main.tf`

```terraform
# Workload storage through the kubeconfig hand-off. `make live-storage` runs
# Terraform against this directory, pointed at a real control plane. It
# creates a cluster, connects the kubernetes provider to it through
# `k0rdent_cluster_kubeconfig`, claims a volume from the cluster's own storage
# class, mounts it in a pod and destroys all of it again.
#
# The cluster provisions the storage itself. The provider only supplies the
# connection the kubernetes provider needs, in the same run.
#
# Needs a real deployment, not kind: the cluster needs a default
# StorageClass and a worker for the pod. TESTING.md, "make live-storage",
# lists what a run needs. Endpoint, region, project and credential come from
# K0RDENT_*.

terraform {
  # Ephemeral values in a provider block arrived in 1.10.
  required_version = ">= 1.10"

  required_providers {
    k0rdent = {
      source  = "k0rdent/k0rdent"
      version = "~> 0.2.0"
    }
    kubernetes = {
      source  = "hashicorp/kubernetes"
      version = "2.38.0"
    }
  }
}

provider "k0rdent" {}

# ---------------------------------------------------------------------------
# 1. A cluster with a worker to run the pod on
# ---------------------------------------------------------------------------

data "k0rdent_cluster_types" "available" {}

# The list doesn't include node pools, so read the chosen one. coalesce()
# takes var.cluster_type_id, or the first type if that's null.
data "k0rdent_cluster_type" "chosen" {
  id = coalesce(var.cluster_type_id, data.k0rdent_cluster_types.available.cluster_types[0].id)
}

locals {
  # The pools you can resize. Control-plane pools can't be.
  worker_pools = [for p in data.k0rdent_cluster_type.chosen.node_pools : p if p.role == "worker"]
  # The first of them. This works with any cluster type.
  worker_pool = local.worker_pools[0]
}

resource "k0rdent_kubernetes_cluster" "storage" {
  id           = var.cluster_name
  cluster_type = data.k0rdent_cluster_type.chosen.self_link

  display_name = "Terraform live storage check"
  description  = "Created by examples/live/storage. Safe to delete."

  tags = {
    owner = "terraform-provider-live-test"
  }

  # At least one node, so the pod has somewhere to run.
  node_pool = {
    (local.worker_pool.id) = {
      node_count = var.worker_nodes
    }
  }
}

# ---------------------------------------------------------------------------
# 2. The hand-off
# ---------------------------------------------------------------------------

ephemeral "k0rdent_cluster_kubeconfig" "storage" {
  # Read the kubeconfig after the cluster exists. `id` is known at plan time,
  # but `state` isn't until the create has run.
  cluster_id = k0rdent_kubernetes_cluster.storage.state != null ? k0rdent_kubernetes_cluster.storage.id : null

  timeouts {
    open = "15m"
  }

  # Stop the run if the kubeconfig has nothing the provider below can use.
  # Otherwise it'd fall back to KUBE_* settings and maybe another cluster.
  lifecycle {
    postcondition {
      condition     = self.host != null && self.token != null
      error_message = "The kubeconfig for ${var.cluster_name} carries no host or no token to hand over, so the kubernetes provider would fall back to KUBE_* settings and reach some other cluster."
    }
  }
}

# `cluster_ca_certificate` is already PEM, so it needs no base64decode. The
# token is short-lived. Each plan or destroy gets a new one.
provider "kubernetes" {
  host                   = ephemeral.k0rdent_cluster_kubeconfig.storage.host
  cluster_ca_certificate = ephemeral.k0rdent_cluster_kubeconfig.storage.cluster_ca_certificate
  token                  = ephemeral.k0rdent_cluster_kubeconfig.storage.token
}

# ---------------------------------------------------------------------------
# 3. A claim on the cluster's storage, and a pod that mounts it
# ---------------------------------------------------------------------------

locals {
  claim_name = "${var.cluster_name}-probe"
}

resource "kubernetes_persistent_volume_claim_v1" "probe" {
  metadata {
    name      = local.claim_name
    namespace = var.namespace
    labels = {
      "app.kubernetes.io/managed-by" = "terraform-provider-live-test"
    }
  }

  spec {
    access_modes = ["ReadWriteOnce"]

    # Null uses the cluster's default StorageClass.
    storage_class_name = var.storage_class_name

    resources {
      requests = {
        storage = var.claim_size
      }
    }
  }

  # The create fails if the claim isn't Bound within the timeout.
  wait_until_bound = true

  timeouts {
    create = "10m"
  }
}

# The pod names the claim through the local, not the resource, so both are
# created together. With a WaitForFirstConsumer class the claim only binds once
# the pod is scheduled, so waiting on each other would deadlock.
resource "kubernetes_pod_v1" "probe" {
  metadata {
    name      = "${var.cluster_name}-probe"
    namespace = var.namespace
    labels = {
      "app.kubernetes.io/managed-by" = "terraform-provider-live-test"
    }
  }

  spec {
    restart_policy = "Never"

    container {
      name  = "probe"
      image = var.probe_image

      # Write to the volume and read it back, then stay Running.
      command = ["sh", "-c", "echo bound > /data/probe && cat /data/probe && exec sleep 3600"]

      volume_mount {
        name       = "data"
        mount_path = "/data"
      }
    }

    volume {
      name = "data"
      persistent_volume_claim {
        claim_name = local.claim_name
      }
    }
  }

  # The create waits for the pod to run, with the volume mounted.
  timeouts {
    create = "10m"
  }
}

# Warns if the claim has no volume or no storage class. A check only warns,
# so make live-storage fails the run on it.
check "claim_bound" {
  data "kubernetes_persistent_volume_claim_v1" "probe" {
    metadata {
      name      = kubernetes_persistent_volume_claim_v1.probe.metadata[0].name
      namespace = var.namespace
    }
  }

  assert {
    condition     = length(data.kubernetes_persistent_volume_claim_v1.probe.spec) == 1 && alltrue([for s in data.kubernetes_persistent_volume_claim_v1.probe.spec : try(coalesce(s.volume_name, "") != "", false)])
    error_message = "The claim ${local.claim_name} isn't bound to a volume. The cluster's storage class didn't provision one."
  }

  assert {
    condition     = length(data.kubernetes_persistent_volume_claim_v1.probe.spec) == 1 && alltrue([for s in data.kubernetes_persistent_volume_claim_v1.probe.spec : try(coalesce(s.storage_class_name, "") != "", false)])
    error_message = "The claim ${local.claim_name} names no storage class, so the cluster has no default class and none was given."
  }
}

# Warns if the pod isn't Running. Its command fails the pod if the write or
# the read fails.
check "pod_running" {
  data "kubernetes_pod_v1" "probe" {
    metadata {
      name      = kubernetes_pod_v1.probe.metadata[0].name
      namespace = var.namespace
    }
  }

  assert {
    condition     = data.kubernetes_pod_v1.probe.status == "Running"
    error_message = "The pod ${kubernetes_pod_v1.probe.metadata[0].name} isn't Running, so it couldn't write through the claim."
  }
}

# ---------------------------------------------------------------------------
# Inputs
# ---------------------------------------------------------------------------

variable "cluster_name" {
  type        = string
  description = "Cluster id, which also names the claim and the pod. make live-storage generates a unique one per run."
  default     = "tf-live-storage"
}

variable "cluster_type_id" {
  type        = string
  description = "Which cluster type to use. Null picks the first in the catalog."
  default     = null
}

variable "worker_nodes" {
  type        = number
  description = "Nodes in the worker pool. At least one, because the pod has to be scheduled for the claim to be used."
  default     = 1

  validation {
    condition     = var.worker_nodes >= 1
    error_message = "worker_nodes must be at least 1: a pod can't mount the claim with nowhere to run."
  }
}

variable "namespace" {
  type        = string
  description = "Namespace for the claim and the pod. It has to exist, and the caller's token has to be allowed to create both in it."
  default     = "default"
}

variable "storage_class_name" {
  type        = string
  description = "StorageClass to claim from. Null uses the cluster's default class, which is how a workload gets storage."
  default     = null
}

variable "claim_size" {
  type        = string
  description = "Storage the claim requests."
  default     = "1Gi"
}

variable "probe_image" {
  type        = string
  description = "Image for the pod that mounts the claim. It needs `sh`. Point it at a mirror where the cluster can't pull from Docker Hub."
  default     = "busybox:1.36"
}

# ---------------------------------------------------------------------------
# Outputs
# ---------------------------------------------------------------------------

# From the claim's state. Nothing here comes from the kubeconfig, so it can be
# an output.
output "claim" {
  description = "The claim as the cluster bound it: its class and the volume provisioned for it."
  value = {
    name          = kubernetes_persistent_volume_claim_v1.probe.metadata[0].name
    namespace     = kubernetes_persistent_volume_claim_v1.probe.metadata[0].namespace
    storage_class = kubernetes_persistent_volume_claim_v1.probe.spec[0].storage_class_name
    volume        = kubernetes_persistent_volume_claim_v1.probe.spec[0].volume_name
  }
}

output "pod" {
  description = "The pod that mounts the claim."
  value = {
    name      = kubernetes_pod_v1.probe.metadata[0].name
    namespace = kubernetes_pod_v1.probe.metadata[0].namespace
  }
}

output "cluster" {
  description = "The cluster the claim was made in."
  value = {
    id        = k0rdent_kubernetes_cluster.storage.id
    state     = k0rdent_kubernetes_cluster.storage.state
    self_link = k0rdent_kubernetes_cluster.storage.self_link
  }
}
```
