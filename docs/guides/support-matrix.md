---
page_title: "Support matrix"
subcategory: "Reference"
description: |-
  Check Terraform, OpenTofu and platform versions.
---

# Support matrix

The matrix lists CI checks and the platform API each provider version targets.

## Terraform and OpenTofu

| CI acceptance suite | Terraform | OpenTofu |
| --- | --- | --- |
| Acceptance suite | 1.15.5, 1.16.7, 1.17.3 | 1.12.15, 1.13.13 |

- CI targets the newest eligible patch of each of the two newest minor
  versions. Terraform 1.15.5 is also tested as a pinned compatibility line.
- A CLI release becomes eligible after one week. Terraform releases from
  2026-12-05, when HashiCorp's build systems were reported compromised, wait
  until HashiCorp issues a new signing key, or says automated upgrades are
  safe again and new Terraform releases are coming out.
- Terraform 1.16.0 to 1.16.4 can empty the state file when an apply is
  interrupted. See [known limitations](known-limitations.md#terraform-1160-to-1164).
- The nightly demo runs the same configuration with Terraform and OpenTofu
  against the local fake API.

Some features need a minimum Terraform version, from its changelog:

| Feature | Used by | Terraform |
| --- | --- | --- |
| Ephemeral resources | the cluster kubeconfig | [1.10](https://github.com/hashicorp/terraform/blob/v1.10/CHANGELOG.md) |
| Write-only attributes | `ssh_public_keys_wo`, `secret_wo`, `create_token` | [1.11](https://github.com/hashicorp/terraform/blob/v1.11/CHANGELOG.md) |
| `import` blocks with `identity` | importing any resource by its parts | [1.12](https://github.com/hashicorp/terraform/blob/v1.12/CHANGELOG.md) |
| Actions | `k0rdent_cluster_cancel_operation`, `k0rdent_instance_power` | [1.14](https://github.com/hashicorp/terraform/blob/v1.14/CHANGELOG.md) |
| List resources and `terraform query` | finding resources to import | [1.14](https://github.com/hashicorp/terraform/blob/v1.14/CHANGELOG.md) |

- OpenTofu has ephemeral resources and write-only attributes from
  [1.11](https://github.com/opentofu/opentofu/blob/v1.11/CHANGELOG.md), and
  `import` blocks with `identity` from
  [1.12](https://github.com/opentofu/opentofu/blob/v1.12/CHANGELOG.md).
- CI skips action and list resource tests under OpenTofu.

## The k0rdent platform

| Provider version | API target |
| --- | --- |
| 0.2.0 | v1.3.3 |

- The client is generated from API v1.3.3.
- The release checks run on API v1.3.3 only. A development build of 0.2.0 passed the local stack's checks on v1.3.2 on 2026-12-25. The released build isn't tested on v1.3.2 or v1.3.1.
- Growing a worker pool from zero needs v1.3.2 or later.
- From API v1.3.3 the platform refuses an instance group without `ssh_access` if its machines need SSH access to be set up.
- CI checks which API version was used to compare the simulator with the platform.
- The contract version and the provider version change separately.

From 0.2.0 on, the release process tests each version against platforms
running its API target, in a local stack and on hardware. Every Terraform and
OpenTofu version in the acceptance suite above runs the pipeline checks on both.
On hardware, Terraform 1.15.5 also runs the state upgrade. The other versions
share the storage, network, and walkthrough checks. The release workflow refuses to publish
a version without signed records of both runs. The version's GitHub release
notes name any hardware check that was waived or is still waiting for hardware.

The API contract identifies what the client was built against. A deployment on
that API can still lack an operation. See
[ClusterType upgrades](cluster-type-upgrades.md) for one the contract marks as
not yet applied to some clusters.

## Version mismatches

The API has no version endpoint or header for the provider to check. Ask the
platform operator for its deployed API version. On a platform too old for
[growing an empty worker pool](../resources/kubernetes_cluster.md#known-platform-limitations),
the apply fails and names the pool.

## Platforms the binary is built for

| Operating system | amd64 | arm64 |
| --- | --- | --- |
| Linux | yes | yes |
| macOS | yes | yes |
| Windows | yes | no |

Each is a single static binary with no other dependencies.
