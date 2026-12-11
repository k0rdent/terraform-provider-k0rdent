#!/usr/bin/env bash
# Check goreleaser's binaries against the secret-free job's scanned builds.
# EXPECTED_VERSION is the release version without its leading v.
set -euo pipefail

fail() {
  printf 'release binary check: %s\n' "$*" >&2
  exit 1
}

[ "$#" -eq 2 ] || fail "usage: $0 DIST MANIFEST"
dist=$1
manifest=$2
: "${EXPECTED_VERSION:?set EXPECTED_VERSION to the release version without its leading v}"
[ -d "$dist" ] || fail "no dist directory: $dist"
[ -s "$manifest" ] || fail "empty or missing manifest: $manifest"

sums="$manifest.dist"
: > "$sums"
seen=' '
count=0
while IFS= read -r line || [ -n "$line" ]; do
  hash=${line%%  *}
  relative=${line#*  }
  [ "$hash" != "$line" ] || fail "malformed manifest line: $line"
  [ "${#hash}" -eq 64 ] || fail "not a SHA-256 digest: $hash"
  case "$hash" in *[!0-9a-f]*) fail "not a lowercase SHA-256 digest: $hash" ;; esac
  case "$relative" in
    darwin_amd64/*|darwin_arm64/*|linux_amd64/*|linux_arm64/*|windows_amd64/*) ;;
    *) fail "unknown release binary path: $relative" ;;
  esac
  platform=${relative%%/*}
  name=${relative#*/}
  case "$name" in */*) fail "release binary isn't directly under its platform directory: $relative" ;; esac
  expected="terraform-provider-k0rdent_v$EXPECTED_VERSION"
  case "$platform" in windows_amd64) expected="$expected.exe" ;; esac
  [ "$name" = "$expected" ] || fail "expected $expected for $platform, got $name"
  case "$seen" in *" $platform "*) fail "duplicate platform: $platform" ;; esac
  seen="$seen$platform "

  matches=("$dist"/*_"$platform"_*/"$name")
  if [ "${#matches[@]}" -ne 1 ] || [ ! -f "${matches[0]}" ]; then
    fail "expected one $platform binary named $name, found ${#matches[@]}"
  fi
  printf '%s  %s\n' "$hash" "${matches[0]}" >> "$sums"
  count=$((count + 1))
done < "$manifest"
[ "$count" -eq 5 ] || fail "expected five release binaries, got $count"
sha256sum --check --strict "$sums"

for binary in "$dist"/*/*; do
  [ -f "$binary" ] || continue
  case "${binary##*/}" in terraform-provider-k0rdent_v*) ;; *) continue ;; esac
  found=false
  while IFS= read -r checked; do
    if [ "$binary" = "${checked#*  }" ]; then
      found=true
      break
    fi
  done < "$sums"
  [ "$found" = true ] || fail "unlisted provider binary: $binary"
done

printf 'release binary check: all %d binaries match the scanned builds\n' "$count"
