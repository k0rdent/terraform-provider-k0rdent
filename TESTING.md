# Testing

The CI job names show what each check measures. `quality:` covers code and
documentation, `verify:` covers behavior against the specification, and
`health:` covers how the repository and release are maintained. The required
`CI` check reports the combined result.

How to run each test, and what a pass does and doesn't prove. Run every
`make` from the repository root.

Unit and acceptance builds use `-tags=testmatrix` to include the test recorder
and its planned private token guard. Default builds and release builds omit
those hooks. Use the same tag when running the root or acceptance package
directly, for example `go test -tags=testmatrix . -count=1`.

## Test commands

The target name identifies the test environment and the operation. The existing
`make testacc` and `make sweep` commands still work.
See [CI path selection](#ci-path-selection) for how PRs select jobs.

| Target or check | Where | What it proves | Minutes | Credentials | When |
| --- | --- | --- | --- | --- | --- |
| `make check` | Local and CI | Formatting, lint, provider checks and repository gates pass | Varies by local caches | No platform credential | PRs that select it, and every push and nightly run |
| `make vulncheck-binary` | Local, CI and release | Release binaries contain no reachable known vulnerabilities | Varies by local caches | No platform credential | PRs that select it, and every push and nightly run, plus before release signing |
| `make test-unit` | Local and CI | Unit tests pass with the race detector | 4.1 in CI | No platform credential | PRs that select the affected packages, and every full run |
| `make test-case-tables` | Local and CI | Every possible ownership cell and every recovery with a changed configuration ends as expected on the fake API | CI timing pending | No platform credential | With the provider suite, including every release run |
| `make test-fake-lifecycle` | Loopback fake API | Resource lifecycles and the testing matrix agree | 10.9 to 16.2 per CLI in CI | No platform credential | PRs that select it, and every push and nightly run |
| `make test-fake-plan-quality` | Loopback fake API | No refresh-only changes and unknown values stay inside the budget | 1.4 to 1.6 per CLI in CI | No platform credential | PRs that select it, and every push and nightly run |
| `make test-fake-walkthrough`, `make test-fake-walkthrough-api`, `make test-fake-configuration` | Loopback fake API | Terraform and API examples, authentication and error paths work | 1.7 for the combined CI job | No platform credential | PRs that select it, and every push and nightly run |
| `make public-text-check` | Local and CI | Checks public text | 0.6 in CI | No platform credential | Every PR |
| `make sdk-godoc-check` | Local and CI | Requires SDK Godoc coverage | Included in build | No platform credential | PRs that select it, and every push and nightly run |
| [SonarQube](#sonarqube) | CI | Open findings match the reviewed list and duplicated lines stay at or below 0.1% | 4.1 in CI | No platform credential | PRs that select it, and every push and nightly run |
| OpenSSF Scorecard | CI | Measures repository security and blocks a release if a score falls below the baseline | Varies | GitHub read token | Pushes to main, nightly, and other full runs including release |
| CodeQL | Standalone GitHub workflow on the public repository | CodeQL analyzes the Go source and the GitHub workflows, and reports code scanning findings | Varies | No platform credential | PRs targeting `main`, pushes to `main`, and weekly |
| `make demo`, `make test-fake-drift` | Loopback fake API | The examples work and applied resources stay drift-free | Varies by CLI | No platform credential | Nightly |
| `make test-fake-pipeline` | Loopback fake API | Retries, interruption and recovery work, including injected failures | Included in fake acceptance | No platform credential | PRs that select it, and every push and nightly run |
| `make test-fake-upgrade` | Loopback fake API | Prior published state plans without unexpected actions | 1.1 to 1.6 per CLI in CI | No platform credential | PRs that select it, and every push and nightly run |
| `make test-fake-cbd-recovery` | Loopback fake API | A stopped `create_before_destroy` replacement with a fixed `create_token` keeps its object | CI timing pending | No platform credential | PRs that select it, and every push and nightly run. The release runs the same cases itself |
| `make test-kind-stack` | Local kind | The pinned API is available in mock mode | 6 on a cold stack, 1 on a warm stack | Package-read credentials to pull private images | Release candidate setup |
| `make test-kind-release` | Local kind | API parity, empty upgrade plans and pipeline recovery | Whole-run time pending. One prior-state upgrade took 2.2 minutes on Terraform 1.15.5 | Local stack credentials | Release candidate |
| `make test-hardware-release` | Confirmed landscape | Pipeline, upgrades, and lifecycle. Each step runs on one of the five CLI versions, and `EXTRA_CLI_TESTS=1` repeats the tests on the others | The required tests take an estimated 1,970 minutes on three servers or 1,200 minutes on six, plus the time for one cluster type upgrade when available. The extra tests add an estimated 2,790 minutes on three servers or 1,440 minutes on six | Service-account credentials and explicit host confirmation | Before release |

CodeQL runs independently of the aggregate `CI` check.

CI timings are wall time for one passing run. Local times vary with caches,
image availability and landscape capacity.

On hardware, a cluster without workers holds one server. It takes 47 to 59
minutes to create and 36 to 47 to delete. One worker makes it two servers,
about 115 minutes to create and 63 to delete. The hardware runner starts tests
side by side while their servers fit the budget, so a higher node quota
shortens the run.

## Release checks

Set `RELEASE_CLI_DIR` to a directory with each pinned binary installed below
`terraform_<version>/terraform` or `tofu_<version>/tofu`. Use the versions
in the CI workflow. Set `RELEASE_PROOF_DIR` to a private directory for the
results and receipts. Use a path outside the checkout or a Git-ignored path
inside it with no tracked files.

The kind and hardware release runners create a temporary project in
`K0RDENT_REGION` with `k0rdent_project` for the create-token scope check.
Automatic provisioning requires project create and delete permissions
provided by `organizations-admin`, plus organization-level compute read
access. If the credential lacks any of these permissions, preflight stops
before Terraform runs. Set `ACC_REAL_TOKEN_SCOPE_PROJECT` to a second
authorized project in the same region to use that project instead.
With a credential for one project only, set
`REAL_API_SECOND_PROJECT_CHECKS=kind` for the hardware run. It skips the
`token-scope-project` check of `TestAccPipeline_NewReleaseCluster` and nothing
else. The receipt names the two checks that hold the same assertions on kind,
`TestAccPipeline_CreateTokenChecksProjectAndRegion/project` and
`TestAccPipeline_SharedCluster/token-scope-project`. The release proof accepts
that only if `kind.json` has both passed on every CLI version, for the same
tree and API version. The release notes name them. A resumed run can't change
the setting, and the kind run ignores it.
The temporary project needs no nodes. Its scope case only reads compute
inventory. The runner destroys the project on success, failure or Ctrl-C.
Each project name starts with its run ID. If the runner is killed, find
its Terraform state, logs and cleanup commands in the run directory
under `RELEASE_PROOF_DIR`.

- After setting up kind, source its environment file. Set
  `ACC_REAL_CLUSTER_TYPE` and `ACC_REAL_WORKER_POOL` for the local pipeline.
  Keep the project credentials from the kind environment. The kind runner
  uses the local organization credential to manage the temporary project and
  read the second project's inventory. If you supply a project, set
  `REAL_API_OTHER_PROJECT` to the same value so the inventory check allows it.
  `make test-kind-release` checks the API, prior-release state and the pipeline
  on each pinned CLI. The pipeline must exercise every workflow in the index.
  The release runner seeds an isolated catalog of synthetic hosts in the
  same local mock stack for failed-create recovery and scaling a pool back
  to zero. The run writes the catalog's manifest and log under
  `RELEASE_PROOF_DIR`. If the stack still holds fixture objects, retry their
  cleanup with `go run ./internal/tools/release kind-pipeline-fixture cleanup MANIFEST`.
  The checks refuse to start on a stack that still lists a fixture's cluster
  type or address pool, since a walkthrough could pick it.
- The kind release has three parts for each CLI version: the walkthroughs, the
  upgrade and the pipeline. One stack runs them one after another. To run them
  at the same time, build more stacks and list their environment files in
  `KIND_RELEASE_STACKS`, separated by spaces:

  ```sh
  KIND_RELEASE_STACKS="<environment file> <environment file>" make test-kind-release
  ```

  Build each stack with its own `REAL_API_KIND_CLUSTER`,
  `REAL_API_PORT_OFFSET`, and `REAL_API_ENV_FILE`. A free stack takes the next
  part. Two parts never share a stack, because the walkthroughs list the
  region's whole catalog and every part checks that the stack is empty. Each
  stack has its own clone of the commit below `checkouts-*` in
  `RELEASE_PROOF_DIR`, and each part its logs below `parts`. `kind.json` is
  written only when every part has passed on every CLI version, for the same
  tree and API version. The first failure stops the other parts. Run it again
  with the same `RELEASE_PROOF_DIR` to repeat only the parts that haven't
  passed for that tree. The failed part's logs stay.
- Within the pipeline part, the two tests that pause the API's workflow worker
  run first. The other tests and the reserved-server fixtures then run at the
  same time, and the stack has to be empty before and after them.
- Configure the hardware API credential and confirm the endpoint using
  `REAL_API_CONFIRM`. Set the read-only Prometheus query endpoint, project
  organization and capacity pools with `REAL_API_PROMETHEUS_URL`,
  `REAL_API_ORGANIZATION_ID` and `REAL_API_CAPACITY_POOLS`. Use values such as
  `provider/machine_type=3` for the pools and set `REAL_API_KUBE_CONTEXT` to
  the corresponding platform's observation context. The preflight needs `curl`
  for the read-only capacity query. The release needs an enforced `node_count`
  quota on the project or on its organization. The lower one counts, and the
  platform refuses any server above it. On an organization's quota the servers
  of its other projects count too, and tests wait for them. Set
  `REAL_API_NODE_BUDGET` to `3`, or to `2` if the project owner agreed to two
  nodes. The run refuses to start without it, with more, or when that quota is
  higher. `go run ./internal/tools/release hardware-quota` checks that alone
  and creates nothing. The run stops starting tests if the quota is raised or
  removed while it runs. A resumed run first deletes what the earlier attempt
  left. The declared capacity pool counts must together cover each step's
  peak, and each named pool must have its declared count free. For a
  walkthrough that needs four nodes in one pool, use
  `provider/machine_type=4`. Set `ACC_REAL_PIPELINE_NODE_POOL` to
  the requested worker counts for the pipeline's cluster type, for example
  `{"workers":{"node_count":1}}` for a one-node minimum. Run only one hardware
  release at a time per project. Set `K0RDENT_OPERATION_TIMEOUT` to change the
  five-hour default for long operations. The runner derives
  `ACC_REAL_PIPELINE_CREATE_TIMEOUT` and `ACC_REAL_PIPELINE_WAIT_SECONDS` from
  that duration. Seeds and cleanup use the same limit, and so do the copies of
  the walkthroughs that `upgrade-walkthroughs` and `rest` apply. A create that
  waits for a deleted cluster's quota has its own limit of two hours, which
  `ACC_REAL_PIPELINE_QUOTA_WAIT` changes. The outer Go tests
  allow at least eight operations and at least 24 hours.

  Three waits say something about the platform and not about an operation, so
  each has a setting of its own. They take a duration such as `90m`.
  `ACC_REAL_PIPELINE_QUOTA_WAIT` is how long a create waits for the quota of a
  deleted cluster. The runner always sets it to its own limit of three hours,
  and a test alone waits two. `ACC_REAL_PIPELINE_ANSWER_WAIT` is how long the
  platform may take to answer a create, 15 minutes by default.
  `ACC_REAL_PIPELINE_REFUSAL_WAIT` is how long it may go on refusing a delete,
  two hours by default. The runner passes the last two on.

  For a landscape whose allocator confines the test machine type to servers
  reserved for the test organization, set
  `REAL_API_CAPACITY_SOURCE=org-machines`. Set `REAL_API_ORGANIZATION_ID`,
  `REAL_API_NODE_BUDGET`, and exactly one `REAL_API_CAPACITY_POOLS` entry.
  The entry must describe the reservation's region and machine type.
  `REAL_API_KUBE_CONTEXT` needs cluster-wide list access to
  `machines.nico.mirantis.com`. The runner counts Machines with
  `spec.labels["k0rdent.io/org_pool"]` equal to the organization ID.
  A Machine is free when it is `Ready`, has no deletion timestamp, and has
  neither `spec.instanceTypeId` nor `spec.instanceId`. The reservation
  provides the cap, and the project cluster list provides usage. A Machine in
  any other phase counts toward the cap and isn't free. An empty, partial, or
  unreadable list can't confirm that any servers are free. The run doesn't start with such a list.
  A run that has started reads again, and stops after an hour without a usable
  list. A wrong setting, or a reservation larger than the budget, stops it at
  once. Machines of other organizations aren't checked. Early deletes need every reserved server free
  before the create and again after the delete. The credential needs a role on the project only. `look/` runs with
  `read_organization = false` and `full/` with `quota_checks = false`, on the
  landscape and on the fake, and the record doesn't ask for those reads.
  Leave the source unset for quota and Prometheus.
  `hardware-quota` reads the selected capacity source without creating objects.

  For the physical server return check, use an isolated release
  project with `REAL_API_NODE_BUDGET=3`. Start with running cases holding all
  three servers and a pending case that needs at least one. Record each
  cluster's scoped create UID and its Machine IDs. Let one case finish its
  delete while its Machine is still returning. Record the times of its first
  scoped cluster 404, the next admission and the Machine's return to `Ready`.

  For `org-machines`, save this listing before the delete, at the 404, on
  each capacity check through the next admission and when the Machine is free.
  Use a new sample file for each reading and keep the timestamps with the
  runner's journal.

  ```sh
  kubectl --context="$REAL_API_KUBE_CONTEXT" get --raw=/apis/nico.mirantis.com/v1alpha1/machines > "$sample"
  jq --arg org "$REAL_API_ORGANIZATION_ID" '
    .metadata.resourceVersion,
    [.items[] | select(.spec.labels["k0rdent.io/org_pool"] == $org) |
      {machine: .metadata.name, deleting: .metadata.deletionTimestamp,
       phase: .spec.phase, instance: .spec.instanceId, type: .spec.instanceTypeId}]
  ' "$sample"
  ```

  For `quota-prometheus`, record the enforced node quota's `used` and the
  runner's free-server reading at the same points. Also keep the physical
  allocator's Machine IDs and return times. Count distinct Machines held by
  running cases or still returning. The count must stay at three or fewer.
  With all three held at the 404, the new case must wait for a confirmed free
  server. Capture at least one capacity reading between the 404 and the
  return to show that the case waited while the server was still held.

  Preflight requires two or more `available` versions of
  `ACC_REAL_CLUSTER_TYPE` for the refused version check. It stops before the
  first cluster if there are fewer. It also stops there if a step creates nodes
  of a machine type that `REAL_API_CAPACITY_POOLS` doesn't name. The name is the
  last part of the cluster type's `machineType`.

  The runner checks HEAD, the tree and clean status before each step and
  before accepting results. The kind run checks them after each step, so its
  receipt can't name a tree that some of its steps didn't run on. The hardware
  runner chooses the previous release from local tags, ignores ambient
  `PREVIOUS` and records the version and tag commit in progress and the
  receipt. Resume with the same checkout and tags. Wait for any surviving
  process group from the interrupted run to exit.

  `make test-hardware-release` checks quota and free capacity first. It then
  runs the required set, which is all the release proof needs. Each step runs
  on one CLI version. Terraform 1.15.5 runs the upgrade, the requested checks
  and the shared cluster, so one version covers the whole workflow. The other
  versions in the CI workflow take turns with the rest. Each of them also works
  on the shared cluster, and destroys a cluster of its own in the last step:

  1. Upgrade (`upgrade`) creates a cluster with the previous release. This
     build then has to plan it clean, set a create token, move it to a keyed
     address and adopt it with the state gone. That opens the gate for the other
     steps. Then a copy of the original state sets the token, moves the cluster
     and saves a destroy plan. The original state scales the cluster without a
     token, then sets the token and moves it too. A new state destroys the
     cluster from a saved plan.
  2. Networks (`networks`) needs no server and runs beside the upgrade. It makes
     a network, subnets and a security group with this build, and checks the
     previous release's.
  3. Core workflow (`pipeline-core`) creates a cluster with this build, plans it
     clean, adopts it, adopts it with the state gone and destroys it from a saved
     plan. It holds the gate if the previous release can't create its cluster.
  4. Shared cluster (`pipeline-shared`) runs the other checks of a new cluster
     on one cluster: an absolute cluster type, the move, a new token on an older
     cluster, tag changes, an unanswered rename, token scope, a wrong or missing
     token, a refused version, a recovery into an empty state, a taken ID, an
     update that's killed while it grows an empty pool, the way back to zero, and
     a destroy whose first two answers get lost. If the platform then refuses the
     third request with a 409 or 504, a second destroy has to succeed. Each
     check reports on its own, and the step fails if any does.
     The worker pool named by `ACC_REAL_WORKER_POOL` must allow zero nodes.
     The test requires growth from zero without a warning.
  5. Recovery (`pipeline-recovery`) exercises runner loss, a retry while the
     cluster is still creating and a retry after the create settled.
  6. Names and versions (`pipeline-tokens`) checks a reused name, a destroy with
     a refused version and a destroy with no cluster.
  7. Scale (`pipeline-scale`) grows an empty pool and empties it again on a
     cluster this build created without a create token.
  8. Full example from the previous release (`upgrade-walkthroughs`) checks it
     with the optional parts off, switches them on, checks it again and destroys
     it without a create token.
  9. Storage (`storage`) binds a volume claim through a cluster's kubeconfig
     and runs a pod that mounts it.
  10. The rest (`rest`) runs the remaining landscape workflows. It also grows
      a worker pool that has a server already. Before creating the pool-metadata
      cluster, it reads the available versions and selects the newest adjacent
      pair that fits the pool layout. It upgrades after the pool and Node checks.
      The saved plan must update the cluster in place, and the API recording
      must show one accepted provider request for that upgrade. The provider
      waits for the upgrade, then the run checks the bound version, cluster UID and node
      count, a Ready Node, and an empty plan. The upgrade uses the cluster and
      server reservation that the pool checks already needed. Running it last
      on that cluster leaves the earlier checks complete before it starts.
      When no pair fits, the earlier checks keep their layout and use the
      newest version from that read.
      The fake exercises the upgrade when the landscape selects a pair.
      The release check uses that same version list to verify the receipt's
      upgrade result and checks that both catalogs name the same cluster type.
      The receipt and release notes give the reason for a skip.
  11. Early deletes (`pipeline-early-deletes`) destroys clusters while they're
      still creating, each in a check of its own. One is destroyed by the state
      that timed out creating it. Another loses its runner during the create,
      and a new state adopts it while it's creating and destroys it. Each other
      CLI version creates and destroys one too.

  The early deletes run alone, after all other cluster work, because the
  platform can answer 404 for such a cluster and still keep its server. Each
  check counts the free servers of every pool in `REAL_API_CAPACITY_POOLS`
  before its create. Servers reserved for the organization all have to be free
  by then, for which it waits up to two hours. A server that earlier work
  returned late could otherwise hide a missing one. After the cluster is gone it waits three minutes for the
  count to settle, and then up to two hours for every pool to have as many free
  servers as before. A returned server is wiped first, which took about 25
  minutes both times it was measured. If one doesn't, or the count can't be read, the check fails with
  both counts, and no later check starts. Other people use the same pools, so
  the failure can't say whose servers are missing. A server that somebody else
  returns meanwhile can also hide a missing one. An earlier failed step leaves
  the early deletes for the resumed run, except when `storage` names a stuck
  volume and a read of its recorded cluster confirms it is gone. In that
  case the early deletes still wait for the servers. `storage` stays failed,
  and the sweep records that it can't verify removal of the workload volume.
  The same exception applies when `rest` or `upgrade-walkthroughs` fails
  only creating or deleting a file store. The runner names the store by ID
  and checks the recorded clusters and instance groups by their scoped API
  addresses. A remaining server holder, an unreadable address, or servers
  that remain unavailable stops new cases. After quota and the server pools
  show the capacity has returned, the main pool and early deletes can proceed.
  The step and the sweep both stay failed.
  `TestAccPipeline_DeleteWhileCreating` in the extra set does the same check and
  comes after the other extra tests, on one CLI version at a time.
  Nothing else on hardware deletes a cluster or an instance group that's still
  creating or updating. Every cleanup waits up to three hours for it, also in a
  run that was stopped: the failed pipeline and upgrade tests, `rest`,
  `networks`, `storage`, the final sweep and the one that starts a resumed run.
  A cluster type upgrade uses the provider's update timeout set for the run.
  For a recorded upgrade in progress, `rest` cleanup and the sweep use that
  timeout to wait for the cluster to settle. Resume sweeps the recorded
  cluster before starting a new attempt. What hasn't settled by its deadline stays, and so does a cluster
  or instance group whose state can't be read.
  The step fails and names it. Destroy it by hand, or run the sweep again, once
  it's active or failed. Only the early deletes don't wait.

  Until the upgrade has passed its gate, nothing else that needs a server
  starts. After that, the runner starts tests of any step side by side while
  their servers fit the budget. It counts each test's servers from the live
  cluster type, and holds them until the landscape reports them free. A test
  that adds servers later asks for them first, and waits until they're free. If
  no other test holds them and the landscape doesn't free them within three
  hours, the runner refuses. The test then fails its scale checks and goes on
  to its destroy. A test starts only if every running test can still reach its
  peak. A failure past the gate fails the run, but the other tests go on. The
  runner refuses a test that can't fit.

  Once the gate is open, the tests that need the whole budget run first, one at
  a time. With three servers they're `upgrade-walkthroughs` and `rest`. Losing a
  server later then can't make them impossible. While one of them waits or runs,
  only tests without servers may start. After them the larger tests go first,
  and smaller ones fill the space beside them. `storage` waits until the other
  cases in its pool have started, including all pipeline cases in that pool,
  even if there are free servers. This lets those cases start before a stuck
  storage cleanup can stop the run. A resumed run keeps this order. The runner
  prints it before the first of these tests.

  If the landscape hasn't freed a server yet and nothing is running, the runner
  reports the shortage and waits up to three hours, because a returned server
  can take two to be wiped. If there are still too few for the next test, the
  smaller tests run on the servers that are free. Once the missing server is
  back, no further smaller test starts until the larger ones have run. If it
  stays away, each larger test waits up to three hours again at the end. The
  report names each one that didn't run.

  The platform accepts a create or a growth that it has no server for, and
  fails the cluster later, so a step that deletes a cluster and makes the next
  one waits as well, up to three hours. The reused-name test waits between
  deleting its first cluster and creating the second. The `rest` step waits
  before creating its second cluster and again before growing the worker pool.

  `rest` changes the labels and taints of a running worker, then adds a second
  one beside it. If the cluster type allows one worker at most, `rest` empties
  the pool instead, waits until the old Node is gone, and grows it from zero to
  one. The new Node has to come with the changed labels and taints. The receipt
  and the release notes say which of the two growths the run showed.

  `rest` also puts a startup taint on that worker's pool and clears it from the
  Node, as a controller does once a Node is ready. It watches the Node for a
  minute, during the pool change and for a minute after it, with one set of
  cluster credentials. The step fails if the taint is back once the change has
  reached the Node. It gives a `NOTE` if the platform puts the taint back before
  Terraform starts, or if the watch can't tell, for example because its reads
  failed. The receipt and the release notes say which.

  A finished test's servers count against the budget until the project's quota
  usage shows that they're off it, whatever the capacity pools have free.
  Without a reported usage, they stay counted. The run stops if the quota still counts them two hours
  after their cluster is gone, if a finished test's cluster is still there after
  six hours, or if the usage can't be read for an hour while something waits
  for it.
  If the upgrade fails before its gate, nothing new starts, and the
  tests in flight finish and delete their clusters.

  Creating a cluster with the previous release can fail for reasons that say
  nothing about this build. When it does, `upgrade` creates
  it again, up to three times, and only once the platform answers 404 for the
  leftover and every declared server is free again. The report and the journal name each try and its error. Nothing
  this build does is tried again.

  If all three tries fail, the step is recorded as `not proven`, never as
  passed. The run goes on with `pipeline-core`, and stops there if that fails.
  Once every other step has passed, the runner tries the unproven step again.
  Until it passes, the run fails and writes no receipt. An override can't
  excuse any `not proven` result, including `upgrade`. A killed
  child or a failure after creation never qualifies for a create retry.

  The journal and receipt record each step separately. `storage` and `rest`
  are Tier 3, which may wait for hardware. The other steps are Tier 1, which
  may not. If the region reports zero share types, `storage` waits for
  hardware and `rest` runs full-everything with file stores off. The copied
  hardware inventory walkthrough uses the preflight's empty catalog for that
  region. With zero share types the report and receipt also list
  `upgrade-file-stores` as a separate Tier 3 wait. Skipping a whole
  walkthrough directory fails the upgrade. Without servers for growth and Node
  checks, `rest` waits for hardware. If a Tier 3 step needs more nodes than
  the budget, its journal row records the need and waits for hardware. A run
  with a step that waits for hardware saves its receipt and exits with an error.
  Set `ACCEPT_TIER_3_HARDWARE_WAIT=1` once a release may go without that step.
  Failed-create adoption and replacement are proven with the seeded hosts on
  kind and recorded in `kind.json`. The runner sweeps on success and after a
  failed step. Even an override needs a sweep after the last test. The runner
  records exact names, create responses, and a digest of any create token in
  the proof directory. The records include the region, project and parent. If
  a create answer is lost, a read of the exact address can recover the UID
  when the object carries the token from the request. The sweep uses the UID
  records for cleanup, including objects absent from lists. A read
  right before each write must match the recorded UID. The sweep lists objects
  after cleanup and reports any other `acc-`, `up-terraform-`, `up-tofu-`,
  `tf-live-storage-` or `rapi-hw-` object it finds. It leaves it alone and fails.
  A create with neither a confirmed answer nor a matching token fails the
  sweep, even when the object never shows up in the inventory. Use the API audit records to confirm whether that
  request committed. If it did, confirm the exact scope and UID before
  deleting the object by hand, and verify that UID is gone. The final check asks for
  every recorded object by its exact scope. A 403 fails the check even if the
  project is gone. A damaged list line fails the sweep.

  With the failed run stopped, use its original `K0RDENT_ENDPOINT` and
  `RELEASE_PROOF_DIR`. List the receipts, then record the audit evidence for
  each request you have verified.

  ```sh
  export HARDWARE_SWEEP_NAMES="$RELEASE_PROOF_DIR/hardware-names"
  export HARDWARE_SWEEP_RUN="$(jq -er .sweep_run "$RELEASE_PROOF_DIR/hardware-progress.json")"
  go run ./internal/tools/release hardware-sweep-review
  go run ./internal/tools/release hardware-sweep-review "$receipt" "$audit_evidence"
  ```

  Use the receipt printed by the first command and a one-line reference to the
  audit evidence. Leave the receipt pending if the audit can't confirm that
  the create never committed or that the object it created is gone. A review
  lets the sweep continue for that receipt and gives it no permission to delete
  anything. Resume the required set with `make test-hardware-release FROM=sweep`
  if the sweep was the first failed step, or use the first failed step as
  described below. For an interrupted extra run, resume with
  `make test-hardware-release EXTRA_CLI_TESTS=1`.

  Preflight checks the rest walkthrough's baseline and metadata peak against
  node headroom. The rest walkthrough creates and destroys its regular
  cluster, instance group, peering and file store before it starts its
  separate pool metadata check.
- The hardware results journal records the outcome and tier for each step.
  Set `FROM` to the failed step, such as `FROM=pipeline-recovery`, to resume
  with the same Git tree and landscape. If several steps failed or didn't
  start, name the first one in the order above. A resumed run must use the
  same capacity source. The receipt records it as `quota-prometheus` or
  `org-machines`. The resumed run starts with the
  preflight and the upgrade, even if the upgrade passed before. It runs the
  named step and every step without a pass. Tests that passed before the
  failure aren't run again, except `pipeline-core` when the upgrade isn't
  proven in this run. The journal names measured Tier 3 hardware failures and
  the checks waiting to be rerun. Tier 1 and the final sweep must pass on
  hardware. A provider failure blocks release. An explicit override entry can
  excuse an individual step only if the release notes name it. The sweep
  always has to pass.
- Every release runs every step of the required set. The runner also compares
  the checkout with the previous release's tag and names the type of release
  before it starts:

  | Type | What changed since the previous release |
  | --- | --- |
  | Security | Only Go, dependencies, workflows and the changelog |
  | Patch | Other files, but no schema and no saved state |
  | Minor | A schema, saved state or the minor version |
  | Major | The major version |

  Only a major release changes the steps. It adds an upgrade from each other
  release that still gets fixes. `RELEASE_TYPE` can name a stricter type, and
  the runner refuses a weaker one. The version comes from `RELEASE_TAG`, or else
  from the newest dated heading in `CHANGELOG.md`. Without `RELEASE_TAG`, a
  release candidate counts as minor.
  - The release proof works out the steps again from the tag. It refuses a
    receipt that leaves out a step, whatever type the receipt names.
  - `internal/hardwareset/paths.go` has rules for which steps test which
    provider files. They can't leave out a step while `smallerSets` in
    `internal/hardwareset/hardwareset.go` is `false`. No environment variable or
    make option changes that.
- The extra set repeats the hardware pipeline tests, and the create with an
  absolute cluster type, on each CLI version the required set didn't run them
  on. The release proof doesn't need it. Start it with
  `make test-hardware-release EXTRA_CLI_TESTS=1`. In a new proof directory that
  runs the required set first. Once `hardware.json` says the required set
  passed, the same command runs only the extra tests. They start only after
  every required step passed on hardware.
  - Stop the run whenever you like and start the same command again. Each test
    that passed is saved, and the run goes on with the others.
  - If extra tests are still waiting for servers, the run sweeps and reports
    the wait. Rerun with `EXTRA_CLI_TESTS=1 ACCEPT_TIER_3_HARDWARE_WAIT=1` to
    accept the wait, or continue the release with the saved required proof.
  - Results go into `hardware.json` beside the required steps, which the extra
    tests never change. The run ends with a list of every extra test as
    `passed`, `failed` or `not run`.
  - An extra test that wasn't run doesn't block the release. One that failed
    does, until someone records what it was, even if it passed when it was run
    again. Write the reasons as a JSON list and run
    `make test-hardware-release EXTRA_FAILURE_NOTES=/path/to/notes.json`.
    That saves them without running a test. The release notes include them, so
    keep names and logins out. A new failure of the same test needs a new
    reason.

    ```json
    [
      {
        "cli": "tofu/1.13.13",
        "step": "TestAccPipeline_RetryWhileCreating",
        "reason": "The region had no free server. The test passed the next day."
      }
    ]
    ```

To supply the release dispatcher with proof, add the two generated receipts
under `ci/real-api/release-proof/` in a signed commit whose only parent is
the tagged release commit. Keep that proof commit on a separate branch. Pass
its hash as `proof_commit` to **Dispatch signed provider release**. The
dispatcher checks the proof signature and compares the receipt trees with
the tagged tree.

The tagged tree can differ from the tested tree in the contents of
`ci/real-api/record.json` and `ci/real-api/hardware-record.json`, so the
records can be committed after the runs that write them. The hardware record
can also be new. [RELEASE.md](RELEASE.md#cut-a-release) has the order of
steps. A version 3 receipt carries three hashes for this:

| Field | Value |
| --- | --- |
| `tree` | The tested Git tree |
| `source` | The same tree with the contents of both records emptied. The dispatcher computes this hash for the tag, so it doesn't need the tested commit |
| `record` | The record file as that run left it. The tagged file must match it when the trees differ |

A changed file, mode, name or symlink anywhere else is refused, and so is a
record that isn't a regular file. Version 1 and 2 receipts lack these hashes,
so they cover only the exact tree they tested. The dispatcher also runs
`verify-release` on the tag, which checks the records' own hash of the
provider code.

Each receipt records the Go toolchain used for the provider builds. The
dispatcher compares it with the tagged `.go-release-version` and verifies the
required CLI versions and steps before building release artifacts.

The dispatcher also runs the CBD recovery test itself. Nothing is signed or
published unless its five gate cases pass. The jobs come from `main`, so the
tag's `ci.yml` and Makefile can't change what they check. Each case replaces
a cluster or a network that has a fixed `create_token` under
`create_before_destroy`. The cases stop an apply after the create or
interrupt a cluster claim. The next apply must keep the object and its UID,
send it no DELETE, and warn that the replacement adopted it.

Jobs `cbd-cases-terraform` and `cbd-cases-tofu` each install one CLI with
`main`'s pinned installer: Terraform 1.15.5 or OpenTofu 1.13.13. Each then
checks out the validated tag commit by SHA, runs the whole test with
`go test`, and uploads only the log. `verify-cbd-recovery` never checks out
the tag. It builds a checker from `main` and fetches each log by artifact ID.
The checker refuses a log whose digest isn't the one its upload reported. It
then needs the five cases to pass under their exact names. It refuses any
failure, any skip, and any case Go renamed with a `#NN` suffix. The jobs can
only read, and none of them gets a release secret. Repocheck holds all three
jobs' shape and keeps the pins equal to the `cbd-recovery` CI jobs. Those
jobs run `make test-fake-cbd-recovery` for earlier feedback on pull requests
and pushes.

The gate catches regressions and accidental breakage. It can't stop a hostile
change to the tag's test code. That code runs before the upload, so it could
print passing results or rewrite its own log. Code review guards against that,
as it guards against deleting the test.

When a Tier 3 check is waiting for hardware, rerun it after capacity returns.
If the release needs to go ahead first, the release operator can set
`accept_tier_3_hardware_wait` in the dispatch. The dispatcher still requires
passing kind proof for all five CLIs on the tagged tree.

To approve a partial hardware run after its sweep passes, write a JSON
approval for the intended release. Include every failed or unrun step and
give a public reason for each. Keep names and logins out of the entry.

```json
{
  "release": "v0.2.0",
  "steps": [
    {
      "cli": "terraform/1.16.7",
      "step": "pipeline-shared",
      "reason": "The lab window closed before the scale check."
    }
  ]
}
```

Use the original run's configuration and proof directory. Leave `FROM` unset
and run `make test-hardware-release RELEASE_TAG=v0.2.0 HARDWARE_OVERRIDE_FILE=/path/to/approval.json`.
This finalizes the saved progress without rerunning tests. The signed proof
commit records approval. The dispatcher matches it to the validated release
tag and includes each overridden step and reason in the published release notes.

## SDK verification

Run `make sdk-gates TREE=HEAD` to print the checks for a candidate.
Use a clean detached worktree for that commit. Set `BASE` to the full
commit ID of the comparison snapshot agreed for the release. Record both
IDs so another reviewer can repeat the comparison. The API version comes
from `ci/real-api/api-version` in the candidate checkout.

Run `make measure` on the base and candidate with the same method and compare
the reports. For each changed SDK behavior, run the new regression
test on the candidate, temporarily restore the previous behavior, and
confirm the test fails for the expected reason. Restore the fix and rerun
the test. For a validation check, also try an invalid input and confirm
the diagnostic identifies it. Save the commands and results with the
measurement reports. Keep the lifecycle traces unchanged.

## Set up

You need make, Go 1.26.12 or later, and Terraform or OpenTofu. On
macOS:

```sh
brew install make go hashicorp/tap/terraform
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
- `make doctor` checks the toolchain and reports missing tools for local tests
  and the kind stack.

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
- `make vulncheck` scans each release platform for reachable vulnerabilities
  under both the CI Go version and the release Go version. On Linux it scans
  every package. On darwin and windows it scans the root main package, the
  release's sole build target, and its imports.
- `make vulncheck-binary` builds each release platform with the release Go,
  `CGO_ENABLED=0`, `-trimpath`, explicit VCS stamping and the release linker
  flags, then scans the linked binary with govulncheck in binary mode. `make
  vulncheck-binary DIST=<dir>` skips the builds and scans every provider binary
  under `dir`. `BINARY_SHA256_MANIFEST=<file>` also records a fresh build's
  hashes by platform. The secret-free release validation job uses that form;
  the signing job compares its own binaries with those hashes before publishing.
  Findings fail both modes. Security exceptions permit early adoption of a
  fixed version and don't suppress current findings.
- `make zizmor`, which `make check` runs, builds zizmor with Cargo under your
  user cache directory. Cargo looks for configuration in every directory
  above its build, so the build refuses to start when that directory or any
  directory above it is writable by its group or by other users, is owned by
  anyone but you or root (an owner can change the mode whenever they like),
  or has an access control list that lets anyone but you add, change or
  delete what's in it. A `.cargo` directory in any of them, and the
  configuration files in it, get the same checks. On macOS the lists are read
  with `ls -lde`, and the deny entries macOS puts on home directories pass. On
  Linux the POSIX lists are read from their extended attributes, ignoring the
  mask. When the path goes through a symlink, the
  directories above the link and those above its target both count, since
  whoever can write the one that holds the link can point it somewhere else.
  It also refuses a cache directory that's a symlink or a file, and stops
  when there's no user cache directory at all. The error names the
  directory and the check it failed. To build somewhere else, create a
  directory only you can write, with parents only you or root can write, and
  set `ZIZMOR_CACHE_DIR` to its absolute path, as in
  `ZIZMOR_CACHE_DIR=/path/to/dir make check`. That directory and its parents
  get the same checks. Each run's build tree goes under it, with a Cargo home
  the runs share. A run holds a lock on its tree, so when one is killed
  before it can clean up, the next run finds the lock free and removes the
  tree. A tree whose lock isn't a plain file it can open stays where it is,
  and each run prints a warning naming it so you can remove it by hand.

### CI path selection

On a pull request, CI compares the target base with GitHub's merge commit.
Ordinary documentation changes run docs and basic repository checks. Examples
and documents used as test inputs also select the jobs that use them. Provider
changes run provider and demo unit tests, the case tables and acceptance.
SDK changes also run the SDK unit suite. Files at the repository root that
build the provider also select its checks and both unsigned release builds.

Changes to workflows, shared test inputs or Go module files select every
pull request job. Unclassified paths take the same route. Pull request jobs
use Terraform 1.17.3, OpenTofu 1.13.13 and formal seed 55.

Pushes to `main` and `release-v*`, the nightly schedule, manual CI dispatch
and release dispatch run every job. Full CI runs the supported CLI matrices,
formal seeds 55, 7 and 13, plan quality on both CLIs and all audit checks. Go
pull requests also run the complexity and provider file size checks. The final CI job
requires every selected job to succeed. A failed or skipped selected job
fails CI. Tests check that every pull request job and matrix entry also runs
in full CI.

Release dispatch passes the validated tag's commit SHA to the reusable CI
workflow. The release checks use that commit. Signing and publishing wait
for the full run and the existing release checks to succeed.

To add an input, update `internal/tools/cipaths/main.go` and `TestPathGroups`.
For a new job, update the classifier, its workflow condition and the final
CI job's dependencies.

### OpenSSF Scorecard

Full CI runs Scorecard on pushes to `main` and on the nightly schedule, which
covers each week. Scorecard measures the repository and its default branch.
The action runs on the default branch, including during release dispatch.
Other full runs use the same version of the Scorecard CLI because the action
requires the default branch. CI saves the JSON result as an artifact.

A release requires an overall score and each check score at least as high as
the committed `ci/scorecard-baseline.json`. Missing results, missing checks
and a pending baseline block the release. To record the first baseline, use
the JSON artifact from a successful full CI run on `main`, or measure the
repository with the matching Scorecard CLI and a read-only GitHub token.

### `make zizmor`

`make zizmor` audits the workflows with zizmor built from the pinned crate.
`make zizmor-test` proves that audit can still fail. A local run reuses a
saved build only when it meets Cargo's own freshness checks. The key
covers the crate pin, `ci/zizmor/Cargo.lock`,
`ci/zizmor/rust-toolchain.toml` and the build inputs below.

Run `make zizmor-clean` after changing inputs Cargo doesn't track. These
include native tools a build script runs, such as `ar` or CMake, tools the
linker calls, SDK contents and other files a build script reads without
declaring them. The command removes saved builds and keeps the shared
Cargo home. If you set `ZIZMOR_CACHE_DIR` for the build, use the same
setting for cleanup. The next `make zizmor` builds from scratch.

The build refuses directories, Cargo configuration files and cache entries
that other local users can write. It trusts your environment, including
`PATH`, your Rust toolchain and the Cargo configuration files you own.
When the build runs under your home directory, Cargo can still use settings
such as `SDKROOT` in the `[env]` table of `~/.cargo/config.toml`.

- The saved builds live in `zizmor-reuse` in your user cache directory. That's
  `~/Library/Caches` on macOS and `$XDG_CACHE_HOME` or `~/.cache` on Linux.
  It sits beside `zizmor-cargo-home`, so moving that cache directory, such as
  with `ZIZMOR_CACHE_DIR`, moves the saved builds too.
- The v7 reuse key hashes the name and value of every variable the build
  keeps from your environment. It keeps `PATH`, `HOME`, the rustup home
  and download settings, and network settings for Cargo, certificates and
  proxies. It drops `USER`, `LOGNAME`, `LANG`, `LC_ALL`, `TERM`,
  `CARGO_TERM_COLOR`, `RUSTFLAGS`, `RUSTC`, `CARGO_PROFILE_*` and `CC`.
- Cargo and the version checks share the same environment. The key includes
  the shared `CARGO_HOME` path. It records the layout of the private tree
  so each run can use a fresh directory. Both `CARGO_TARGET_DIR` and
  `CARGO_BUILD_BUILD_DIR` point to `target` in that tree, and `TMPDIR`
  points to `tmp` there.
- The key includes `cargo -V`, `rustc -vV`, rustup's `settings.toml` and
  the resolved paths and contents of both executables. With rustup proxies,
  it covers the proxies and the programs rustup selects in the build directory.
- The key hashes the resolved paths and contents of configured linkers and
  the default `cc` on `PATH`. It checks both because a linker setting can
  apply to only one target.
- Under the `lib` directory of `rustc --print sysroot`, the key records
  each file's relative path, size and modification time. This covers compiler
  libraries and the target standard library. Replacing a file while keeping
  all three values the same won't change the key.
- On macOS the key includes the SDK path and version from `xcrun`. Both
  queries use Cargo's configured `SDKROOT` and keep their lookup cache
  in the checked Cargo home. The build drops an inherited `SDKROOT`.
- The audit skips both lookup and saving when the lock names a non-registry
  dependency or an active Cargo `[source.*]` table sets `replace-with`,
  `directory`, `local-registry` or `git`. Cargo builds every time so edits to
  vendored packages take effect even when the lock still names crates.io.
- For lock file sources that start with `registry+` or `sparse+`, Cargo builds
  from files it extracted under `registry/src` in the shared Cargo home.
  Before lookup, the audit checks who can write there and hashes the file
  paths and contents for the packages in the lock. When Cargo extracts more
  packages, the audit includes them before saving the build.
- The reuse key includes the paths and contents of `config.toml` and `config`
  in the Cargo home and in each `.cargo` directory from the build directory
  up to the root. Cargo prefers `config` when both exist, but the audit checks
  both files. The key also includes the resolved paths and contents of
  programs the configuration names, such as compiler wrappers and target
  linkers. A top-level `include` in any of these files stops the run
  before it builds or reuses zizmor. Remove the include or set
  `ZIZMOR_CACHE_DIR` to a private directory where Cargo won't read that file.
- A saved build that another user owns, or that its group or other users can
  write, is built again and never run.
- When reuse is possible, two runs at once build zizmor once. The second
  waits for the first, then reuses its build.
- A saved build whose SHA-256 doesn't match its record is built again and
  never run.
- The run stops when another user could write `zizmor-reuse` or a directory
  above it.
- A fresh CI runner has no saved build, so each CI job still builds zizmor
  once.

### Go complexity and file size

Run `COMPLEXITY_BASE=origin/main make complexity-check` to check for named Go
functions over Sonar cyclomatic complexity 15. The check matches function
names, including receiver types, within each package directory. It fails
only when the number over 15 rises in a package. Editing an already-complex
function, renaming it, or moving it between files in the same package passes.
Moving it to a different package counts as new in that package.

`make provider-file-size-check` limits handwritten provider Go files to 500
code lines. It takes the provider packages from `go list -deps .` and excludes
the SDK, tests, generated files and `testdata`. The complexity check scans
tracked Go source. Both work without a product list. Use
[`make measure`](ci/measure/README.md) for a manual release comparison.

### Review records

- `ci/lifecycle-golden-refresh.tsv` records why an existing golden changed. New goldens, byte-identical renames and deletions need no row.
- `ci/deadcode-kept.tsv` gives a reason for retaining each reviewed unreachable function.
- `ci/tested-resource-attributes.tsv` preserves SDK assertions CI has already observed.
- `ci/sonar-issues.tsv` and the Go gosec budget record findings and suppressions a reviewer agreed to keep.
- `ci/secret-jobs.tsv` limits which jobs can read secrets.
- The download pins, dependency age overrides and security exceptions record deliberate supply-chain decisions.
- The public-text lists identify text the repository must keep out of public output and terms reviewers allow.
- `ci/scorecard-baseline.json` guards repository settings at release.
- `formal/mapping.json` links model cases to existing Go functions and tests.
- `formal/known-failures.txt` identifies replays that must fail until their fixes land.
- `internal/repocheck/testdata/testing-matrix-gaps.txt` records accepted gaps so a newly uncovered attribute gets flagged.

### SonarQube

CI runs the pinned scanner against a fresh private SonarQube service with
the Sonar way comprehensive profile for Go. The check looks at open code
smells, bugs and vulnerabilities in Go source. It skips tests, generated
files and vendored code. Security hotspots awaiting review need a row too.

Each finding needs a tab-separated row in `ci/sonar-issues.tsv` with its rule
key, package directory from the repository root, message, status and reason.
SonarQube matches approvals by rule, package directory and normalized message,
with runs of digits replaced by `<number>` and whitespace collapsed.
The gosec suppression check matches approvals by rule, package directory and
normalized statement text.
The first list records findings already on main as
`existing` with the reason `present on main when the gate began`. If a
reviewer agrees to keep a finding, use `accepted` and say why. Use
`false-positive` and explain why if the finding's wrong. The CI log shows
the finding, its line number and a row to fill in. Renaming the file or
moving its function within the package preserves the match. Each occurrence
consumes one approval. Fixing a finding passes without a ledger edit.

The gate verifies the reviewed generated exclusions and compares the indexed
main-source paths with tracked Go files. Run the issue-matching tests locally
or set `SONAR_CI_RUN=1` with the private service to run the scanner.

### Terraform provider lint

`make provider-lint` runs the pinned tfproviderlint analyzer over the Go
module. It compares findings by package directory, rule and message against
`PROVIDER_LINT_BASE`, which defaults to `HEAD` locally. CI uses the PR base,
so moving a warning to another file in the package preserves the match.

### Terraform example lint

`make examples-lint` checks Terraform and OpenTofu examples with pinned
TFLint. It compares findings by directory, rule and message against
`EXAMPLES_BASE`, which defaults to `HEAD` locally. CI uses the PR base.
Renaming an example file within its directory preserves its findings.

Registry snippets inherit the surrounding configuration's file layout and
Terraform and provider version requirements, so the gate skips those three
rules for registry directories. Registry snippets under
`examples/data-sources` may declare unused data blocks. The gate checks that TFLint initialized
each directory and rejects in-source ignores and symlinks.

### Static Terraform fixtures and Python in examples

`make test-hcl-ratchet` checks static fixture formatting and syntax.
Fixtures interpolated by Go format calls or assembled by concatenation are
checked after rendering by `make testacc-hcl`.

`make examples-python-check` rejects Python files, interpreter shebangs and
Python calls from example scripts and Terraform or OpenTofu `local-exec`.

### `make testacc`

Real Terraform against the fake, one lifecycle per resource. Each case checks
its resources are gone after the destroy. CI runs the same acceptance suite.

`make testacc-hcl` also checks the HCL the tests write for Terraform. The
Terraform 1.17.3 acceptance shards run this check on pull requests and in full
CI. It checks authored fixtures after the suite runs, including configurations
assembled dynamically in Go.
Terraform Plugin Testing appends its own import blocks, which the target
identifies separately.

- Tests run side by side against one fake, `TESTACC_PARALLEL` at a time, 8
  by default. The serial ones run first, one at a time. Lint fails a new test
  that doesn't call `t.Parallel()`, unless it calls `t.Setenv`, which Go
  keeps serial, or carries `//nolint:paralleltest // <why>`.
- Runs under `terraform`, then checks [coverage gaps](#the-testing-matrix).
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
| `TestAccGeneratedCreate_DeletesImportedHandoff/same-state` | OpenTofu has no `state_key` for sharing state between test runs |
| `TestAccKubeconfig_EphemeralKubeconfigDependsOnDoesNotDeferTheOpen` | It records a Terraform behavior that OpenTofu doesn't share |

- `TestAccImport_TenManagedResources` for `k0rdent_file_store` expects OpenTofu's error at the
  generated-configuration step. OpenTofu 1.12 and 1.13 write a map key like
  `10.0.0.31` without quotes, then can't read it back. The step fails once
  OpenTofu fixes that.

#### Terraform and OpenTofu versions in CI

CI tests the Terraform and OpenTofu versions one policy names, in
`internal/repocheck/cli_policy_test.go`. For each CLI, that's:

- Its oldest supported release. For Terraform that's 1.15.5, pinned for a
  large deployment. OpenTofu has none.
- The newest patch of each of its two newest minors, counting only stable
  releases at least a week old, none on a hold, and for Terraform none of
  1.16.0 to 1.16.4, which can empty the state file on an interrupt.
  HashiCorp fixes only its two newest minors.

A week is the release age `make pin-age-check` uses, and holds are in
`internal/repocheck/holds_test.go`. The HashiCorp hold's rule is one:
nothing HashiCorp released on or after 2026-12-05 until HashiCorp issues a
new release-signing key, or says automated upgrades are safe again and new
Terraform releases are coming out. Dependabot can't filter by date, so it
holds every HashiCorp update. This policy can, so it tests no Terraform
release from 2026-12-05 on, and still moves to an older one, such as
1.17.3. Lifting the hold lets both this policy and `make cli-pin` take
later releases. Full CI runs Terraform 1.16.7, 1.17.3 and 1.15.5 in
`testacc`, and OpenTofu 1.12.15 and 1.13.13 in `testacc-opentofu`. Pull
requests run only the newest of each. Terraform upgrade tests use the same
matrix as Terraform acceptance. Full CI runs recovery on Terraform 1.15.5
and 1.17.3. Pull requests run recovery on 1.17.3. OpenTofu upgrade and
recovery use 1.13.13 in both modes.

Each selected CLI version runs the acceptance package across five runners.
The shard lists come from `go test -list`, so new tests are assigned
automatically. `python3 ci/acceptance-shards.py list 1` prints the first
shard's tests. The acceptance records job checks that every listed test
reported a result and checks each Terraform version's combined coverage.
Use **Re-run failed jobs** to retry a failed acceptance run. The records job
uses the latest uploaded result for each shard in the workflow run and checks
that every shard tested the commit checked out by the records job.

The newest Terraform acceptance leg reports changes to the documented
managed fields exercised by passing SDK attribute assertions. Full CI also
checks them on Terraform 1.15.5. The record contains resource types and
top-level field names. To reproduce it locally, run
`make testacc TESTACC_ATTRIBUTE_RECORD=1` with Terraform 1.17.3, then run
`go run ./internal/tools/attributeproof`. The check fails if a field in
`ci/tested-resource-attributes.tsv` loses its passing assertion. New passing
assertions need no record edit.

- When a release qualifies under the policy, the nightly's
  `make cli-releases-check` fails, and the nightly-failing issue says so.
  It reads both projects' release records, and its log says when each newer
  release qualifies or which hold keeps it out. Pin each new version with
  `make cli-pin`, then move that CLI's versions in `.github/workflows/` in one
  pull request. Update the full matrices, the pull request pins in
  `internal/tools/cipaths/matrices.go` and the jobs that use the newest
  version. For example, Terraform 1.17.3 qualified on 2026-12-09,
  a week after it was released.
- `make cli-releases-check-test` runs the policy offline against release
  records written in the test: the week's edge, a hold, the refused releases
  and the oldest supported Terraform.
- A new minor also changes the versions in `docs/guides/support-matrix.md` and
  `docs/guides/getting-started.md`.
- `make workflow-actions-test` holds the newest two entries to adjacent
  minors, permits one older pinned Terraform line, and refuses any additional
  version. It also requires a matrix check name that shows its version and a
  job outside the matrix to use the newest release.

Every job installs its CLI with `make install-cli` and sets either
`TERRAFORM_VERSION` or `TOFU_VERSION` in the step's environment. The target
checks the archive against the SHA-256 in `ci/pinned-downloads.txt` before
unpacking the binary and printing its version. The workflow tests check that
CI passes the installed directory to Make and that release recovery uses the
installed binary by absolute path.
Terraform and OpenTofu pins use `major.minor.patch` with no leading zeroes in
any version number.

Moving a pin starts with its checksums. This writes the release's lines into
`ci/pinned-downloads.txt`, with where they came from and when the release
came out, and fails unless two sources agree on every platform:

```sh
make cli-pin CLI=terraform VERSION=1.17.3
```

- For Terraform, the sources are the release's `SHA256SUMS` and HashiCorp's
  Homebrew formula at the commit that moved it to that version. While the
  hold in `internal/repocheck/holds_test.go` covers Terraform, that commit
  has to have reached GitHub before the hold began, by GitHub's own record
  of the push, since a commit's date is whatever its author set. Without
  that, the second source is the Internet Archive's copy of each archive,
  captured before the hold began. When neither has the version, find
  another source from before then and write it in the comment above the
  release's lines. Once the hold is lifted, the formula counts whenever it
  was pushed.
- For OpenTofu, the sources are the release's `SHA256SUMS`, whose signature
  has to verify against OpenTofu's published key, and the SHA-256 GitHub
  computed for each asset at upload. It needs `gpg`.
- Set `GH_TOKEN` if GitHub's API refuses an unauthenticated request.
- `go test ./internal/tools/repoaudit` fails while a workflow installs a
  version with no lines, or lines are left that no workflow installs.
- `make docs` fails when `terraform` isn't on `PATH`, since `tfplugindocs`
  would otherwise download one it can't check.

Every configuration that installs a provider from a registry, other than
this one, pins it to one version and commits its `.terraform.lock.hcl`:
the walkthrough's `nodes/` and `examples/live/storage`, both with
`hashicorp/kubernetes` 2.38.0. The tests run `init -lockfile=readonly`, so
init installs only a package whose checksum is in the lock, whatever
signature it carries. `go test ./internal/repocheck` fails on a configuration
like that without a tracked lock for the version it pins, and on Go code
that writes one. To move the version, change it in `main.tf` and run
`terraform providers lock -platform=linux_amd64 -platform=linux_arm64
-platform=darwin_amd64 -platform=darwin_arm64` in that directory.

#### Release age

Every third-party download CI runs by checksum is in
`ci/pinned-downloads.txt`: Terraform, OpenTofu, syft, the zizmor crate, the
SonarQube image and the `hashicorp/kubernetes` provider the example lock
files hold. Each release there has a line with the vendor's release time.
`make pin-age-check` reads `git blame` for when each release's lines were
committed, and fails when that was less than a week after the release. A
compromised release is usually found and pulled within days, and a
signature doesn't help when the signing key is the thing that leaked.
`internal/repocheck/pin_age_test.go` sets the week, once, and Dependabot's
cooldown has to match it.

- The check needs the whole history. It fails in a shallow clone, and CI
  runs it in the records job, which fetches everything.
- A line not committed yet counts as committed now, so a local run refuses a
  too-new pin before it's committed. A line whose commit is dated after the
  run's time, beyond ten minutes of clock skew, is refused, since a future
  date would make a too-new pin look old enough.
- For Terraform and OpenTofu, a release counts as taken up when a workflow
  first named it, if that was before its pin. Three releases CI took up
  early, before this check, are listed in `earlyAdoptions` with why.
- The nightly's `make pin-dates-check` holds each release time to the
  vendor's own record: HashiCorp's releases API, GitHub releases, crates.io
  and Docker Hub. A time written by hand can't make a pin look older.
- `go test ./internal/repocheck` fails when a release has no time, when a
  file that uses a pin holds another version or checksum, or when any other
  tracked file holds a SHA-256 that isn't in the pin file. The few files
  that hold other kinds of SHA-256 are listed there with why.

The same week holds for every other third-party version the repository
pins: each requirement and versioned replacement in `go.mod` and in the CI
tools' `go.mod` files under `ci/`, each action a workflow or local action
pins by commit, each Go tool the Makefile pins by a `*_VERSION` variable or a
literal `@version`, golangci-lint's version in `ci.yml`, the Rust channel in
`ci/zizmor/rust-toolchain.toml`, and Go itself. `make dependency-age-check`,
in the records job, reads `git blame` for when each was pinned and refuses
one pinned less than a week after it came out. The inventory refuses a
Dockerfile or Containerfile `FROM` line, an `action.yml` or `action.yaml`
outside the local actions and workflows it reads, and a Makefile `*_VERSION`
assignment with `:=` or `=` instead of `?=`. Each refusal names its file and
line. The offline inventory test walks the tracked tree for these shapes
and fails on one the inventory neither classified nor refused.

- The check reads release times from their sources when it runs. Go modules
  and the Go toolchain use the module proxy's `.info` time. A Go tool uses
  the later of that time and its GitHub release's publish time when the
  repository has that release. An action uses the later of its commit's date
  and its release's publish time, after checking that the tag in each pin's
  comment is the pinned commit. The commit date is the fallback only when
  GitHub says the release doesn't exist. Any other release lookup error
  fails the check. Rust uses the `date` field in its official channel
  manifest.
- GitHub requests use `GITHUB_TOKEN` when it's set, so a runner doesn't need
  unauthenticated API capacity. A Dependabot pull request changes `go.mod`
  alone. It needs no release-file update or follow-up commit.
- A Dependabot pull request can still fail when its bump also raises an
  indirect requirement that's under a week old. Dependabot's cooldown covers
  only the module it updates. The error gives the time the version turns a
  week old. The pin's date is its commit's, so rerunning the job fails the
  same way. After that time, comment `@dependabot recreate` for a new commit.
- `go test ./internal/repocheck` stays offline. Source fixtures cover every
  kind of lookup, failed action release lookups, the gap between a Go tool's
  two release times, and a `go.mod`-only bump on both sides of the week's
  edge. A module requirement and a Makefile tool with the same path and
  version have separate lookup keys and release records, so only the tool
  takes a later GitHub release time.
- A version on several lines of one file is judged by the earliest pin.
  A version taken up early, before this check, is listed in
  `earlyDependencyAdoptions` with why. An entry nothing pins any more fails
  the check, so the bump that moves past it deletes the entry too.
- A Go module in `go.mod` or a pinned Go toolchain may use a security
  exception, below. While the version is under a week old at the
  run, the current `ci/security-exceptions.txt` must hold its line. Once the
  version is a week old, the copy in the commit that pinned it can show it
  was excepted then, after the current line is deleted.

#### Explicit dependency-age overrides

The pull request that adds an entry to `ci/dependency-age-overrides.txt`
approves the override. Put the entry in the commit that pins the version.
Each row has the pin's file, module, version, UTC expiry, advisory IDs or
`-`, required pins or `-`, and the reason. Write `go` for a Go toolchain.
Requirements in the root and CI Go manifests, workflow Go pins, and the
release Go pin all use this format.

A module can cover a requirement only when the entry names its exact
module, version, and expiry and its own `go.mod` requires that version.
Each expiry ends no later than seven days after that target was released.
Remove targets at expiry, and keep any remaining targets in the row. If the
primary expires first, a required target can move to a row of its own with
the same expiry, advisory, and reason. A row with an expired target fails
while any of its targets is under seven days old. Once every target in the
row reaches its normal seven-day date, the
expired row stops causing a failure and only warns. The warning names the
row and says "expired, safe to delete". The row then approves nothing, but
the pinning-commit checks still apply, so a pin committed after the expiry
still fails. The
check uses the pinning commit once the normal wait has passed. If a later
commit deletes the row after the wait, reviewers can still find the entry
in the pinning commit even when the final diff has no row. That commit's
copy of the file must pass as a whole, as of that commit. A problem in any
row means it approves nothing. The check compares the version with the pin
in the target branch's merge base and in each parent of the pinning commit.
A pin's own override error, such as a failing copy in its pinning commit,
never cancels a security exception. The exception admits the pin as if no
override existed. A problem in a row of today's file still fails the check
on its own, with or without an exception. Vendor holds and vulnerability
scans still apply.

#### Security exceptions

A Go module version in `go.mod` or a Go toolchain version can be taken up
before it's a week old for one reason: it fixes a vulnerability this
provider's code calls. Each such version has a line in
`ci/security-exceptions.txt` with the module, the version, the advisory, who
approved it, when, and why. Go uses the `golang.org/toolchain` module and the
exact toolchain module version the age check reads.
`make security-exceptions-check`, in the govulncheck job, holds every line
to the rule:

- For a module, `go.mod` in the pinning commit's parent has to require a
  version the advisory affects, and govulncheck has to report the advisory as
  called at that exact version. An update from an already-fixed version, or a
  module the parent didn't require, can't take an exception, and neither can
  a module either go.mod replaces. For a Go
  toolchain, the scan uses the newest earlier version the advisory affects.
  Each scan installs the pinned govulncheck into a temporary GOBIN and scans a
  temporary copy of the tracked tree, including go.sum. The copy's go.mod
  changes to select the module or Go version, then `go mod tidy` adds that
  version's sums to the copy's go.sum. A Go scan also installs and runs
  govulncheck under that Go. The real tree doesn't change. An earlier version
  this code can't build with can't be scanned, so its line fails. A vulnerability the
  code doesn't call fails no check, so its fix waits the week like any update.
- The advisory can't affect the version on the line. `go.mod` has to require
  a module version, or a Go pin has to name the exact toolchain version. For
  Go, the current scan can't report the advisory as called either. The job
  fetches the whole history for blame and the parent requirement. The history
  reader is injected in the offline rule tests.
- A line fails once its version is a week old, by the module proxy's release
  time, so it gets deleted and the list stays short.
  `make dependency-age-check` fails on it too.
- No hold may cover a module. A hold wins, and
  `internal/repocheck/holds_test.go` says how to take up a held vendor's
  fix by hand.
- CI's other inputs get no manual security exception: the modules under
  `ci/`, the actions, the version-pinned tools and the pinned downloads.

`go test ./internal/repocheck` checks each line's form, the pins and the
holds without the network. It checks the rule itself against module and
standard-library govulncheck output recorded in
`internal/repocheck/testdata/govulncheck`. It also checks the installation and
scan commands and the temporary tree's module and toolchain edits without
running those commands.

### The testing matrix

[docs/testing-matrix.md](docs/testing-matrix.md) names, for every attribute
of every resource, the acceptance tests that import it and change it. No
test declares what it covers. `make testacc` runs the suite with a recorder
around the provider, which writes down what each test made the provider do.
PR acceptance checks the fresh Terraform observations against the schema and
gap list so new uncovered cells fail immediately. Release CI compares those
observations with `ci/testing-matrix-record.jsonl` and the generated page
because those files describe a complete release test run.

- A gap is a cell no test covers yet. The page shows it as gap, and each one
  is a line in `internal/repocheck/testdata/testing-matrix-gaps.txt`. A cell
  with no test and no line fails. When a test closes a gap, the release
  regeneration removes its line.
- A change to an attribute that only sometimes replaces, such as
  `ssh_access`, counts for its update cell whether the plan updates it in
  place or replaces the resource. The page says which it saw.
- A test that runs a built provider binary has to add `matrixTestEnv(t)` to
  the command's environment, or the check fails.

Upgrades aren't on the page and the check doesn't gate them.
[`make upgrade-test`](#make-upgrade-test) is what gates upgrades.

Before release, regenerate the record, page and gap list, then commit them.

```sh
make testing-matrix
```

`make testing-matrix-check` verifies the page against the committed record.
`make testing-matrix-page` regenerates it from that record.
Both refuse a record from a run that failed, ran only some tests or stopped
early, or one where a test skipped, which the check names. A test here skips
only through `skipTest`, which notes the skip in the record.

### The ownership table

`internal/ownership` lists what each command does to an object, for every
resource, for what state holds, what the platform has under the name, and what
proves that the two belong together. `ends.go` has the expected ends, and each
names its rule. `impossible.go` has the cases that can't happen, with the
reason. [ADR 4](docs/adr/0004-create-ownership.md) explains the rules.

`TestOwnershipTable` in `internal/provider` runs every possible cell against
the fake, with the steps that Terraform's core takes. Run it with
`make test-case-tables`, which `make check` and CI also run. Race builds
skip this test because the independent cells take too long under the race
detector. `TestRecoveryWithChangedConfiguration` runs the same way. A cell without an expected end fails, and so does one that ends
differently.
`TestAccOwnership_CellsOnTheCLI` runs a part of the cells with the real CLI, so
that the steps in the table test stay true. `make testacc` runs it before the
acceptance tests, unless `RUN` or OpenTofu narrows them.

```sh
make test-case-tables
make testacc
```

If you change who may write or delete an object, change the table first and see
the cell fail.

### `make demo`

Builds the provider, starts the fake, then applies, re-plans, scales, imports
and destroys.

- The fake pins an unversioned cluster type, returns relative paths and adds
  node pools. A clean re-plan exercises these behaviors.
- Each of those behaviors is described in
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
  the platform moves. `internal/k0rdent/fake/churn.go` has the rules.
- `TestPerpetualDiffCoversEveryResource` fails when a resource has no case.

### `make plan-quality`

The walkthroughs apply against the fake and must replan without drift.
In each full walkthrough, renaming the cluster or changing one security group
rule port must plan one update in place with zero unknown values.

### `make walkthrough-test` and `make walkthrough-api-test`

Follow [docs/guides/walkthrough-hardware.md](docs/guides/walkthrough-hardware.md) and
[docs/guides/walkthrough-api.md](docs/guides/walkthrough-api.md) against the fake. A page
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
  no input file only when no build override is requested. Any build override requires the file. The cluster's own API server is required by `nodes/`, so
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

`make testacc` runs the ordinary pipeline cases with the rest of the suite.
When CI selects acceptance, it checks those cases on all Terraform and
OpenTofu versions in the matrix. `make testacc-pipeline` runs those cases
on their own. The default API is local, and the HTTP backend runs in
process on loopback with basic auth.

| Workflow step | Acceptance test |
| --- | --- |
| Run init, create from a saved plan, plan clean, adopt without a platform write, adopt again with the state gone, then apply a saved destroy plan | `TestAccPipeline_AdoptBeforeDestroy` |
| Pull the same HTTP state in a fresh working directory after reclaiming the dead runner's lock | `TestAccPipeline_RecoverAfterRunnerLoss` |
| Set the token before the initial apply, reuse it on recovery, and keep it out of the saved plan and state | `TestAccPipeline_RecoverAfterRunnerLoss` |
| Keep the untainted cluster in state when the active-state postcondition fails after a create timeout | `TestAccPipeline_RetryWhileCreating` |
| Retry while the cluster is still creating. The plan waits on an update and the apply keeps the UID | `TestAccPipeline_RetryWhileCreating` |
| Retry after the cluster is active and get an empty plan for the same UID | `TestAccPipeline_RetryAfterCreationSettles` |
| Lose the runner after the create is accepted. Recover with the original token and record the same UID without a second accepted create | `TestAccPipeline_RecoverAfterRunnerLoss` |
| Record nothing over a cluster with a missing or different token, tell the operator how to proceed, and leave the cluster alone in the destroy | `TestAccPipeline_RefuseAMissingOrWrongToken` |
| Keep token recovery scoped to the configured cluster ID, project and region | `TestAccPipeline_CreateTokenChecksProjectAndRegion` |
| Leave a cluster that reused the old name alone | `TestAccPipeline_LeaveAReusedNameAlone` |
| Apply a saved destroy after the name is reused, clear state and leave the replacement alone | `TestAccPipeline_SavedDestroyLeavesAReusedName` |
| Meet a cluster that reused the name in the state that created the original, and with a destroy saved from a second state. On hardware it's the release proof for both separate cases | `TestAccPipeline_ReusedName` |
| Destroy the recorded cluster when its configured version would be refused on upgrade | `TestAccPipeline_DeleteWithARefusedVersion` |
| Record an empty row when adopt-only finds no cluster, and apply a no-op saved destroy | `TestAccPipeline_SkipDestroyWhenNoClusterExists` |
| Adopt and destroy a cluster that is still creating | `TestAccPipeline_DeleteWhileCreating` |
| Adopt and destroy a failed cluster, or retry with identical inputs before adopting and destroying the replacement | `TestAccPipeline_CreateFails` |
| From empty HTTP state, run the import guide's module to adopt a failed or still-creating cluster without a platform write, then destroy the same UID through a saved plan | `TestAccPipeline_RecoverFailedClusterFromEmptyState` |
| Move a singleton cluster to a keyed address without replacement or a platform write | `TestAccPipeline_MoveToTheKeyedAddress` |
| Refuse a second HTTP state's create on an occupied ID and leave the first state and cluster unchanged | `TestAccPipeline_TakenIDSecondState` |
| Set and clear ordinary tags through saved plans, preserve the create token and UID, and get an empty re-plan after each change | `TestAccPipeline_TagChangesKeepTheCreateToken` |
| Scale a GPU pool from zero to one and back through saved plans while preserving the CPU pool count and cluster UID. No version is set anywhere, and the plan has no warning | `TestAccPipeline_ScalesAnEmptyPoolUpAndBackToZero` |
| Finish a saved rename and scale update after runner loss without resending the accepted rename | `TestAccPipeline_KilledUpdate` |
| Kill the update that renames a cluster and grows its empty pool, finish it from a fresh directory, then scale the pool back to zero. On hardware it's the release proof for the two cases above | `TestAccPipeline_KilledScaleFromZero` |
| Replay the same saved apply when a DELETE or PATCH did not reach the platform | `TestAccPipeline_UnansweredWrite` |
| Set the configured token on an existing cluster, then adopt the same UID from fresh state | `TestAccPipeline_TokenToAnOlderCluster` |
| Run the checks that only refuse something, or change nothing on a server, on one shared cluster. On hardware it's the release proof for the separate cases | `TestAccPipeline_SharedCluster` |
| Destroy clusters that are still creating, one after the other, and stop if the pool doesn't get a server back. Only a hardware run needs it | `TestAccPipeline_EarlyDeletes` |
| Run every check of a new cluster on one cluster, apart from the five that keep their own and the early deletes, and the same workflow on each other pinned CLI. Only a hardware run needs it | `TestAccPipeline_NewReleaseCluster` |
| Run the two upgrade cases below on one cluster the previous release created. Only a hardware run needs it | `TestAccPipeline_PreviousReleaseCluster` |
| Upgrade state written by the previous release, plan it clean, set its create token, adopt it with the state gone and destroy the same UID from a saved plan | `TestAccPipeline_UpgradeFromPreviousRelease` |
| Scale a cluster the previous release created, then set its create token, move the singleton to its keyed address and destroy the same UID in the original state | `TestAccPipeline_ScaleAClusterFromThePreviousRelease` |

`make testacc` also grows a CPU-only cluster's GPU pool to one node and back
in `TestAccCluster_GrowsAnEmptyPoolWithNothingSet`.
`TestAccCluster_GrowthThePlatformDropsFailsTheApply` uses a platform that
accepts the growth and settles without the node. The apply has to fail and the
next plan has to show the growth again.

On Unix, `make testacc` runs
`TestAccInstanceGroup_RefusesInterruptedReplacementWithoutToken` with Terraform
and OpenTofu against the local fake. The test holds the replacement create
until the runner exits. OpenTofu can retain the old binding. The test checks
the original UID if that happens and runs the next plan without editing state.

With either value of `allow_replace`, the plan must propose a single create
and show the import command. The retry must receive a 409 without updating
or deleting the group. After explicit import, apply must preserve the new UID
and the next plan must show no changes.

- The repository check requires a named pipeline acceptance test for each
  step and a row for every pipeline acceptance test.
- A hardware run leaves out the separate cases whose assertions another test
  holds on a cluster it has anyway. The fake and kind run both. `MergedCases`
  in `internal/testmatrix` names, for each of those cases, the checks that hold
  its assertions. Most are checks of `TestAccPipeline_NewReleaseCluster`.
- Five tests always keep clusters of their own on hardware. `RequestedTests` in
  `internal/testmatrix` lists them: a retry while the cluster is creating, a
  retry after the create settled, recovery after runner loss, a destroy with a
  refused version, and a reused name. No other check counts for them. A skip
  fails the release run, and a hardware override can't excuse them.
- A failed check on the shared cluster doesn't stop the others. The next check
  that needs the state adopts the cluster again first. If the shared cluster
  itself can't be created, no check runs and the step fails.
- The shared cluster's one destroy loses two answers, a 504 and a dropped
  connection, so it holds both `delete-504` and `delete-drop` of
  `TestAccPipeline_UnansweredWrite`.
- The previous-release workflow runs in the separate upgrade stages under
  [`make upgrade-test`](#make-upgrade-test) or
  [`make upgrade-test-real`](#make-upgrade-test-real).
- The kind and hardware release runners check the indexed pipeline cases
  against the API. The empty-state recovery test runs on the fake, which
  seeds both cluster states on demand. Some live cases need reservations. The scale case uses the
  configured worker pool and scales down when reservations are available.
  See [`make testacc-real`](#make-testacc-real) for setup.
- The real token scope case checks that a different ID or project cannot adopt
  the cluster and that a regional cluster type mismatch fails at plan. Its
  project check needs a second authorized project in the same region.
- On kind, the two failed-create cases use a separate capacity blocker with
  the same cluster type and node pools. `make testacc-pipeline-real` excludes
  these cases. `ACC_REAL_PIPELINE_NODE_POOL` can override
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

On the fake, the upgrade target also applies a display name change without
refreshing state from v0.1.0. It checks that the GPU pool keeps its label
and taint. The real API target omits this case because it uses the fake
pool's metadata.

- The previous release is the newest one `CHANGELOG.md` dates that the cache
  or both registries can supply. Only the newest may be missing from them, since the
  release pull request dates it before it's published.
- The test reuses the version and platform archive under
  `k0rdent/upgrades` in the user cache directory (override with
  `UPGRADE_CACHE_DIR`) only when its SHA-256 matches the checked-in lock.
  Otherwise the mirror command downloads the archive with three tries. Read-only `init` checks the archive hashes before any case
  runs. Every case installs from that mirror, with this tree's build beside
  the checked release.
- The cases are each resource's acceptance configuration and every
  directory of the previous release's `examples/walkthrough` from its tag,
  but `nodes/`, plus `full-everything`, `full/` with every build switch on.
  The walkthrough runs one directory at a time, with the values a reader
  picks from `look/`, and with the commands the removed script ran: the
  previous release applies and plans, then this build runs `show -json` on
  the old state, plans and destroys.
- After an empty plan in `cluster/`, this build sets a create token and moves
  the cluster to its keyed address in the same state. It then adopts the
  cluster again from an empty directory and an empty backend, and destroys it
  from that state with a saved plan.
- `TestAccPipeline_ScaleAClusterFromThePreviousRelease` upgrades a `cluster/`
  of its own and requests one more worker.
  It then sets a create token and moves the cluster to its keyed address in
  the same state before destroy.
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
  On hardware, `full-everything` has its own names for the store, network
  and subnets. If its only failure is the file store and scoped reads confirm
  the server holders are gone, the remaining directories run and the step
  still fails. A resumed release sweeps first. If a store was removed by hand,
  the sweep accepts the service's 404 for that address and the failed step
  can run again.
- `PREVIOUS=0.1.0-rc.2` selects that release from the same cache or
  registries. Accepted findings from other releases
  aren't read, so read such a run, don't gate on it.
- `DIRS="look cluster"` runs only those walkthrough directories, without the
  acceptance configurations, and skips the coverage check.
  `UPGRADE_EXCEPT="cluster"` leaves those directories out instead and keeps
  the coverage check. Set one or the other. `UPGRADE_RUN` names one test to
  run in place of all of them.
  `UPGRADE_KEEP=1` keeps each case's working directory and says where.
  Set `UPGRADE_ONE_FULL=1 UPGRADE_EXCEPT="full"` to check `full/` on the
  cluster already used by `full-everything/`. If you select directories with
  `DIRS`, include `full-everything` and leave out `full` to use this setting.
- Every `init`, including mirror verification, gets three attempts with a
  90-second deadline each. `UPGRADE_INIT_TIMEOUT` changes that per-attempt
  deadline in seconds.
- In `make upgrade-test-real`, each command that signs in waits
  `UPGRADE_PACE` seconds first.

To pin a new previous release, verify its GitHub release's `SHA256SUMS`
signature as described in [SECURITY.md](SECURITY.md#release-signatures). Add
`internal/acceptance/testdata/upgrade-locks/vVERSION.lock.hcl` using the
existing locks as a template. Copy each provider ZIP's SHA-256 digest into
the `hashes` list as `zh:<digest>`. Both CLIs use the same archive hashes.
The suite requires hashes because read-only `init` also accepts locks that
specify only a version.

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

- On this machine, the kind stack [`make real-api-stack`](#set-up-the-stack)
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
  with its workers and one host. The hardware upgrade matrix leaves out
  `cluster-own-project` and turns off `full/`'s `webhook` and
  `own_project` switches, as the hardware check does.
  When the region reports zero share types, `full-everything` also leaves
  `file_store` off. The run logs why and still checks coverage for every
  other supported resource.
  `REAL_API_CLUSTER_TYPE` names the cluster type to build and
  `REAL_API_ADDRESS_POOL` the pool to take subnets from, since on a shared
  landscape the first one `look/` lists may be someone else's.
  The landscape's API version comes as hardware mode takes it: read from the
  API's images in `REAL_API_KUBE_CONTEXT`, or as `REAL_API_VERSION` states
  it. The run refuses to start when the two differ or neither is set.

Either way, the run says at the start which API version it meets and where
that came from, so an upgrade result never reads as proof for another API
version.

The test adds any file store exception for this run to a copy of the
landscape's `notUpgraded` list. A landscape's credential gets ten token
mints a minute, so the run waits `UPGRADE_PACE` seconds, 7 by default, before each
Terraform command that signs in. A run takes hours. `UPGRADE_CLIS`,
`PREVIOUS`, `DIRS`, `UPGRADE_EXCEPT`, `UPGRADE_RUN`, `UPGRADE_KEEP` and
`UPGRADE_ONE_FULL` work as in `make upgrade-test`.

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
export K0RDENT_REGION="<region id>"
export K0RDENT_PROJECT="<project id>"
export K0RDENT_CLIENT_ID="<client id>"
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
| `make sweep` | nothing, it deletes | Cleanup of the recorded run passed |

Run the preflight first. `LIVE_CONFIRM` has to name the endpoint's host:

```sh
make live-preflight
LIVE_CONFIRM=api.example.com make live
```

### `make live`

The same steps as `make demo`, against the real API.

- Tries a destroy on the way out, after a failure or ctrl-C too. Automatic cleanup stops when recovery can't prove the original cluster UID. It names the scoped import ID and the preserved state instead of suggesting a destroy against an unverified workspace.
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

`fakedrift record` accepts only loopback Host values and requires a new output
file for each recording. `fakedrift compare` escapes control characters in
field names when it prints differences.

Fix discrepancies in the fake or explain each exception in
`ci/fake-drift-accepted.json`. Scope an exception to `kind` or `hardware`
when only that environment produces the difference. An entry without a
scope applies to both.

Set `in_flight` on an entry for a field that the API sends only while an
operation runs. A run's reads can miss that moment, so such an entry can go
unused. Name the exact field.

The full kind comparison fails if it finds an unexplained difference or
an unused exception that applies to kind. The
[hardware comparison](#make-real-api-check-hardware) runs with `-partial`.
It rejects unexplained differences and lists unused exceptions in
`compare.txt`. Check those entries against the operations the run covered.
A passing kind run cannot establish whether a hardware-only exception is
still needed.

The kind check seeds reservation capacity through the release fixture. Its
walkthrough starts with a system node and one worker, then drains the
system pool and grows the worker pool by one. The API requires reservations
to resize nonempty pools, including on the mock stack. The same fixture
also backs the live lifecycle's growth and upgrade checks.

When every step passes, the check writes `ci/real-api/record.json`. Commit it
with the release evidence. It lists the managed resource types observed in
Terraform state before verified cleanup. The release check requires each
type named in `ci/real-api/required-managed-resources`.

PR CI runs the real-API checks' negative controls against local stand-ins.
Release CI runs `make real-api-record-check` because refreshing the record
requires a local kind stack running the real API.

| Hash | Covers | Release check |
| --- | --- | --- |
| `fake` | The fake, the API client and its spec, `fakedrift`, the accepted list, the lifecycle and the check itself in `internal/realapi` | `make real-api-record-check` with the API version in `ci/real-api/api-version` |
| `code` | Everything in `fake`, plus the provider, `make live` and the walkthroughs | `make real-api-record-release-check` |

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
  installs. The API source's `go.work` at tag v1.3.3 declares `go 1.27.5`.
  With automatic toolchain selection, an older Go downloads that version on
  first use.

1. Check out the API's source at the version `ci/real-api/api-version` names,
   and point the setup at it:

   ```sh
   export REAL_API_SOURCE="<path to the API source>"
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
  without it. A run without it takes both out again. Setup records the
  project's UID in `.live/real-api-kind/other-project-uid` after creating it.
  It reuses an existing project only when that record matches. An older setup
  with no record is refused. Verify that you own the project and record its
  current UID yourself, or delete it and let setup create it again. The env
  file names them in `REAL_API_OTHER_REGION` and `REAL_API_OTHER_PROJECT`
  only when they're there.
- It issues the two service accounts and writes `.live/real-api-kind.env`,
  mode 600, which git ignores. `REAL_API_ENV_FILE` puts it elsewhere.
- It also issues 12 service accounts with the project account's roles and 12
  with the organization's, in `REAL_API_PROJECT_CLIENTS` and
  `REAL_API_ORG_CLIENTS`. The API gives an account ten tokens a minute, and
  every Terraform command takes one or two. `make test-kind-release` gives each
  command the account with the most tokens left, so it drops the fixed pauses
  that one account needs. It also polls every second and runs up to eight
  pipeline tests at once. `TestAccPipeline_TagChangesKeepTheCreateToken` stays
  on one account, uses up its tokens and checks that the provider waits out the
  429. A stack without the extra accounts keeps the pauses and runs one group
  of pipeline tests at a time.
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
| `REAL_API_ORG_CLIENT_ID`, `REAL_API_ORG_CLIENT_SECRET` | A service account scoped to the organization, with `compute-admin`, `organizations-admin` and `iam-viewer`, for the walkthroughs, as `docs/guides/walkthrough-hardware.md` lists them |
| `REAL_API_CLUSTER_TYPE` | A cluster type in the region with a worker pool and two or more `available` versions. `make live` uses it too, and a skipped step fails the check |
| `REAL_API_WALKTHROUGH_GAPS` | What the stack can't do that a walkthrough asks for. `subnet-cidr`: the stack answers a subnet's CIDR without allocating it from the pool, so `full/` doesn't check it. `no-file-store`: no storage service, so `full-everything` leaves `file_store` off. `no-hosts`: no server for an instance group's host, so `full-everything` leaves `instance_group` and `vpc_peering` off. A separate check uses two zero-host clusters to create one side of a peering, verify both re-plans and audit inventory after destroy. The built-in kind stack uses `subnet-cidr no-hosts`. A storage-free stack can skip file stores with `no-file-store`, which leaves the run short of the release record's managed-resource coverage floor. The record lists each gap. Default none |
| `REAL_API_KUBE_CONTEXT` | The stack's kube context. The API version is read from its images. Default `kind-k0rdent-rc5` |
| `KIND_NAMESPACE` | The API source Makefile's `KIND_NAMESPACE`, used for workflow-worker kubectl operations |

### `make real-api-check-hardware`

The kind lifecycle creates an empty instance group. Hardware adds host
allocation, storage, and VPC peering. This check runs `look/` and then `full/`
with the hardware switches on, against the fake and the landscape through
the same recorder, then runs `fakedrift compare`. It creates a cluster and
hosts, or an instance group alone when the cluster is disabled.

With `cluster` on, preflight chooses a worker pool that can run a node
within its bounds and the project budget. A second pool participates if
it fits. The check keeps writable ClusterType defaults and adds distinct
labels and `PreferNoSchedule` taints. It requires an empty replan after
create and update and verifies the platform pool's labels and
`effective_taints`. It observes how existing Nodes pick up changes and
checks that new Nodes register with the new metadata. A Node-local taint
survives an empty plan and stays out of the platform pool's
`effective_taints`. The check removes the taint and its temporary plan.

The runner needs `kubectl`, workload API network access and permission to
read and update Nodes. `REAL_API_NODE_WAIT` sets the convergence window
in seconds. Without it, Nodes get as long as other late values. The kind fixture uses two worker pools
backed by mock reservations and checks the platform pool values. The
hardware stand-in also exercises Kubernetes Node reads and writes.

After each apply, the check reruns the plan until it's clean, evaluating each
plan's saved JSON. Some values can come late: a state, a count, the
API endpoint, a VPC, a host's addresses, a peering. While one of them isn't
consistent yet, the check waits and reads again, and it takes a late value into
state only if a second read or the configuration shows that it's right. Any
other drift fails the run at once, and so does a value that belongs to another
object. `REAL_API_SETTLE_WAIT` limits the wait in seconds. Without it, the wait
is as long as one operation may take, because that's how long a late server can
need.

Once the plan is clean, the check compares the whole state with the platform,
also the values that never changed: pools and hosts with the layout, the
endpoint and CA, the VPCs, both sides of the peering and the SSH lines. The
platform promises no order for a host's addresses, so those lines count as a
set. The result says so if their order changed.

For the workload credential and plan timing check, use a healthy
hardware walkthrough. Record the region, project, ID, and UID from its create
response. Read the scoped cluster just before and after the credential
handoff and compare both UIDs with the create UID. Record the handoff's
request path and check that it is
`GET /v1/regions/<region>/projects/<project>/compute/clusters/<id>/kubeconfig`
with that same scope. Keep the downloaded kubeconfig in a private file.
Compare its endpoint and CA with the workload's and verify the two commands
return the same `kube-system` namespace UID. Use a context established from
the created workload independently of the download.

```sh
kubectl --kubeconfig="$downloaded" get namespace kube-system -o jsonpath='{.metadata.uid}'
kubectl --context="$verified_workload_context" get namespace kube-system -o jsonpath='{.metadata.uid}'
```

Use the same CLI and inputs as the walkthrough. Keep the first plan after
apply and the settled plan, their exit codes and elapsed times. For each saved
plan, keep its JSON in the private proof directory.

```sh
plan_exit=0
"$walkthrough_cli" -chdir="$walkthrough_dir" plan -input=false -detailed-exitcode -out="$plan_file" || plan_exit=$?
printf 'plan exit %s\n' "$plan_exit"
if [ "$plan_exit" -eq 0 ] || [ "$plan_exit" -eq 2 ]
then
  "$walkthrough_cli" -chdir="$walkthrough_dir" show -json "$plan_file" > "$plan_json"
fi
```

Inspect managed changes, drift, and check results even when the plan exits with
code 0. Compare any
late values with scoped API reads. Require a quiet plan with the expected
passing checks within the configured settlement deadline. Record when the
drift first clears.

An apply gets three times `K0RDENT_OPERATION_TIMEOUT` plus 30 minutes.
A destroy gets one operation window for each resource in the longest
chain of deletes, at least three windows, plus 30 minutes. It uses four
windows if state is unreadable. Each window is at least 3 hours.
`REAL_API_COMMAND_LIMIT` is in seconds and must allow at least three windows.
For apply and destroy, the runner uses the longer of the command limit and the
time allowed for the sequence of operations. At the
limit, the command is interrupted, then killed with its children after
`REAL_API_KILL_GRACE` seconds (600 by default).
`make live-storage` keeps its three-window apply and destroy limits.

The hardware run polls every 10 seconds. The loopback stand-in can set
`K0RDENT_POLL_INTERVAL` with `REAL_API_HARDWARE_TEST_LOOPBACK=1`.
The release driver pins 10 seconds for every step and includes it in the
scope checked on resume.

A plan, plain apply, or destroy retries temporary read failures for up to
30 minutes, or `REAL_API_READ_WAIT` seconds. Earlier attempts are kept as
`<step>-try-<n>.log`.
Before applying the full example or pool metadata, the runner saves the
names and parents of planned creates in the side's `planned.json`.
If the state is missing or unreadable after an apply, the results list those
objects, since nothing can tell which of them exist, and the run fails.

Neither target forwards `TF_VAR_*`, `TF_CLI_ARGS*`, `TF_WORKSPACE`,
`TF_DATA_DIR` or `TF_REATTACH_PROVIDERS` from the shell, since they could leave
out what the record says a run covered. `make live-storage` keeps the cluster
type and the inputs of its claim, and its results name the ones that were set.

Preflight reads the project's enforced node quota using the project's
organization. Set `REAL_API_ORGANIZATION_ID` if the credential cannot
discover it. `REAL_API_NODE_BUDGET` can lower the quota or supply a limit
when the project has no enforced node quota. A type or quota that cannot
accommodate any worker skips pool metadata checks and records why. A pool
that can run a node but cannot grow still runs the create, update and
Node-local checks. The regular walkthrough keeps its build switches.

It refuses to start unless `REAL_API_CONFIRM` names the endpoint's host, and it
refuses localhost, where `make real-api-check` runs. Before it creates
anything, a preflight reads the landscape: the credential's token, the region,
the project, the current cluster type version, the address pool and, with
file stores on, a share type. Each read retries temporary failures for up
to 10 minutes. The results name the available version pinned for the
landscape, and preflight sizes the run from that version's pools. The
fake pins the current version of its own type.

| Build switch in `full/` | Here | Why |
| --- | --- | --- |
| `cluster` | On | Cluster lifecycle, pool metadata and Kubernetes Node checks |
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

The runner reports the result of comparing the fake with the landscape
separately. The walkthroughs decide whether the run passes. A difference
between the two recordings, or a comparison that didn't run, leaves the record
with `"fake drift": "FAIL"`, and such a record is no release evidence. Both
recordings stay in `.real-api/hardware/<run>`. Fix the fake or
`ci/fake-drift-accepted.json`, then judge the saved recording again:

```sh
make real-api-fake-drift RUN_ID=rapi-hw-42
```

It needs no landscape or credential. It runs the walkthroughs against this
tree's fake, compares them with the saved recording and changes only that
verdict, in `results.txt` and in the record. Without `RUN_ID` it takes every
run in the record that has no comparison that passed. It refuses a recording
once the provider, the walkthrough or the harness has changed since the run.

When every walkthrough passes, it writes `ci/real-api/hardware-record.json`: the
landscape's label, the API version and where it came from, the code hash, the
build switches and the resources covered. A record names each run that wrote it
and what that run covered. Runs on the same code and API merge only under an
explicit deployment label, so a landscape run in pieces still covers it all
together. Records under the generic `hardware` label never merge.
`make real-api-record-kind-release-check` checks the exact source tree and
reports any missing hardware coverage during the kind rehearsal.
`make real-api-record-release-check` and the release workflow require hardware
coverage for every resource kind omitted from the kind run. They fail with a
list of the missing kinds, for example `kind only, no hardware for: k0rdent_file_store`.

The release report counts hardware coverage only when the code and API version
match the release. If the record lists steps, both the walkthroughs and the
drift check must pass. Repeating a run ID replaces its previous coverage.
The report uses the combined resource lists from individual runs. For older
records without those lists, it uses the saved total.

| Variable | Value |
| --- | --- |
| `K0RDENT_ENDPOINT` | The landscape's gateway, https |
| `REAL_API_CONFIRM` | The endpoint's host, to confirm the landscape |
| `K0RDENT_REGION`, `K0RDENT_PROJECT` | Where to build. The walkthrough takes them from here, not from what `look/` lists first |
| `K0RDENT_CLIENT_ID`, `K0RDENT_CLIENT_SECRET` | A service account scoped to the organization, with `compute-admin`, `organizations-viewer` and `iam-viewer` |
| `REAL_API_CLUSTER_TYPE` | A cluster type in the region with two worker-role pools for the metadata check. For a three-node budget with a standalone control plane, choose two zero-minimum worker pools and a type whose group defaults fit after the cluster workers are released. A type with one worker at most shows growth from zero to one |
| `REAL_API_VERSION` or `REAL_API_KUBE_CONTEXT` | The landscape's API version, stated, or a kube context to read it from the API's images. The record says which |
| `REAL_API_LANDSCAPE` | A deployment-specific label for the record, never a host name. Default `hardware`, which is ineligible for merging |
| `REAL_API_CAPACITY_WAIT` | How many seconds the run waits for free servers before its second cluster and before the growth. Default: 10800 |
| `REAL_API_ORGANIZATION` | The organization the quota checks read. Default: the first `look/` lists |
| `REAL_API_ADDRESS_POOL` | A pool that isn't routable. Default: the first active one |
| `TF_VAR_probe_image` | Image for the peering probe. It needs `sh`, `nc`, and `head`. Set this to use a registry the workload cluster can reach |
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
the pod and claim. It checks that Kubernetes reclaimed the bound volume
before it destroys the cluster.

```sh
LIVE_CONFIRM=api.example.com make live-storage
```

It needs:

- A kubeconfig whose server the machine running Terraform can reach
- A cluster type with a worker pool, and room for one node. `LIVE_WORKERS`
  raises the count
- `kubectl` and permission to get the bound persistent volume in the
  workload cluster
- An image with `sh` the cluster can pull. `TF_VAR_probe_image` names a
  mirror
- Registry access for `terraform init`, to fetch `hashicorp/kubernetes`

Results go to `.live/storage/results.txt`. `make live-storage-validate`
checks the configuration without an endpoint and creates nothing.

The class must have the `Delete` reclaim policy. Set
`TF_VAR_storage_class_name` to name an existing class. Otherwise, the
hardware storage step checks for a default class and uses it if present.
If the cluster has none, the run installs a temporary node-local provisioner
with the `Delete` policy and records the source of the class in its results.
The fallback requires permission to install the provisioner and its RBAC in
the workload cluster. Set `REAL_API_STORAGE_PROVISIONER_IMAGE` or
`REAL_API_STORAGE_HELPER_IMAGE` to use a mirror.

### `make testacc-real`

The acceptance suite from `make testacc`, against the API the provider's
variables name instead of the fake. `ACC_REAL_CONFIRM` has to name the
endpoint's host:

```sh
ACC_REAL_CONFIRM=api.example.com ACC_REAL_CLUSTER_TYPE="<cluster type id>" \
  ACC_REAL_WORKER_POOL="<its worker pool>" make testacc-real
```

| Variable | What it is |
| --- | --- |
| `ACC_REAL_CLUSTER_TYPE` | A cluster type in the region with a worker pool. The tests build clusters from it |
| `ACC_REAL_WORKER_POOL` | That cluster type's worker pool, the fake's `gpu-workers` |
| `ACC_REAL_ORGANIZATION` | The project's organization. Optional: the tests that name it skip without it |
| `ACC_REAL_ADDRESS_POOL` | An address pool in the region, for subnets. Optional, as above |
| `ACC_REAL_GAPS` | What the landscape can't do, from `no-file-store`, `no-hosts` and `subnet-cidr`, as `REAL_API_WALKTHROUGH_GAPS` names them. The tests that need it skip |
| `ACC_REAL_OTHER_REGION`, `ACC_REAL_OTHER_PROJECT` | A second region the landscape lists and a project locked to it, as `REAL_API_OTHER_REGION` and `REAL_API_OTHER_PROJECT` name them on a kind stack built with `REAL_API_SECOND_REGION=1`. Optional: the region mismatch tests read them |
| `ACC_REAL_TOKEN_SCOPE_PROJECT` | Optional for release runners, which create a temporary project in the same region by default. Set it to a second project the credential may read to reuse that project. The project case skips when a standalone acceptance command runs without this variable |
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

### `make sweep`

Against a real API, set `HARDWARE_SWEEP_NAMES` and `HARDWARE_SWEEP_RUN` to the
list and run ID of the run you want to clean up. Only a loopback API can be
swept by the `acc-` prefix.

```sh
HARDWARE_SWEEP_NAMES="<run list path>" HARDWARE_SWEEP_RUN="<run id>" \
  SWEEP_CONFIRM=api.example.com make sweep SWEEP_REGION="<region id>"
```

- Uses the provider's endpoint, project and credential variables.
  `SWEEP_CONFIRM` has to name the endpoint's host.
- Deletes an `acc-` project only once it's empty in every region.

### Drift against a live API

Keep what `make live` made, then refresh and plan a few minutes apart. A plan
that doesn't exit 0 is a finding.

- `.live/kept.tfvars` holds the variables the run ended on: the cluster id,
  the worker count after the scale, and the cluster type and version the
  upgrade pinned. Without the version, every plan moves the cluster back to
  the unversioned reference. Without the type, it lands on whichever type
  sorts first in the catalog.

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

## Expected output that looks like a failure

- **"Provider development overrides are in effect"** on every command. The
  local build is in use, as intended.
- **Don't run `terraform init` with `dev_overrides`.** There's nothing to
  install.
- **An empty cluster-type list in `make live-preflight`.** A pass. See
  [Seed a cluster type](#seed-a-cluster-type).
- **`apply ... 0 worker(s)` in `make live`.** The default worker count is
  zero. Growing the pool needs a platform with API v1.3.2 or later. See
  [scaling limits](docs/guides/apply-lifecycle.md).
- **`SKIP scale` in `make live`.** With `LIVE_WORKERS=1`, the runner tries
  to grow the pool from one worker to two. API v1.3.1 requires a bound
  infrastructure reservation for this change. Setting the worker count
  does not create a reservation. A skipped scale step prevents
  `make real-api-check` from writing a passing record.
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
| `make zizmor` reuses a build after a native tool, SDK file or build script input changed | Run `make zizmor-clean` with the same `ZIZMOR_CACHE_DIR` setting, then run `make zizmor` again |
| `make zizmor` says a directory is writable by its group or other users | Fix that directory's mode, or set `ZIZMOR_CACHE_DIR` to a private directory. See [`make check`](#make-check) |
| `make zizmor` says a directory has an access control list that lets someone write it | Remove that entry (`chmod -a` on macOS, `setfacl -x` on Linux), or set `ZIZMOR_CACHE_DIR` to a private directory |

## Reporting a result

Open an issue with the command, the PASS and FAIL lines (`.live/results.txt`
for a live run), the failing step's full output, and your Terraform or
OpenTofu version. Never paste a client secret, a token or a kubeconfig.
