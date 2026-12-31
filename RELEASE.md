# Releasing

For maintainers: how to cut a signed release, and the repository settings it
needs. [docs/release-signing.md](docs/release-signing.md) says what each
control protects.

1. Push a signed tag on `main` or the version's release branch. Create the
   signed proof commit with the tag commit as its parent.
2. Dispatch `release-dispatch.yml` from `main` with the tag and proof commit.
3. The workflow validates the release evidence, builds and scans each release
   binary, checks the unsigned packages against the scanned binaries, and runs
   recovery tests.
4. A second maintainer approves the `release-signing` environment.
5. The signing job checks the approved payload's digest, signs it, verifies
   the signatures, and uploads the files to a draft GitHub Release.
6. The signing job checks the draft's files and their digests, then publishes
   it. The Terraform and OpenTofu registries read the published release.

The recovery jobs run `make install-cli` from the `main` checkout. The
target verifies the archive's pinned SHA-256 before unpacking the CLI. The
jobs run the tagged tests with that binary's absolute path.

The commands below use this shorthand for the repository's API path:

```sh
R=repos/k0rdent/terraform-provider-k0rdent
```

## Repository settings

Each needs a repository admin. Check them before a release.

| Setting | Where | Check | Want |
| --- | --- | --- | --- |
| Signing key in environment secrets only | Settings, Environments, `release-signing` | `gh api $R/environments/release-signing/secrets --jq '[.secrets[].name] \| sort'` | The three names below |
| Not at repository scope | Settings, Secrets and variables, Actions | `gh api $R/actions/secrets --jq '[.secrets[].name \| select(startswith("TERRAFORM_PROVIDER_GPG"))]'` | `[]` |
| Not at organization scope | Organization settings | `gh api $R/actions/organization-secrets --jq '[.secrets[].name \| select(startswith("TERRAFORM_PROVIDER_GPG"))]'` | `[]` |
| One approval from the required reviewers, no self-review | `release-signing`, Required reviewers | `gh api $R/environments/release-signing --jq '.protection_rules[] \| select(.type == "required_reviewers") \| {prevent_self_review, reviewers: (.reviewers \| length)}'` | `prevent_self_review: true`, and `reviewers` 2 or more, so someone other than the person who started the run can approve |
| No admin bypass | `release-signing`, "Allow administrators to bypass" | `gh api $R/environments/release-signing --jq .can_admins_bypass` | `false` |
| Deploys from `main` only | `release-signing`, Deployment branches, "Selected branches and tags" | `gh api $R/environments/release-signing/deployment-branch-policies --jq '[.branch_policies[] \| {name, type}]'` | `[{"name":"main","type":"branch"}]`, and `.deployment_branch_policy` shows `custom_branch_policies: true` |
| Fork runs get no secrets | Settings, Actions, General | `gh api $R/actions/permissions/fork-pr-workflows-private-repos` | `send_secrets_and_variables: false`, or approval required |
| Old tag workflow disabled | Actions, "Retired tag release workflow" | `gh api $R/actions/workflows/release.yml --jq .state` | `disabled_manually` |
| Releases are immutable | Settings, General, Releases, "Enable release immutability" | `gh api $R/immutable-releases --jq .enabled` | `true` |
| Release tags can't change | Settings, Rules, Rulesets, the `refs/tags/v*` ruleset | `gh api $R/rulesets --jq '.[].name'`, then that ruleset's `[.rules[].type]` | `deletion`, `non_fast_forward` and `update` |
| `main` protected | Settings, Branches | `gh api $R/branches/main/protection --jq '{checks: .required_status_checks.contexts, approvals: .required_pull_request_reviews.required_approving_review_count, signed: .required_signatures.enabled, force_pushes: .allow_force_pushes.enabled}'` | `checks` includes `CI`, `approvals` 1 or more, `signed: true` and `force_pushes: false` |
| Release branches protected | Settings, Rules, a ruleset on `refs/heads/release-v*` | `gh api $R/rules/branches/release-v0.1.x --jq '[.[].type]'` | The same as `main`, plus `deletion`. The dispatch refuses a branch without `pull_request` with one approval or more, `required_signatures`, `required_status_checks` including `CI`, `non_fast_forward` and `deletion` |

