# Security policy

## Report a vulnerability

Report it privately on GitHub:
[report a vulnerability](https://github.com/k0rdent/terraform-provider-k0rdent/security/advisories/new).
Don't open a public issue, pull request or discussion.

Include what you can:

- The provider version, and the Terraform or OpenTofu version
- What an attacker can do, and what they need first
- Steps or a configuration that reproduce it
- Whether a secret can reach state, a plan, a log or the console

Leave real credentials, tokens and kubeconfigs out. Describe them instead.

## What happens next

- A maintainer acknowledges the report and works on it in a private advisory,
  which you're invited to.
- The fix ships in a new release, and the advisory is published with it.
- You're credited unless you ask not to be.

## Release signatures

Every release's `SHA256SUMS` is signed with this key:

- Fingerprint `B217 83BF D3FD 4F36 5F33  DE67 F36C A5FC E570 B234`
- Public key: [`docs/signing-key.asc`](docs/signing-key.asc)

To check a release you downloaded:

```sh
curl -fsSLO https://raw.githubusercontent.com/k0rdent/terraform-provider-k0rdent/main/docs/signing-key.asc
gpg --import signing-key.asc
gpg --verify terraform-provider-k0rdent_0.1.0_SHA256SUMS.sig \
             terraform-provider-k0rdent_0.1.0_SHA256SUMS
sha256sum --check --ignore-missing terraform-provider-k0rdent_0.1.0_SHA256SUMS
```

gpg names a signing subkey, then the primary key fingerprint, which has to be
the one above. The subkey changes every year, and the primary key doesn't.

A signature that doesn't verify, or a release signed by any other key, is a
vulnerability. Report it as above.

## Secrets in CI

Keep release credentials out of pull request, push and scheduled jobs. The
two [public text check](docs/public-text-check.md) steps can read the private
word list. The secret-scope gate checks those bindings at step level.

Today:

- The stored release signing secrets are `TERRAFORM_PROVIDER_GPG_PRIVATE_KEY`,
  `TERRAFORM_PROVIDER_GPG_PASSPHRASE` and
  `TERRAFORM_PROVIDER_GPG_KEY_FINGERPRINT`. They're secrets of the
  `release-signing` environment, not of the repository.
- Every run that uses `release-signing` waits for one approval from the
  environment's required reviewers. Self-review is blocked, so the approver
  is never the person who started the run. Administrators can't skip the
  approval, and only `main` can deploy to it.
- Two jobs read them: `build-signed-artifacts` in `release-dispatch.yml` and
  `check-signing-key` in `release-signing-check.yml`. Both workflows are
  dispatch only (started by hand or through the API).
- The other jobs use the run's own `GITHUB_TOKEN`.

A new credential:

- lives in its own environment, which needs one approval from its required
  reviewers, blocks self-review and lets only `main` deploy
- is read by the one job that needs it, never by a pull request, push or
  scheduled job
- is a short-lived OIDC token instead, when the service accepts one
- sits in a job with checksum-pinned downloads. The
  [release age](TESTING.md#release-age) check requires each download to be at
  least a week old when pinned. Its Actions follow Dependabot's 7-day cooldown
- has its job added to [`ci/secret-jobs.tsv`](ci/secret-jobs.tsv) in the same
  pull request, with the exact names of the secrets that job reads

`make check` enforces the list. It fails when a job the list doesn't name
reads a secret other than `GITHUB_TOKEN`,
when a listed job reads a secret its line doesn't name, when a listed job
has no environment or another one
than its line says, and when a listed job's workflow runs on anything but
`workflow_dispatch`. It also fails on `secrets: inherit`, on reading every
secret at once, as `toJSON(secrets)` does, and on a line or a secret name
that a job no longer reads.

## Supported versions

Fixes go into the latest release. There's no long-term support branch while
the provider is 0.x.

## Scope

- This provider: its code, its releases and their signatures
- Anything that writes a credential, token or kubeconfig into state, a plan,
  a log or an error message

A problem in the k0rdent platform itself belongs with the platform. If you're
not sure which it is, report it here.
