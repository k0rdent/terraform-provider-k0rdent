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

The provider writes no files of its own. To take an object over after a lost
runner, it needs the original configuration and the object's `create_token` or
`adopt_uid`. An instance group and a webhook subscription have no
`create_token`. See
[Recover a create after a lost runner](import.md#recover-a-create-after-a-lost-runner).

Terraform's go-plugin handshake socket on Unix lives in the operating system's
temporary directory unless `PLUGIN_UNIX_SOCKET_DIR` is set.

Provider logs omit headers and request bodies.

## Cluster access and readiness

The [`k0rdent_cluster_kubeconfig` ephemeral resource](../ephemeral-resources/cluster_kubeconfig.md)
returns a kubeconfig for the current run only. Cluster readiness comes from
`state` on the [`k0rdent_kubernetes_cluster` resource](../resources/kubernetes_cluster.md)
or [data source](../data-sources/kubernetes_cluster.md). The deprecated
`k0rdent_cluster_kubeconfig` data source is scheduled for removal in v1.0.0.
