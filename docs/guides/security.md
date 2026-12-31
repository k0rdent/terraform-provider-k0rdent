---
page_title: "Security"
subcategory: "Reference"
description: |-
  Handle credentials and report provider vulnerabilities privately.
---

# Security

## How the provider handles secrets

- The provider reads API credentials from the environment. Use the runner's
  secret store and follow the [authentication guide](authentication.md).
- Use write-only arguments for SSH keys and webhook signing secrets. These
  arguments stay out of saved plans and state. The provider can store a
  fingerprint for comparison. See the [support matrix](support-matrix.md)
  for the write-only argument requirements.
- The [ephemeral kubeconfig reader](../ephemeral-resources/cluster_kubeconfig.md)
  returns sensitive connection values without persisting them. Pass these
  values to an ephemeral context. The optional relay listens on loopback
  and renews the platform token during the run.
- The provider redacts known secrets in diagnostics and logs and keeps
  credentials out of URLs. Review all output before sharing it.
- Terraform's `sensitive` flag hides a value in routine CLI output.
  Use [remote state controls](remote-state.md) to protect saved plans,
  state and older backups.

See [release verification](release-verification.md) to verify archives for
an offline mirror. Security fixes go into the latest release.

## Create tokens

A `create_token` is evidence that an object came from an earlier create with
that token. The token grants no API access. Someone with create access in the
same project who learns the token before your first create lands could create
an object with it first. The API gives no proof of who created the object, so
the provider sees the same evidence it would see on a genuine retry.

Generate a fresh token for each object before its first apply. Keep the token
outside Terraform state and out of shared logs. Use it for that object alone. State never holds the token of a cluster, but
it holds a SHA-256 digest of it. A short or common token can be guessed from its
digest, so use a long random one.

The provider uses the token only to find an object that state doesn't hold.
Once an object is in state, its UID decides what the provider may change or
delete.

Cloud APIs also return idempotency tokens on reads. For example, EC2 returns
the client token when you [read the instance](https://docs.aws.amazon.com/AWSEC2/latest/APIReference/API_DescribeInstances.html).

## Report a vulnerability

Use the [private vulnerability form](https://github.com/k0rdent/terraform-provider-k0rdent/security/advisories/new).
Include the provider and CLI versions, what an attacker could do and what
access they would need, reproduction steps, and whether a secret can reach
state, plans, logs or console output. Describe credentials without sharing
their values.

A maintainer acknowledges the report in the private advisory. The fix
ships in a new release, and the advisory is published with it. The advisory
credits reporters who want credit. Report platform vulnerabilities to
your platform operator. Use private intake when the affected component
is unclear.
