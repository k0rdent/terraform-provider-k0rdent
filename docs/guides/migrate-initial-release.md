---
page_title: "Migrate configurations to the initial release"
subcategory: "Releases"
description: |-
  Update state and configuration for breaking changes in the initial release.
---

# Migrate configurations to the initial release

Check the [breaking changes](release-notes-initial.md#breaking) before upgrading
a configuration that used an earlier build. Follow the steps for the resources you use.

## Pin cluster and instance group IDs

Add `id = "<the id in state>"` to the instance group. Get the ID from
`terraform state show 'k0rdent_instance_group.<name>'`.
For a cluster that left its ID out, add `id = "<the id in state>"` from
`terraform state show 'k0rdent_kubernetes_cluster.<name>'`.
Check that the cluster plan shows no change.

## Detach managed service accounts

Read accounts with `k0rdent_service_account` or `k0rdent_service_accounts`.
Before upgrading, take managed service accounts out of state without deleting them.
Replace each resource block with a `removed` block that names its address:

```hcl
removed {
  from = k0rdent_service_account.example

  lifecycle {
    destroy = false
  }
}
```

Apply with Terraform 1.7 or later. You can also run `terraform state rm`.

Use `k0rdent_service_account_credentials` to read credentials and when they expire.
Detach a managed credential with a `removed` block and `destroy = false` so it keeps working.

## Update project, region and quota configuration

Follow the [compatibility guide](compatibility.md) to migrate project regions and quota lookups.
Use `dimensions["<name>"].headroom` and its `scopes` for quota.

## Switch kubeconfig consumers to the ephemeral resource

Remove the retired identity arguments from the ephemeral resource configuration.
For consumers of the data source's raw body, read the body from the ephemeral resource of the same name.
See the [compatibility guide](compatibility.md) for kubeconfig migration.

## Approve a planned replacement

If you intend to replace the resource, set `allow_replace = true` on that resource
in the same configuration as the change. Check the resource reference for the attributes that force replacement.

## Set operation timeouts

Set a positive duration such as `45m` or `2h`. Omit the value to use the default.
