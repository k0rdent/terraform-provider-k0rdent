---
page_title: "Quickstart"
subcategory: "Getting started"
description: |-
  Install the provider and check API access with a read-only plan.
---

# Quickstart

Use a CLI from the [support matrix](support-matrix.md). Ask your platform
operator for the API endpoint and a credential with access to at least one
region. Follow the [authentication guide](authentication.md) to set the
credential and endpoint in your shell.

Create an empty directory and save this as `main.tf`.

```hcl
terraform {
  required_providers {
    k0rdent = {
      source  = "k0rdent/k0rdent"
      version = "~> 0.2.0"
    }
  }
}

provider "k0rdent" {}

data "k0rdent_regions" "available" {}

output "region_ids" {
  value = data.k0rdent_regions.available.ids
}
```

In that directory, run:

```sh
terraform init
terraform plan
```

Use `tofu` in place of `terraform` with OpenTofu. The plan reads the
[regions catalog](../data-sources/regions.md) and displays region IDs in the
planned output. This configuration creates no platform resources. Commit
`.terraform.lock.hcl` to keep the selected provider version across runs.

If access fails, see [common issues](common-issues.md). When you're ready to
create a cluster, follow [getting started](getting-started.md).
