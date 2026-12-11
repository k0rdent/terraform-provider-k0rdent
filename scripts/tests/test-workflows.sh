#!/usr/bin/env bash
#
# Proves scripts/check-workflows.sh passes this repository's .github and fails
# on each planted problem: an expression in a run line, a tag pin, a checkout
# that keeps its token, a workflow zizmor can't
# parse, and a cached archive that isn't the pinned one. It runs against a
# scratch repository holding a copy of .github. Needs the network the first
# time, to download the pinned zizmor.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
gate="$here/scripts/check-workflows.sh"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
export TOOLS_BIN="${TOOLS_BIN:-$here/.tools/bin}"
# Offline, so a result doesn't hang on the GitHub API.
unset GH_TOKEN GITHUB_TOKEN ZIZMOR_GITHUB_TOKEN

fail() { echo "workflows test: FAIL - $1" >&2; exit 1; }

# zizmor exits 11 to 14 on a finding, by its highest severity, and 1 when it
# can't run. Telling them apart keeps a planted problem that only breaks the
# run from passing as a finding.
expect() {
  local want="$1" label="$2" rc=0
  shift 2
  (cd "$work" && "$@") > "$work/out" 2>&1 || rc=$?
  case "$want:$rc" in
    clean:0 | finding:1[1-4] | error:1) ;;
    *) cat "$work/out" >&2; fail "$label: exit $rc, want $want" ;;
  esac
}

# Replaces the first match of a Perl regex in a workflow, and fails when there
# is none, since an edit that changes nothing tests nothing. Escape @ and $ in
# the replacement, or Perl reads them as variables.
plant() {
  local file="$work/.github/$1" pattern="$2" replace="$3"
  cp "$file" "$work/before"
  perl -0pi -e "s{$pattern}{$replace}" "$file"
  ! cmp -s "$file" "$work/before" || fail "$pattern matches nothing in $1"
}

reset() {
  rm -rf "$work/.github"
  cp -R "$here/.github" "$work/.github"
}

git -C "$work" init -q
reset
expect clean "this repository's .github" "$gate"

plant workflows/ci.yml 'run: make actionlint' 'run: echo "\${{ github.event.pull_request.title }}"'
expect finding "a pull request title in a run line" "$gate"
reset

plant workflows/ci.yml 'uses: actions/setup-go@[0-9a-f]{40}\s+# v[0-9.]+' 'uses: actions/setup-go\@v5'
expect finding "a tag pin" "$gate"
reset

plant workflows/nightly.yml '\n\s+with:\n\s+persist-credentials: false\n' "\n"
expect finding "a checkout that keeps its token" "$gate"
reset

plant workflows/ci.yml '- uses: actions/setup-go@[0-9a-f]{40}\s+# v[0-9.]+' '- { uses: actions/setup-go\@v5 }'
expect error "a workflow zizmor can't parse" "$gate"
grep -q "invalid YAML" "$work/out" || { cat "$work/out" >&2; fail "the parse failure doesn't say it couldn't parse"; }
reset

# A cached archive that isn't the pinned release is refused, not run.
bin="$work/tools"
mkdir -p "$bin"
for a in "$TOOLS_BIN"/zizmor-*.tar.gz; do
  [ -f "$a" ] || fail "no cached zizmor archive in $TOOLS_BIN"
  printf 'not zizmor\n' > "$bin/$(basename "$a")"
done
expect error "a cached archive with the wrong checksum" env TOOLS_BIN="$bin" "$gate"
grep -q "want" "$work/out" || { cat "$work/out" >&2; fail "the checksum refusal doesn't say which checksum it wanted"; }

echo "workflows test: ok"
