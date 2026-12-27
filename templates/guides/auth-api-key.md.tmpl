---
page_title: "Authenticate with an API key"
subcategory: "Getting started"
description: |-
  Authenticate with an API key and rotate it.
---

# Authenticate with an API key

Create an API key in your platform account. The key can use only roles granted
to both the key and your account. It can stop working if your account loses
access. For
unattended runs, use a [service account](auth-service-account.md).

Set the [endpoint and scope](authentication.md). Clear the service account
variables before using an API key in a shell.

```bash
unset K0RDENT_CLIENT_ID K0RDENT_CLIENT_SECRET
printf 'API key: ' >&2
read -rs K0RDENT_API_KEY && export K0RDENT_API_KEY && echo >&2
```

Keep the key in a secret store. Leave it out of Terraform configuration,
variable files and version control. If the platform returns 401, check that
the key is valid for the endpoint and the account still has access.

To rotate the key, create a replacement, update the secret store, confirm
a read-only plan works with the replacement, then revoke the old key.
