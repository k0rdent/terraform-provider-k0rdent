---
page_title: "Walkthrough on real hardware"
subcategory: "Walkthroughs"
description: |-
  Create and remove a cluster on a real platform.
---

# Walkthrough on real hardware

Takes you from nothing to a Kubernetes cluster on a real k0rdent platform and
back, with plain Terraform in a directory of your own.

- To try the provider with no platform, see [the laptop walkthrough](walkthrough.md).
- To check the platform itself first, with only `curl`, see
  [Checking the API with curl](walkthrough-api.md).
- For a pinned ClusterType version and explicit GPU worker counts, use the
  [GPU cluster pipeline](gpu-cluster-pipeline.md).

Every command is one short line, so you can paste them one at a time.

**When testing from a source checkout** `walkthrough.sh`
runs the same commands, printing each one first. From your clone:

```sh
cd terraform-provider-k0rdent
examples/walkthrough/walkthrough.sh setup
```
It makes a new run folder and prints its name. Go to it, then:

```sh
cd ~/k0rdent-runs/2026-10-16-142233-origin-main/walkthrough
. ./setup.sh
./walkthrough.sh up look
```
Fill in `cluster/terraform.tfvars` from what `look` printed. Run
`./walkthrough.sh up cluster`. When you're done, run
`./walkthrough.sh down cluster`. Each step below says which command does it.

## What you need

Ask whoever runs the platform for:

| What | Looks like |
| --- | --- |
| The API URL, scheme and host only, no `/v1` | `https://api.example.k0rdent.ai` |
| A service account's client id and secret | `sa-...`, and a secret shown once |
| An organization, or a project in one | `org-acme`, `proj-a1b2c3d4` |
| A published cluster type with hardware behind it | `gpu-training` |

- You don't need the region, organization or project ids up front. Step 4
  lists them.
- **Ask for a service account scoped to the organization**, with the roles
  below on it.

| Step | Scoped to the organization | Scoped to a project |
| --- | --- | --- |
| `look/` | `compute-viewer`, `organizations-viewer` and `iam-viewer` | `compute-viewer`, with `read_organization = false` |
| `network/` and `cluster/` | `compute-admin` | `compute-admin` |
| `nodes/` | `compute-viewer` | `compute-viewer` |
| `cluster-own-project/` | `compute-admin` and `organizations-admin` | Can't run it |
| `full/` | `compute-admin` and `organizations-viewer` | `compute-admin`, with `quota_checks = false` |
| `full/` with `own_project` | `compute-admin` and `organizations-admin` | Can't run it |

- An admin role covers the viewer role of its family, so `compute-admin`,
  `organizations-admin` and `iam-viewer` on the organization run every step.
- `compute-admin` and `organizations-viewer` run every step that doesn't
  create a project. Without `iam-viewer`, run `look/` with
  `read_roles = false`.
- A member role isn't enough to clean up. `compute-member` can't delete, so
  destroying `network/`, `cluster/` or `full/` fails, and
  `organizations-member` can create a project but not delete it.
- A service account scoped to a project can't hold the organizations or IAM
  roles, which bind to the organization, so it can't read the organization or
  create a project.
- The role examples come from API v1.3.0-rc.4. Confirm the grants for your
  account with the operator of your deployment.
- An API key also works, but prefer a service account. `setup.sh` only asks
  for a client id and secret, so with a key, export `K0RDENT_ENDPOINT`
  and `K0RDENT_API_KEY` yourself. Set `TF_CLI_CONFIG_FILE` only for a local build.

You also need `terraform` or `tofu` at a version in the
[support matrix](support-matrix.md).

## 1. Make a run folder

