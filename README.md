# Terraform provider for k0rdent AI

Manage k0rdent AI infrastructure with Terraform or OpenTofu: clusters,
instance groups, networks, subnets, security groups, VPC peerings, file
stores, projects and webhooks.

- Registry address: `k0rdent/k0rdent`
- Registry pages: the
  [Terraform Registry](https://registry.terraform.io/providers/k0rdent/k0rdent/latest)
  and the
  [OpenTofu Registry](https://search.opentofu.org/provider/k0rdent/k0rdent/latest)
- [Support matrix](docs/guides/support-matrix.md) for CI-tested CLI versions and
  platform compatibility
- [Provider reference](docs/index.md) and [installation guide](docs/guides/install.md)

## Install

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

```sh
terraform init
```

- `tofu init` works the same way.
- Air-gapped sites: [docs/guides/install.md](docs/guides/install.md).

## Authenticate

The credential comes from the environment only, so it never lands in a `.tf`
file, a plan or state.

`read -rs` reads the secret without echoing it, so it stays out of your shell
history:

```sh
export K0RDENT_CLIENT_ID='sa-terraform@example.iam'
printf 'client secret: ' >&2
read -rs K0RDENT_CLIENT_SECRET && export K0RDENT_CLIENT_SECRET && echo >&2
```

| Variable | Provider argument | What it is |
| --- | --- | --- |
| `K0RDENT_CLIENT_ID`, `K0RDENT_CLIENT_SECRET` | none | A service account's credentials. Use these |
| `K0RDENT_API_KEY` | none | An API key. Works, with a warning |
| `K0RDENT_ENDPOINT` | `endpoint` | API URL, scheme and host only, no `/v1`. Default `https://api.k0rdent.ai` |
| `K0RDENT_REGION` | `region` | Region id. List them with `k0rdent_regions` |
| `K0RDENT_PROJECT` | `project` | Project id |
| `K0RDENT_OPERATION_TIMEOUT` | `operation_timeout` | How long to wait for a change to finish |
| `K0RDENT_POLL_INTERVAL` | `poll_interval` | How often to check while waiting |

- An argument wins over its variable. An empty variable counts as unset.
- Setting both a service account and an API key is an error.
- A tenant administrator creates the service account. See the
  [authentication guide](docs/guides/authentication.md).

## Example

```hcl
provider "k0rdent" {
  region  = "us-texas-1"
  project = "my-project"
}

data "k0rdent_regions" "all" {}

data "k0rdent_cluster_types" "available" {
  status = "available"
}

output "region_ids" {
  value = data.k0rdent_regions.all.ids
}

# Each cluster type's id, mapped to the reference a cluster's cluster_type takes.
output "cluster_types" {
  value = { for t in data.k0rdent_cluster_types.available.cluster_types : t.id => t.self_link }
}
```

## Guides

| Guide | What it covers |
| --- | --- |
| [Getting started](docs/guides/getting-started.md) | From a credential to a cluster you can reach |
| [Authentication](docs/guides/authentication.md) | Service account setup and rotation |
| [Credential reference](docs/guides/credential-reference.md) | API access, state and cluster credentials |
| [Import](docs/guides/import.md) | Adopting existing objects |
| [What happens during an apply](docs/guides/apply-lifecycle.md) | Interrupted runs, recovery and replacement |
| [Remote state](docs/guides/remote-state.md) | Running from a remote backend in a pipeline |
| [Worker pool labels and taints](docs/guides/worker-pool-metadata.md) | Ownership, drift and upgrades |
| [ClusterType upgrades](docs/guides/cluster-type-upgrades.md) | Check platform support and move to a newer version |
| [Hardcoded values](docs/guides/hardcoded-values.md) | Values you still have to write as literals |

Also:

- [`examples/`](examples): a configuration for each resource and data source
- [Local walkthrough](docs/guides/walkthrough.md) and [demo commands](docs/guides/local-demo.md)
- [Hardware walkthrough](docs/guides/walkthrough-hardware.md) and [API walkthrough](docs/guides/walkthrough-api.md)
- [GPU cluster pipeline](examples/gpu-cluster-pipeline/README.md) with a pinned ClusterType version and explicit worker counts
- [Known limitations](docs/guides/known-limitations.md)
- [Performance and scale](docs/guides/performance.md)
- [Compatibility and upgrades](docs/public-compatibility.md)

## Run the local demo

`make demo` builds the provider and runs apply, re-plan, scale, import and
destroy against a local fake API. No credential needed.

```sh
git clone https://github.com/k0rdent/terraform-provider-k0rdent
cd terraform-provider-k0rdent
make demo
```

`make demo-up` leaves the fake running so you can edit
`examples/demo/main.tf`. `make demo-down` stops it.

## Build from source

Needs Go 1.26.12 or later.

```sh
git clone https://github.com/k0rdent/terraform-provider-k0rdent
cd terraform-provider-k0rdent
make build
```

`make build` writes `terraform-provider-k0rdent` in the clone. Point
Terraform at that directory in a CLI config file, and don't run
`terraform init`:

```hcl
provider_installation {
  # Use the local build instead of downloading the provider.
  dev_overrides {
    "registry.terraform.io/k0rdent/k0rdent" = "/path/to/terraform-provider-k0rdent"
  }
  # Every other provider installs as usual.
  direct {}
}
```

Full steps: [docs/guides/build-from-source.md](docs/guides/build-from-source.md).

## Develop and test

| Command | What it does |
| --- | --- |
| `make check` | Format, vet, lint and unit tests |
| `make testacc` | Each resource's lifecycle through real Terraform, against the fake, and the testing matrix check |
| `make demo` | The whole lifecycle against the fake |
| `make help` | Every target |

See [TESTING.md](TESTING.md) and [RELEASE.md](RELEASE.md).

## Support

- Bugs and feature requests: [support guide](docs/guides/support.md)
- Security problems: [private reporting instructions](docs/guides/security.md#report-a-vulnerability).
- Contributing: [CONTRIBUTING.md](CONTRIBUTING.md)

## License

Apache-2.0. See [LICENSE](LICENSE).