- `main` only, not every protected branch: both jobs that use the
  environment refuse to run unless started from `main`, and the release
  builds a release branch's tags from `main` by their name.
- The fork-run setting matters only while the repository is private.
- `main` uses branch protection, not a ruleset, so
  `gh api $R/rules/branches/main` doesn't show its rules.
- The tag ruleset needs `update` too, since moving a tag forward counts as a
  fast-forward.
- Immutability locks a release's files and tag once it's published, and
  GitHub signs an attestation of them. It applies only to releases published
  after it was turned on (2026-10-28), so `v0.1.0-rc.1` and `v0.1.0-rc.2`
  aren't immutable. The release job can't check the setting before it
  publishes: reading it needs admin access, which no `GITHUB_TOKEN` has. Step
  8 checks the published release instead.

### The signing key

Three `release-signing` environment secrets:

| Secret | Value |
| --- | --- |
| `TERRAFORM_PROVIDER_GPG_PRIVATE_KEY` | Only the newest signing subkey, from `gpg --armor --export-secret-subkeys '<signing-subkey-fingerprint>!'` |
| `TERRAFORM_PROVIDER_GPG_KEY_FINGERPRINT` | The primary key's 40-hex-digit fingerprint, no spaces |
| `TERRAFORM_PROVIDER_GPG_PASSPHRASE` | The key's passphrase |

Keep the primary secret key offline. Use an RSA or DSA signing subkey
and keep the primary fingerprint in the fingerprint secret. Run
[Check release signing](docs/release-signing.md) after updating the secrets.

Set each one like this, reading the value from a file:

```sh
gh secret set TERRAFORM_PROVIDER_GPG_PRIVATE_KEY --env release-signing < private-key.asc
```

## Versions

- **Spelling.** `vMAJOR.MINOR.PATCH` for a release. A release candidate adds
  `-rc.N`: `v0.1.0-rc.1`, `v0.1.0-rc.2`, then `v0.1.0`. The dot makes `rc.10`
  sort after `rc.9`.
- **Candidates are opt-in.** Terraform and OpenTofu never choose a
  prerelease for a constraint such as `~> 0.1`. Only an exact
  `version = "0.1.0-rc.1"` installs one, so a candidate on the registry reaches
  only the people testing it.
