---
page_title: "Credential access and storage"
subcategory: "Reference"
description: |-
  The permissions a credential has and where the provider exposes sensitive values.
---

# Credential access and storage

## API access

The platform limits each credential to the API permissions granted by its
identity's roles. When configuration sets SSH keys, a cluster or instance
group import reads each key's fingerprint. That read needs
`credentials.metadata.read` in the resource's project. The
[import guide](import.md#after-the-import-run-a-plan) lists the narrowest role.

## State, files and logs

The provider keeps credentials and kubeconfig contents out of Terraform
state. If the platform returns a cluster CA certificate, the cluster
resource and data source record that public certificate so clients can
verify the API server.

The provider coordinates derived IDs within one Terraform or OpenTofu run
using private files in the `k0rdent-provider` subdirectory of the CLI data
directory. The default is `.terraform`. Relative `TF_DATA_DIR` paths start
in the working directory selected by the CLI, including with `-chdir`.
Terraform's go-plugin handshake socket on Unix lives in the operating system's
temporary directory unless `PLUGIN_UNIX_SOCKET_DIR` is set.

On Linux and macOS, derived-ID operations stop if another user can replace
the path to the CLI data directory. For a shared or read-only working directory,
set `TF_DATA_DIR` to a writable directory you own with protected parent
directories. For example, create a private directory for the workspace under
your home directory and export its absolute path before running the CLI.

```sh
mkdir -m 700 "$HOME/.terraform-data-example"
export TF_DATA_DIR="$HOME/.terraform-data-example"
```

Use existing parents for an absolute path or a path outside the working directory.
On Windows, use a fixed local drive that supports Windows access controls
and a path with no junctions or other reparse points. Derived-ID operations
stop if the provider cannot verify or open the store.

The files contain leases and reservation records for the current run. To
recover after a lost runner, use the original configuration and create
token. [Recover a create after a lost runner](import.md#recover-a-create-after-a-lost-runner).

Provider logs omit headers and request bodies.

## Cluster access and readiness

The [`k0rdent_cluster_kubeconfig` ephemeral resource](../ephemeral-resources/cluster_kubeconfig.md)
returns a kubeconfig for the current run only. Cluster readiness comes from
`state` on the [`k0rdent_kubernetes_cluster` resource](../resources/kubernetes_cluster.md)
or [data source](../data-sources/kubernetes_cluster.md). The deprecated
`k0rdent_cluster_kubeconfig` data source is scheduled for removal in v1.0.0.
