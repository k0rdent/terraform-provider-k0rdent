---
page_title: "Set up a hardware walkthrough with a local build"
subcategory: "Walkthroughs"
description: |-
  Build the provider from a chosen revision and use it in a dedicated run folder.
---

# Set up a hardware walkthrough with a local build

Use a local build to test a provider revision in the [hardware walkthrough](walkthrough-hardware.md).

## Build the provider and set the override

From a source checkout, `walkthrough.sh setup` creates a run folder with a
provider built at the chosen branch or commit. For example,
`walkthrough.sh setup my-branch` tests that branch.

Then for each run, name a new folder and build into it. Use a branch or
commit in place of `origin/main` to test that instead. `chmod 700` makes the
folder yours alone, since whoever can write `bin/` chooses the provider
Terraform runs with your credential.

```sh
cd terraform-provider-k0rdent
git fetch origin
RUN=~/k0rdent-runs/2026-10-16-main
mkdir -p $RUN/bin
chmod 700 $RUN
git worktree add --detach $RUN/provider origin/main
cd $RUN/provider
go build -o $RUN/bin/terraform-provider-k0rdent .
cp -R examples/walkthrough $RUN/walkthrough
```
Last, create `$RUN/terraform.rc` in an editor, for example
`nano $RUN/terraform.rc`, using the path `echo $RUN/bin` prints:

