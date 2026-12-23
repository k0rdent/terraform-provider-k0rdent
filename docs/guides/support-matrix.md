---
page_title: "Support matrix"
subcategory: "Reference"
description: |-
  Check Terraform, OpenTofu and platform versions.
---

# Support matrix

What CI tests and which platform releases have been tested on hardware.

## Terraform and OpenTofu

| CI acceptance suite | Terraform | OpenTofu |
| --- | --- | --- |
| Acceptance suite | 1.15.5, 1.16.7, 1.17.3 | 1.12.13, 1.13.11 |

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

| Provider version | Platform release tested on hardware | API target | CLI versions tested on hardware |
| --- | --- | --- | --- |
| 0.2.0 | Pending release evidence | v1.3.2-rc.2 | Pending release evidence |

- API v1.3.2-rc.2 is the v0.2.0 target. The client is generated from API v1.3.2-rc.2.
- API v1.3.1 remains supported. The provider refuses to grow empty worker pools on that API.
- CI checks which API version was used to compare the simulator with the platform.
- The contract version and the provider version change separately.

The API contract identifies what the client was built against. Hardware
qualification remains pending until a run records the deployed build, CLI
version, authenticated readiness and teardown. See
[ClusterType upgrades](cluster-type-upgrades.md) for an operation whose
availability depends on the deployed build.

## Version mismatches

The API has no version endpoint or header for the provider to check. Ask the
platform operator for its deployed API version. Set `api_version` on the
provider for version-specific checks such as [scaling an empty worker pool](../resources/kubernetes_cluster.md#known-platform-limitations).

## Platforms the binary is built for

| Operating system | amd64 | arm64 |
| --- | --- | --- |
| Linux | yes | yes |
| macOS | yes | yes |
| Windows | yes | no |

Each is a single static binary with no other dependencies.
