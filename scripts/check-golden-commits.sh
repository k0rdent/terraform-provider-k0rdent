#!/usr/bin/env bash
#
# A commit that changes the lifecycle goldens under
# internal/acceptance/testdata/lifecycle/ mustn't also change a Go file that
# isn't a test. The goldens record what the provider does, so a change to
# them goes in its own commit, where a reviewer reads it apart from the code.
# A range that never touches the directory passes, whether it exists or not.
set -euo pipefail

goldens="internal/acceptance/testdata/lifecycle/"
range="${1:-}"

if [ -z "$range" ]; then
  echo "usage: check-golden-commits.sh <base>..<head>" >&2
  exit 2
fi

commits="$(git rev-list --no-merges "$range")"
total=0
bad=0
while read -r sha; do
  [ -n "$sha" ] || continue
  total=$((total + 1))
  files="$(git diff-tree --no-commit-id --name-only -r "$sha")"
  golden="$(grep "^$goldens" <<<"$files" || true)"
  code="$(grep '\.go$' <<<"$files" | grep -v '_test\.go$' || true)"
  if [ -n "$golden" ] && [ -n "$code" ]; then
    bad=$((bad + 1))
    echo "  $sha  $(git log -1 --format=%s "$sha")" >&2
    sed 's/^/      golden: /' <<<"$golden" >&2
    sed 's/^/      code:   /' <<<"$code" >&2
  fi
done <<<"$commits"

if [ "$bad" -gt 0 ]; then
  echo "golden commits: $bad of $total commits change a lifecycle golden and a non-test Go file together." >&2
  echo "Move the golden change into a commit of its own." >&2
  exit 1
fi
echo "golden commits: none of $total commits in $range mixes a lifecycle golden with a non-test Go file"
