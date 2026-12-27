# Testing

The CI job names show what each check measures. `quality:` covers code and
documentation, `verify:` covers behavior against the specification, and
`health:` covers how the repository and release are maintained. The required
`CI` check reports the combined result.

How to run each test, and what a pass does and doesn't prove. Run every
`make` from the repository root.

## Test commands

The target name identifies the test environment and the operation. The existing
`make testacc` and `make sweep` commands still work.

| Target or check | Where | What it proves | Minutes | Credentials | When |
| --- | --- | --- | --- | --- | --- |
| `make check` | Local and CI | Formatting, lint, provider checks and repository gates pass | Varies by local caches | No platform credential | Every PR |
| `make test-unit` | Local and CI | Unit tests pass with the race detector | 4.1 in CI | No platform credential | Every PR |
| `make test-fake-lifecycle` | Loopback fake API | Resource lifecycles and the testing matrix agree | 10.9 to 16.2 per CLI in CI | No platform credential | Every PR on all five CLIs |
| `make test-fake-plan-quality` | Loopback fake API | No refresh-only changes and unknown values stay inside the budget | 1.4 to 1.6 per CLI in CI | No platform credential | Every PR |
| `make test-fake-walkthrough`, `make test-fake-walkthrough-api`, `make test-fake-configuration` | Loopback fake API | Terraform and API examples, authentication and error paths work | 1.7 for the combined CI job | No platform credential | Every PR |
| `make public-text-check`, `make comment-ratchet`, SonarQube | Local and CI | User-facing text and code quality stay within their limits | 0.6 for public text and 4.1 for SonarQube in CI | No platform credential | Every PR |
| `make demo`, `make test-fake-drift` | Loopback fake API | The examples work and applied resources stay drift-free | Varies by CLI | No platform credential | Nightly |
| `make test-fake-pipeline` | Loopback fake API | Retries, interruption and recovery work, including injected failures | Included in fake acceptance | No platform credential | Every PR |
| `make test-fake-upgrade` | Loopback fake API | Prior published state plans without unexpected actions | 1.1 to 1.6 per CLI in CI | No platform credential | Every PR |
| `make test-kind-stack` | Local kind | The pinned API is available in mock mode | 6 on a cold stack, 1 on a warm stack | Package-read credentials to pull private images | Release candidate setup |
| `make test-kind-release` | Local kind | API parity, empty upgrade plans and pipeline recovery | Whole-run time pending. One prior-state upgrade took 2.2 on Terraform 1.15.5 | Local stack credentials | Release candidate |
| `make test-hardware-release` | Confirmed landscape | Pipeline, upgrades and lifecycle across the ordered hardware tiers | Historical minimum 3,168 total | Service-account credentials and explicit host confirmation | Before release |

CI timings are wall time for one passing run. Local times vary with caches,
image availability and landscape capacity.

Runs on a previous release measured about 10.6 hours of Tier 1, 7.7 hours
of Tier 2, and 34.5 hours of Tier 3. The estimates cover the previously
timed pipeline, upgrade and smoke cases. Add storage, the remaining cases,
capacity waits and the sweep.

## Release checks

Set `RELEASE_CLI_DIR` to a directory with each pinned binary installed below
`terraform_<version>/terraform` or `tofu_<version>/tofu`. Use the versions
in the CI workflow. Set `RELEASE_PROOF_DIR` to a private directory for the
results and receipts.

For both kind and hardware, set `ACC_REAL_TOKEN_SCOPE_PROJECT` to a second
project in the same region that the test credential can read. The create-token
scope test checks that a matching token cannot claim a resource in that project.

- After setting up kind, source its environment file. Set
  `ACC_REAL_CLUSTER_TYPE` and `ACC_REAL_WORKER_POOL` for the local pipeline.
  Set `REAL_API_OTHER_PROJECT` to the same second project as
  `ACC_REAL_TOKEN_SCOPE_PROJECT` so the inventory check accepts that fixture.
  Keep the project credentials from the kind environment. The kind pipeline
  uses the local organization credential for the cross-project check so that
  it can read the second project's inventory.
  `make test-kind-release` checks the API, prior-release state and the pipeline
  on each pinned CLI. The pipeline must exercise every workflow in the index.
  The release runner seeds an isolated catalog of synthetic hosts in the
  same local mock stack for failed-create recovery and scaling a pool back
  to zero. The run writes the catalog's manifest and log under
  `RELEASE_PROOF_DIR`. If the stack still holds fixture objects, retry their
  cleanup with `go run ./internal/tools/release kind-pipeline-fixture cleanup MANIFEST`.
- Configure the hardware API credential and confirm the endpoint using
  `REAL_API_CONFIRM`. Set the read-only Prometheus query endpoint, project
  organization and capacity pools with `REAL_API_PROMETHEUS_URL`,
  `REAL_API_ORGANIZATION_ID` and `REAL_API_CAPACITY_POOLS`. Use values such
  as `provider/machine_type=3` for the pools and set
  `REAL_API_KUBE_CONTEXT` to the corresponding platform's observation context.
  The preflight needs `curl` for the read-only capacity query.
  Set `ACC_REAL_PIPELINE_NODE_POOL` to the requested worker counts for the
  pipeline's cluster type, for example `{"workers":{"node_count":1}}` for a
  one-node minimum. The tests run serially. The release defaults are two
  hours to create and two hours to wait for a cluster to settle.
  `make test-hardware-release` checks quota and
  free capacity, then runs the pinned Terraform upgrade and pipeline, smokes
  the other CLIs, and exercises their pipelines, storage and the remaining
  landscape checks. It sweeps on success and after a failed step. The
  full walkthrough needs room for its cluster and instance group together.
  Under a three-node budget, a type with one control-plane node and an
  empty worker pool for the cluster can leave two nodes for the group.
- The hardware results journal records the outcome and tier for each step.
  Set `FROM` to the failed step to resume with the same Git tree and landscape.
  For a step on another CLI, qualify it as `smoke:tofu/1.13.11` or
  `pipeline:terraform/1.17.2`. The journal names measured Tier 3 hardware
  failures and the checks waiting to be rerun. Tiers 1 and 2 and the final
  sweep must pass on hardware. A provider failure blocks release.

To supply the release dispatcher with proof, add the two generated receipts
under `ci/real-api/release-proof/` in a signed commit whose only parent is
the tagged release commit. Keep that proof commit on a separate branch. Pass
its hash as `proof_commit` to **Dispatch signed provider release**. The
dispatcher checks the proof signature and compares the receipt trees with
the tagged tree. It verifies the required CLI versions and steps before
building release artifacts.

When a Tier 3 check is waiting for hardware, rerun it after capacity returns.
If the release needs to go ahead first, the release operator can set
`accept_tier_3_hardware_wait` in the dispatch. The dispatcher still requires
passing kind proof for all five CLIs on the tagged tree.

