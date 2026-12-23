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
Fill in `cluster/terraform.tfvars` from what `look` printed, then run
`./walkthrough.sh up cluster`, and `./walkthrough.sh down cluster` when
you're done. Each step below says which command does it.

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
  for a client id and secret, so with a key, export `K0RDENT_ENDPOINT`,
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
needed for the local build below.

### Test a local build

From a source checkout, `walkthrough.sh setup` creates a run folder with a
provider built at the chosen branch or commit. For example,
`walkthrough.sh setup my-branch` tests that branch.

Then for each run, name a new folder and build into it. Use a branch or
commit in place of `origin/main` to test that instead. `chmod 700` makes the
folder yours alone, since whoever can write `bin/` chooses the provider
Terraform runs with your credential.

```sh
cd terraform-provider-k0rdent
git fetch origin
RUN=~/k0rdent-runs/2026-10-16-main
mkdir -p $RUN/bin
chmod 700 $RUN
git worktree add --detach $RUN/provider origin/main
cd $RUN/provider
go build -o $RUN/bin/terraform-provider-k0rdent .
cp -R examples/walkthrough $RUN/walkthrough
```
Last, create `$RUN/terraform.rc` in an editor, for example
`nano $RUN/terraform.rc`, using the path `echo $RUN/bin` prints:

```text
provider_installation {
  # Use the run folder's build instead of downloading the provider.
  dev_overrides {
    "k0rdent/k0rdent" = "/Users/you/k0rdent-runs/2026-10-16-main/bin"
  }
  # Every other provider installs as usual.
  direct {}
}
```
See [Build it](build-from-source.md#build-it) for more on the build and the
override.

## 2. Go to the walkthrough

```sh
cd $RUN/walkthrough
```
For a Registry install, stay in the walkthrough directory you
created in step 1. The table lists the configurations and the two local
build scripts. You only
edit the `terraform.tfvars` in each directory.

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

Both directories run the same way: fill in `terraform.tfvars`, then `plan`,
`apply`, `plan -detailed-exitcode` and `destroy`. `walkthrough.sh up` and
`down` work for both.

### Networking on its own

`network/` makes a network, a
subnet, and a security group that lets in SSH, the Kubernetes API and ping
from `allowed_cidr`, the range you connect from, and lets out what nodes
need. No cluster, so it takes seconds.

- It takes `prefix`, `region`, `project` and `allowed_cidr`.
- The subnet is a /28 from the region's first active address pool that isn't
  routable. A region without one stops the plan and says so.
- The outputs show the VLAN, the subnet's CIDR and the group's rules.

### Every tenant resource in one apply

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
Save the script blocks as files before running them.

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

### `examples/walkthrough/full/main.tf`

```terraform
# Everything a tenant can build, in one apply. Inputs are in variables.tf,
# outputs in outputs.tf.
#
# By default: a network with subnets, a security group, a cluster filtered by
# that group with your users on its nodes, and a webhook. Bare hosts, a file
# store, VPC peering and a project of its own are off until you turn them on
# in terraform.tfvars. The scorecard output says what ran.
#
# Not here:
# - The k0rdent_cluster_kubeconfig ephemeral resource. nodes/ uses it.
# - The k0rdent_cluster_cancel_operation action. You run it by hand.
# - List resources. They go in a .tfquery.hcl file for terraform query.
# - Data sources whose answer the resources here already hold, and the ones
#   look/ uses.
# - Service accounts. Only a person can create them.

terraform {
  required_version = ">= 1.11"

  required_providers {
    k0rdent = {
      source  = "k0rdent/k0rdent"
      version = "~> 0.2.0"
    }
  }
}

# The endpoint and the credential come from K0RDENT_* in the environment.
# See setup.sh. Every resource that takes tags gets these.
provider "k0rdent" {
  region       = var.region
  default_tags = local.tags
}

# ---------------------------------------------------------------------------
# Names, tags and descriptions, from prefix and environment
# ---------------------------------------------------------------------------

locals {
  # The cluster keeps this name, so nodes/ finds it as <prefix>-walkthrough.
  name = "${var.prefix}-walkthrough"
  # A scripted run, not a person, says so in what it names itself, so what a
  # killed run leaves behind reads as safe to delete.
  display_name = var.test_purpose != "" ? "${var.prefix} ${var.test_purpose}" : "${var.prefix} walkthrough"
  description  = var.test_purpose != "" ? "${var.test_purpose} for ${var.prefix}, safe to delete if left over." : "${var.environment} walkthrough for ${var.prefix}, from examples/walkthrough/full. Safe to delete."

  tags = {
    app         = "walkthrough"
    environment = var.environment
    owner       = var.prefix
    managed_by  = "terraform"
  }

  # In prod, a destroy waits for a running operation instead of cancelling it.
  on_destroy_busy = var.environment == "prod" ? "wait" : "cancel"

  # One entry per user in var.ssh_users. The keys go separately, in
  # ssh_keys: write-only, so an import of what this makes plans clean.
  ssh_access = [
    for username, u in var.ssh_users : {
      username = username
      sudo     = u.sudo ? "ALL=(ALL) NOPASSWD:ALL" : null
    }
  ]

  # Each user's keys, or your key if it names none. Each key file is read
  # and trimmed.
  ssh_keys = {
    for username, u in var.ssh_users :
    username => [for f in(length(u.public_key_files) > 0 ? u.public_key_files : [var.ssh_public_key_file]) : trimspace(file(pathexpand(f)))]
  }
}

# ---------------------------------------------------------------------------
# Where it builds
# ---------------------------------------------------------------------------

# With build.own_project, a project of its own, deleted last on destroy. That
# needs organizations-admin on the organization: organizations-member can't
# delete a project.
resource "k0rdent_project" "own" {
  # count = 1 or 0 turns the resource on or off.
  count = var.build.own_project ? 1 : 0

  id              = local.name
  organization_id = var.organization
  region          = var.region
  display_name    = local.display_name
  description     = local.description
}

# Otherwise one you already have, read first so a wrong id stops the plan.
data "k0rdent_project" "existing" {
  count = var.build.own_project ? 0 : 1

  id = var.project

  lifecycle {
    # Fail the plan if nothing can be built in the project.
    postcondition {
      condition     = !contains(["suspended", "disabled", "deleting"], coalesce(self.status, "active"))
      error_message = "Project ${var.project} is ${coalesce(self.status, "in no status")}, so nothing can be built in it."
    }
  }
}

# The project in use, whichever of the two above is on. [0] is the one
# instance when count is 1.
locals {
  project      = var.build.own_project ? k0rdent_project.own[0].id : data.k0rdent_project.existing[0].id
  organization = var.build.own_project ? var.organization : data.k0rdent_project.existing[0].organization_id
}

# ---------------------------------------------------------------------------
# Networking
# ---------------------------------------------------------------------------

data "k0rdent_address_pools" "active" {
  count = var.build.network ? 1 : 0

  state = "active"
}

locals {
  # Routable pools are kept for cluster endpoints and load balancers, so use
  # address_pool if set, else the first active pool that isn't routable.
  unroutable_pools = var.build.network ? [for p in data.k0rdent_address_pools.active[0].address_pools : p if !p.routable] : []
  pool_id          = var.address_pool != "" ? var.address_pool : try(local.unroutable_pools[0].id, "")
}

data "k0rdent_address_pool" "chosen" {
  count = var.build.network && local.pool_id != "" ? 1 : 0

  id = local.pool_id

  # Fail the plan if the chosen pool can't give out subnets.
  lifecycle {
    postcondition {
      condition     = !self.routable
      error_message = "Address pool ${self.id} is routable. It holds clusters' endpoint and load balancer addresses, so subnets don't come from it. Set address_pool to one that isn't, or leave it empty."
    }

    postcondition {
      condition     = self.state == "active"
      error_message = "Address pool ${self.id} is ${coalesce(self.state, "in no state")}, and only an active pool gives out subnets."
    }
  }
}

locals {
  # The pool, or null if none was read. [*] makes a list of the 0 or 1
  # instances, and one() turns that into the item or null.
  pool = one(data.k0rdent_address_pool.chosen[*])

  # Each subnet's prefix length, kept within what the pool allows.
  subnet_prefix_lengths = {
    for purpose, want in var.subnets :
    purpose => local.pool == null ? want : min(max(want, local.pool.min_prefix_length), local.pool.max_prefix_length)
  }
}

resource "k0rdent_network" "this" {
  count = var.build.network ? 1 : 0

  id           = local.name
  project      = local.project
  display_name = local.display_name
  description  = local.description

  # An Ethernet fabric. "auto" lets the platform pick the VLAN.
  evpn = {
    service_type = "l3vpn"
    vlan_id      = "auto"
  }
}

# One subnet per entry in var.subnets. The platform picks each CIDR from the
# pool. Adding an entry leaves the others alone.
resource "k0rdent_subnet" "this" {
  for_each = var.build.network ? var.subnets : {}

  id            = "${local.name}-${each.key}"
  project       = local.project
  network       = k0rdent_network.this[0].id
  display_name  = "${local.display_name} ${each.key}"
  description   = "${each.key} subnet. ${local.description}"
  address_pool  = try(local.pool.self_link, null)
  prefix_length = local.subnet_prefix_lengths[each.key]

  # No gateway: only a routable pool gives one.

  lifecycle {
    # Fail the plan if there's no pool to use.
    precondition {
      condition     = local.pool != null
      error_message = "Region ${var.region} has no active address pool that isn't routable, so no subnet can be made. Set address_pool to one, set build.network = false, or ask whoever runs the landscape for one."
    }

    # Fail if the CIDR the platform gave isn't inside one of the pool's
    # prefixes. It compares the network address at each prefix's length.
    postcondition {
      condition = self.cidr != "" && anytrue([
        for p in local.pool.prefixes : try(cidrsubnet("${split("/", self.cidr)[0]}/${split("/", p)[1]}", 0, 0) == cidrsubnet(p, 0, 0), false)
      ])
      error_message = "Subnet ${self.id} came back with ${coalesce(self.cidr, "no block")}, which isn't inside pool ${local.pool.id} (${join(", ", local.pool.prefixes)})."
    }
  }
}

# Rules match first to last, so the order is fixed: services by name, then
# ranges as listed.
locals {
  # One permit rule per service and range. The nested for makes a list of
  # lists, and flatten() makes it one list.
  ingress_rules = flatten([
    for service, s in var.ingress_services : [
      for cidr in var.allowed_cidrs : {
        name     = "${service} from ${cidr}"
        protocol = s.protocol
        port     = s.port
        source   = cidr
      }
    ]
  ])

  # One deny per service, after the permits. The nico fabric denies what no
  # rule permits, but the VPC's default group is checked after this group and
  # permits traffic between the VPC's subnets, so these keep each service
  # closed between nodes too. Not 6443, so nodes can still reach each other's
  # Kubernetes API.
  ingress_denies = [
    for service, s in var.ingress_services : {
      name     = "${service} from anywhere else"
      protocol = s.protocol
      port     = s.port
    } if s.port != "6443"
  ]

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
    { name = "nfs", protocol = "tcp", port = "2049" },
  ]

  # Ingress rules are stateless, so each service's replies need a rule from
  # its own port.
  egress_replies = [
    for service, s in var.ingress_services : {
      name        = "${service} replies"
      protocol    = s.protocol
      source_port = s.port
    }
  ]

  egress_rules = concat(local.egress_out, local.egress_replies)
}

# Filters node interfaces on a nico VPC. It doesn't filter the cluster's
# Kubernetes API address.
resource "k0rdent_security_group" "this" {
  count = var.build.security_group ? 1 : 0

  id           = local.name
  project      = local.project
  display_name = local.display_name
  description  = "${join(", ", keys(var.ingress_services))} from ${join(", ", var.allowed_cidrs)} only. ${local.description}"

  # One ingress block per entry in local.ingress_rules. `ingress.value` is
  # the current entry.
  dynamic "ingress" {
    for_each = local.ingress_rules

    content {
      name                   = ingress.value.name
      action                 = "permit"
      protocol               = ingress.value.protocol
      source_prefix          = ingress.value.source
      destination_prefix     = "0.0.0.0/0"
      destination_port_range = ingress.value.port
    }
  }

  # After the permits. local.ingress_denies says what they're for.
  dynamic "ingress" {
    for_each = local.ingress_denies

    content {
      name                   = ingress.value.name
      action                 = "deny"
      protocol               = ingress.value.protocol
      source_prefix          = "0.0.0.0/0"
      destination_prefix     = "0.0.0.0/0"
      destination_port_range = ingress.value.port
    }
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

# ---------------------------------------------------------------------------
# The cluster
# ---------------------------------------------------------------------------

data "k0rdent_cluster_types" "available" {
  status = "available"
}

data "k0rdent_cluster_type" "chosen" {
  id = var.cluster_type
}

# The available versions, listed in the outputs.
data "k0rdent_cluster_type_versions" "chosen" {
  cluster_type = var.cluster_type
  status       = "available"
}

# With cluster_type_version set, that version. A wrong id or an unavailable
# version fails the plan.
data "k0rdent_cluster_type_version" "pinned" {
  count = var.cluster_type_version != "" ? 1 : 0

  cluster_type = var.cluster_type
  version_id   = var.cluster_type_version

  lifecycle {
    postcondition {
      condition     = self.status == "available"
      error_message = "Version ${var.cluster_type_version} of ${var.cluster_type} is ${coalesce(self.status, "in no status")}. Only an available version backs a new cluster."
    }
  }
}

# The pinned version if one is set, else the cluster type's newest.
locals {
  cluster_type_ref = var.cluster_type_version != "" ? data.k0rdent_cluster_type_version.pinned[0].self_link : data.k0rdent_cluster_type.chosen.self_link
  node_pools       = var.cluster_type_version != "" ? data.k0rdent_cluster_type_version.pinned[0].node_pools : data.k0rdent_cluster_type.chosen.node_pools

  # The pools you can resize. Control-plane pools can't be.
  worker_pools = [for p in local.node_pools : p if p.role == "worker"]
  # Each pool's node count, keyed by pool id: from var.worker_counts, else
  # the pool's minimum.
  worker_counts = {
    for p in local.worker_pools : p.id => lookup(var.worker_counts, p.id, coalesce(p.node_count_min, 0))
  }
  # The pools to set: the first always, the others only if their count is
  # above 0.
  cluster_node_pool = {
    for i, p in local.worker_pools : p.id => { node_count = local.worker_counts[p.id] }
    if i == 0 || local.worker_counts[p.id] > 0
  }
}

resource "k0rdent_kubernetes_cluster" "this" {
  count = var.build.cluster ? 1 : 0

  id           = local.name
  project      = local.project
  cluster_type = local.cluster_type_ref
  display_name = local.display_name
  description  = local.description

  node_pool = local.cluster_node_pool

  # Null leaves the cluster's groups alone. A list attaches exactly those.
  security_groups = var.build.security_group ? [k0rdent_security_group.this[0].id] : null

  # On every node. Set when nodes are built, so a change later replaces the
  # cluster.
  ssh_access         = local.ssh_access
  ssh_public_keys_wo = local.ssh_keys

  on_destroy_busy = local.on_destroy_busy

  # A change that would replace the cluster fails the plan instead. Set true
  # only if you mean it.
  allow_replace = false

  # Building or freeing hardware can take more than 2 hours.
  timeouts {
    create = "3h"
    update = "3h"
    delete = "3h"
  }

  # Fail the plan on a cluster type, pool name or worker count that can't
  # work. [*].id is the list of every entry's id.
  lifecycle {
    precondition {
      condition     = contains(data.k0rdent_cluster_types.available.cluster_types[*].id, var.cluster_type)
      error_message = "Cluster type ${var.cluster_type} isn't available in region ${var.region}. Run look again for the ones that are."
    }

    precondition {
      condition     = length(local.worker_pools) > 0
      error_message = "Cluster type ${var.cluster_type} has no worker pool to put nodes in."
    }

    precondition {
      condition     = alltrue([for id in keys(var.worker_counts) : contains(local.worker_pools[*].id, id)])
      error_message = "worker_counts names a pool ${var.cluster_type} doesn't have. Its worker pools are ${join(", ", local.worker_pools[*].id)}."
    }

    precondition {
      condition = alltrue([
        for p in local.worker_pools :
        local.worker_counts[p.id] >= coalesce(p.node_count_min, 0) && local.worker_counts[p.id] <= coalesce(p.node_count_max, local.worker_counts[p.id])
      ])
      error_message = "A worker count is outside its pool's range: ${join(", ", [for p in local.worker_pools : "${p.id} takes ${coalesce(p.node_count_min, 0)} to ${p.node_count_max == null ? "any number" : p.node_count_max}"])}."
    }

    # Fail the apply if the cluster didn't get every SSH user.
    postcondition {
      condition     = length(self.ssh_access) == length(local.ssh_access)
      error_message = "The cluster came back with ${length(self.ssh_access)} SSH users, not the ${length(local.ssh_access)} asked for."
    }
  }
}

# ---------------------------------------------------------------------------
# VPCs: the group on each one this makes, and peering between them
# ---------------------------------------------------------------------------

locals {
  # Every VPC this makes, by what made it: the cluster's, and the instance
  # group's if it's on. A VPC can't be created on its own. With build.cluster
  # off, only the ones the instance group makes are here.
  owners = merge(
    var.build.cluster ? {
      cluster = {
        kind = "cluster"
        id   = k0rdent_kubernetes_cluster.this[0].id
        vpc  = k0rdent_kubernetes_cluster.this[0].vpc
      }
    } : {},
    var.build.instance_group ? {
      hosts = {
        kind = "instance_group"
        id   = k0rdent_instance_group.this[0].id
        vpc  = k0rdent_instance_group.this[0].vpc
      }
    } : {},
  )
}

# Each VPC, read for its backend, since only a nico VPC takes security groups.
data "k0rdent_vpc" "owned" {
  for_each = local.owners

  id      = each.value.vpc
  project = local.project
}

# Each VPC's default group, which the platform makes with the VPC. Its id is
# random, so it's found as the group in the VPC's own security_groups that
# the platform owns: owner_kind is "vpc" only on the platform's groups. The
# binding below keeps the default in that list, so later plans find it too.
data "k0rdent_security_groups" "vpc_default" {
  for_each = var.build.vpc_security_groups ? local.owners : {}

  project = local.project
  # The VPC's region, from its read, so the list waits until the VPC exists.
  region = data.k0rdent_vpc.owned[each.key].region
}

locals {
  vpc_default_group = {
    for owner, d in data.k0rdent_security_groups.vpc_default :
    owner => [for g in d.security_groups : g.id if g.owner_kind == "vpc" && contains(data.k0rdent_vpc.owned[owner].security_groups, g.id)]
  }
}

# The same group on every VPC this makes, ahead of the VPC's default group.
# An instance group has no security_groups of its own, so this is what
# filters the hosts. A list without the default would replace it, and with
# it the default's rules for traffic between the VPC's subnets.
resource "k0rdent_vpc_security_groups" "this" {
  for_each = var.build.vpc_security_groups ? local.owners : {}

  vpc     = each.value.vpc
  project = local.project
  # Two entries, so a first plan shows ours first even before the default's id
  # is known. The precondition below stops anything but one default.
  security_groups = [k0rdent_security_group.this[0].id, try(one(local.vpc_default_group[each.key]), null)]

  lifecycle {
    # Fail the plan if the VPC can't take security groups. A held read has
    # null state and passes so a plan after an interrupted destroy succeeds.
    precondition {
      condition     = data.k0rdent_vpc.owned[each.key].state == null || data.k0rdent_vpc.owned[each.key].backend == "nico"
      error_message = "The ${each.key} VPC, ${each.value.vpc}, is on ${coalesce(data.k0rdent_vpc.owned[each.key].backend, "no backend")}, and only a nico VPC takes security groups. Set build.vpc_security_groups = false."
    }

    # Fail rather than drop the default group from the VPC.
    precondition {
      condition     = data.k0rdent_vpc.owned[each.key].backend != "nico" || length(local.vpc_default_group[each.key]) == 1
      error_message = "Found ${length(local.vpc_default_group[each.key])} default groups for the ${each.key} VPC, ${each.value.vpc}, not 1. Either the VPC has none, as from API v1.3.0-rc.4 a VPC with no subnet prefixes or more than 16 doesn't, or more than one group with owner_kind = \"vpc\" is in its security_groups. Without one, this binding would replace the VPC's rules for traffic between its subnets, and on a VPC with none it couldn't be taken off again. Set build.vpc_security_groups = false, or check the VPC's groups with the k0rdent_security_groups data source."
    }
  }
}

# Every group that applies to each owner, from all its bindings.
data "k0rdent_effective_security_groups" "owned" {
  for_each = var.build.security_group ? local.owners : {}

  object_kind = each.value.kind
  object_id   = each.value.id
  project     = local.project

  # Read after the bindings are made. See terraform_data.made below.
  depends_on = [k0rdent_vpc_security_groups.this, terraform_data.made]
}

# A peering needs one on each side, so both are here: the cluster's VPC to the
# hosts', and back. Both VPCs are in this project, so remote_vpc takes the id
# from the owner, which stays known when the cluster changes.
locals {
  peerings = var.build.vpc_peering ? {
    cluster-to-hosts = { id = "${local.name}-to-hosts", from = "cluster", to = "hosts" }
    hosts-to-cluster = { id = "${local.name}-to-cluster", from = "hosts", to = "cluster" }
  } : {}
}

resource "k0rdent_vpc_peering" "this" {
  for_each = local.peerings

  id           = each.value.id
  project      = local.project
  vpc          = local.owners[each.value.from].vpc
  remote_vpc   = local.owners[each.value.to].vpc
  display_name = "${local.display_name} ${each.key}"
}

# Moves a binding made by an earlier version of this directory to its new
# address, so it isn't removed and made again.
moved {
  from = k0rdent_vpc_security_groups.cluster[0]
  to   = k0rdent_vpc_security_groups.this["cluster"]
}

# ---------------------------------------------------------------------------
# Events and automation
# ---------------------------------------------------------------------------

# Cluster events, signed with the secret from TF_VAR_webhook_secret. Raise
# webhook_secret_version in terraform.tfvars to rotate it. The old secret
# keeps working for a day.
resource "k0rdent_webhook_subscription" "this" {
  count = var.build.webhook ? 1 : 0

  url         = var.webhook_url
  event_types = var.webhook_events

  secret_wo         = var.webhook_secret
  secret_wo_version = var.webhook_secret_version
  rotation_overlap  = true
}

# ---------------------------------------------------------------------------
# Hosts and storage. Off by default.
# ---------------------------------------------------------------------------

# Bare hosts with the same users: at least one in the cluster type's first
# worker pool, and the platform adds each other pool at its default size.
# This takes real hardware.
resource "k0rdent_instance_group" "this" {
  count = var.build.instance_group ? 1 : 0

  id           = "${local.name}-hosts"
  project      = local.project
  cluster_type = local.cluster_type_ref
  display_name = "${local.display_name} hosts"
  description  = local.description

  # worker_counts sizes the pool here too, so a run with no cluster can grow
  # the group. Left out, the pool starts at the smallest count the cluster
  # type allows, at least one host.
  node_pool = {
    (local.worker_pools[0].id) = {
      size = max(1, local.worker_counts[local.worker_pools[0].id])
    }
  }

  ssh_access         = local.ssh_access
  ssh_public_keys_wo = local.ssh_keys

  lifecycle {
    # Fail the plan if there's no pool to put a host in. The cluster's own
    # check is gone with build.cluster = false.
    precondition {
      condition     = length(local.worker_pools) > 0
      error_message = "Cluster type ${var.cluster_type} has no worker pool to put hosts in."
    }
  }

  timeouts {
    create = "3h"
    update = "3h"
    delete = "3h"
  }
}

data "k0rdent_instance_group" "hosts" {
  count = var.build.instance_group ? 1 : 0

  id      = k0rdent_instance_group.this[0].id
  project = local.project
}

data "k0rdent_instances" "hosts" {
  count = var.build.instance_group ? 1 : 0

  project        = local.project
  instance_group = k0rdent_instance_group.this[0].id
}

# A shared file store from file_store.share_type, or the first active one.
data "k0rdent_share_types" "active" {
  count = var.build.file_store ? 1 : 0

  state = "active"
}

data "k0rdent_share_type" "chosen" {
  count = var.build.file_store ? 1 : 0

  # file_store.share_type if set, else the first active one. try() gives ""
  # when there's none, and the precondition below stops the plan.
  id = var.file_store.share_type != "" ? var.file_store.share_type : try(data.k0rdent_share_types.active[0].ids[0], "")

  lifecycle {
    # Fail the plan if there's no share type to use.
    precondition {
      condition     = var.file_store.share_type != "" || length(data.k0rdent_share_types.active[0].ids) > 0
      error_message = "Region ${var.region} has no active share type, so no file store can be made. Set file_store.share_type to one, set build.file_store = false, or ask whoever runs the landscape for one."
    }

    postcondition {
      condition     = self.state == "active"
      error_message = "Share type ${self.id} is ${coalesce(self.state, "in no state")}, and only an active one gives out storage."
    }
  }
}

# With an instance group, its hosts may mount the store.
resource "k0rdent_file_store" "this" {
  count = var.build.file_store ? 1 : 0

  # Derive the store ID from a token based on this walkthrough's unique
  # prefix. Keep the prefix stable when retrying an interrupted create.
  create_token = "${local.name}-file-store"
  project      = local.project
  display_name = local.display_name
  description  = local.description
  share_type   = data.k0rdent_share_type.chosen[0].id
  capacity_gib = var.file_store.capacity_gib

  # Only with an instance group. null leaves consumers unset.
  consumers = var.build.instance_group ? {
    (k0rdent_instance_group.this[0].id) = {
      type       = "instanceGroup"
      mount_path = var.file_store.mount_path
      network    = { type = "ethernet" }
    }
  } : null

  # Fail the plan if the store is bigger than the share type allows.
  lifecycle {
    precondition {
      condition     = data.k0rdent_share_type.chosen[0].max_capacity_gib == null || var.file_store.capacity_gib <= data.k0rdent_share_type.chosen[0].max_capacity_gib
      error_message = "file_store.capacity_gib is ${var.file_store.capacity_gib}, more than the ${coalesce(data.k0rdent_share_type.chosen[0].max_capacity_gib, 0)} GiB share type ${data.k0rdent_share_type.chosen[0].id} gives one store."
    }
  }
}

data "k0rdent_file_store" "this" {
  count = var.build.file_store ? 1 : 0

  id      = k0rdent_file_store.this[0].id
  project = local.project
}

# ---------------------------------------------------------------------------
# What the platform reports back
# ---------------------------------------------------------------------------
#
# Reads that should stop the run on a wrong answer have a postcondition. The
# rest feed the scorecard output.
#
# Reads of what this made use names from locals and depends_on
# terraform_data.made, so they're read at plan time unless something they
# report on changes.

# Fail the plan if the endpoint doesn't list the region.
data "k0rdent_regions" "all" {
  include_global = true

  lifecycle {
    postcondition {
      condition     = contains(self.ids, var.region)
      error_message = "Region ${var.region} isn't one this endpoint lists: ${join(", ", self.ids)}."
    }
  }
}

# Reading the organization needs the same organizations role as its quota, so
# quota_checks turns both off, for a credential scoped to a project.
data "k0rdent_organization" "this" {
  count = var.quota_checks ? 1 : 0

  id = local.organization

  lifecycle {
    postcondition {
      condition     = self.status == "active"
      error_message = "Organization ${local.organization} is ${coalesce(self.status, "in no status")}, so nothing can be built in it."
    }
  }
}

# Quota is the likeliest reason a create is refused.
data "k0rdent_project_quota" "this" {
  count = var.quota_checks ? 1 : 0

  organization_id = local.organization
  project_id      = local.project

  # With build.own_project the id is known at plan, so without this the read
  # runs before the project exists and gets a 404.
  depends_on = [k0rdent_project.own]
}

data "k0rdent_tenant_quota" "this" {
  count = var.quota_checks ? 1 : 0

  organization_id = local.organization
}

# What the reads below report on: what this made, its tags, and its rule
# count. When one changes, those reads wait for the apply. Otherwise, such as
# for a new display name, they're read at plan time.
resource "terraform_data" "made" {
  input = {
    cluster        = var.build.cluster ? k0rdent_kubernetes_cluster.this[0].self_link : null
    hosts          = k0rdent_instance_group.this[*].self_link
    network        = [for n in k0rdent_network.this : { link = n.self_link, tags = n.tags_all }]
    security_group = [for g in k0rdent_security_group.this : { link = g.self_link, tags = g.tags_all, rules = g.rule_count }]
    webhook        = k0rdent_webhook_subscription.this[*].id
  }
}

# The cluster as the platform reports it, for its API address.
data "k0rdent_kubernetes_cluster" "this" {
  count = var.build.cluster ? 1 : 0

  id      = local.name
  project = local.project

  depends_on = [terraform_data.made]
}

# The project's VPCs. The cluster output checks this made ones are listed.
data "k0rdent_vpcs" "all" {
  project = local.project

  depends_on = [terraform_data.made]
}

# A search by the tags from locals, to check the tags reached the platform.
data "k0rdent_networks" "tagged" {
  project = local.project
  tags    = local.tags

  depends_on = [terraform_data.made]
}

data "k0rdent_security_groups" "tagged" {
  project           = local.project
  tags              = local.tags
  only_tenant_owned = true

  depends_on = [terraform_data.made]
}

data "k0rdent_network" "this" {
  count = var.build.network ? 1 : 0

  id      = k0rdent_network.this[0].id
  project = local.project

  # Fail if the network isn't active.
  lifecycle {
    postcondition {
      condition     = self.state == "active"
      error_message = "Network ${self.id} is ${coalesce(self.state, "in no state")}: ${coalesce(self.state_message, "no message")}."
    }
  }
}

# Fails unless every subnet this made is listed under the network.
data "k0rdent_subnets" "this" {
  count = var.build.network ? 1 : 0

  network = k0rdent_network.this[0].id
  project = local.project

  depends_on = [k0rdent_subnet.this]

  lifecycle {
    postcondition {
      condition     = alltrue([for s in values(k0rdent_subnet.this) : contains(self.cidrs, s.cidr)])
      error_message = "A subnet this made isn't listed under network ${local.name}."
    }
  }
}

# Every subscription to the same URL. Delivery problems are only reported.
data "k0rdent_webhook_subscriptions" "same_url" {
  count = var.build.webhook ? 1 : 0

  url = var.webhook_url

  depends_on = [terraform_data.made]
}

# The peerings on the cluster's VPC.
data "k0rdent_vpc_peerings" "cluster" {
  count = var.build.vpc_peering ? 1 : 0

  vpc     = local.owners["cluster"].vpc
  project = local.project

  depends_on = [k0rdent_vpc_peering.this]
}
```

### `examples/walkthrough/full/outputs.tf`

```terraform
# What it made, and how to reach it. Each output with a `cond ? {...} : null`
# value is null when its build switch is off.

output "project" {
  description = "Project and organization IDs, and whether this run created the project."
  value = {
    id           = local.project
    organization = local.organization
    from         = var.build.own_project ? "created here, deleted last on destroy" : "already there"
  }
}

output "cluster" {
  description = "Cluster identity, Kubernetes version and reported state."
  value = var.build.cluster ? {
    id                 = k0rdent_kubernetes_cluster.this[0].id
    state              = k0rdent_kubernetes_cluster.this[0].state
    kubernetes_version = k0rdent_kubernetes_cluster.this[0].kubernetes_version
    nodes              = k0rdent_kubernetes_cluster.this[0].node_count
    worker_pools       = { for id, p in local.cluster_node_pool : id => p.node_count }
    vpc                = "${k0rdent_kubernetes_cluster.this[0].vpc} on ${coalesce(data.k0rdent_vpc.owned["cluster"].backend, "no backend reported")}"
    security_groups    = k0rdent_kubernetes_cluster.this[0].security_groups
    ssh_users          = [for u in k0rdent_kubernetes_cluster.this[0].ssh_access : u.username]
    on_destroy_busy    = local.on_destroy_busy
    tags               = k0rdent_kubernetes_cluster.this[0].tags_all
  } : null

  # Fail if a VPC this made isn't in the project's list.
  precondition {
    condition     = alltrue([for o in values(local.owners) : contains(data.k0rdent_vpcs.all.ids, o.vpc)])
    error_message = "A VPC this made isn't in project ${local.project}'s list of VPCs."
  }
}

output "cluster_type" {
  description = "Selected cluster type version and the versions available for upgrade."
  value = {
    id     = var.cluster_type
    in_use = var.cluster_type_version != "" ? "version ${var.cluster_type_version}, pinned" : "version ${data.k0rdent_cluster_type.chosen.version}, the current one"
    # Any of these can go in cluster_type_version. A later one upgrades the
    # cluster in place.
    versions = {
      for v in data.k0rdent_cluster_type_versions.chosen.versions :
      v.version_id => "version ${v.version}, Kubernetes ${coalesce(v.kubernetes_version, "not given")}"
    }
  }
}

# The security group filters node interfaces, not the API address. Test it on
# a node's SSH port: one nc command per host address.
output "kubernetes_api" {
  description = "Kubernetes API address and instructions for checking node filtering."
  value = var.build.cluster ? {
    endpoint = coalesce(data.k0rdent_kubernetes_cluster.this[0].api_endpoint, "not reported yet")
    filtered = "No. The security group doesn't filter the Kubernetes API address."
    test_the_group = var.build.security_group ? concat(
      var.build.instance_group ? flatten([
        for i in data.k0rdent_instances.hosts[0].instances : [
          for n in i.network_interfaces : [for ip in n.ip_addresses : "nc -vz -w 5 ${ip} 22  # ${i.hostname}"]
        ]
      ]) : [],
      [
        "For the cluster's nodes, apply nodes/ for their addresses, then: nc -vz -w 5 <node address> 22",
        "Run it from inside allowed_cidrs (${join(", ", var.allowed_cidrs)}), then from outside. Inside connects, outside times out.",
        "A change to the group can take a few minutes to reach the nodes.",
      ],
    ) : []
  } : null
}

output "ssh" {
  description = "Instructions for connecting to the nodes with SSH."
  value = {
    cluster = var.build.cluster ? "Apply nodes/ with prefix ${var.prefix}, region ${var.region} and project ${local.project}. It lists ${k0rdent_kubernetes_cluster.this[0].id}'s nodes with an ssh command for each, as ${join(" or ", keys(var.ssh_users))}." : "No cluster. build.cluster is off"
    hosts = var.build.instance_group ? flatten([
      for i in data.k0rdent_instances.hosts[0].instances : [
        for n in i.network_interfaces : [
          for ip in n.ip_addresses : "ssh -i <your private key> ${keys(var.ssh_users)[0]}@${ip}  # ${i.hostname}"
        ]
      ]
    ]) : []
  }
}

output "network" {
  description = "Network identity and the address ranges assigned to its subnets."
  value = var.build.network ? {
    network = "${k0rdent_network.this[0].id}: ${k0rdent_network.this[0].type}, VLAN ${k0rdent_network.this[0].evpn.vlan_id_resolved}, ${k0rdent_network.this[0].state}"
    pool    = "${local.pool.id}: ${join(", ", local.pool.prefixes)}, not routable, /${local.pool.min_prefix_length} to /${local.pool.max_prefix_length}"
    subnets = {
      for purpose, s in k0rdent_subnet.this :
      purpose => "${s.cidr}, asked for /${var.subnets[purpose]}, given /${s.prefix_length}, ${s.state}"
    }
  } : null
}

output "filtering" {
  description = "Security-group rules, VPC bindings and the effective group order."
  value = var.build.security_group ? {
    group = k0rdent_security_group.this[0].id
    rules = concat(
      [for r in k0rdent_security_group.this[0].ingress : "in:  ${r.action} ${r.protocol}${r.destination_port_range == null ? "" : " ${r.destination_port_range}"} from ${r.source_prefix} (${r.name})"],
      [for r in k0rdent_security_group.this[0].egress : "out: ${r.action} ${r.protocol}${r.destination_port_range == null ? "" : " ${r.destination_port_range}"}${r.source_port_range == null ? "" : " from port ${r.source_port_range}"} to ${r.destination_prefix} (${r.name})"],
    )
    vpc_bindings = { for owner, b in k0rdent_vpc_security_groups.this : "${owner} VPC ${b.vpc}" => b.attached }
    # Each group that reaches each owner, in the order it applies, and what
    # bound it.
    effective = {
      for owner, e in data.k0rdent_effective_security_groups.owned : owner => {
        for v in e.vpcs :
        v.id => [for g in v.security_groups : "${g.id} (bound by ${g.source} ${g.source_id}, ${g.rule_count} rules)"]
      }
    }
  } : null
}

output "webhook" {
  description = "Webhook status, selected events and how to rotate the signing secret."
  value = var.build.webhook ? {
    id             = k0rdent_webhook_subscription.this[0].id
    url            = k0rdent_webhook_subscription.this[0].url
    events         = k0rdent_webhook_subscription.this[0].event_types
    active         = k0rdent_webhook_subscription.this[0].is_active
    secret_version = k0rdent_webhook_subscription.this[0].secret_version
    rotate         = "export TF_VAR_webhook_secret=$(openssl rand -hex 32), set webhook_secret_version = ${var.webhook_secret_version + 1} in terraform.tfvars, and apply"
  } : null
}

output "instance_group" {
  description = "Instance group identity and the state and health of its hosts."
  value = var.build.instance_group ? {
    id    = k0rdent_instance_group.this[0].id
    state = k0rdent_instance_group.this[0].state
    vpc   = k0rdent_instance_group.this[0].vpc
    hosts = [for i in data.k0rdent_instances.hosts[0].instances : "${i.hostname}: ${i.state}, ${i.health}"]
  } : null
}

output "file_store" {
  description = "File store capacity, mount target and consumer grant status."
  value = var.build.file_store ? {
    id       = k0rdent_file_store.this[0].id
    state    = k0rdent_file_store.this[0].state
    capacity = "${k0rdent_file_store.this[0].capacity_gib} GiB of ${k0rdent_file_store.this[0].share_type}"
    mount    = try("${k0rdent_file_store.this[0].preferred_export_location.server}:${k0rdent_file_store.this[0].preferred_export_location.path}, at ${var.file_store.mount_path}", null)
    grants   = { for ref, c in coalesce(k0rdent_file_store.this[0].consumer_status, {}) : ref => c.state }
  } : null
}

output "vpc_peering" {
  description = "VPC peering connections and their reported state."
  value = var.build.vpc_peering ? {
    for key, p in k0rdent_vpc_peering.this : p.id => "${key}, ${p.state}"
  } : null
}

# What the platform reports back, for the scorecard. None of it stops a run.
# concat([0], ...) keeps sum() working on an empty list.
locals {
  over_quota = var.quota_checks ? concat(
    [for k, d in data.k0rdent_project_quota.this[0].dimensions : "${k} in the project" if d.over_limit],
    [for k, d in data.k0rdent_tenant_quota.this[0].dimensions : "${k} in the organization" if d.over_limit],
  ) : []

  tags_landed = concat(
    var.build.network ? ["network ${contains(data.k0rdent_networks.tagged.ids, local.name) ? "yes" : "no"}"] : [],
    var.build.security_group ? ["security group ${contains(data.k0rdent_security_groups.tagged.ids, local.name) ? "yes" : "no"}"] : [],
  )

  hosts_ready = var.build.instance_group ? {
    ready   = sum(concat([0], [for p in values(data.k0rdent_instance_group.hosts[0].node_pools) : coalesce(p.ready_count, 0)]))
    desired = sum(concat([0], [for p in values(data.k0rdent_instance_group.hosts[0].node_pools) : coalesce(p.desired_count, 0)]))
  } : null
}

# One line per thing this directory can build: what it made, or the switch
# that turns it on and what that needs.
output "scorecard" {
  description = "Status of the walkthrough's checks and switches."
  value = {
    "project"                       = var.build.own_project ? "made ${local.project}" : "used ${local.project}. build.own_project makes one, with organizations-admin on the organization"
    "quota"                         = !var.quota_checks ? "not read. quota_checks is false" : length(local.over_quota) == 0 ? "within every limit" : "over on ${join(", ", local.over_quota)}"
    "cluster"                       = var.build.cluster ? "made ${k0rdent_kubernetes_cluster.this[0].id}, ${k0rdent_kubernetes_cluster.this[0].state}, with ${join(", ", keys(var.ssh_users))} on every node" : "off. build.cluster = false, for a run of the hosts alone"
    "control plane"                 = var.build.cluster ? coalesce(data.k0rdent_kubernetes_cluster.this[0].control_plane_state, "not reported") : "no cluster. build.cluster is off"
    "network and subnets"           = var.build.network ? format("made %s, with %s", k0rdent_network.this[0].id, join(", ", [for purpose, s in k0rdent_subnet.this : "${purpose} ${s.cidr}"])) : "off. build.network, needs an address pool that isn't routable"
    "tags landed"                   = length(local.tags_landed) > 0 ? join(", ", local.tags_landed) : "nothing tagged to look for"
    "security group on the cluster" = var.build.security_group ? "made ${k0rdent_security_group.this[0].id}, rules: ${length(local.ingress_rules) + length(local.ingress_denies) + length(local.egress_rules)} sent, ${coalesce(k0rdent_security_group.this[0].rule_count, 0)} on the platform" : "off. build.security_group, needs a cluster type whose nodes sit on a nico-backed VPC"
    "security group on the VPCs"    = var.build.vpc_security_groups ? "on the ${join(" and ", keys(k0rdent_vpc_security_groups.this))} ${length(k0rdent_vpc_security_groups.this) > 1 ? "VPCs" : "VPC"}, ${alltrue([for owner, b in k0rdent_vpc_security_groups.this : join(",", b.attached) == join(",", concat([k0rdent_security_group.this[0].id], local.vpc_default_group[owner]))]) ? "each with its default group after it" : "not as asked: see filtering.vpc_bindings"}" : "off. build.vpc_security_groups, needs build.security_group and a nico-backed VPC"
    "webhook"                       = var.build.webhook ? "made ${k0rdent_webhook_subscription.this[0].id}, ${k0rdent_webhook_subscription.this[0].is_active ? "active" : "not active"}, subscriptions to this URL: ${length(data.k0rdent_webhook_subscriptions.same_url[0].subscriptions)}" : "off. build.webhook, needs webhook_url and TF_VAR_webhook_secret"
    "instance group"                = var.build.instance_group ? "made ${k0rdent_instance_group.this[0].id}, ${k0rdent_instance_group.this[0].state}, ${local.hosts_ready.ready} of ${local.hosts_ready.desired} hosts ready" : "off. build.instance_group, needs a free host per pool"
    "file store"                    = var.build.file_store ? "made ${k0rdent_file_store.this[0].id}, ${k0rdent_file_store.this[0].state}, ${data.k0rdent_file_store.this[0].reconciling ? "still settling" : "settled"}" : "off. build.file_store, needs a share type in the region"
    "vpc peering"                   = var.build.vpc_peering ? "both sides declared, ${join(" and ", [for p in values(k0rdent_vpc_peering.this) : p.state])}, the cluster's side ${join(", ", [for p in data.k0rdent_vpc_peerings.cluster[0].peerings : p.state])}" : "off. build.vpc_peering, needs build.instance_group"
  }
}
```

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

### `examples/walkthrough/setup.sh`

```text
# shellcheck shell=bash
#
# Sets the environment the provider reads, in your current shell. Works in
# bash and zsh.
#
# Usage: source it, don't run it.
#
#   . ./setup.sh
#
# It asks for the landscape's API endpoint and a service account's client id
# and secret. The secret is read without echoing, so it never lands in your
# shell history, a .tf file or a plan. Source it again to change any of them.
#
# Needs: a provider build. In a run folder from walkthrough.sh setup, or one
# made by hand as docs/guides/walkthrough-hardware.md shows, that's the build in the
# folder's terraform.rc, one level up from this file. Otherwise it's the one
# docs/guides/build-from-source.md makes. It says which build it points Terraform at,
# and what TF_CLI_CONFIG_FILE was if that changes it.
#
# Status: 0 with the environment set. 1 with a message on stderr when there is
# no provider build, input ends early, or a value is still missing.
#
# It runs in your shell, so it never sets shell options or exits. Its work is
# in one function with local variables, removed again before it returns.

k0rdent_setup() {
  local rc_file answer run_dir

  # The provider build. Without it, Terraform looks for k0rdent/k0rdent in a
  # registry and fails. A run folder's own build comes first.
  run_dir="$(cd "$(dirname "$1")/.." && pwd)"
  if [[ -f "$run_dir/terraform.rc" ]]; then
    rc_file="$run_dir/terraform.rc"
  else
    rc_file="${XDG_CACHE_HOME:-$HOME/.cache}/k0rdent-dev/terraform.rc"
  fi
  if [[ ! -f "$rc_file" ]]; then
    printf 'No provider build at %s. Follow docs/guides/walkthrough-hardware.md step 1 first.\n' "$rc_file" >&2
    return 1
  fi
  if [[ -n "${TF_CLI_CONFIG_FILE:-}" && "$TF_CLI_CONFIG_FILE" != "$rc_file" ]]; then
    printf 'TF_CLI_CONFIG_FILE was %s, now %s.\n' "$TF_CLI_CONFIG_FILE" "$rc_file" >&2
  fi
  export TF_CLI_CONFIG_FILE="$rc_file"
  printf 'Provider build: %s, from %s.\n' \
    "$(sed -n 's/.*"k0rdent\/k0rdent" *= *"\([^"]*\)".*/\1/p' "$rc_file")" "$rc_file" >&2

  # Enter on any prompt keeps the value already set.
  printf 'API endpoint, such as https://api.example.k0rdent.ai [%s]: ' "${K0RDENT_ENDPOINT:-}" >&2
  read -r answer || return 1
  if [[ -n "$answer" ]]; then
    export K0RDENT_ENDPOINT="$answer"
  fi

  printf 'Client id [%s]: ' "${K0RDENT_CLIENT_ID:-}" >&2
  read -r answer || return 1
  if [[ -n "$answer" ]]; then
    export K0RDENT_CLIENT_ID="$answer"
  fi

  printf 'Client secret (not shown, Enter keeps the current one): ' >&2
  read -rs answer || return 1
  printf '\n' >&2
  if [[ -n "$answer" ]]; then
    export K0RDENT_CLIENT_SECRET="$answer"
  fi

  if [[ -z "${K0RDENT_ENDPOINT:-}" || -z "${K0RDENT_CLIENT_ID:-}" || -z "${K0RDENT_CLIENT_SECRET:-}" ]]; then
    printf 'The endpoint, client id and secret are all needed.\n' >&2
    return 1
  fi

  # Left over from another landscape. The .tf files set the region and the
  # project themselves.
  unset K0RDENT_API_KEY K0RDENT_REGION K0RDENT_PROJECT

  printf 'Set for %s as %s.\n' "$K0RDENT_ENDPOINT" "$K0RDENT_CLIENT_ID" >&2
}

# This file's own path: bash names it in BASH_SOURCE, zsh in $0.
if k0rdent_setup "${BASH_SOURCE[0]:-$0}"; then
  unset -f k0rdent_setup
else
  unset -f k0rdent_setup
  return 1
fi
```

### `examples/walkthrough/walkthrough.sh`

```text
#!/usr/bin/env bash
#
# The quick path through docs/guides/walkthrough-hardware.md. It runs the same
# commands the page shows, and prints each one first, so you can follow along
# or do it by hand next time.
#
# Usage:
#
#   examples/walkthrough/walkthrough.sh setup [ref]   from a clone
#   ./walkthrough.sh up <directory>     plan, apply, plan again
#   ./walkthrough.sh check <directory>  plan only
#   ./walkthrough.sh down <directory>   destroy
#
# setup starts from a clean slate every time. It makes a new run folder under
# ~/k0rdent-runs (or WALKTHROUGH_RUNS) with a worktree of exactly <ref>,
# origin/main unless you name one, a provider built from it, a terraform.rc
# pointing at that build, and a copy of that ref's walkthrough. Each
# terraform.tfvars comes from ~/.config/k0rdent-walkthrough/<directory>.tfvars
# when you keep one there, and ships empty otherwise.
#
# up, check and down run in the run folder that holds this script, so the
# state stays there and a destroy uses the build that made it. They need
# `. ./setup.sh` in this shell first. Arguments after the directory go to
# `terraform apply` or `terraform destroy`.
#
# Status: 0 when it worked, 1 with the next step on stderr otherwise. up exits
# 1 when the plan after the apply proposes a change.

set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
runs="${WALKTHROUGH_RUNS:-$HOME/k0rdent-runs}"
config="${XDG_CONFIG_HOME:-$HOME/.config}/k0rdent-walkthrough"
tf="${TF_BIN:-terraform}"

# say prints a command as the page writes it, with ~ for your home directory.
say() {
  local line="$*" tilde='~'
  printf '\n$ %s\n' "${line//"$HOME"/$tilde}" >&2
}
run() { say "$*"; "$@"; }
stop() { printf '\n%s\n' "$*" >&2; exit 1; }

setup() {
  local ref="${1:-origin/main}" repo run_dir sha tfvars_file example
  repo="$(git -C "$here" rev-parse --show-toplevel 2>/dev/null)" ||
    stop "setup works from a clone. Run it as examples/walkthrough/walkthrough.sh setup there."

  say "cd $repo"
  cd "$repo"
  if [[ "$ref" == origin/* ]]; then
    run git fetch origin || stop "git fetch failed, so $ref may be stale. Fix access, or name a local ref."
  fi
  sha="$(git rev-parse --verify --quiet "$ref^{commit}")" || stop "No commit $ref here."

  run_dir="$runs/$(date -u +%Y-%m-%d-%H%M%S)-$(printf '%s' "$ref" | tr -c 'A-Za-z0-9.\n' '-')"
  [[ ! -e "$run_dir" ]] || stop "$run_dir already exists. Run setup again in a second."
  run mkdir -p "$run_dir/bin"
  run chmod 700 "$run_dir"
  run git worktree add --detach "$run_dir/provider" "$sha"

  say "cd $run_dir/provider"
  cd "$run_dir/provider"
  run go build -o "$run_dir/bin/terraform-provider-k0rdent" . ||
    stop "The build failed. docs/guides/build-from-source.md has what to check."
  run cp -R examples/walkthrough "$run_dir/walkthrough"

  printf '\nWriting %s, which points Terraform at the build in bin/.\n' "$run_dir/terraform.rc" >&2
  printf '%s\n' 'provider_installation {' \
    "  dev_overrides { \"k0rdent/k0rdent\" = \"$run_dir/bin\" }" \
    '  direct {}' '}' > "$run_dir/terraform.rc"

  for tfvars_file in "$run_dir"/walkthrough/*/terraform.tfvars; do
    example="$(basename "$(dirname "$tfvars_file")")"
    if [[ -f "$config/$example.tfvars" ]]; then
      run cp "$config/$example.tfvars" "$tfvars_file"
    fi
  done

  printf '\nBuilt %s from %s. Next:\n\n' "$(git log -1 --format='%h %s')" "$ref" >&2
  printf '  cd %s/walkthrough\n  . ./setup.sh\n  ./walkthrough.sh up look\n' "$run_dir" >&2
}

# ready <directory>: a run folder, its build in this shell, a credential, and
# a filled-in terraform.tfvars.
ready() {
  local rc
  rc="$(cd "$here/.." && pwd)/terraform.rc"
  [[ -f "$rc" ]] ||
    stop "This isn't a run folder. Make one with walkthrough.sh setup from a clone."
  [[ -d "$here/$1" ]] || stop "No directory $1 in $here."

  [[ "${TF_CLI_CONFIG_FILE:-}" == "$rc" && -n "${K0RDENT_ENDPOINT:-}" ]] ||
    stop "This shell isn't set up for this run folder. Run . ./setup.sh in $here first."
  [[ -n "${K0RDENT_CLIENT_SECRET:-}${K0RDENT_API_KEY:-}" ]] ||
    stop "No credential in this shell. Run . ./setup.sh in $here first."

  if command -v "$tf" >/dev/null 2>&1; then
    :
  elif command -v tofu >/dev/null 2>&1; then
    tf=tofu
  else
    stop "Neither terraform nor tofu is on PATH. See docs/guides/support-matrix.md."
  fi

  if grep -Eq '^prefix *= *""' "$here/$1/terraform.tfvars" 2>/dev/null; then
    stop "Fill in $1/terraform.tfvars first. Its plan names each value."
  fi
}

# init_if_needed: only a directory that also uses a registry provider needs
# init. The k0rdent build needs none.
init_if_needed() {
  if grep -q 'source *= *"hashicorp/' ./*.tf && [[ ! -d .terraform ]]; then
    run "$tf" init
  fi
}

up() {
  local status=0
  init_if_needed
  run "$tf" plan
  run "$tf" apply "$@"
  say "$tf plan -detailed-exitcode"
  "$tf" plan -detailed-exitcode || status=$?
  case "$status" in
    0) printf '\nNo changes after the apply. That is the result.\n' >&2 ;;
    2) stop "The plan after the apply proposes a change. That is a defect worth reporting." ;;
    *) stop "The plan after the apply failed." ;;
  esac
}

main() {
  local cmd="${1:-}" dir="${2:-}"
  case "$cmd" in
    setup) shift; setup "$@"; return ;;
    up | check | down) [[ -n "$dir" ]] || stop "Usage: $0 $cmd <directory>" ;;
    *) stop "Usage: $0 setup [ref] | up <directory> | check <directory> | down <directory>" ;;
  esac

  shift 2
  ready "$dir"
  say "cd $here/$dir"
  cd "$here/$dir"
  case "$cmd" in
    up) up "$@" ;;
    check) init_if_needed; run "$tf" plan ;;
    down) init_if_needed; run "$tf" destroy "$@" ;;
  esac
}

main "$@"
```
