#!/usr/bin/env bash
#
# Proves scripts/check-golden-commits.sh refuses a commit that changes a
# lifecycle golden and a non-test Go file together, names it, and passes a
# golden in its own commit, a golden beside a test file, and a range from a
# base without the directory. It runs against a scratch repository.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
gate="$here/scripts/check-golden-commits.sh"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

fail() { echo "golden commits test: FAIL - $1" >&2; exit 1; }

expect() {
  local want="$1" label="$2" rc=0
  shift 2
  (cd "$work" && "$@") > "$work/out" 2>&1 || rc=$?
  [ "$rc" -eq "$want" ] || { cat "$work/out" >&2; fail "$label: exit $rc, want $want"; }
}

commit() {
  local message="$1"
  shift
  for f in "$@"; do
    mkdir -p "$work/$(dirname "$f")"
    echo "$message" >> "$work/$f"
  done
  git -C "$work" add -A
  git -C "$work" -c user.name=t -c user.email=t@example.com commit -q --no-gpg-sign -m "$message"
  git -C "$work" rev-parse HEAD
}

golden="internal/acceptance/testdata/lifecycle/create.golden"
git -C "$work" init -q
base="$(commit "base without the golden directory" main.go)"
commit "golden alone" "$golden" > /dev/null
commit "golden beside its test" "$golden" internal/acceptance/lifecycle_test.go > /dev/null
commit "code alone" internal/provider/cluster.go > /dev/null
expect 0 "goldens kept apart from code" "$gate" "$base..HEAD"
grep -q "none of 3 commits" "$work/out" || fail "the passing run didn't count 3 commits: $(cat "$work/out")"

mixed="$(commit "golden with code" "$golden" internal/provider/cluster.go)"
commit "code after" internal/provider/cluster.go > /dev/null
expect 1 "a golden changed with provider code" "$gate" "$base..HEAD"
grep -q "$mixed  golden with code" "$work/out" || fail "the refusal didn't name the mixed commit: $(cat "$work/out")"
grep -q "code:   internal/provider/cluster.go" "$work/out" || fail "the refusal didn't name the code file: $(cat "$work/out")"
grep -q "1 of 5 commits" "$work/out" || fail "the refusal didn't count 1 of 5: $(cat "$work/out")"

expect 2 "no range" "$gate"
echo "golden commits test: ok"