For a Registry install, create a dedicated run directory and copy the
[example files](#example-files) into it. Preserve the directory structure
shown with each file, then enter the walkthrough directory. Fill in each
`terraform.tfvars` before using its configuration.
Use the [service account guide](auth-service-account.md) to set credentials.
Run `terraform init` in each directory before its first plan. Go is only
needed for a local build.

### Test a local build

Use the [local build setup](walkthrough-hardware-local-build.md) to build a provider
and prepare the run folder from a source checkout.

## 2. Go to the walkthrough

```sh
cd $RUN/walkthrough
```
For a Registry install, stay in the walkthrough directory you
created in step 1. You only edit the `terraform.tfvars` in each directory.

To reuse your values in every run, keep filled-in copies in
`~/.config/k0rdent-walkthrough`, named for the directory, such as
`cluster.tfvars`. `walkthrough.sh setup` copies them in. By hand:

```sh
CFG=~/.config/k0rdent-walkthrough
cp $CFG/cluster.tfvars cluster/terraform.tfvars
```
| What | What it's for |
| --- | --- |
| `setup.sh` | Sets the endpoint and credential in your shell |
| `walkthrough.sh` | The quick path: `setup`, `up`, `check` and `down` |
| `look/` | Lists what the credential can see and build. Creates nothing |
| `cluster/` | A cluster in a project you already have |
| `cluster-own-project/` | A cluster in a new project, deleted with it |
| `nodes/` | Lists a cluster's nodes with an `ssh` command for each. Creates nothing |
| `network/` | A network, a subnet and a security group. No cluster |
| `full/` | Everything a tenant can build, in one apply, with switches |

## 3. Set the endpoint and credential

For a Registry install, set the endpoint and credential using the
[authentication guide](authentication.md). For a local build, the leading
`.` runs the script in your current shell so its exports stay set:

```sh
. ./setup.sh
```
- It asks for the endpoint, client id and secret. The secret isn't shown or
  saved in your history. Press Enter to keep a value already set.
- It points Terraform at this run folder's build and prints which build that
  is.
- It clears settings left over from another platform.
- Run it again in each new shell. `walkthrough.sh` can't do it for you, since
  it has to change your own shell.

## 4. List what the credential can read

```sh
cd look
terraform apply
```
It only reads, so it reports `0 added, 0 changed, 0 destroyed`, then lists
regions, organizations, projects, and the cluster types, address pools and
share types in each region. For the first active project with a region it
lists the instances, networks, subnets, security groups, VPCs, peerings and
quota, and for that project's organization the roles, quota and webhook
subscriptions.
`./walkthrough.sh up look` does the same.

If it fails here, it's the endpoint or the credential:

| What you see | What it means |
| --- | --- |
| A 401 | Wrong client id or secret |
| A 403 reading the organization or its quota | The credential has no `organizations-viewer` on the organization, which a credential scoped to a project can't have. Ask for it, or run `terraform apply -var read_organization=false` |
| A 403 listing the roles | The credential has no `iam-viewer` on the organization. Ask for it, or run `terraform apply -var read_roles=false` |
| A 403 listing instances, networks, security groups or VPCs | The credential has no compute role on the project or its organization |
| A 429 | Too many token requests. Wait a minute |
| A connection error | Wrong URL, or you need the VPN |

`walkthrough.sh` runs a `plan` before the apply, and passes no arguments to
it. With the script, set the variable in your shell instead, such as
`export TF_VAR_read_roles=false`.

Note a region, a cluster type listed under it, and a project or organization.
An empty list of cluster types means the region has nothing to build from
yet. Ask the platform's operator.

## 5. Build a cluster

Pick one of the two cluster directories:

- **`cluster/`** builds in a project
  you already have. A wrong project id stops the plan before anything is
  created.
- **`cluster-own-project/`**
  creates a project, builds in it, and deletes it last. Needs a credential
  scoped to the organization, with `organizations-admin`.

```sh
cd ../cluster
```
Or `cd ../cluster-own-project`. Fill in `terraform.tfvars` from what `look`
printed. The plan refuses until every value is set. In `cluster/`:

```hcl
# Starts every name the walkthrough makes. Pick a prefix unique to this run.
prefix       = "training-demo"
region       = "global"
project      = "proj-a1b2c3d4"
cluster_type = "gpu-training"

# Your public key, for logging in to nodes as `ops`. Set it before the first
# apply: a different key later replaces the cluster.
ssh_public_key_file = "~/.ssh/id_ed25519.pub"
```
`cluster-own-project/` takes `organization` instead of `project`, and no key.

Plan, then apply:

```sh
terraform plan
terraform apply
```
- The plan should create one cluster (and one project in
  `cluster-own-project/`), and nothing else.
- The apply waits until the cluster is ready, which on real hardware can take
  more than 2 hours. `main.tf` allows 3.
- Let the apply finish. If the run stops while the platform is creating the
  cluster, check its lifecycle state and Terraform state before retrying.
  See [interrupted apply recovery](apply-lifecycle.md).
- To watch progress, run the apply with `TF_LOG_PROVIDER=INFO`. That log never
  holds the credential.

`./walkthrough.sh up cluster` does steps 5 and 6.

## 6. Plan again

`echo $?` prints the plan's exit code:

```sh
terraform plan -detailed-exitcode
echo $?
```
**Exit code 0 is the result you want.** 2 means the provider wants to change
something it just created, which is a bug.

In the `cluster` output, `written` is the reference you gave and `bound` is
the version the platform pinned. They differ, and the plan is still empty.

## 7. Log in to a node

The platform doesn't report node addresses, so
`nodes/` asks the cluster. It reads
the kubeconfig as an ephemeral resource, so it's never saved, and prints an
`ssh` command for each node.

```sh
cd ../nodes
```
Fill in its `terraform.tfvars` with the same `prefix`, `region` and `project`
as the cluster. This directory also uses the `kubernetes` provider, so it
needs `terraform init` once, including when using a local build.
`./walkthrough.sh up nodes` runs both in a local build directory.

```sh
terraform init
terraform apply
```
The apply prints something like:

```text
ssh = {
  "node-a" = "ssh ops@10.0.0.11"
}
```
Run one, adding `-i` and your private key if it isn't your default. Your
machine has to reach the cluster's API server and the node. If either times
out, ask whoever runs the platform which address to use, and whether you need
their VPN.

## 8. Change it

```sh
cd ../cluster
```
In `main.tf`, change the cluster's `display_name`, for example to
`"${var.prefix} walkthrough, changed"`, then:

```sh
terraform plan
terraform apply
```
The plan shows `1 to change, 0 to destroy`: an update in place. Plan again
afterwards, and it's empty.

## 9. Destroy

Destroy from the run folder that created the cluster, with its `setup.sh`
sourced, so it uses the same build. `nodes/` creates nothing, so skip it.

```sh
cd ../cluster
terraform destroy
```
In `cluster-own-project/`, the project goes last. `./walkthrough.sh down
cluster` does the same.

When everything is destroyed, delete the run folder, then run
`git worktree prune` in your clone.

## 10. More to try

After you finish the cluster walkthrough, you can
[build the network on its own](walkthrough-hardware-network.md#networking-on-its-own)
or [deploy the full tenant configuration](walkthrough-hardware-full.md#every-tenant-resource-in-one-apply).

Both configurations use the same sequence. Fill in `terraform.tfvars`, then `plan`,
`apply`, `plan -detailed-exitcode` and `destroy`. `walkthrough.sh up` and
`down` work for both.

## When something goes wrong

| What you see | What to do |
| --- | --- |
| 401 | Check the client id and secret |
| `Unauthorized` from `nodes/` | The cluster refused its kubeconfig. Report it to the platform operator with the cluster id and the time |
| 404 that reads like a missing project | Copy the region and project ids from `look` |
| 429 | Too many token requests. Wait a minute between commands |
| `No such project` at plan | This credential can't see that project |
| 403 creating or deleting the project | The credential has no `organizations-admin` on the organization. `organizations-member` creates a project but can't delete it. Without it, use `cluster/` |
| 409 creating the project | The project already exists. Change `prefix`, or use `cluster/` |
| 403 reading the organization or quota in `full/` | The credential has no `organizations-viewer` on the organization, which a credential scoped to a project can't have. Ask for it, or set `quota_checks = false` |
| 403 creating, changing or deleting a network, subnet, security group or cluster | The credential has no `compute-admin` on the project or its organization. `compute-member` can't delete, and `compute-viewer` only reads |
| `The cluster did not become active` | Check whether the original cluster is still building. If it becomes `active`, follow [recovery after a create timeout](import.md#retry-a-cluster-create-after-a-timeout) before applying again |
| `The cluster did not finish deleting`, with `timed out` | Freeing hardware can take hours. Wait until the cluster is gone from the UI, then run `terraform destroy` again |
| `The cluster did not finish deleting`, with `failed` | Try the delete once [with curl](walkthrough-api.md#6-delete-it). If that fails too, send the platform operator the execution id from the error |
| A 422 about the node count's range | The cluster type's pool has a minimum or maximum. Check the cluster type |
| `Unable to open CLI configuration file`, `Inconsistent dependency lock file`, or a registry lookup for `k0rdent/k0rdent` | Source `setup.sh` again. If you ran `terraform init` in a k0rdent-only directory, delete `.terraform.lock.hcl` |

## Next

- Each resource's page under the Registry resource section has its full
  reference and an example.
- [The laptop walkthrough](walkthrough.md#example-files) includes more: networks, subnets, security groups, a
  kubeconfig, and a scorecard.
- Maintainers: `make live-preflight` and `make live` run that configuration
  end to end. See `TESTING.md`.

## Example files

Save each block at the path shown, relative to your working directory.

### `examples/walkthrough/cluster/main.tf`

```terraform
# One Kubernetes cluster, in a project you already have, with your SSH key on
# every node. Set the values in terraform.tfvars, next to this file.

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

variable "cluster_type" {
  type        = string
  description = "A cluster type from look, in that region."

  validation {
    condition     = var.cluster_type != ""
    error_message = "Set cluster_type in terraform.tfvars to a cluster type look listed under your region."
  }
}

variable "ssh_public_key_file" {
  type        = string
  description = "Your SSH public key, put on every node for the user ops."

  validation {
    condition     = fileexists(pathexpand(var.ssh_public_key_file))
    error_message = "Set ssh_public_key_file in terraform.tfvars to your own public key, such as ~/.ssh/id_ed25519.pub."
  }
}

locals {
  name = "${var.prefix}-walkthrough"
}

terraform {
  # ssh_public_keys_wo is write-only, which needs 1.11.
  required_version = ">= 1.11"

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

data "k0rdent_cluster_type" "chosen" {
  id = var.cluster_type
}

data "k0rdent_cluster_types" "available" {
  status = "available"
}

locals {
  # The pools you can resize. Control-plane pools can't be.
  worker_pools = [for p in data.k0rdent_cluster_type.chosen.node_pools : p if p.role == "worker"]
  # The first of them. This works with any cluster type.
  workers = local.worker_pools[0]
}

resource "k0rdent_kubernetes_cluster" "walkthrough" {
  id           = local.name
  project      = data.k0rdent_project.this.id
  cluster_type = data.k0rdent_cluster_type.chosen.self_link
  display_name = "${var.prefix} walkthrough"

  # Start the pool as small as the cluster type allows. coalesce() gives 0
  # when the type sets no minimum.
  node_pool = {
    (local.workers.id) = {
      node_count = coalesce(local.workers.node_count_min, 0)
    }
  }

  # Set when nodes are built. Changing the key later replaces the cluster,
  # which needs `allow_replace = true` here. The key is write-only: sent on
  # the create and never stored, so an import of this cluster plans clean.
  ssh_access = [
    {
      username = "ops"
      sudo     = "ALL=(ALL) NOPASSWD:ALL"
    },
  ]
  ssh_public_keys_wo = {
    ops = [trimspace(file(pathexpand(var.ssh_public_key_file)))]
  }

  # A create or a delete waits up to 3 hours by default, as long as building
  # or freeing the hardware takes. No timeouts block here, so an import of
  # this cluster plans no changes.

  lifecycle {
    # Fail the plan if the cluster type isn't available in this region.
    precondition {
      condition     = contains([for ct in data.k0rdent_cluster_types.available.cluster_types : ct.id], var.cluster_type)
      error_message = "Cluster type ${var.cluster_type} isn't available in region ${var.region}. Run look again for the ones that are."
    }
  }
}

output "cluster" {
  description = "Cluster identity, Kubernetes version and reported state."
  value = {
    id                 = k0rdent_kubernetes_cluster.walkthrough.id
    state              = k0rdent_kubernetes_cluster.walkthrough.state
    kubernetes_version = k0rdent_kubernetes_cluster.walkthrough.kubernetes_version
    written            = k0rdent_kubernetes_cluster.walkthrough.cluster_type
    bound              = k0rdent_kubernetes_cluster.walkthrough.cluster_type_resolved
  }
}
```

### `examples/walkthrough/cluster/terraform.tfvars`

```terraform
# The only file you edit. Fill these in from what look printed.

prefix       = "" # yours, such as your username. Every name starts with it
region       = "" # a region from look
project      = "" # a project id from look
cluster_type = "" # a cluster type look listed under that region

ssh_public_key_file = "~/.ssh/id_ed25519.pub" # your own public key
```

### `examples/walkthrough/cluster-own-project/main.tf`

```terraform
# One Kubernetes cluster, in a project of its own. Terraform creates the
# project, and deletes it last on destroy. This needs a credential scoped to
# the organization, with compute-admin and organizations-admin on it. Set the
# values in terraform.tfvars, next to this file.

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

variable "organization" {
  type        = string
  description = "An organization id from look."

  validation {
    condition     = var.organization != ""
    error_message = "Set organization in terraform.tfvars to an organization id from look."
  }
}

variable "cluster_type" {
  type        = string
  description = "A cluster type from look, in that region."

  validation {
    condition     = var.cluster_type != ""
    error_message = "Set cluster_type in terraform.tfvars to a cluster type look listed under your region."
  }
}

locals {
  name = "${var.prefix}-walkthrough"
}

terraform {
  # The cluster uses a lifecycle precondition.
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

resource "k0rdent_project" "this" {
  id              = local.name
  organization_id = var.organization
  display_name    = "${var.prefix} walkthrough"
}

data "k0rdent_cluster_type" "chosen" {
  id = var.cluster_type
}

data "k0rdent_cluster_types" "available" {
  status = "available"
}

locals {
  # The pools you can resize. Control-plane pools can't be.
  worker_pools = [for p in data.k0rdent_cluster_type.chosen.node_pools : p if p.role == "worker"]
  # The first of them. This works with any cluster type.
  workers = local.worker_pools[0]
}

resource "k0rdent_kubernetes_cluster" "walkthrough" {
  id           = local.name
  project      = k0rdent_project.this.id
  cluster_type = data.k0rdent_cluster_type.chosen.self_link
  display_name = "${var.prefix} walkthrough"

  # Start the pool as small as the cluster type allows. coalesce() gives 0
  # when the type sets no minimum.
  node_pool = {
    (local.workers.id) = {
      node_count = coalesce(local.workers.node_count_min, 0)
    }
  }

  # A create or a delete waits up to 3 hours by default, as long as building
  # or freeing the hardware takes. No timeouts block here, so an import of
  # this cluster plans no changes.

  lifecycle {
    # Fail the plan if the cluster type isn't available in this region.
    precondition {
      condition     = contains([for ct in data.k0rdent_cluster_types.available.cluster_types : ct.id], var.cluster_type)
      error_message = "Cluster type ${var.cluster_type} isn't available in region ${var.region}. Run look again for the ones that are."
    }
  }
}

output "cluster" {
  description = "Cluster identity, Kubernetes version and reported state."
  value = {
    id                 = k0rdent_kubernetes_cluster.walkthrough.id
    state              = k0rdent_kubernetes_cluster.walkthrough.state
    kubernetes_version = k0rdent_kubernetes_cluster.walkthrough.kubernetes_version
    written            = k0rdent_kubernetes_cluster.walkthrough.cluster_type
    bound              = k0rdent_kubernetes_cluster.walkthrough.cluster_type_resolved
  }
}
```

### `examples/walkthrough/cluster-own-project/terraform.tfvars`

```terraform
# The only file you edit. Fill these in from what look printed.

prefix       = "" # yours, such as your username. Every name starts with it
region       = "" # a region from look
organization = "" # an organization id from look
cluster_type = "" # a cluster type look listed under that region
```

### `examples/walkthrough/look/main.tf`

```terraform
# Read only: lists what this credential can see, and what it can build.
# Nothing is created, so `terraform apply` reports 0 added, 0 changed,
# 0 destroyed.
#
# It also reads up to three entries of each list by id, as another
# configuration would, so a read this credential can't make fails here. Those
# reads are in the state, not the outputs: `terraform state list`.

terraform {
  required_version = ">= 1.0"

  required_providers {
    k0rdent = {
      source  = "k0rdent/k0rdent"
      version = "~> 0.2.0"
    }
  }
}

# The endpoint and the credential come from K0RDENT_* in the environment.
# See setup.sh.
provider "k0rdent" {}

# A credential scoped to one project can't read its organization. With one,
# run `terraform apply -var read_organization=false`.
variable "read_organization" {
  type        = bool
  default     = true
  description = "Read the organization's roles, quotas and webhooks."
}

# Listing roles needs iam-viewer on the organization, which nothing else in the
# walkthrough needs. Without it, run `terraform apply -var read_roles=false`.
variable "read_roles" {
  type        = bool
  default     = true
  description = "List the organization's roles. Needs iam-viewer or iam-admin on it."
}

data "k0rdent_regions" "all" {}
data "k0rdent_organizations" "all" {}
data "k0rdent_projects" "all" {}

locals {
  regions  = toset([for r in data.k0rdent_regions.all.regions : r.id])
  projects = data.k0rdent_projects.all.projects
  orgs     = data.k0rdent_organizations.all.organizations

  # The project and organization the reads below look in: the first active
  # project that has a region, and its organization. With no project, the
  # first organization. The reads for each are skipped when there's none.
  project = try(
    [for p in local.projects : p if p.region != null && p.status == "active"][0],
    [for p in local.projects : p if p.region != null][0],
    local.projects[0],
    null,
  )
  organization = var.read_organization ? try(
    local.project == null ? local.orgs[0] : [for o in local.orgs : o if o.id == local.project.organization_id][0],
    null,
  ) : null
  # A project made before regions were required has none. Read it in the first
  # region that hosts projects.
  region     = try(coalesce(local.project.region, [for r in data.k0rdent_regions.all.regions : r.id if r.hosts_projects]...), null)
  in_org     = local.organization == null ? 0 : 1
  in_project = local.project == null || local.region == null ? 0 : 1
}

data "k0rdent_webhook_subscriptions" "all" {
  count = local.in_org
}

# The catalog is per region, so read it once for each region id.
data "k0rdent_cluster_types" "available" {
  for_each = local.regions

  region = each.key
  status = "available"
}

data "k0rdent_address_pools" "all" {
  for_each = local.regions
  region   = each.key
}

data "k0rdent_share_types" "all" {
  for_each = local.regions
  region   = each.key
}

data "k0rdent_organization" "this" {
  count = local.in_org
  id    = local.organization.id
}

data "k0rdent_roles" "all" {
  count           = var.read_roles ? local.in_org : 0
  organization_id = local.organization.id
}

data "k0rdent_tenant_quota" "this" {
  count           = local.in_org
  organization_id = local.organization.id
}

data "k0rdent_project" "this" {
  count           = local.in_project
  id              = local.project.id
  organization_id = local.project.organization_id
}

data "k0rdent_project_quota" "this" {
  count           = local.in_project * local.in_org
  organization_id = local.project.organization_id
  project_id      = local.project.id
}

data "k0rdent_instances" "all" {
  count   = local.in_project
  region  = local.region
  project = local.project.id
}

data "k0rdent_networks" "all" {
  count   = local.in_project
  region  = local.region
  project = local.project.id
}

data "k0rdent_security_groups" "all" {
  count   = local.in_project
  region  = local.region
  project = local.project.id
}

data "k0rdent_vpcs" "all" {
  count   = local.in_project
  region  = local.region
  project = local.project.id
}

locals {
  # Up to three entries of each list, for the reads by id, so a big account
  # stays fast. The catalog's are keyed region/id.
  catalog = {
    for kind, by_region in {
      cluster_types = { for r, d in data.k0rdent_cluster_types.available : r => [for t in d.cluster_types : t.id] }
      address_pools = { for r, d in data.k0rdent_address_pools.all : r => d.ids }
      share_types   = { for r, d in data.k0rdent_share_types.all : r => d.ids }
    } :
    kind => merge({}, [
      for r, ids in by_region : { for id in slice(ids, 0, min(3, length(ids))) : "${r}/${id}" => { region = r, id = id } }
    ]...)
  }

  first = {
    for kind, ids in {
      subscriptions   = [for s in flatten(data.k0rdent_webhook_subscriptions.all[*].subscriptions) : s.id]
      instances       = flatten(data.k0rdent_instances.all[*].ids)
      instance_groups = distinct([for i in flatten(data.k0rdent_instances.all[*].instances) : i.instance_group if i.instance_group != null])
      networks        = flatten(data.k0rdent_networks.all[*].ids)
      security_groups = flatten(data.k0rdent_security_groups.all[*].ids)
      vpcs            = flatten(data.k0rdent_vpcs.all[*].ids)
    } :
    kind => toset(slice(ids, 0, min(3, length(ids))))
  }
}

data "k0rdent_cluster_type" "each" {
  for_each = local.catalog.cluster_types
  region   = each.value.region
  id       = each.value.id
}

data "k0rdent_cluster_type_versions" "each" {
  for_each     = local.catalog.cluster_types
  region       = each.value.region
  cluster_type = each.value.id
  status       = "available"
}

# The newest available version of each. The list is oldest first.
data "k0rdent_cluster_type_version" "newest" {
  for_each = { for k, v in data.k0rdent_cluster_type_versions.each : k => reverse(v.versions)[0].version_id if length(v.versions) > 0 }

  region       = local.catalog.cluster_types[each.key].region
  cluster_type = local.catalog.cluster_types[each.key].id
  version_id   = each.value
}

data "k0rdent_address_pool" "each" {
  for_each = local.catalog.address_pools
  region   = each.value.region
  id       = each.value.id
}

data "k0rdent_share_type" "each" {
  for_each = local.catalog.share_types
  region   = each.value.region
  id       = each.value.id
}

data "k0rdent_webhook_subscription" "each" {
  for_each = local.first.subscriptions
  id       = each.key
}

data "k0rdent_webhook_deliveries" "each" {
  for_each        = local.first.subscriptions
  subscription_id = each.key
  limit           = 5
}

data "k0rdent_instance" "each" {
  for_each = local.first.instances
  region   = local.region
  project  = local.project.id
  id       = each.key
}

data "k0rdent_instance_group" "each" {
  for_each = local.first.instance_groups
  region   = local.region
  project  = local.project.id
  id       = each.key
}

data "k0rdent_network" "each" {
  for_each = local.first.networks
  region   = local.region
  project  = local.project.id
  id       = each.key
}

data "k0rdent_subnets" "each" {
  for_each = local.first.networks
  region   = local.region
  project  = local.project.id
  network  = each.key
}

data "k0rdent_security_group" "each" {
  for_each = local.first.security_groups
  region   = local.region
  project  = local.project.id
  id       = each.key
}

data "k0rdent_vpc" "each" {
  for_each = local.first.vpcs
  region   = local.region
  project  = local.project.id
  id       = each.key
}

data "k0rdent_vpc_peerings" "each" {
  for_each = local.first.vpcs
  region   = local.region
  project  = local.project.id
  vpc      = each.key
}

data "k0rdent_effective_security_groups" "each" {
  for_each    = local.first.vpcs
  region      = local.region
  project     = local.project.id
  object_kind = "vpc"
  object_id   = each.key
}

locals {
  # The same for the lists read per network and per VPC, keyed network/id
  # and vpc/id.
  subnets = merge({}, [
    for n, d in data.k0rdent_subnets.each : { for s in slice(d.subnets, 0, min(3, length(d.subnets))) : "${n}/${s.id}" => { network = n, id = s.id } }
  ]...)
  peerings = merge({}, [
    for v, d in data.k0rdent_vpc_peerings.each : { for p in slice(d.peerings, 0, min(3, length(d.peerings))) : "${v}/${p.id}" => { vpc = v, id = p.id } }
  ]...)
}

data "k0rdent_subnet" "each" {
  for_each = local.subnets
  region   = local.region
  project  = local.project.id
  network  = each.value.network
  id       = each.value.id
}

data "k0rdent_vpc_peering" "each" {
  for_each = local.peerings
  region   = local.region
  project  = local.project.id
  vpc      = each.value.vpc
  id       = each.value.id
}

locals {
  # Every list the outputs show, keyed by name, or by name/key for the ones
  # in a map.
  lists = merge(
    { for r, d in data.k0rdent_address_pools.all : "address_pools/${r}" => [for p in d.address_pools : "${p.id} (${coalesce(p.state, "unknown")}${p.routable == true ? ", routable" : ""})"] },
    { for r, d in data.k0rdent_share_types.all : "share_types/${r}" => [for s in d.share_types : "${s.id} (${coalesce(s.state, "unknown")})"] },
    { for n, d in data.k0rdent_subnets.each : "subnets/${n}" => [for s in d.subnets : "${s.id} ${coalesce(s.cidr, "(no CIDR yet)")}"] },
    { for v, d in data.k0rdent_vpc_peerings.each : "peerings/${v}" => [for p in d.peerings : "${p.id} (${coalesce(p.state, "unknown")})"] },
    {
      roles           = flatten(data.k0rdent_roles.all[*].ids)
      instances       = [for i in flatten(data.k0rdent_instances.all[*].instances) : "${i.id} (${coalesce(i.state, "unknown")})"]
      networks        = [for n in flatten(data.k0rdent_networks.all[*].networks) : "${n.id} (${coalesce(n.type, "unknown")}, ${coalesce(n.state, "unknown")})"]
      security_groups = [for g in flatten(data.k0rdent_security_groups.all[*].security_groups) : "${g.id} (${coalesce(g.rule_count, "?")} rules)"]
      vpcs            = [for v in flatten(data.k0rdent_vpcs.all[*].vpcs) : "${v.id} (${coalesce(v.state, "unknown")})"]
    },
  )
  deliveries = { for id, d in data.k0rdent_webhook_deliveries.each : id => d.deliveries[*].status if length(d.deliveries) > 0 }

  # The first ten of each, then how many more.
  ten = { for k, l in local.lists : k => concat(slice(l, 0, min(10, length(l))), length(l) > 10 ? ["and ${length(l) - 10} more"] : []) }

  # How much more fits, by quota dimension.
  quota = {
    for scope, q in {
      organization = one(data.k0rdent_tenant_quota.this[*].dimensions)
      project      = one(data.k0rdent_project_quota.this[*].dimensions)
    } :
    scope => q == null ? null : {
      for name, d in q : name => d.enforced != true ? "not enforced" : d.headroom == null ? "no limit" : "${d.headroom}${d.unit == null || d.unit == "count" ? "" : " ${d.unit}"} left"
    }
  }
}

output "regions" {
  description = "Region IDs and region types visible to the credential."
  value       = [for r in data.k0rdent_regions.all.regions : "${r.id} (${coalesce(r.type, "unknown")})"]
}

output "organizations" {
  description = "Organizations and their reported status."
  value       = [for o in data.k0rdent_organizations.all.organizations : "${o.id} (${coalesce(o.status, "unknown")})"]
}

output "projects" {
  description = "Projects, their organizations, regions and status."
  value       = [for p in data.k0rdent_projects.all.projects : "${p.id} in ${p.organization_id}, region ${coalesce(p.region, "none")} (${coalesce(p.status, "unknown")})"]
}

# Cluster type ids by region. An empty list means nothing to build there yet.
output "cluster_types" {
  description = "Cluster type IDs available in each region."
  value = {
    for region, catalog in data.k0rdent_cluster_types.available :
    region => [for ct in catalog.cluster_types : ct.id]
  }
}

# The pools a subnet's addresses come from, by region.
output "address_pools" {
  description = "Address pools available in each region."
  value       = { for r in local.regions : r => local.ten["address_pools/${r}"] }
}

# The classes a file store is made from, by region.
output "share_types" {
  description = "File store classes available in each region."
  value       = { for r in local.regions : r => local.ten["share_types/${r}"] }
}

# roles is null when read_roles is off, so it doesn't read as an empty list.
output "in_organization" {
  description = "The selected organization, with roles and quota when requested."
  value = local.in_org == 0 ? null : {
    id    = local.organization.id
    roles = var.read_roles ? local.ten.roles : null
    quota = local.quota.organization
  }
}

output "in_project" {
  description = "The selected project's resources, inventory and quota."
  value = local.in_project == 0 ? null : {
    id              = "${local.project.id} in ${local.region}"
    instances       = local.ten.instances
    networks        = local.ten.networks
    security_groups = local.ten.security_groups
    vpcs            = local.ten.vpcs
    # By network and by VPC, for the first three of each.
    subnets  = { for n in keys(data.k0rdent_subnets.each) : n => local.ten["subnets/${n}"] }
    peerings = { for v in keys(data.k0rdent_vpc_peerings.each) : v => local.ten["peerings/${v}"] }
    quota    = local.quota.project
  }
}

# Each subscription's state, and its last few deliveries for the first three.
output "webhooks" {
  description = "Webhook status and recent delivery state."
  value = {
    for s in flatten(data.k0rdent_webhook_subscriptions.all[*].subscriptions) :
    s.id => "${s.is_active == null ? "unknown" : s.is_active ? "active" : "inactive"}${try(", last deliveries: ${join(", ", local.deliveries[s.id])}", "")}"
  }
}
```

### `examples/walkthrough/nodes/main.tf`

```terraform
# Read only: lists a cluster's nodes, with their addresses and an ssh command
# for each. Apply it once the cluster is up. Set the values in
# terraform.tfvars, next to this file.
#
# Node addresses come from the cluster itself, through its kubeconfig. The
# kubeconfig is ephemeral, so it's never written to state or to disk.

variable "prefix" {
  type        = string
  description = "The prefix the cluster was made with. The cluster is <prefix>-walkthrough."

  validation {
    condition     = can(regex("^[a-z]([-a-z0-9]{0,30}[a-z0-9])?$", var.prefix))
    error_message = "Set prefix in terraform.tfvars to the one the cluster was made with."
  }
}

variable "region" {
  type        = string
  description = "The cluster's region."

  validation {
    condition     = var.region != ""
    error_message = "Set region in terraform.tfvars to the cluster's region."
  }
}

variable "project" {
  type        = string
  description = "The cluster's project. In cluster-own-project/ that's <prefix>-walkthrough."

  validation {
    condition     = var.project != ""
    error_message = "Set project in terraform.tfvars to the cluster's project."
  }
}

terraform {
  # The Kubernetes provider is configured from an ephemeral resource.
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

# The endpoint and the credential come from K0RDENT_* in the environment.
# See setup.sh.
provider "k0rdent" {
  region = var.region
}

ephemeral "k0rdent_cluster_kubeconfig" "this" {
  cluster_id = "${var.prefix}-walkthrough"
  project    = var.project

  lifecycle {
    # Without a host and a credential, the kubernetes provider falls back to
    # your own ~/.kube/config and would list some other cluster's nodes.
    postcondition {
      condition     = self.host != null && (self.token != null || self.client_certificate != null)
      error_message = "The cluster's kubeconfig has no usable host and credential, so this stops rather than read another cluster."
    }
  }
}

provider "kubernetes" {
  host                   = ephemeral.k0rdent_cluster_kubeconfig.this.host
  cluster_ca_certificate = ephemeral.k0rdent_cluster_kubeconfig.this.cluster_ca_certificate
  token                  = ephemeral.k0rdent_cluster_kubeconfig.this.token
  client_certificate     = ephemeral.k0rdent_cluster_kubeconfig.this.client_certificate
  client_key             = ephemeral.k0rdent_cluster_kubeconfig.this.client_key
}

data "kubernetes_nodes" "all" {}

locals {
  # For each node name, its addresses keyed by type, such as InternalIP.
  nodes = {
    for n in data.kubernetes_nodes.all.nodes : n.metadata[0].name => {
      for a in n.status[0].addresses : a.type => a.address
    }
  }
}

# Each node's addresses, as the cluster reports them.
output "nodes" {
  description = "Kubernetes nodes and the addresses they report."
  value       = local.nodes
}

# An ssh command per node, as the user cluster/ sets up. try() uses the
# ExternalIP if there is one, and the InternalIP otherwise.
output "ssh" {
  description = "Instructions for connecting to the nodes with SSH."
  value = {
    for name, addr in local.nodes : name => "ssh ops@${try(addr.ExternalIP, addr.InternalIP)}"
  }
}
```

### `examples/walkthrough/nodes/terraform.tfvars`

```terraform
# The only file you edit: the same values the cluster was made with.

prefix  = "" # the prefix in cluster/ or cluster-own-project/
region  = "" # the cluster's region
project = "" # the cluster's project. In cluster-own-project/ it's <prefix>-walkthrough
```
