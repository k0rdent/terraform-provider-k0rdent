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

v0.1.0 has no check for a state entry without a UID. Its next refresh records
whatever object has the ID, without a warning, and a destroy then deletes that
object. An `adopt_only` apply can leave such an entry for a cluster that belongs
to somebody else. So clean up the state with v0.2.0 first:

1. Run `terraform apply -refresh-only` with v0.2.0, and keep the refresh on. It
   drops each entry that an `adopt_only` apply saved without a cluster. If a
   stopped v0.1.0 run lost the UID of an object, it compares the object with state
   and records the UID or warns.
2. Read the warnings. "Took the object under this ID for the one in state" is fine
   if the object is yours. If it isn't, or if the warning is "Could not recover a
   row from v0.1.0", run `terraform state rm '<address>'`. Import the object with
   v0.1.0 later if it's yours.
3. Run `terraform state list`. Go on when it lists only objects that you want
   v0.1.0 to manage.

v0.1.0 doesn't know `create_token`, `adopt_uid`, `adopt_only` or
`on_create_timeout`. Take them out of the configuration, then change the version
and run `terraform init -upgrade`. Run `terraform plan` before you apply or
destroy anything. An object whose UID is still in state keeps its entry when
you return to v0.2.0. If a row loses its UID during a v0.1.0 change, v0.2.0 can
refuse to change or delete an object that still has a v0.2.0 create token.
Verify that you own the live object, run `terraform state rm '<address>'`,
then [import](import.md) it before you apply or destroy again.

A state backup from before the upgrade can hold entries without a UID too. Before
you use one with v0.1.0, check that each object in it still belongs to this
workspace.

v0.1.0 can't find an object by its token. If a run with v0.1.0 loses its state,
import the objects it held.

Pinning an older provider cannot restore an operation the platform has
retired. Check the deployed API version when deciding whether to downgrade.

### Roll back to v0.1.0 with InfiniBand networks

If an InfiniBand network needs to work with v0.1.0, set both `infiniband.index0`
and `infiniband.ip_over_ib` when you create it. Choose `true` or `false` for each
to match the fabric. The [network example](../resources/network.md#example-usage)
shows both settings. If you omit either one, the platform can leave it unset.
v0.1.0 then refreshes it as null, plans false, and refuses both plan and destroy with
"Changing `infiniband` would replace this network."

Keep the workspace on v0.2.0 if it manages an affected network. If you've
already downgraded, restore the v0.2.0 configuration, version constraint,
and lock file. Run `terraform init` and `terraform plan` with v0.2.0. You can
keep managing the network there or run `terraform destroy` when you're ready
to remove it.
Adding a missing setting to the configuration doesn't update the existing
fabric in place. If you need to roll this workspace back, move workloads off
the affected network and remove it with v0.2.0 first. Set both flags when you
create its replacement, before rolling back.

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