## Set up

You need make, Go 1.26.12 or later, Python 3, and Terraform or OpenTofu. On
macOS:

```sh
brew install make go python hashicorp/tap/terraform
```

Then install the pinned linter, put Go's bin directory on `PATH`, and check
the machine:

```sh
make lint-install
export PATH="$(go env GOPATH)/bin:$PATH"
make doctor
```

- `make lint-install` builds the golangci-lint version `make check` expects.
  Any other version can fail lint for reasons that aren't the code's.
- `make doctor` checks every local prerequisite and says how to install what's
  missing.

## Local tests

CI also runs `make docs-check`, `make docs-hcl-check`, `make doc-commands`,
`make client-check`,
`make changelog-check`, `make shellcheck` and each script's own test.
[`.github/workflows/ci.yml`](.github/workflows/ci.yml) lists them all.
`make help` says what each target does.

None of these prove the real API behaves like the fake.
[`make real-api-check`](#make-real-api-check) and the other live tests do.

### `make check`

- Includes the state guard: `TestStateSchemaSnapshots` fails when a
  resource's stored state changes shape with no migration, and says what to
  add. The shapes are in `internal/provider/testdata/state-schemas`.
- With `terraform` on `PATH`, it also has the real CLI upgrade an old state
  and plan a `moved` block.

### Terraform provider lint

`make provider-lint` runs the pinned tfproviderlint analyzer over the Go
module. CI uses the same command. It reports the native total and fails on
findings beyond these reviewed locations.

- AT004 matches seven diagnostic or schema strings in `apierr.go`,
  `cluster_create_timeout.go`, `cluster_upgrade.go`, `provider.go`,
  `resource_instance_group.go`, and twice in `resource_project.go`. Their
  prose mentions a provider and contains no HCL provider block.
- AT004 in `plan_fake_test.go` sees the provider block in the standalone CLI
  fixture. That fixture intentionally tests explicit provider settings.
- R009 in `busy_conflict.go` and `transport.go` guards code-owned operation
  names and generated API routes. The calls use static identifiers.
- R009 in the fake API guards one illegal cluster transition in `main.go`,
  random fixture generation in `projects.go`, `serviceaccounts.go` and twice
  in `webhooks.go`, and fixture failures in `churn_test.go` and
  `run_guard_test.go`.

The check requires an exact match for the rule, source location and line.
When an exception moves or changes, check the finding before updating it.

### Terraform example lint

`make examples-lint` runs pinned TFLint over every directory in
`examples/`. CI uses the same command and prints the native finding count.

- Registry documentation snippets are inputs to the documentation generator.
  They inherit the CLI and provider version choices of the configuration
  that uses them. The standalone walkthrough and demo roots declare the
  CLI version needed by their language features.
- The examples use the provider built from this checkout when run by the
  corresponding Make target or walkthrough. The registry examples refer
  to the configuration's chosen provider versions.
- The standard module file layout is for distributed, reusable modules.
  These directories are standalone demonstrations or generator inputs.
- The read-only walkthrough asks readers to inspect data sources in state.
  The full walkthrough has reads whose lifecycle postconditions verify
  that the example ran correctly. Specific standalone query and provider
  alias demonstrations are also reviewed exceptions.

The unused-declaration rule still applies to new declarations. The gate
matches each reviewed unused declaration by file and diagnostic.

### `make testacc`

Real Terraform against the fake, one lifecycle per resource. Each case checks
its resources are gone after the destroy. CI runs the same acceptance suite.

`make testacc-hcl` also checks the HCL the tests write for Terraform. The first
Terraform entry in the CI matrix uses this target. It checks authored fixtures
after the suite runs, including configurations assembled dynamically in Go.
Terraform Plugin Testing appends its own import blocks, which the target
identifies separately.

- Tests run side by side against one fake, `TESTACC_PARALLEL` at a time, 8
  by default. The serial ones run first, one at a time. Lint fails a new test
  that doesn't call `t.Parallel()`, unless it calls `t.Setenv`, which Go
  keeps serial, or carries `//nolint:paralleltest // <why>`.
- Runs under `terraform`, then checks the [testing matrix](#the-testing-matrix).
  `make testacc TF_BIN=tofu` runs it under OpenTofu, without the matrix
  check, and CI runs both.
- `make testacc RUN=TestAccImport_TenManagedResources` runs only the tests the regexp matches.
  It doesn't record or check the matrix, so the last whole run's record
  stays.
- Under OpenTofu, a test that needs something only Terraform has skips and
  says why. `skipUnderOpenTofu` in `internal/acceptance/cli_test.go` holds
  the reasons:

| Skipped under OpenTofu | Why |
| --- | --- |
| The cancel and power action tests, and the three that cancel a cluster with the action | OpenTofu has no actions or `apply -invoke` |
| `TestAccQuery_GeneratesConfigThatPlansClean` | OpenTofu has no `query` command or list resources |
| `TestAccKubeconfig_EphemeralKubeconfigInTheSameRun` | OpenTofu checks an ephemeral resource's postconditions at plan, before it opens |
| `TestAccKubeconfig_EphemeralKubeconfigDependsOnDoesNotDeferTheOpen` | It records a Terraform behaviour that OpenTofu doesn't share |

- `TestAccImport_TenManagedResources` for `k0rdent_file_store` expects OpenTofu's error at the
  generated-configuration step. OpenTofu 1.12 and 1.13 write a map key like
  `10.0.0.31` without quotes, then can't read it back. The step fails once
  OpenTofu fixes that.

#### Terraform and OpenTofu versions in CI

CI runs the acceptance suite under the two newest releases of Terraform and
of OpenTofu: for each, the newest patch of the newest minor, and the newest
patch of the minor before it. HashiCorp fixes only those two Terraform
minors. The Terraform matrix also pins 1.15.5 for a large deployment. The
`testacc` job's matrix in `.github/workflows/ci.yml` holds the two current
Terraform releases and that pinned line, and the `testacc-opentofu` job's
matrix holds the OpenTofu pair. Every other job runs the newest release.

The Terraform 1.15.5 job also reports changes to the documented managed fields
exercised by passing SDK attribute assertions. The record contains resource
types and top-level field names. To reproduce it locally, run
`make testacc TESTACC_ATTRIBUTE_RECORD=1` with Terraform 1.15.5, then run
`go run ./internal/tools/attributeproof`. The check compares observed fields
with `ci/tested-resource-attributes.tsv`. Review and update that file when an
intentional schema or test change changes the set.

- When either project ships a new patch or minor, the nightly's
  `make cli-releases-check` fails, and the nightly-failing issue says so.
  Move that CLI's pins in `.github/workflows/` in one pull request: the
  matrix to the two releases the check names, every other job to the newer
  one. For example, Terraform 1.18.0 moves the matrix from 1.16 and 1.17 to
  1.17's newest patch and 1.18.0.
- A new minor also changes the versions in `docs/support-matrix.md` and
  `templates/guides/getting-started.md.tmpl`.
- `make workflow-actions-test` holds the newest two entries to adjacent
  minors, permits one older pinned Terraform line, and refuses any additional
  version. It also requires a matrix check name that shows its version and a
  job outside the matrix to use the newest release.

### The testing matrix

[docs/testing-matrix.md](docs/testing-matrix.md) names, for every attribute
of every resource, the acceptance tests that import it and change it. No
test declares what it covers. `make testacc` runs the suite with a recorder
around the provider, which writes down what each test made the provider do,
then checks the page against that record. The page is terraform's run: under
OpenTofu, the tests it can't run skip, so `make testacc TF_BIN=tofu` doesn't
check it. The page and the check depend only on the commit, so a release tag
changes neither.

- A gap is a cell no test covers yet. The page shows it as gap, and each one
  is a line in `internal/repocheck/testdata/testing-matrix-gaps.txt`. A cell
  with no test and no line fails the check, and so does a line for a cell a
  test now covers. Drop the line in the same change as the test.
- A change to an attribute that only sometimes replaces, such as
  `ssh_access`, counts for its update cell whether the plan updates it in
  place or replaces the resource. The page says which it saw.
- A test that runs a built provider binary has to add `matrixTestEnv(t)` to
  the command's environment, or the check fails.

Upgrades aren't on the page and the check doesn't gate them.
[`make upgrade-test`](#make-upgrade-test) is what gates upgrades.

When the check says the page isn't current, regenerate it and commit it:

```sh
make testing-matrix
```

After a change to the gap list alone, `make testing-matrix-page` rewrites
the page from the last run's record in `.testing-matrix/`, without the suite.
Both refuse a record from a run that failed, ran only some tests or stopped
early, or one where a test skipped, which the check names. A test here skips
only through `skipTest`, which notes the skip in the record.

### `make demo`

Builds the provider, starts the fake, then applies, re-plans, scales, imports
and destroys.

- The fake answers like the API does, not with what it was sent: it pins an
  unversioned cluster type, returns relative paths, adds node pools and drops
  an empty tag map. So a clean re-plan is a real result.
- Each of those behaviours is described in
  `docs/design/fake-api-behavior.md`.

| Command | What it does |
| --- | --- |
| `make demo-up` | Leaves the fake running for hand edits |
| `make demo-env` | Prints the exports a new shell needs |
| `make demo-down` | Stops the fake |
| `make demo-session` | Use instead of `demo-up` in a runner that stops background processes after each command |

Set a different `DEMO_RUN_DIR` for each demo you run at the same time.

### `make plan-fake`

`TestAccProviderConfig_ConfiguredScopeAndCredentials` reads a build's schema through the CLI and holds it to the
provider's promises: every provider attribute optional and not sensitive, no
credential or organization, and every name derived from the one name
constant. Then it checks the error for a missing credential and a bad secret,
that a rejected token request isn't retried, and what the fake refuses.
Creates no resources. As with `make walkthrough-test`, `make testacc` leaves
it out.

### `make drift`

Applies every resource, then plans, refreshes and plans twice more. Any
planned change fails the run.

- A refresh also has to leave state unchanged. `refreshMayMove` in
  `internal/acceptance/perpetual_diff_test.go` names the attribute allowed
  to move.
- Objects with `fake-churns` in their id change on every read, in the fields
  the platform moves. `internal/tools/fakeapi/churn.go` has the rules.
- `TestPerpetualDiffCoversEveryResource` fails when a resource has no case.

### `make plan-quality` and the unknown budget

`TestAccPlan_Quality` applies every directory in `examples/walkthrough`
against the fake, except `nodes/`, which needs real hardware. As with
`make walkthrough-test`, `make testacc` leaves it out.

- After each apply and change, `terraform plan -refresh-only` must report no
  drift and no change.
- Every value the first plan shows as unknown is counted and held to
  `ci/unknown-budget.json`. The run fails when a count goes up or down, or a
  new path goes unknown.
- Renaming the cluster or changing one security-group rule port in either
  full walkthrough must plan one update in place with zero unknown values
  in resources, data sources, or root outputs.

**Updating the budget**, after a change that makes a value known at plan or
leaves a new one unknown:

```sh
make unknown-budget-update
git diff ci/unknown-budget.json
```

Give every new path a reason, since an empty one fails. Run
`make plan-quality`, then commit the file. If a count goes up, say why in the
pull request.

### `make walkthrough-test` and `make walkthrough-api-test`

Follow [docs/walkthrough-hardware.md](docs/walkthrough-hardware.md) and
[docs/walkthrough-api.md](docs/walkthrough-api.md) against the fake. A page
that no longer matches its directories or commands fails here.

- `TestAccWalkthrough_ApplyAndDestroy` sources `setup.sh` as a reader does and applies
  `look/`. Then it copies each other directory, fills in only its
  `terraform.tfvars`, applies, plans again and destroys. `nodes/` is only
  validated. `network/` runs again through `walkthrough.sh`, and `full/` runs
  as shipped and with every switch on.
  The fake and real-API runs share the inputs a reader gets from `look/`.
  They choose the first region with a cluster type and prefer a project in
  that region. The full example prefers a type other than `cpu-general`,
  whose nodes have no interface for the security group the example attaches.
  A `terraform.tfvars` file must have a value for every required blank and
  a switch for every named build override. The all-on run enables every
  switch before applying explicit overrides. A run restricted to selected
  switches leaves unnamed switches off. A directory without that file needs
  no input file. The cluster's own API server is required by `nodes/`, so
  it stays out of the directory loop that applies against the fake.
- `TestAccWalkthrough_PublicAPIRequests` runs the page's `sh` blocks in bash and zsh, in
  the page's order and with a cancel in place of step 5. curl is wrapped, and
  no run may hand it the client secret or the token as an argument.
- Each make target sets `AGAINST_FAKE=1`, which `make testacc` leaves unset,
  so each runs in its own CI job.

### `make testacc-pipeline`

The pipeline group exercises unattended Terraform workflows. The HTTP state
scenarios start in fresh working directories, lock state and apply saved
plans. A failed or interrupted run recovers by planning and applying again,
without `untaint`, `import`, `force-unlock` or `-replace`. The tests check
that a cluster keeps its UID across runs and that retries don't duplicate a
platform change.

`make testacc` runs the ordinary pipeline cases with the rest of the suite,
so every pull request checks them on all Terraform and OpenTofu versions in
the CI matrix. `make testacc-pipeline` selects those cases. The default API
is local, and the HTTP backend runs in process on loopback with basic auth.

| Workflow step | Acceptance test |
| --- | --- |
| Run init, create from a saved plan, adopt without a platform write, then apply a saved destroy plan | `TestAccPipeline_AdoptBeforeDestroy` |
| Pull the same HTTP state in a fresh working directory after reclaiming the dead runner's lock | `TestAccPipeline_RecoverAfterRunnerLoss` |
| Set the token before the initial apply, reuse it on recovery, and keep it out of the saved plan and state | `TestAccPipeline_RecoverAfterRunnerLoss` |
| Keep the untainted cluster in state when the active-state postcondition fails after a create timeout | `TestAccPipeline_RetryWhileCreating` |
| Retry while the cluster is still creating. The plan waits on an update and the apply keeps the UID | `TestAccPipeline_RetryWhileCreating` |
| Retry after the cluster is active and get an empty plan for the same UID | `TestAccPipeline_RetryAfterCreationSettles` |
| Lose the runner after the create is accepted. Recover with the original token and record the same UID without a second accepted create | `TestAccPipeline_RecoverAfterRunnerLoss` |
| Refuse adoption with a missing or different token and tell the operator how to proceed | `TestAccPipeline_RefuseAMissingOrWrongToken` |
| Keep token recovery scoped to the configured cluster ID, project and region | `TestAccPipeline_CreateTokenChecksProjectAndRegion` |
| Leave a cluster that reused the old name alone | `TestAccPipeline_LeaveAReusedNameAlone` |
| Apply a saved destroy after the name is reused, clear state and leave the replacement alone | `TestAccPipeline_SavedDestroyLeavesAReusedName` |
| Destroy the recorded cluster when its configured version would be refused on upgrade | `TestAccPipeline_DeleteWithARefusedVersion` |
| Skip destroy when adopt-only finds no cluster | `TestAccPipeline_SkipDestroyWhenNoClusterExists` |
| Adopt and destroy a cluster that is still creating | `TestAccPipeline_DeleteWhileCreating` |
| Adopt and destroy a failed cluster, or retry with identical inputs before adopting and destroying the replacement | `TestAccPipeline_CreateFails` |
| Move a singleton cluster to a keyed address without replacement or a platform write | `TestAccPipeline_MoveToTheKeyedAddress` |
| Refuse a second HTTP state's create on an occupied ID and leave the first state and cluster unchanged | `TestAccPipeline_TakenIDSecondState` |
| Set and clear ordinary tags through saved plans, preserve the create token and UID, and get an empty re-plan after each change | `TestAccPipeline_TagChangesKeepTheCreateToken` |
| Scale an empty GPU pool through saved plans without changing the CPU pool or cluster UID. On affected API versions, require the plan warning and pre-write apply refusal. The disposable kind fixture records the separate platform probe under platform ask 22. | `TestAccPipeline_ScalesAnEmptyPoolUpAndBackToZero` |
| Finish a saved rename and scale update after runner loss without resending the accepted rename | `TestAccPipeline_KilledUpdate` |
| Replay the same saved apply when a DELETE or PATCH did not reach the platform | `TestAccPipeline_UnansweredWrite` |
| Set the configured token on an existing cluster, then adopt the same UID from fresh state | `TestAccPipeline_TokenToAnOlderCluster` |
| Upgrade state written by the previous release, scale and set its create token, then adopt and destroy the same UID from a fresh HTTP backend | `TestAccPipeline_UpgradeFromPreviousRelease` |

With Terraform on Unix, `make testacc` also runs
`TestAccInstanceGroup_RecoversAnInterruptedReplacement` against the local fake.
It holds the replacement create until after the apply exits, then checks that
the retry plan shows the import command and that importing keeps the new UID.

- The repository check requires a named pipeline acceptance test for each
  step and a row for every pipeline acceptance test.
- The previous-release workflow runs in the separate upgrade stage under
  [`make upgrade-test`](#make-upgrade-test) or
  [`make upgrade-test-real`](#make-upgrade-test-real).
- The kind and hardware release runners check the indexed pipeline cases
  against the API. Some cases need reservations. The scale case uses the
  configured worker pool and scales down when reservations are available.
  See [`make testacc-real`](#make-testacc-real) for setup.
- The real token scope case checks that a different ID or project cannot adopt
  the cluster and that a regional cluster type mismatch fails at plan. Its
  project check needs a second authorized project in the same region.
- The two real failed-create cases use a separate capacity blocker with the
  same cluster type and node pools. `ACC_REAL_PIPELINE_NODE_POOL` can override
  the catalog pool minima. `ACC_REAL_PIPELINE_FAILED_CREATE_POOL` takes a pool
  map such as `{"worker":{"node_count":8}}` and runs only adopt and destroy.
  Don't explicitly enable `ACC_REAL_PIPELINE_FAILED_CREATE_BLOCKER` with that
  override. Setting the blocker to `0` without the override keeps both cases
  and requires the first create to fail and its identical retry to succeed.

### `make upgrade-test`

`TestAccPipeline_UpgradeFromPreviousRelease` applies each case with the previous
release, then plans it with this build. Only `make upgrade-test` runs it,
under each CLI in `UPGRADE_CLIS`, `terraform tofu` by default. It needs the
network and the release tags, so `make testacc` stays offline and leaves it
off.

- The previous release is the newest one `CHANGELOG.md` dates that both
  registries serve. Only the newest may be missing from them, since the
  release pull request dates it before it's published.
- It's downloaded once, with three tries, into a filesystem mirror every
  case installs from, with this tree's build beside it.
- The cases are each resource's acceptance configuration and every
  directory of the previous release's `examples/walkthrough` from its tag,
  but `nodes/`, plus `full-everything`, `full/` with every build switch on.
  The walkthrough runs one directory at a time, with the values a reader
  picks from `look/`, and with the commands the removed script ran: the
  previous release applies and plans, then this build runs `show -json` on
  the old state, plans and destroys. Four of them sign in.
- A case fails on a planned change, a changed output, a data source read
  left to apply, drift it doesn't list, and old state `show -json` under
  this build can't read: a schema version or an attribute this build
  doesn't have. The acceptance configurations also plan without a refresh,
  under both releases. Drift the previous release sees on its own state is
  the platform's, and isn't counted.
- Every resource type the previous release registers has to reach some
  case's state, or be in `notUpgraded` with a reason for that landscape.
- A walkthrough case is destroyed with whichever release last installed, so
  the previous release destroys what this build can't plan.
- `PREVIOUS=0.1.0-rc.2` upgrades from that release instead, which both
  registries still have to serve. Accepted findings from other releases
  aren't read, so read such a run, don't gate on it.
- `DIRS="look cluster"` runs only those walkthrough directories, without the
  acceptance configurations, and skips the coverage check.
  `UPGRADE_KEEP=1` keeps each case's working directory and says where.
- In `make upgrade-test-real`, each command that signs in waits
  `UPGRADE_PACE` seconds first.

**Accepting a change**, when it's meant and the upgrade notes say so:
drift goes in the case's `drift`, by address. A planned change, a
`show -json` failure or a plan that fails goes in its `accept`, as an
`accepted` with the release it's from and a reason. Each has to happen, and
an entry from any other release fails, so once a new release ships its
entries go.

### `make upgrade-test-real`

The same run against an endpoint that already exists, instead of the fake,
with the walkthrough's directories alone. The endpoint's host picks the
landscape:

- On this machine, the kind stack [`make real-api-stack`](#make-real-api-stack)
  builds. Source the env file it writes and run:

  ```sh
  . .live/real-api-kind.env
  make upgrade-test-real
  ```

  The run starts with the stack check `make real-api-check` makes first,
  which vets the stack's API version and refuses one holding what an
  earlier run left.
  `REAL_API_FRESH=1 make real-api-stack` rebuilds it clean. The walkthroughs
  run as the organization's service account, since `cluster-own-project`
  needs `organizations-admin`. A kind stack answers a subnet's CIDR without
  allocating it from a pool, so `full/`'s check that each subnet is inside
  its pool is dropped, and `instance_group`, `file_store` and `vpc_peering`
  go off, since the stack has no host and no storage service. Polls run at
  200ms, as against the fake.

- Elsewhere, a landscape with hardware. It refuses to start unless
  `UPGRADE_REAL_CONFIRM` names the endpoint's host, and unless the endpoint
  is https:

  ```sh
  set -a; . ./hardware.env; set +a
  UPGRADE_REAL_CONFIRM=api.example.com make upgrade-test-real
  ```

  The env file is the one `make real-api-check-hardware` reads, and
  [`make real-api-check-hardware`](#make-real-api-check-hardware) documents
  its variables. The run holds at most three servers, since it runs one
  directory at a time and destroys each before the next starts: one cluster
  with its workers and one host. `cluster-own-project` is left out, since
  its project needs `organizations-admin`, which the landscape's service
  account doesn't carry, and `full/`'s `webhook` and `own_project` switches
  go off, for the same reasons the hardware check turns them off.
  `REAL_API_CLUSTER_TYPE` names the cluster type to build and
  `REAL_API_ADDRESS_POOL` the pool to take subnets from, since on a shared
  landscape the first one `look/` lists may be someone else's.
  The landscape's API version comes as hardware mode takes it: read from the
  API's images in `REAL_API_KUBE_CONTEXT`, or as `REAL_API_VERSION` states
  it. The run refuses to start when the two differ or neither is set.

Either way, the run says at the start which API version it meets and where
that came from, so an upgrade result never reads as proof for another API
version.

The resource types a landscape's switches leave out are in `notUpgraded`
for that landscape. A landscape's credential gets ten token mints a minute,
so the run waits `UPGRADE_PACE` seconds, 7 by default, before each
Terraform command that signs in. A run takes hours. `UPGRADE_CLIS`,
`PREVIOUS`, `DIRS` and `UPGRADE_KEEP` work as in `make upgrade-test`.

## Live tests

These run against a real k0rdent API. All but the preflight **create real
resources**. You need:

- An API endpoint: scheme and host, no `/v1`
- A region id. `make live-preflight` lists them
- A project id, or an organization id the run can create a project in
- Service-account credentials with a compute role on that project

`read -rs` reads the secret without echoing it, so it stays out of your shell
history:

```sh
export K0RDENT_ENDPOINT=https://api.example.com
export K0RDENT_REGION=<region id>
export K0RDENT_PROJECT=<project id>
export K0RDENT_CLIENT_ID=<client id>
printf 'client secret: ' >&2
read -rs K0RDENT_CLIENT_SECRET && export K0RDENT_CLIENT_SECRET && echo >&2
```

`K0RDENT_API_KEY` works instead of the two client variables, with a warning.

| Command | Creates | A pass means |
| --- | --- | --- |
| `make live-preflight` | nothing | The credential works, regions and cluster types read, and `terraform plan` runs |
| `make live` | a cluster, then destroys it | Apply, re-plan, scale, upgrade, import and destroy work against the real API |
| `make live-storage` | a cluster, a volume claim and a pod | A volume claim binds through the kubeconfig the provider hands over |
| `make testacc-real` | what each acceptance test makes, then destroys it | The acceptance suite passes against the real API, less the tests that need the fake |
| `make sweep` | nothing, it deletes | No `acc-` test object from a killed run is left |

Run the preflight first. `LIVE_CONFIRM` has to name the endpoint's host:

```sh
make live-preflight
LIVE_CONFIRM=api.example.com make live
```

### `make live`

The same steps as `make demo`, against the real API.

- Always tries a destroy on the way out, after a failure or ctrl-C too.
- Writes a PASS, FAIL or SKIP line per step to `.live/results.txt`.
- Waits between token requests, since they're rate limited. Raise
  `LIVE_MINT_PACE` if you still get a 429.

| Variable | Effect |
| --- | --- |
| `LIVE_CONFIRM` | Required. The endpoint's host |
| `LIVE_CLUSTER` | The cluster id. Default `tf-live-<epoch>` |
| `LIVE_KEEP=1` | Skip the destroy, to inspect what was made. Writes the variables the cluster ended on to `.live/kept.tfvars` |
| `LIVE_WORKERS` | Worker count. Default 0 |
| `LIVE_UPGRADE=1` | Run the upgrade steps. On by default for localhost only |
| `TF_VAR_organization_id` | Create a project in this organization, and delete it after |
| `TF_VAR_project_id` | Build in this project, or name the new one |

A passing run:

```text
PASS  build
PASS  apply                  cluster tf-live-1789985940, 0 worker(s)
PASS  replan                 exit 0, no changes
PASS  scale                  0 -> 1, re-plan exit 0
PASS  upgrade                version 1 -> 3, 2 steps, re-plan exit 0
PASS  head-ref               in-place to the unversioned reference, re-plan exit 0
PASS  import                 re-plan exit 0
PASS  destroy
```

The upgrade steps need two or more `available` versions of the cluster type.
With fewer, they're SKIP.

### `make real-api-check`

The acceptance tests run against the fake, so they're only as good as the
fake's answers. This check runs the same Terraform against the fake and
against the real API on a local kind stack, and compares the shape of every
answer: each field's path and JSON type, never a value. Then it runs
`make live` against the stack. It refuses an endpoint that isn't on
localhost.

It runs:

- `look/` and every directory of `examples/walkthrough` the fake can apply,
  each applied, planned again and destroyed
- A cluster and an instance group with write-only SSH keys, applied, removed
  from state, imported and planned again (`ci/real-api/lifecycle`)
- `fakedrift compare` on the two recordings
- `make live` against the stack

Each difference `fakedrift` finds is either fixed in the fake or listed in
`ci/fake-drift-accepted.json` with a reason. A listed difference that no
longer turns up fails the check too, so the list can't go stale.

An entry may name a landscape, `kind` or `hardware`: the one whose real
recording shows the difference. Without one it applies to every landscape.
`fakedrift compare` takes the landscape it's judging, `-landscape kind` from
`make real-api-check` and `-landscape hardware` from
[`make real-api-check-hardware`](#make-real-api-check-hardware), and an entry
for another landscape is neither matched nor stale: the kind record keeps
the kind lines current and the hardware run the hardware ones, because a
difference one landscape's recording shows is judged only where it shows.

When every step passes, the check writes `ci/real-api/record.json`. Commit it
with the change. It lists the managed resource types observed in Terraform
state before verified cleanup. CI requires each type named in
`ci/real-api/required-managed-resources`.

The record holds two hashes.

| Hash | Covers | CI checks it |
| --- | --- | --- |
| `fake` | The fake, the API client and its spec, `fakedrift`, the accepted list, the lifecycle and the check itself in `internal/realapi` | On every pull request, with the API version in `ci/real-api/api-version` |
| `code` | Everything in `fake`, plus the provider, `make live` and the walkthroughs | Before a release, with `go run ./internal/tools/realapi verify-release` |

So a pull request needs a new run when it changes the fake or the API client,
or moves `ci/real-api/api-version` to a new API. A change to the provider alone
doesn't, since its tests run against a fake that's known to match. A release
does.

`ci/real-api/paths` lists what each hash covers. The check reads it from the
tree it checks, so a release branch's tag is held to that branch's own lists,
and a change to the lists says so when the record is checked.

#### Set up the stack

`make real-api-stack` builds the stack on a kind cluster from the platform
API's source, and writes an env file that sets every variable the check reads.
You need:

- Read access to the platform API's source repository, and a GitHub token
  with `read:packages` for its images on `ghcr.io`. Both are private to the
  GitHub organization. Ask a platform maintainer for the repository and for
  access to it.
- Docker, kind, kubectl and helm, as well as what [Set up](#set-up)
  installs. The API source's `go.work` names the Go it builds with, 1.27.4 at
  v1.3.1-rc.4. An older Go downloads that version the first time, as Go does
  by default.

1. Check out the API's source at the version `ci/real-api/api-version` names,
   and point the setup at it:

   ```sh
   export REAL_API_SOURCE=<path to the API source>
   git -C "$REAL_API_SOURCE" fetch --tags
   git -C "$REAL_API_SOURCE" checkout "$(cat ci/real-api/api-version)"
   ```

2. Log docker in to `ghcr.io`. The user is your GitHub user, and the password a
   token with `read:packages`:

   ```sh
   docker login ghcr.io
   ```

3. Build the stack. On an M-series Mac the first run took six minutes,
   mostly pulling images and installing. A run on a built stack took one:

   ```sh
   make real-api-stack
   ```

- It creates the kind cluster `k0rdent-rc5` and adds 6000 to every forwarded
  port, so the gateway is on `localhost:14000`. `REAL_API_KIND_CLUSTER` and
  `REAL_API_PORT_OFFSET` change them. It refuses a kind cluster of that name
  it didn't make, unless that cluster already runs the API or
  `REAL_API_KIND_REUSE=1` is set.
- It installs the API in mock mode, with the source's kind values and a mock
  identity provider. The secrets in those values are throwaway ones the
  source ships, so there's nothing to supply.
- It seeds a machine type, an address pool, and three cluster types:
  `seed-ct-local` with three versions for `make live`, `kind-ct-subnets`
  with subnets for `full/`, and `kind-ct-two-pools` with a control-plane pool
  beside its workers and three versions, for the acceptance tests that name a
  control-plane pool or a second version. It signs in as the mock identity
  provider's administrator to do it. It also publishes a mock storage backend
  and an NFS share type for the file-store walkthrough.
- `REAL_API_SECOND_REGION=1 make real-api-stack` also lists a second region,
  `local-2`, and seeds a project locked to it, `kind-other`, for the
  acceptance tests that ask for a project in a region it isn't in. No cluster
  serves `local-2`, so the gateway answers 404 for it, and `look/` reads every
  region the stack lists. So `make real-api-check` needs a stack built
  without it. A run without it takes both out again. The env file names them
  in `REAL_API_OTHER_REGION` and `REAL_API_OTHER_PROJECT` only when they're
  there.
- It issues the two service accounts and writes `.live/real-api-kind.env`,
  mode 600, which git ignores. `REAL_API_ENV_FILE` puts it elsewhere.
- Run it again to restart the port-forwards after Docker or the machine
  restarts. It reuses what's there, writes the env file again, and issues new
  credentials only when the old ones stop working.
- `REAL_API_FRESH=1 make real-api-stack` deletes the cluster and builds it
  again. It deletes only a cluster it made, not one it found and installed
  into. Use it when `make real-api-check` says the stack holds what an
  earlier run left, as an interrupted run does. The check refuses such a
  stack before it starts, since `look/` would read those objects and the
  comparison would count them.

Then run the check with the env file:

```sh
. .live/real-api-kind.env
make real-api-check
git add ci/real-api/record.json
```

For a stack built another way, set the variables yourself:

| Variable | Value |
| --- | --- |
| `K0RDENT_ENDPOINT` | The stack's gateway, such as `http://localhost:14000` |
| `K0RDENT_REGION` | A region the stack serves |
| `K0RDENT_PROJECT` | A project to build in |
| `K0RDENT_CLIENT_ID`, `K0RDENT_CLIENT_SECRET` | A service account scoped to that project, with `compute-admin` and `credentials-admin`, so an import can check SSH keys |
| `REAL_API_ORG_CLIENT_ID`, `REAL_API_ORG_CLIENT_SECRET` | A service account scoped to the organization, with `compute-admin`, `organizations-admin` and `iam-viewer`, for the walkthroughs, as `docs/walkthrough-hardware.md` lists them |
| `REAL_API_CLUSTER_TYPE` | A cluster type in the region with a worker pool and two or more `available` versions. `make live` uses it too, and a skipped step fails the check |
| `REAL_API_WALKTHROUGH_GAPS` | What the stack can't do that a walkthrough asks for. `subnet-cidr`: the stack answers a subnet's CIDR without allocating it from the pool, so `full/` doesn't check it. `no-file-store`: no storage service, so `full-everything` leaves `file_store` off. `no-hosts`: no server for an instance group's host, so `full-everything` leaves `instance_group` and `vpc_peering` off. A separate check uses two zero-host clusters to create one side of a peering, verify both re-plans and audit inventory after destroy. The built-in kind stack uses `subnet-cidr no-hosts`. A storage-free stack can skip file stores with `no-file-store`, which leaves the run short of the release record's managed-resource coverage floor. The record lists each gap. Default none |
| `REAL_API_KUBE_CONTEXT` | The stack's kube context. The API version is read from its images. Default `kind-k0rdent-rc5` |

### `make real-api-check-hardware`

The kind lifecycle creates an empty instance group. Hardware adds host
allocation, storage, and VPC peering. This check runs `look/` and then `full/`
with the hardware switches on, against the fake and the landscape through
the same recorder, then runs `fakedrift compare`. It creates a cluster and
hosts, or an instance group alone when the cluster is disabled.

It refuses to start unless `REAL_API_CONFIRM` names the endpoint's host, and it
refuses localhost, where `make real-api-check` runs. Before it creates
anything, a preflight reads the landscape: the credential's token, the region,
the project, the cluster type and its versions, the address pool and, with
file stores on, a share type. A missing piece fails there, in seconds.

| Build switch in `full/` | Here | Why |
| --- | --- | --- |
| `cluster` | On | Hardware, for the cluster's create, upgrade and destroy paths |
| `network`, `security_group`, `vpc_security_groups` | On | Subnets allocated from a real pool, and groups on a real VPC |
| `instance_group`, `vpc_peering` | On | Kind has no host for a group |
| `file_store` | On | Covers provisioning and cleanup on a real storage backend |
| `webhook`, `own_project` | Off | Kind covers both. A webhook to an address nobody serves gets turned off partway through a long run, and a project of its own needs `organizations-admin` |

A landscape whose quota fits no cluster and group at once runs the group by
itself: `REAL_API_BUILD_OFF="cluster vpc_peering"` leaves both out, and a
peering needs the cluster's VPC, so the run refuses the cluster off without the
peering. The preflight says which resources the run creates. After the apply and
the empty re-plan, the run grows the group's worker pool by one and plans again,
then destroys: on a quota of three servers that is the peak, two for the group
and one more while it grows.

A cluster with hosts can take two hours to create and as long to destroy. Each
Terraform command prints a line when it starts, with its log file, and one when
it ends, with how long it took. In between, a line every five minutes names
what Terraform is still creating or destroying. `results.txt` gets a line as
each step ends, so a killed run still leaves one.

On any exit, ctrl-C included, the run destroys what it made. With
`REAL_API_KEEP=1` it leaves everything in place and prints how to destroy it.
When a destroy fails, the summary lists what each directory's state still holds
and the command that removes it. Every name starts with the run's id,
`rapi-hw-<number>`, so what a killed run left is easy to find.

When every step passes, it writes `ci/real-api/hardware-record.json`: the
landscape's label, the API version and where it came from, the code hash, the
build switches and the resources covered. A record names each run that wrote it
and what that run covered, and runs on the same code merge, so a landscape run
in pieces still covers it all together. `go run ./internal/tools/realapi
verify-release` prints the union. When it doesn't cover the release's code, or a
resource kind can't run isn't in it, the release check says so plainly, such as
`kind only, no hardware for: k0rdent_file_store`.

| Variable | Value |
| --- | --- |
| `K0RDENT_ENDPOINT` | The landscape's gateway, https |
| `REAL_API_CONFIRM` | The endpoint's host, to confirm the landscape |
| `K0RDENT_REGION`, `K0RDENT_PROJECT` | Where to build. The walkthrough takes them from here, not from what `look/` lists first |
| `K0RDENT_CLIENT_ID`, `K0RDENT_CLIENT_SECRET` | A service account scoped to the organization, with `compute-admin`, `organizations-viewer` and `iam-viewer` |
| `REAL_API_CLUSTER_TYPE` | A cluster type in the region with a worker pool and hardware free for one control plane, its workers and one host |
| `REAL_API_VERSION` or `REAL_API_KUBE_CONTEXT` | The landscape's API version, stated, or a kube context to read it from the API's images. The record says which |
| `REAL_API_LANDSCAPE` | A label for the record, never a host name. Default `hardware` |
| `REAL_API_ORGANIZATION` | The organization the quota checks read. Default: the first `look/` lists |
| `REAL_API_ADDRESS_POOL` | A pool that isn't routable. Default: the first active one |
| `REAL_API_BUILD_OFF` | Switches to turn off as well, such as `file_store` when the landscape's storage is down, or `cluster vpc_peering` for a run of the instance group alone. The record lists what they leave uncovered |
| `REAL_API_KEEP` | `1` leaves everything in place |

```sh
set -a; . ./hardware.env; set +a
REAL_API_CONFIRM=api.example.com make real-api-check-hardware
git add ci/real-api/hardware-record.json
```

### Seed a cluster type

`make live` builds from a cluster type in the region's catalog. An empty
catalog passes the preflight but leaves nothing to build. Only a platform
operator can publish a cluster type, so ask whoever runs the deployment. Ask
for two `available` versions to run the upgrade steps.

### `make live-storage`

Creates a cluster with one worker, connects the `hashicorp/kubernetes`
provider through `k0rdent_cluster_kubeconfig`, and creates a volume claim
and a pod that mounts it. Then plans again, expects no changes, and destroys
everything.

```sh
LIVE_CONFIRM=api.example.com make live-storage
```

It needs:

- A kubeconfig whose server the machine running Terraform can reach
- A cluster type with a worker pool, and room for one node. `LIVE_WORKERS`
  raises the count
- A default StorageClass, or one named in `TF_VAR_storage_class_name`
- An image with `sh` the cluster can pull. `TF_VAR_probe_image` names a
  mirror
- Registry access for `terraform init`, to fetch `hashicorp/kubernetes`

Results go to `.live/storage/results.txt`. `make live-storage-validate`
checks the configuration without an endpoint and creates nothing.

### `make testacc-real`

The acceptance suite from `make testacc`, against the API the provider's
variables name instead of the fake. `ACC_REAL_CONFIRM` has to name the
endpoint's host:

```sh
ACC_REAL_CONFIRM=api.example.com ACC_REAL_CLUSTER_TYPE=<cluster type id> \
  ACC_REAL_WORKER_POOL=<its worker pool> make testacc-real
```

| Variable | What it is |
| --- | --- |
| `ACC_REAL_CLUSTER_TYPE` | A cluster type in the region with a worker pool. The tests build clusters from it |
| `ACC_REAL_WORKER_POOL` | That cluster type's worker pool, the fake's `gpu-workers` |
| `ACC_REAL_ORGANIZATION` | The project's organization. Optional: the tests that name it skip without it |
| `ACC_REAL_ADDRESS_POOL` | An address pool in the region, for subnets. Optional, as above |
| `ACC_REAL_GAPS` | What the landscape can't do, from `no-file-store`, `no-hosts` and `subnet-cidr`, as `REAL_API_WALKTHROUGH_GAPS` names them. The tests that need it skip |
| `ACC_REAL_OTHER_REGION`, `ACC_REAL_OTHER_PROJECT` | A second region the landscape lists and a project locked to it, as `REAL_API_OTHER_REGION` and `REAL_API_OTHER_PROJECT` name them on a kind stack built with `REAL_API_SECOND_REGION=1`. Optional: the region mismatch tests read them |
| `ACC_REAL_TOKEN_SCOPE_PROJECT` | A second project in the same region that the credential may read. The create-token scope test's project case skips without it |
| `ACC_REAL_KEEP_LOG` | Set, it keeps the run's TRACE log and prints where |

- A test that needs the fake skips and says why: one that sends a marker
  the fake injects a fault on, names an object only the fake seeds, or calls
  the fake's harness.
- A test that checks what only the fake seeds, such as a project's display
  name, skips too, and so does one that needs what the landscape doesn't
  give: a cluster API endpoint on a kind stack, or a PKey the platform
  allocated, which the API reports on neither backend.
- A pool a test scales starts empty against a real API, since the API grows
  a pool with nodes only into an infrastructure reservation. A network's
  `vlan_id = "auto"` reads back as the API answers it: the fake resolves it,
  and the API echoes `auto`.
- On the kind stack `make real-api-stack` builds, run it with the
  organization's service account, `ACC_REAL_CLUSTER_TYPE=kind-ct-subnets`,
  `ACC_REAL_WORKER_POOL=worker`, `ACC_REAL_ORGANIZATION=kind`,
  `ACC_REAL_ADDRESS_POOL=pool-tenant-v4` and
  `ACC_REAL_GAPS="$REAL_API_WALKTHROUGH_GAPS"`. `kind-ct-subnets` puts its
  nodes on a VPC with subnets, which is what gives the VPC a default
  security group and a node an interface for one.
- The tests that make or read projects need `organizations-admin` on the
  organization. With a credential scoped to the project they fail with a
  403.
- Gate S4 still searches the TRACE log for the client secret. The request
  visibility audit reads the fake's log, so it doesn't run.
- The API allows a credential ten token mints a minute, and each Terraform
  command mints one, so a whole run takes hours. `RUN=<regexp>` narrows it.
- Every test's object has an `acc-` id, so `make sweep` removes what a
  killed run left.

### `make sweep`

Deletes every object whose id starts with `acc-`, children first, in the
configured project and in every `acc-` project.

```sh
SWEEP_CONFIRM=api.example.com make sweep SWEEP_REGION=<region id>
```

- Uses the provider's endpoint, project and credential variables.
  `SWEEP_CONFIRM` has to name the endpoint's host.
- Deletes an `acc-` project only once it's empty in every region.
- Doesn't check age, so it also removes `acc-` objects a parallel run is
  still using.

### Drift against a live API

Keep what `make live` made, then refresh and plan a few minutes apart. A plan
that doesn't exit 0 is a finding.

- `.live/kept.tfvars` holds the variables the run ended on: the cluster id,
  the worker count after the scale, and the cluster type and version the
  upgrade pinned. Without the version, every plan moves the cluster back to
  the unversioned reference. Without the type, it lands on whichever type
  sorts first in the catalog.
- Use the `acc-` prefix, so `make sweep` can clean up a killed run.

```sh
LIVE_KEEP=1 LIVE_CONFIRM=api.example.com LIVE_CLUSTER=acc-live-drift make live
export TF_CLI_CONFIG_FILE="$PWD/.live/terraform.rc"
cd examples/live
terraform apply -refresh-only -auto-approve -var-file=../../.live/kept.tfvars
terraform plan -detailed-exitcode -var-file=../../.live/kept.tfvars
terraform destroy -auto-approve -var-file=../../.live/kept.tfvars
```

## Writing tests

Five rules keep the suite fast to run and easy to trust:

- Test each behavior at the lowest layer that can see it. A plan modifier's
  decision is a unit test. An acceptance test checks only what needs
  Terraform: the wire shape, state across a refresh, import, and the plan
  the CLI shows.
- Name the resource in the test's name, or in the subtest's when one test
  covers several, such as `TestAccInstanceGroup_SSHAccess`. A resource missing
  a case then shows up in `go test -list`.
- Start an acceptance test with `t.Parallel()`, and give everything it
  creates a name no other test uses. The fake is shared, so a change to a
  shared object, such as revoking an SSH key, reaches the tests running
  beside it.
- A test that reads a whole list, or binds a VPC, which lists every security
  group, runs in a project of its own from `ownProject`. A list read in pages
  skips a row when a test beside it deletes one ahead of it.
- Delete a test only when every mutant it catches is caught by another test.
  A mutant is the code with one line broken on purpose, such as a condition
  negated. Two tests can run the same lines and check different things, so
  matching coverage doesn't make a test redundant.

## Looks like a failure, isn't

- **`make check` prints a long list under "Places a rename must edit".**
  That's the name audit listing files. It fails only when a Go file is
  listed. Check `make check; echo $?`.
- **"Provider development overrides are in effect"** on every command. The
  local build is in use, as intended.
- **Don't run `terraform init` with `dev_overrides`.** There's nothing to
  install.
- **An empty cluster-type list in `make live-preflight`.** A pass. See
  [Seed a cluster type](#seed-a-cluster-type).
- **`apply ... 0 worker(s)` in `make live`.** Intended. Growing an empty pool
  needs no extra hardware.
- **An ephemeral kubeconfig failing with `not found: cluster` at plan.** Pass
  `cluster_id = <cluster>.state != null ? <cluster>.id : null` so Terraform
  waits for the cluster. `depends_on` doesn't.

## Troubleshooting

| Symptom | Fix |
| --- | --- |
| `429 Too Many Requests` on the token request | Wait a minute, or raise `LIVE_MINT_PACE` |
| `401` with an API key, repeatedly | Wrong key, or its creator's account changed. Use a service account |
| `403 forbidden` on a project route | The credential needs a compute role on the project |
| `403 Principal type … is not in the allowed list` | That route doesn't accept service accounts |
| `Invalid region` | Region ids are lower-case. Copy one from `make live-preflight` |
| `API endpoint includes a version segment` | Drop the `/v1` |
| `Ambiguous credentials` | Unset either the API key or the service account |
| `make check` fails only on lint | Run `make lint-install` |

## Reporting a result

Open an issue with the command, the PASS and FAIL lines (`.live/results.txt`
for a live run), the failing step's full output, and your Terraform or
OpenTofu version. Never paste a client secret, a token or a kubeconfig.