```text
provider_installation {
  # Use the run folder's build instead of downloading the provider.
  dev_overrides {
    "k0rdent/k0rdent" = "/Users/you/k0rdent-runs/2026-10-16-main/bin"
  }
  # Every other provider installs as usual.
  direct {}
}
```
See [Build it](build-from-source.md#build-it) for more on the build and the
override.

## Save the scripts

Save the script blocks as files before running them.
Use the paths shown relative to the run folder. Then [go to the walkthrough](walkthrough-hardware.md#2-go-to-the-walkthrough).

### `examples/walkthrough/setup.sh`

```text
# shellcheck shell=bash
#
# Sets the environment the provider reads, in your current shell. Works in
# bash and zsh.
#
# Usage: source it, don't run it.
#
#   . ./setup.sh
#
# It asks for the landscape's API endpoint and a service account's client id
# and secret. The secret is read without echoing, so it never lands in your
# shell history, a .tf file or a plan. Source it again to change any of them.
#
# Needs: a provider build. In a run folder from walkthrough.sh setup, or one
# made by hand as docs/guides/walkthrough-hardware.md shows, that's the build in the
# folder's terraform.rc, one level up from this file. Otherwise it's the one
# docs/guides/build-from-source.md makes. It says which build it points Terraform at,
# and what TF_CLI_CONFIG_FILE was if that changes it.
#
# Status: 0 with the environment set. 1 with a message on stderr when there is
# no provider build, input ends early, or a value is still missing.
#
# It runs in your shell, so it never sets shell options or exits. Its work is
# in one function with local variables, removed again before it returns.

k0rdent_setup() {
  local rc_file answer run_dir

  # The provider build. Without it, Terraform looks for k0rdent/k0rdent in a
  # registry and fails. A run folder's own build comes first.
  run_dir="$(cd "$(dirname "$1")/.." && pwd)"
  if [[ -f "$run_dir/terraform.rc" ]]; then
    rc_file="$run_dir/terraform.rc"
  else
    rc_file="${XDG_CACHE_HOME:-$HOME/.cache}/k0rdent-dev/terraform.rc"
  fi
  if [[ ! -f "$rc_file" ]]; then
    printf 'No provider build at %s. Follow docs/guides/walkthrough-hardware.md step 1 first.\n' "$rc_file" >&2
    return 1
  fi
  if [[ -n "${TF_CLI_CONFIG_FILE:-}" && "$TF_CLI_CONFIG_FILE" != "$rc_file" ]]; then
    printf 'TF_CLI_CONFIG_FILE was %s, now %s.\n' "$TF_CLI_CONFIG_FILE" "$rc_file" >&2
  fi
  export TF_CLI_CONFIG_FILE="$rc_file"
  printf 'Provider build: %s, from %s.\n' \
    "$(sed -n 's/.*"k0rdent\/k0rdent" *= *"\([^"]*\)".*/\1/p' "$rc_file")" "$rc_file" >&2

  # Enter on any prompt keeps the value already set.
  printf 'API endpoint, such as https://api.example.k0rdent.ai [%s]: ' "${K0RDENT_ENDPOINT:-}" >&2
  read -r answer || return 1
  if [[ -n "$answer" ]]; then
    export K0RDENT_ENDPOINT="$answer"
  fi

  printf 'Client id [%s]: ' "${K0RDENT_CLIENT_ID:-}" >&2
  read -r answer || return 1
  if [[ -n "$answer" ]]; then
    export K0RDENT_CLIENT_ID="$answer"
  fi

  printf 'Client secret (not shown, Enter keeps the current one): ' >&2
  read -rs answer || return 1
  printf '\n' >&2
  if [[ -n "$answer" ]]; then
    export K0RDENT_CLIENT_SECRET="$answer"
  fi

  if [[ -z "${K0RDENT_ENDPOINT:-}" || -z "${K0RDENT_CLIENT_ID:-}" || -z "${K0RDENT_CLIENT_SECRET:-}" ]]; then
    printf 'The endpoint, client id and secret are all needed.\n' >&2
    return 1
  fi

  # Left over from another landscape. The .tf files set the region and the
  # project themselves.
  unset K0RDENT_API_KEY K0RDENT_REGION K0RDENT_PROJECT

  printf 'Set for %s as %s.\n' "$K0RDENT_ENDPOINT" "$K0RDENT_CLIENT_ID" >&2
}

# This file's own path: bash names it in BASH_SOURCE, zsh in $0.
if k0rdent_setup "${BASH_SOURCE[0]:-$0}"; then
  unset -f k0rdent_setup
else
  unset -f k0rdent_setup
  return 1
fi
```

### `examples/walkthrough/walkthrough.sh`

```text
#!/usr/bin/env bash
#
# The quick path through docs/guides/walkthrough-hardware.md. It runs the same
# commands the page shows, and prints each one first, so you can follow along
# or do it by hand next time.
#
# Usage:
#
#   examples/walkthrough/walkthrough.sh setup [ref]   from a clone
#   ./walkthrough.sh up <directory>     plan, apply, plan again
#   ./walkthrough.sh check <directory>  plan only
#   ./walkthrough.sh down <directory>   destroy
#
# setup starts from a clean slate every time. It makes a new run folder under
# ~/k0rdent-runs (or WALKTHROUGH_RUNS) with a worktree of exactly <ref>,
# origin/main unless you name one, a provider built from it, a terraform.rc
# pointing at that build, and a copy of that ref's walkthrough. Each
# terraform.tfvars comes from ~/.config/k0rdent-walkthrough/<directory>.tfvars
# when you keep one there, and ships empty otherwise.
#
# up, check and down run in the run folder that holds this script, so the
# state stays there and a destroy uses the build that made it. They need
# `. ./setup.sh` in this shell first. Arguments after the directory go to
# `terraform apply` or `terraform destroy`.
#
# Status: 0 when it worked, 1 with the next step on stderr otherwise. up exits
# 1 when the plan after the apply proposes a change.

set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
runs="${WALKTHROUGH_RUNS:-$HOME/k0rdent-runs}"
config="${XDG_CONFIG_HOME:-$HOME/.config}/k0rdent-walkthrough"
tf="${TF_BIN:-terraform}"

# say prints a command as the page writes it, with ~ for your home directory.
say() {
  local line="$*" tilde='~'
  printf '\n$ %s\n' "${line//"$HOME"/$tilde}" >&2
}
run() { say "$*"; "$@"; }
stop() { printf '\n%s\n' "$*" >&2; exit 1; }

setup() {
  local ref="${1:-origin/main}" repo run_dir sha tfvars_file example
  repo="$(git -C "$here" rev-parse --show-toplevel 2>/dev/null)" ||
    stop "setup works from a clone. Run it as examples/walkthrough/walkthrough.sh setup there."

  say "cd $repo"
  cd "$repo"
  if [[ "$ref" == origin/* ]]; then
    run git fetch origin || stop "git fetch failed, so $ref may be stale. Fix access, or name a local ref."
  fi
  sha="$(git rev-parse --verify --quiet "$ref^{commit}")" || stop "No commit $ref here."

  run_dir="$runs/$(date -u +%Y-%m-%d-%H%M%S)-$(printf '%s' "$ref" | tr -c 'A-Za-z0-9.\n' '-')"
  [[ ! -e "$run_dir" ]] || stop "$run_dir already exists. Run setup again in a second."
  run mkdir -p "$run_dir/bin"
  run chmod 700 "$run_dir"
  run git worktree add --detach "$run_dir/provider" "$sha"

  say "cd $run_dir/provider"
  cd "$run_dir/provider"
  run go build -o "$run_dir/bin/terraform-provider-k0rdent" . ||
    stop "The build failed. docs/guides/build-from-source.md has what to check."
  run cp -R examples/walkthrough "$run_dir/walkthrough"

  printf '\nWriting %s, which points Terraform at the build in bin/.\n' "$run_dir/terraform.rc" >&2
  printf '%s\n' 'provider_installation {' \
    "  dev_overrides { \"k0rdent/k0rdent\" = \"$run_dir/bin\" }" \
    '  direct {}' '}' > "$run_dir/terraform.rc"

  for tfvars_file in "$run_dir"/walkthrough/*/terraform.tfvars; do
    example="$(basename "$(dirname "$tfvars_file")")"
    if [[ -f "$config/$example.tfvars" ]]; then
      run cp "$config/$example.tfvars" "$tfvars_file"
    fi
  done

  printf '\nBuilt %s from %s. Next:\n\n' "$(git log -1 --format='%h %s')" "$ref" >&2
  printf '  cd %s/walkthrough\n  . ./setup.sh\n  ./walkthrough.sh up look\n' "$run_dir" >&2
}

# ready <directory>: a run folder, its build in this shell, a credential, and
# a filled-in terraform.tfvars.
ready() {
  local rc
  rc="$(cd "$here/.." && pwd)/terraform.rc"
  [[ -f "$rc" ]] ||
    stop "This isn't a run folder. Make one with walkthrough.sh setup from a clone."
  [[ -d "$here/$1" ]] || stop "No directory $1 in $here."

  [[ "${TF_CLI_CONFIG_FILE:-}" == "$rc" && -n "${K0RDENT_ENDPOINT:-}" ]] ||
    stop "This shell isn't set up for this run folder. Run . ./setup.sh in $here first."
  [[ -n "${K0RDENT_CLIENT_SECRET:-}${K0RDENT_API_KEY:-}" ]] ||
    stop "No credential in this shell. Run . ./setup.sh in $here first."

  if command -v "$tf" >/dev/null 2>&1; then
    :
  elif command -v tofu >/dev/null 2>&1; then
    tf=tofu
  else
    stop "Neither terraform nor tofu is on PATH. See docs/guides/support-matrix.md."
  fi

  if grep -Eq '^prefix *= *""' "$here/$1/terraform.tfvars" 2>/dev/null; then
    stop "Fill in $1/terraform.tfvars first. Its plan names each value."
  fi
}

# init_if_needed: only a directory that also uses a registry provider needs
# init. The k0rdent build needs none.
init_if_needed() {
  if grep -q 'source *= *"hashicorp/' ./*.tf && [[ ! -d .terraform ]]; then
    run "$tf" init
  fi
}

up() {
  local status=0
  init_if_needed
  run "$tf" plan
  run "$tf" apply "$@"
  say "$tf plan -detailed-exitcode"
  "$tf" plan -detailed-exitcode || status=$?
  case "$status" in
    0) printf '\nNo changes after the apply. That is the result.\n' >&2 ;;
    2) stop "The plan after the apply proposes a change. That is a defect worth reporting." ;;
    *) stop "The plan after the apply failed." ;;
  esac
}

main() {
  local cmd="${1:-}" dir="${2:-}"
  case "$cmd" in
    setup) shift; setup "$@"; return ;;
    up | check | down) [[ -n "$dir" ]] || stop "Usage: $0 $cmd <directory>" ;;
    *) stop "Usage: $0 setup [ref] | up <directory> | check <directory> | down <directory>" ;;
  esac

  shift 2
  ready "$dir"
  say "cd $here/$dir"
  cd "$here/$dir"
  case "$cmd" in
    up) up "$@" ;;
    check) init_if_needed; run "$tf" plan ;;
    down) init_if_needed; run "$tf" destroy "$@" ;;
  esac
}

main "$@"
```
