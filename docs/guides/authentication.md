---
page_title: "Authentication"
subcategory: "Getting started"
description: |-
  Choose credentials and set the API endpoint.
---

# Authentication

The provider reads credentials from environment variables. Choose one
credential method:

- [Service account](auth-service-account.md) for automation and shared
  infrastructure.
- [API key](auth-api-key.md) for work tied to an individual account.

Set `K0RDENT_ENDPOINT` to the API scheme and host without `/v1`.
Set `K0RDENT_REGION` and, for project-scoped operations, `K0RDENT_PROJECT`.
You can also set the corresponding non-secret arguments in the provider block.

```hcl
provider "k0rdent" {
  endpoint = "https://api.k0rdent.ai"
  region   = "us-texas-1"
  project  = "cp-production"
}
```

See [credential identity](credential-identity.md) for how each method
behaves when access changes and [credential access](credential-reference.md)
for roles and state handling.
