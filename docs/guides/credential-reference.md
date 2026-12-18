---
page_title: "Credential access and storage"
subcategory: ""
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

The provider keeps credentials, certificates and kubeconfig contents out
of Terraform state. It writes no files of its own. Its logs omit headers
and request bodies.

## Cluster access and readiness

The [`k0rdent_cluster_kubeconfig` ephemeral resource](../ephemeral-resources/cluster_kubeconfig.md)
returns a kubeconfig for the current run only. Cluster readiness comes from
`state` on the [`k0rdent_kubernetes_cluster` resource](../resources/kubernetes_cluster.md)
or [data source](../data-sources/kubernetes_cluster.md). The deprecated
`k0rdent_cluster_kubeconfig` data source is scheduled for removal in v1.0.0.
