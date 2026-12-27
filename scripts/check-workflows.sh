#!/usr/bin/env bash
#
# Audits the GitHub workflows and dependabot.yml with zizmor, under
# .github/zizmor.yml. actionlint covers syntax, expressions and shell. zizmor
# covers the security patterns actionlint doesn't: template injection,
# persisted credentials, cache poisoning and unpinned actions.
#
# The pinned release archive is downloaded once into .tools/bin. Every run
# checks it against the checksum written here and unpacks it into a new
# directory, so a changed download or cached copy fails instead of running.
#
# With GH_TOKEN set, zizmor also runs its online audits, such as an action
# pinned to a commit that isn't in the action's repository. CI sets it.
#
# Exits 0 when clean, 1 when it can't run, and zizmor's own non-zero code on a
# finding.
set -euo pipefail

ZIZMOR_VERSION=1.33.1
# From the sha256 digests GitHub lists for the v1.33.1 release assets.
zizmor_sha256() {
  case "$1" in
    x86_64-unknown-linux-gnu) echo 3e6a301c7a820a2501915f5a9de8c0486da82bdec7965f068477538a98743d43 ;;
    aarch64-unknown-linux-gnu) echo aa487c792a7cbbe86e4f8dccd3b66de33b3b51813c090aaa0842d7ea08a3fc35 ;;
    x86_64-apple-darwin) echo 8b609d38243c6dd6ddd29bf93d02d886eb507383fe4735b1cde73e66e4de4f29 ;;
    aarch64-apple-darwin) echo 68516d45723aac36e9c87c47d56e8418009fcb919c6ceb44514d85b9d0c1c011 ;;
    *) return 1 ;;
  esac
}

die() { echo "zizmor: $*" >&2; exit 1; }

root="$(git rev-parse --show-toplevel)" || die "not in a git repository"
cd "$root"

sha256() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1"; else shasum -a 256 "$1"; fi | awk '{ print $1 }'
}

case "$(uname -m)" in x86_64 | amd64) arch=x86_64 ;; arm64 | aarch64) arch=aarch64 ;; *) die "no zizmor build for $(uname -m)" ;; esac
case "$(uname -s)" in Linux) platform="$arch-unknown-linux-gnu" ;; Darwin) platform="$arch-apple-darwin" ;; *) die "no zizmor build for $(uname -s)" ;; esac
want_sha="$(zizmor_sha256 "$platform")" || die "no pinned checksum for $platform"
archive="${TOOLS_BIN:-$root/.tools/bin}/zizmor-${ZIZMOR_VERSION}-$platform.tar.gz"

scratch="$(mktemp -d)"
trap 'rm -rf "$scratch"' EXIT

verify() {
  local got_sha
  got_sha="$(sha256 "$1")"
  [ "$got_sha" = "$want_sha" ] || die "$1 has checksum $got_sha, want $want_sha. Delete it to download it again"
}

if [ ! -f "$archive" ]; then
  curl -fsSL --retry 3 -o "$scratch/zizmor.tar.gz" \
    "https://github.com/zizmorcore/zizmor/releases/download/v${ZIZMOR_VERSION}/zizmor-$platform.tar.gz" ||
    die "couldn't download zizmor $ZIZMOR_VERSION"
  verify "$scratch/zizmor.tar.gz"
  mkdir -p "$(dirname "$archive")"
  mv "$scratch/zizmor.tar.gz" "$archive"
fi
verify "$archive"
tar -xzf "$archive" -C "$scratch" zizmor || die "couldn't unpack zizmor"

# --strict-collection fails on a workflow zizmor can't parse. Without it,
# zizmor skips that file with a warning and reports no findings.
"$scratch/zizmor" --strict-collection --no-progress "$@" .