- **Candidates aren't GitHub pre-releases.** registry.terraform.io ignores a
  GitHub release marked pre-release. The registry's first publish of
  `v0.1.0-rc.1` failed with "release is a draft or pre-release" until the mark
  was cleared by hand, though registry.opentofu.org listed it while marked.
  So `.goreleaser.yaml` doesn't set `prerelease`, and the release job publishes
  with `prerelease=false` whatever the tag's `.goreleaser.yaml` says. HashiCorp's
  [publishing docs](https://developer.hashicorp.com/terraform/registry/providers/publishing)
  don't say so, and
  [other providers hit it](https://discuss.hashicorp.com/t/publishing-pre-release-versions-of-provider-ignored-draft-release-event/69536).
- **Every version is permanent.** A published release can't be replaced, and
  users' lock files and caches hold its checksums. If one is wrong, fix
  forward with the next version.
- **Only the newest final version is Latest.** GitHub marks a release Latest
  by date unless told otherwise, and `/releases/latest` and the repository
  page point people to it. The release job publishes a candidate, and a
  patch to an older minor, with `make_latest=false`. Any later update to a
  release that doesn't pass `make_latest` makes it Latest, which is how
  editing `v0.1.0-rc.2`'s notes made it Latest. Before the first final
  version, a candidate can still be Latest. The version's `-rc.N`, not any
  GitHub setting, is what Terraform and OpenTofu read.
- **A tag push starts nothing.** A release is built only when someone
  dispatches the release workflow from `main` and a second maintainer
  approves it.

## Release branches

Release candidates and patches for a minor version come from its release
branch, `release-vMAJOR.MINOR.x`, so `main` can take new work meanwhile.

- **Cut it from `main`** when the first candidate is due, and push it before
  tagging:

  ```sh
  git fetch origin main
  git push origin origin/main:refs/heads/release-v0.1.x
  ```

- **Tag on it**, not on `main`: `v0.1.0-rc.1`, `v0.1.0-rc.2`, then `v0.1.0`,
  and later `v0.1.1`. The dispatch builds a tag from `main` or from the release
  branch for that tag's minor version, and from no other branch.
- **Everything on it comes through a pull request.** Rules alone don't prove
  that, since the push that creates a branch isn't a pull request. So for a
  tag on a release branch, the dispatch also checks:
  - the branch leaves `main` at a commit of `main`'s own history
  - every commit on the branch's own history since then is the merge of a
    pull request into that branch, approved by someone other than its author

  Cut the branch at a `main` commit, as above, and change it only by merging
  pull requests.
- **Fix on `main` first.** Then backport each fix in its own pull request to
  the release branch, made with `git cherry-pick -x <main commit>`, so the
  commit names where it came from. If it doesn't apply, rewrite the fix for
  the branch's code, port its test, and say so in the pull request.
- **Don't merge `main` into the release branch** once candidates are being
  tested. Only backports go in.
- **Never merge the release branch back into `main`.** Fixes reach `main`
  first. A tag that ends up reachable from `main` only through such a merge
  is checked as a release-branch tag, not as a `main` one.

## Check API deprecations locally

In a checkout of the commit you plan to tag, run this from the repository
root with Bash, `jq`, and the Go version in `.go-release-version`. The
unsigned build job runs the same command on the validated tag commit. The
command ignores saved Go settings. Each named test must report a pass.

```bash
(
  set -euo pipefail
  checks=$(mktemp)
  trap 'rm -f "$checks"' EXIT
  go_status=0
  GOENV=off GOFLAGS='' GOTOOLCHAIN=local GOWORK=off go test -count=1 -json \
    -run '^Test(DeprecationInventory(DetectsChanges)?|DeprecatedAPIUses(DetectsNewConsumers|RequireMappingDecisions|TrackPagingByOperation)?)$' \
    ./internal/k0rdent/spec ./internal/repocheck >"$checks" || go_status=$?
  cat "$checks" >&2
  if (( go_status != 0 )); then exit "$go_status"; fi
  jq -ers --arg module github.com/k0rdent/terraform-provider-k0rdent '
    map(select(.Action == "pass" and .Test != null) | [.Package, .Test]) as $passed
    | [
        [$module + "/internal/k0rdent/spec", "TestDeprecationInventory"],
        [$module + "/internal/k0rdent/spec", "TestDeprecationInventoryDetectsChanges"],
        [$module + "/internal/repocheck", "TestDeprecatedAPIUses"],
        [$module + "/internal/repocheck", "TestDeprecatedAPIUsesDetectsNewConsumers"],
        [$module + "/internal/repocheck", "TestDeprecatedAPIUsesRequireMappingDecisions"],
        [$module + "/internal/repocheck", "TestDeprecatedAPIUsesTrackPagingByOperation"]
      ] - $passed
    | if length == 0 then true
      else error("Required API deprecation checks did not pass: \(.)")
      end
  ' "$checks"
)
```

## Cut a release

`VERSION` is the version without the leading `v`, for example `0.1.0`.

1. **Pick the version.** `vMAJOR.MINOR.PATCH`, or a candidate such as
   `v0.1.0-rc.1`. See [Versions](#versions). Build metadata (`+...`) is refused. A new major is
   refused until the dispatch sets `allow_major` (step 5).

2. **Update `CHANGELOG.md`, for a final version only.** A candidate doesn't
   change it: skip to step 3. Every candidate for `0.1.0` ships the same
   entries, and they all belong in the `0.1.0` section.

   `.changelog/.published.md` already holds the version's edited section,
   headed `## VERSION (Unreleased)`. List every numbered entry, and add any
   that ships but is missing from that section:

   ```sh
   make changelog VERSION="$VERSION"
   ```

   If the version has a release branch, run that in a checkout of the branch,
   because `main` may hold entries for the next minor. Keep the edited text.
   Don't replace it with that list. Then, like any fix, `main` first. Open a
   pull request with the `no-changelog-needed` label:

   - In `.changelog/.published.md`, change the version's heading to
     `## VERSION (Month D, YYYY)`, such as `## 0.1.0 (November 6, 2026)`. Use
     the date you plan to publish. If the release slips after the runs in
     step 3, keep that date. Changing it means running them again.
   - Add a section above it for later changes, headed exactly
     `## [Unreleased]`. `make docs` refuses a changelog without an Unreleased
     section. Don't name the next version yet: with `## 0.3.0 (Unreleased)`,
     for example, CI compares the provider with
     `internal/repocheck/testdata/registry-v0.2.0.txt`, the list of what 0.2.0
     registered. Add that list after the release, then name the next version.
   - Replace each `{{ entry ... }}` reference with its text, then remove the
     numbered entries that ship in this version. Keep any entry that the
     release branch doesn't have.
   - Check that the version's section has a `provider: Target API` line naming
     the current API contract. A test reads it once no numbered entry does.
   - Run `make changelog CHANGELOG_PUBLISH=1 > CHANGELOG.md` and `make docs`.
     Include the regenerated changelog and Registry release notes in the
     same pull request.
   - If the version has a release branch, backport the pull request to it with
     `git cherry-pick -x`, so both branches carry the same section and neither
     renders those entries again.
   - A new major also needs a migration in `docs/public-compatibility.md` for
     each BREAKING CHANGES line. Check the Registry upgrade guide before
     cutting the release. For each removal, confirm that the warning shipped
     at least one minor release and 90 days earlier.

3. **Rehearse on the commit you'll tag.** CI must be green. On Linux, or with
   GNU findutils and bash 4:

   ```sh
   make release-validate release-config-test
   ```

   `release-validate` builds an unsigned snapshot and checks its files.
   Run the [API deprecation checks](#check-api-deprecations-locally) on the
   same commit.

   Run `make testing-matrix` with Terraform 1.17.3 and commit the regenerated
   record, page and gap list. Run `make testing-matrix-check` to verify the page.
   Release CI also compares the record and page with a fresh acceptance run.

   Then run the kind and hardware release checks once, in this order.
   [Release testing](TESTING.md#release-checks) has their settings.

   1. Merge everything else that ships, including the dated changelog, the
      docs, the testing matrix and any CI change. From here until the tag
      exists, merge only the records in step 5. A change to any other file
      means doing both runs again.
   2. Check out that commit twice, once for each run. The two runs can overlap.
      Each needs its own `RELEASE_PROOF_DIR`.
   3. Run `make test-kind-release` against a kind stack running the API version
      `ci/real-api/api-version` names. It writes `kind.json` and
      `ci/real-api/record.json`. Set `KIND_RELEASE_STACKS` to spread it over
      several stacks.
   4. Run `make test-hardware-release` against a landscape running that same API
      version. It writes `hardware.json`, and its `rest` step writes
      `ci/real-api/hardware-record.json`. The hardware receipt requires a
      known `capacity_source`. After its pool growth and Node checks, `rest`
      upgrades that same cluster by one available cluster type version and
      verifies the binding, the original UID and node count, a Ready Node, and
      an empty plan. The provider's update timeout applies. A resumed run
      sweeps the interrupted upgrade's recorded cluster before retrying. The
      sweep starts the removal timeout when the API accepts DELETE.
      If the catalog read before cluster creation has no compatible adjacent
      pair, the receipt and release notes give the reason for the skip.
      For an organization reservation, opt in with
      `REAL_API_CAPACITY_SOURCE=org-machines` as described in
      [release testing](TESTING.md#release-checks). Keep the same source on
      resume. The upgrade from the previous release runs first, in a resumed
      run too. If it fails on a cluster the
      previous release created, nothing else runs. If the previous release
      can't create that cluster in three tries, each after the last one's
      servers are free again, the step is `not proven`: the
      other steps run, the upgrade is tried again at the end, and there's no
      `hardware.json` until it passes. After the upgrade, the steps that need
      all the servers run first. `storage` starts after the other cases in
      its pool have started, including the pipeline cases. The early deletes
      run in a separate pool after that work. Fetch the previous release's tag
      first, since the run compares the checkout with it. Every release runs
      every step. That's the required set, and it's all the release needs. To
      repeat the hardware tests on the other CLI versions too, run
      `make test-hardware-release EXTRA_CLI_TESTS=1` in the same proof
      directory. The results go into the same `hardware.json`, so commit the
      receipts after that. A failed extra test blocks the dispatch until
      `EXTRA_FAILURE_NOTES` records what it was.
      If `rest` or `upgrade-walkthroughs` fails only on file-store creation
      or deletion, the runner names the store and records a failed step.
      Scoped reads must confirm that its clusters and instance groups are gone,
      and the servers must be free before new release cases start. The other
      cases and early deletes can then run. The sweep still runs and records a
      failure, which blocks publication and overrides. After manual cleanup,
      resume from the failed step so it can produce fresh proof.
      `rest` passes on what the provider did. Its comparison of the fake with
      the landscape is a second result, `fake_drift`, and there's no
      `hardware.json` until both pass. To repeat only the comparison from the
      saved recording, on the same tree and in the same proof directory, run
      `make test-hardware-release JUDGE_FAKE_DRIFT=1 RUN_ID=rapi-hw-42` with the
      run ID printed in the log for the proof's current passing `rest` attempt.
      If the proof did not record a run ID, resume with `FROM=rest` before
      repeating the comparison. A change to the fake or
      to `ci/fake-drift-accepted.json` makes another tree, and that needs both
      runs again.
   5. Merge one pull request that contains only those two records, exactly as
      the runs wrote them. The receipts still cover the merged commit. The
      dispatcher refuses an edited record and any other difference from the
      tested tree.
   6. Run `make real-api-record-release-check` on the merged commit, then tag it.

   Every release runs `rest`, which writes a new hardware record. The previous
   release's record doesn't count once the code it covers has changed.

   The kind record leaves some resource kinds to hardware. If `rest` waits for
   hardware or is overridden, the hardware record is missing and this check
   fails, even when the dispatch accepts the wait. The dispatch runs the same
   check, so an override of `rest` can't release a version whose kind record
   lists `subnet-cidr`, `no-file-store` or `no-hosts` under `landscape_gaps`.

   The hardware gate reads Git from the working directory, ignoring `GIT_DIR` and `GIT_WORK_TREE`.
   `make real-api-stack` builds the kind stack. [Set up the stack](TESTING.md#set-up-the-stack)
   in TESTING.md has the steps and the access it needs.

   For v0.2.0, verify zero-to-one GPU worker growth with the reserved kind
   pipeline fixture. The fixture expects growth and a return to zero.
   [Release testing](TESTING.md#release-checks) covers the fixture.

   The kind and hardware release runners create and destroy a temporary
   `k0rdent_project` for the token-scope case. Set
   `ACC_REAL_TOKEN_SCOPE_PROJECT` to reuse an authorized project in the same
   region. If the hardware credential can't use a second project, set
   `REAL_API_SECOND_PROJECT_CHECKS=kind` for the hardware run. The release then
   takes the two checks that need one from `kind.json`, and its notes name
   them. The kind run must be of the same tree and API version.
   [Release testing](TESTING.md#release-checks) covers preflight and recovery
   after an interrupted run.

   CI runs the `upgrade` and `upgrade-tofu` jobs in
   [ci.yml](.github/workflows/ci.yml) against the fake. See
   [TESTING.md](TESTING.md) for the automated checks. To repeat the check
   manually, use the same previous release. State written by the
   previous release, installed from the registry, must plan empty under the
   candidate with the previous release's configuration. Build the candidate
   into a filesystem mirror, and write one CLI configuration for each source:

   ```sh
   PREVIOUS=0.1.0
   WORK="$(mktemp -d)"
   git archive "v$PREVIOUS" examples/walkthrough | tar -x -C "$WORK"
   PLATFORM="$(go env GOOS)_$(go env GOARCH)"
   for host in registry.terraform.io registry.opentofu.org; do
     go build -ldflags "-X main.version=$VERSION" -o "$WORK/mirror/$host/k0rdent/k0rdent/$VERSION/$PLATFORM/terraform-provider-k0rdent_v$VERSION" .
   done
   printf 'provider_installation {\n  direct {}\n}\n' > "$WORK/registry.tfrc"
   cat > "$WORK/candidate.tfrc" <<EOF
   provider_installation {
     filesystem_mirror {
       path    = "$WORK/mirror"
       include = ["registry.terraform.io/k0rdent/k0rdent", "registry.opentofu.org/k0rdent/k0rdent"]
     }
     direct {
       exclude = ["registry.terraform.io/k0rdent/k0rdent", "registry.opentofu.org/k0rdent/k0rdent"]
     }
   }
   EOF
   ```

   Then in each directory under `$WORK/examples/walkthrough`, with the
   variables [docs/guides/walkthrough-hardware.md](docs/guides/walkthrough-hardware.md)
   gives, against a deployment you can create test objects on or the fake from
   `make demo-up`:

   1. Pin the previous release: add `version = "<PREVIOUS>"`, such as
      `version = "0.1.0"`, under
      `source = "k0rdent/k0rdent"` in `main.tf`. Create its objects:

      ```sh
      TF_CLI_CONFIG_FILE="$WORK/registry.tfrc" terraform init
      TF_CLI_CONFIG_FILE="$WORK/registry.tfrc" terraform apply
      ```

   2. Change the pin to the candidate's version, keep the rest of the
      configuration, and plan:

      ```sh
      TF_CLI_CONFIG_FILE="$WORK/candidate.tfrc" terraform init -upgrade
      TF_CLI_CONFIG_FILE="$WORK/candidate.tfrc" terraform plan -detailed-exitcode
      ```

      Exit 0 means no changes. Exit 2 means the candidate would change
      something the previous release wrote. Read the plan. A change a fix in
      this version explains, such as an output that now lists more, goes in
      the upgrade notes (step 12). Don't tag a candidate with any other
      change.

   3. Destroy with the candidate. Then repeat steps 1 to 3 with `tofu` in a
      fresh copy of the directory.

4. **Tag the merged commit and push the tag.** `-s` signs the tag. `BRANCH`
   is the release branch for a candidate, the final version and its patches.
   It's `main` only for a version released straight from `main`, with no
   release branch.

   ```sh
   BRANCH=release-v0.1.x
   git fetch origin "$BRANCH"
   git tag -s "v$VERSION" -m "v$VERSION" "origin/$BRANCH"
   git push origin "v$VERSION"
   ```

   - The tag must be on that branch's first-parent history: a merge, or a
     commit made on it.
   - Pushing it starts nothing.
   - A pushed tag can't be deleted or moved. If it's wrong, cut the next
     version.

5. **Commit the proof, then dispatch from `main`.** The kind and hardware
   receipts go under `ci/real-api/release-proof/` in a signed commit whose
   only parent is the tag commit, on a branch other than `main`. TESTING.md
   says how the receipts are made. Set `KIND_PROOF_DIR` and
   `HARDWARE_PROOF_DIR` to the `RELEASE_PROOF_DIR` of each run in step 3, and
   copy each receipt unchanged. GitHub must verify the resulting signature
   with reason `valid`, and the release dispatcher must be both the commit's
   author and committer. Then find the run:

   ```sh
   git switch -c "release-proof-v$VERSION" "v$VERSION" && \
   mkdir -p ci/real-api/release-proof && \
   cp "$KIND_PROOF_DIR/kind.json" "$HARDWARE_PROOF_DIR/hardware.json" ci/real-api/release-proof/ && \
   git add ci/real-api/release-proof/kind.json ci/real-api/release-proof/hardware.json && \
   git commit -S -m "Release proof for v$VERSION" && \
   git push origin "release-proof-v$VERSION" && \
   gh workflow run release-dispatch.yml --ref main \
     -f tag="v$VERSION" -f proof_commit="$(git rev-parse HEAD)"
   gh run list --workflow release-dispatch.yml --limit 1
   ```

   For a new major only, add `-f allow_major=true` once the questions the
   check prints are answered.

6. **Approve.** "Validate release tag" runs first. Full CI, the unsigned build
   and its checks, and the recovery cases follow. Once they all pass, "Sign
   verified provider artifacts" waits for approval. A required reviewer who
   didn't dispatch the run approves it under "Review deployments".

7. **Download the published release:**

   ```sh
   gh release download "v$VERSION" -D "release-v$VERSION"
   ```

   The job publishes it only after checking the draft holds exactly the files
   it built and validated. It holds:

   - five archives: `terraform-provider-k0rdent_VERSION_{darwin,linux}_{amd64,arm64}.zip`
     and `..._windows_amd64.zip`
   - an SBOM per archive, `<archive>.sbom.json`, each with a `.sig`
   - `terraform-provider-k0rdent_VERSION_manifest.json`
   - `terraform-provider-k0rdent_VERSION_SHA256SUMS`, covering all of the
     above, and its signature `..._SHA256SUMS.sig`

8. **Verify it as a user would.** Import the public key, then check the
   signature and every file's checksum:

   ```sh
   gpg --import docs/signing-key.asc
   cd "release-v$VERSION"
   gpg --verify "terraform-provider-k0rdent_${VERSION}_SHA256SUMS.sig" "terraform-provider-k0rdent_${VERSION}_SHA256SUMS"
   sha256sum --check "terraform-provider-k0rdent_${VERSION}_SHA256SUMS"
   ```

   Check the primary key fingerprint gpg prints is the one in `SECURITY.md`. To rerun the full
   check from the repository root:

   ```sh
   commit="$(git rev-parse --verify "refs/tags/v$VERSION^{commit}")" &&
   TAG_COMMIT="$commit" EXPECTED_VERSION="$VERSION" GPG_KEY_FINGERPRINT="<fingerprint>" go run ./internal/tools/release artifacts "release-v$VERSION"
   ```

   Then check GitHub's attestation. It exits 1 with "No attestations for
   tag" if the release isn't immutable:

   ```sh
   gh release verify "v$VERSION" -R k0rdent/terraform-provider-k0rdent
   ```

9. **Check the registries took it.** Each lists its versions:

   ```sh
   curl -s https://registry.terraform.io/v1/providers/k0rdent/k0rdent/versions | jq -r '.versions[].version'
   curl -s https://registry.opentofu.org/v1/providers/k0rdent/k0rdent/versions | jq -r '.versions[].version'
   ```

   registry.terraform.io learns of a release from the repository webhook
   whose URL starts `https://registry.terraform.io/`. If the version is
   missing there, read that webhook's recent deliveries. A `release` delivery
   the registry answered with "Ignored draft release event" means the release
   was marked pre-release or still a draft. Reading deliveries needs the
   `admin:repo_hook` scope (`gh auth refresh -s admin:repo_hook`). Delivery ids
   are above 2^53, where a float64 no longer holds every integer, so as a
   precaution the second command prints the list with Python, not `--jq`:

   ```sh
   HOOK="$(gh api $R/hooks --jq '.[] | select(.config.url | startswith("https://registry.terraform.io/")) | .id')"
   gh api "$R/hooks/$HOOK/deliveries?per_page=20" | python3 -c 'import json, sys; [print(d["id"], d["delivered_at"], d["event"], d["action"], d["status_code"]) for d in json.load(sys.stdin)]'
   gh api "$R/hooks/$HOOK/deliveries/<id>" --jq '.response.payload'
   ```

   registry.opentofu.org lags behind its own repository. For `v0.1.0-rc.2`
   the repository had the version 1 minute after the publish and the API
   listed it 21 minutes after, because its CDN caches the versions list
   (`max-age=14400`, so up to four hours). `curl -sI` on the versions URL
   skips that cache: a `content-length` there larger than a plain GET's means
   the version is in and only the cache is behind.

10. **Check it installs.** Once both registries list the version, put
    Terraform and OpenTofu on PATH and run the following from the checkout.
    Set `VERSION` to the exact release or candidate without a leading `v`.

    ```sh
    go run ./internal/tools/release registry-install "$VERSION"
    ```

    Save both PASS lines with the release checks. Each CLI runs `init` in
    a fresh directory with direct installation and checks the lock file
    against its own registry and the requested version. Never replace a
    published file. See
    [docs/guides/distribution.md](docs/guides/distribution.md) and
    [docs/guides/install.md](docs/guides/install.md).

11. **Check the published documentation.** Select the exact provider tag at
    [Terraform Registry](https://registry.terraform.io/providers/k0rdent/k0rdent/)
    and [OpenTofu Registry](https://search.opentofu.org/provider/k0rdent/k0rdent/).
    On each site, open the overview, the release notes and the upgrade guide
    for the tag. Check the sidebar groups, example code blocks and links to
    resources and guides. Record both versioned page URLs with the release
    checks. If the tag has yet to appear, wait for indexing and check again.

12. **Write the release notes** in the GitHub release's body. The job
    publishes it empty, or with the reasons for any hardware check that was
    overridden and any extra hardware test that failed. Editing the notes replaces the whole body, so start from the
    current one and keep those reasons:

    ```sh
    gh release view "v$VERSION" --json body --jq .body > notes.md
    ```

    Say:

    - the k0rdent API version it was tested against, such as "the k0rdent API
      v1.3.0-rc.4"
    - the exact pin that installs it: `version = "0.1.0-rc.2"`
    - upgrade notes: what changes for state or configuration written by the
      previous release, or that nothing does
    - known issues, each with its workaround
    - each hardware check the dispatch accepted as waiting for hardware. The
      job doesn't add those

    Pass `--latest`, or the edit makes this release Latest. Work it out as
    the job does: true only for a final version at least as new as every
    published final one.

    ```sh
    LATEST=false
    if [[ "$VERSION" != *-* ]]; then
      PUBLISHED="$(gh api --paginate "$R/releases?per_page=100" --jq '.[] | select((.draft or .prerelease) | not) | .tag_name')"
      NEWEST="$(printf '%s\n' "$PUBLISHED" "v$VERSION" | grep -v -e '-' | sort -V | tail -n 1)"
      if [[ "$NEWEST" == "v$VERSION" ]]; then LATEST=true; fi
    fi
    gh release edit "v$VERSION" --notes-file notes.md --latest="$LATEST"
    ```

The release is built with the Go version in `.go-release-version`. To change
it, change that file. `make vulncheck` scans under both CI's Go and that one.
`make vulncheck-binary` builds with that Go too. The secret-free validation job
scans its builds and passes their SHA-256 hashes to the signing job. Before
publication, `scripts/check-release-binaries.sh` compares every goreleaser
binary with that manifest. A missing, extra or changed binary stops the release.

## If something fails

The workflow names each failure in its error title.

| Title | Cause | Fix |
| --- | --- | --- |
| Release tag is not a commit of a release branch | The tag is on the own history of neither `main` nor its version's release branch: on another branch, or on a branch merged into one of them, usually because it was made before the merge | Don't move the tag. Tag a commit on one of them, such as a pull request's squash merge, as the next version |
| Release branch is not protected | The release branch lacks one of the rules the dispatch checks, its pull requests need no approval, or it doesn't require `CI` | Fix the release-branch ruleset, then dispatch again |
| Release branch doesn't start from main | The branch was cut from a commit that isn't on `main`'s own history | Cut a new release branch for the next version from `main` |
| Release branch has an unreviewed commit | A commit was pushed to the release branch rather than merged through a pull request, or its pull request has no approval from someone other than its author | Don't move the tag. Revert it through a pull request and tag the next version |
| Dispatcher must run from main | The dispatch used another `--ref` | Dispatch with `--ref main` |
| Invalid release tag | Not a valid version | Use `vMAJOR.MINOR.PATCH` or a prerelease |
| Required release secret is not set | One of the three GPG secrets is empty. Nothing was signed | Set it, then dispatch again |
| Unsupported signing key algorithm | The key isn't RSA or DSA | Make an RSA key, replace all three secrets, dispatch again |
| Major version release is gated | A new major needs `allow_major` | See step 5 |
