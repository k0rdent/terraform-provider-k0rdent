---
page_title: "Upgrade to v1.0.0"
subcategory: "Releases"
description: |-
  Migrate deprecated features before upgrading the provider to v1.0.0.
---

# Upgrade to v1.0.0

Make the configuration changes below while still using a 0.x release. Review
the [release notes](release-notes.md) and the
[compatibility policy](compatibility.md#deprecation-policy) before upgrading.

## Pin and downgrade

Keep the provider on the 0.2 patch series while you migrate. For an exact
rollback, restore the last working constraint and lock file.

```hcl
terraform {
  required_providers {
    k0rdent = {
      source  = "k0rdent/k0rdent"
      version = "~> 0.2.0"
    }
  }
}
```

Run `terraform init -upgrade`, review the selected versions, and commit
`.terraform.lock.hcl` with the configuration. Before upgrading, save that
configuration and lock file. Back up the state for each workspace and
protect the backup as you protect your backend state. In the initialized
workspace, restrict file permissions before saving the backup.

```sh
umask 077
terraform state pull > before-upgrade.tfstate
```

To return to an earlier provider, pause automated runs for the workspace.
Restore the matching configuration, exact version constraint and lock file,
then run `terraform init`. If the lock file is unavailable, run
`terraform init -upgrade` and review the resulting changes to the lock file.

Run `terraform plan` and check it before applying. If the earlier provider
refuses state upgraded by the newer version, first save the current state.
Restoring a backup drops state changes made since it was taken and leaves
infrastructure as it is. Reconcile any differences before resuming applies.
Use your backend's snapshot recovery procedure if it has one. To restore a
backup through Terraform, first confirm the workspace and state lineage.

```sh
terraform state push -force before-upgrade.tfstate
terraform plan
```

### Roll back to v0.1.0 with create tokens

Provider v0.2.0 tags a cluster, network or security group that it creates
with a `create_token`. The tag is a create receipt, named
`terraform-provider-k0rdent/create-receipt`. After a rollback, the v0.1.0
plan removes that tag. If you expect to return to v0.2.0, don't apply that
change.

If you applied it and then return to v0.2.0, the plan shows no changes and
warns that the create token or receipt changed. Destroy and update refuse
those objects because the receipt is missing. The objects and their state
entries stay in place. A refresh doesn't clear the refusal.

To keep managing the objects with v0.2.0, remove each one from state and
import it again at the same address. For example, for a cluster:

```sh
terraform state rm k0rdent_kubernetes_cluster.training
terraform import k0rdent_kubernetes_cluster.training training-01
terraform plan
```

Check that the plan shows no replacement before applying. To delete the
objects instead, run `terraform destroy` with v0.1.0 before you return to
v0.2.0.

Pinning an older provider cannot restore an operation the platform has
retired. Check the deployed API version when deciding whether to downgrade.

## Deprecations

### `data-source/k0rdent_cluster_kubeconfig`

Provider v1.0.0 removes this data source. Migrate before upgrading to
platform API 1.4, which removes the records the data source reads.

**Before**

```hcl
data "k0rdent_cluster_kubeconfig" "training" {
  cluster_id = "training-01"
}

output "cluster_ready" {
  value = data.k0rdent_cluster_kubeconfig.training.status == "active"
}
```

**After**

```hcl
data "k0rdent_kubernetes_cluster" "training" {
  id = "training-01"
}

ephemeral "k0rdent_cluster_kubeconfig" "training" {
  cluster_id = data.k0rdent_kubernetes_cluster.training.id
}

output "cluster_ready" {
  value = data.k0rdent_kubernetes_cluster.training.state == "active"
}
```

If you need credentials, pass
`ephemeral.k0rdent_cluster_kubeconfig.training.raw` to an ephemeral context,
such as a write-only argument. Omit the ephemeral block if you only need
readiness. To fetch credentials in the same apply that creates the cluster,
follow the [ephemeral resource example](../ephemeral-resources/cluster_kubeconfig.md#example-usage).
The stored record selector `id` and metadata `issued_for`, `status` and
`available` have no replacements. Remove references to these fields.

**State impact**

Terraform drops the old data source from current state when you remove its
configuration and apply. This leaves the cluster and its managed state
intact. Ephemeral credentials stay out of plan and state. Backups and older
backend snapshots can still contain values saved by earlier configurations.
