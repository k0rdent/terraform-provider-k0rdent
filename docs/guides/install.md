---
page_title: "Installing the provider"
subcategory: "Getting started"
description: |-
  Install the provider from a registry or a local mirror and verify the download.
---

# Installing the provider

Use `k0rdent/k0rdent` from the Terraform or OpenTofu registry. Check the
[support matrix](support-matrix.md) before choosing a CLI version. See
[distribution](distribution.md) for release files and
[building from source](build-from-source.md) for unreleased changes.

## From the registry

```hcl
terraform {
  required_providers {
    k0rdent = {
      # Terraform reads this from registry.terraform.io, OpenTofu from
      # registry.opentofu.org.
      source  = "k0rdent/k0rdent"
      version = "~> 0.2.0"
    }
  }
}
```

Then run `terraform init`, or `tofu init`.

For your first cluster, follow [getting started](getting-started.md).

- No registry account or token is needed.
- `init` checks each download against the release's signed checksums and
  records them in `.terraform.lock.hcl`. Commit that file.
- The constraint allows only 0.2.x final releases. To try a specific
  release candidate, change the constraint to that candidate's exact version.
- The registry only says where each version is. The files themselves download
  from the provider's GitHub Releases, so a GitHub outage stops a fresh
  `init`. A directory that already ran `init` keeps working. For offline
  installs, follow [Air-gapped sites](#air-gapped-sites) to verify the signed
  checksums and prepare a mirror and lock file. Connected machines can also
  install from a `network_mirror` or a registry proxy such as Artifactory.

## Air-gapped sites

Build a filesystem mirror on a machine with internet access. Copy the mirror,
configuration and lock file to the isolated machine.

### On the connected machine

Run these commands in the same Bash session with `curl`, `gpg` and GNU
`sha256sum` available.
Set `K0RDENT_CLI` to `terraform` or `tofu`. The lock file selects the version
to mirror. To mirror a previously selected patch, provide its existing lock
file as an absolute `K0RDENT_LOCK_FILE` path before running these commands.
Adjust `platforms` to include every operating system and architecture at the
isolated site.

```sh
export K0RDENT_CLI=terraform
```

```bash
set -euo pipefail
cli="${K0RDENT_CLI:?Set K0RDENT_CLI to terraform or tofu}"
case "$cli" in
  terraform) registry=registry.terraform.io ;;
  tofu) registry=registry.opentofu.org ;;
  *) printf 'Unknown CLI: %s\n' "$cli" >&2; exit 1 ;;
esac

platforms=(linux_amd64 linux_arm64 darwin_arm64)
platform_args=()
for platform in "${platforms[@]}"; do
  platform_args+=("-platform=$platform")
done

mirror_dir="$(mktemp -d "$PWD/k0rdent-mirror.XXXXXXXX")"
cd "$mirror_dir"
cat > providers.tf <<EOF
terraform {
  required_providers {
    k0rdent = {
      source  = "$registry/k0rdent/k0rdent"
      version = "~> 0.2.0"
    }
  }
}
EOF

if [[ -n "${K0RDENT_LOCK_FILE:-}" ]]; then
  cp "$K0RDENT_LOCK_FILE" .terraform.lock.hcl
fi
"$cli" providers lock "${platform_args[@]}"
version="$(awk -v address="$registry/k0rdent/k0rdent" '
  $1 == "provider" { selected = ($2 == "\"" address "\"") }
  selected && $1 == "version" { gsub(/"/, "", $3); print $3; exit }
' .terraform.lock.hcl)"
[[ -n "$version" ]]
"$cli" providers mirror "${platform_args[@]}" ./mirror
```

Download the checksum manifest and its signature for the exact version you
mirrored. Copy the [public signing key](release-verification.md#public-key)
to `signing-key.asc` in the mirror workspace.

```bash
release="https://github.com/k0rdent/terraform-provider-k0rdent/releases/download/v$version"
sums="$PWD/terraform-provider-k0rdent_${version}_SHA256SUMS"
curl -fsSLo "$sums" "$release/${sums##*/}"
curl -fsSLo "$sums.sig" "$release/${sums##*/}.sig"
(
  keyring="$(mktemp -d)"
  trap 'rm -rf "$keyring"' EXIT
  gpg --batch --homedir "$keyring" --import signing-key.asc

  fingerprint=B21783BFD3FD4F365F33DE67F36CA5FCE570B234
  gpg --batch --homedir "$keyring" --status-fd 1 --verify "$sums.sig" "$sums" |
    awk -v key="$fingerprint" '
      $1 == "[GNUPG:]" && $2 == "VALIDSIG" && ($3 == key || $NF == key) { valid = 1 }
      END {
        if (!valid) {
          print "Expected release signing key: " key > "/dev/stderr"
          exit 1
        }
      }
    '
)
```

The signed manifest also lists files that a mirror doesn't need. Check each
requested archive against its own entry. Every archive must report `OK`.

```bash
(
  cd "mirror/$registry/k0rdent/k0rdent"
  shopt -s nullglob
  archives=(*.zip)
  if (( ${#archives[@]} != ${#platforms[@]} )); then
    printf 'Expected %s provider ZIPs, found %s\n' "${#platforms[@]}" "${#archives[@]}" >&2
    exit 1
  fi
  for platform in "${platforms[@]}"; do
    archive="terraform-provider-k0rdent_${version}_${platform}.zip"
    awk -v archive="$archive" '
      $2 == archive || $2 == "*" archive { print; matches++ }
      END {
        if (matches != 1) {
          print "Expected one signed checksum for " archive > "/dev/stderr"
          exit 1
        }
      }
    ' "$sums" | sha256sum --check --strict
  done
)
```

Use the same provider source and lock selection in the project you'll run
offline. Copy the mirror's provider lock file into a new project or run
the lock command in an existing project with the same provider selection.
Commit the lock file with the configuration.

```bash
"$cli" providers lock "${platform_args[@]}"
```

### On the isolated machine

Copy the `mirror` directory to a fixed path. Save the following as `mirror.tfrc`
in your project, with `path` set to the copied directory. This configuration
uses the mirror for all provider installs. If the project requires other
providers, include those packages in the mirror too.

```hcl
provider_installation {
  filesystem_mirror {
    path = "/opt/terraform/providers"
  }
}
```

Set `TF_CLI_CONFIG_FILE` to that file and run your CLI from the project
directory. A missing package or a checksum mismatch fails `init`.

For Terraform, run:

```sh
TF_CLI_CONFIG_FILE="$PWD/mirror.tfrc" terraform init -lockfile=readonly
```

For OpenTofu, run:

```sh
TF_CLI_CONFIG_FILE="$PWD/mirror.tfrc" tofu init -lockfile=readonly
```

### Upgrading

Repeat the connected steps in a fresh workspace to select the latest
eligible patch. For a new minor series, review its migration and update the
constraint first. Copy the verified packages, updated configuration and
matching lock file across. Keep the old archives, configuration and lock
file for rollback.

## Not ways to install

- Downloading an archive from a GitHub Release by hand. It skips the
  signature check `init` does.
- `dev_overrides`. It's for provider developers, and skips the checksum
  check too.

## What a release contains

- Archives for `darwin_amd64`, `darwin_arm64`, `linux_amd64`, `linux_arm64`
  and `windows_amd64`
- `SHA256SUMS`, its GPG signature, and the signing key's fingerprint

Check a new version installs on a clean machine before relying on it in
automation.
