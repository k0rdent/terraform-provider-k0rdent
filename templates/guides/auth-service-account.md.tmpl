---
page_title: "Authenticate with a service account"
subcategory: "Getting started"
description: |-
  Set up and rotate the credentials your pipeline uses to run Terraform.
---

# Authenticate with a service account

Use a service account to give the pipeline an identity of its own. See
[why the provider reads credentials from the environment](credential-identity.md).

## Get a credential

Ask a tenant administrator to create a service account and give you its
client ID and client secret. Capture the secret when the platform shows it.
The provider can't create credentials, and the platform shows the secret only once.

Grant the service account only the roles the pipeline needs. For SSH key
checks during import, see the role in the [import guide](import.md#after-the-import-run-a-plan).

## Pass the credential to Terraform

Set the credential in your shell before you run Terraform. Clear any API
key from a previous session.

```bash
unset K0RDENT_API_KEY
export K0RDENT_CLIENT_ID='sa-terraform-provider@vendor.iam'
printf 'client secret: ' >&2
read -rs K0RDENT_CLIENT_SECRET && export K0RDENT_CLIENT_SECRET && echo >&2
```

`read -rs` keeps the secret out of your shell history.

```hcl
provider "k0rdent" {
  endpoint = "https://api.k0rdent.ai"
  region   = "us-texas-1"
  project  = "cp-production"
  # No credential here. It comes from the environment.
}
```

For a service account, store both values in the runner's secret store.
Expose both as environment variables to the Terraform step. Keep credentials out of tfvars files, variable
files and version control.

If a service account token request fails with 401, check the client ID and secret.
See the [credential reference](credential-reference.md) for access and state details.

## Rotate a service account secret

1. Create a new credential on the service account.
2. Update the pipeline's secret.
3. Confirm a run works.
4. Revoke the old credential.

The Terraform configuration stays the same.
