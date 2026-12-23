# Real API runners

The `internal/realapi` package and `internal/tools/realapi` command run the real-API check, hardware mode, `make live` and `make live-storage`. The real-API record job verifies the recorded run when CI selects it. TESTING.md describes the make targets and their inputs.

## The record

The record holds two hashes, because it vouches for two things.

- The fake hash covers the fake, the API client and its spec, fakedrift, the accepted differences, the lifecycle and the record check. The real-API record job checks that hash and the API version. A provider-only change can use the existing record.
- The code hash adds the provider, `make live` and the walkthroughs. Only a release is held to it, so each release has run end to end without every merge asking for a run.

`ci/real-api/paths` is read from the tree being hashed, so a release branch's tag is hashed by that branch's own lists. `readPathLists` rejects an entry that isn't exactly one path matching a file, because a typo or trailing comment would otherwise shrink what a hash covers, silently.

`Hashing` versions how `TreeHash` and `ListHash` hash. A record is checked by the version it names, since a release branch's tag is checked by main's code. Version 2 hashes Go files by tokens, so a comment-only change needs no new run, but directives such as `//go:build` still count. Changing the hashing needs a new version.

`CheckRecord` for a release names the resources only kind ran and those a hardware record covers, but doesn't fail on them. The release decides. `mergeHardwareRecord` keeps the union of runs on the same code and API under an explicit deployment label, because a deployment whose quota fits only part of the walkthrough runs it in pieces. Records under the generic `hardware` label don't merge.

The release report counts hardware coverage only when the code and API version
match the release. If the record lists steps, both the walkthroughs and the
drift check must pass. Repeating a run ID replaces its previous coverage.
The report uses the combined resource lists from individual runs. For older
records without those lists, it uses the saved total.

## Kind stack and deployment gaps

A kind stack allocates no subnet from a pool, runs no storage service and has no host for an instance group. `kindGaps` changes the copied walkthroughs for each gap `REAL_API_WALKTHROUGH_GAPS` names, and fails when the line it changes has moved.

- `subnet-cidr` drops full/'s check that each subnet is inside its pool, on the real side only.
- `no-file-store` leaves `file_store` off.
- `no-hosts` leaves `instance_group` off, and `vpc_peering`, which peers with the group's VPC.

Gaps that turn a resource off change both sides' copies. Otherwise the fake records requests the stack never got and the compare reads them as drift.

The kind check runs a full comparison with `-landscape kind`. It fails on unused exceptions that apply to kind. Hardware runs use `-partial -landscape hardware`. They report unused entries in `compare.txt` for review. Both modes reject unexcused differences and fail if they cannot write the comparison. Only a hardware run can show whether a hardware-only exception still applies.

A skipped step proves nothing, so a `SKIP` in `.live/results.txt` fails the check.

## Token mints

A credential gets ten token mints a minute, and `make live` mints one per command. `tfRun.pace` waits before each command that signs in, and the check sleeps `REAL_API_MINT_PAUSE` (60 seconds by default) before `make live` because the drift legs just used some of the minute's mints. `get` waits out a 429 on the call or on the mint as Retry-After asks, twice at most, so a busy credential and a refused one read differently. `state rm` reads no API, so it needs no pause.

## Hardware mode

Hardware mode runs look/ and full-everything on a deployment with hardware to cover what kind can't. It creates real hosts for hours.

- `webhook` and `own_project` stay off: kind covers both, a webhook to an address nobody serves gets turned off partway through a long run, and a project of its own needs organizations-admin.
- `REAL_API_BUILD_OFF=cluster` allows a group-only run, because a deployment can hold more pools than its quota gives servers for a cluster and a group at once. `grow` then adds a host to the group's pool, read from state, through `worker_counts`.
- Both sides put "Terraform provider automated test" in display names and descriptions, so what a killed run leaves reads as safe to delete.
- `LandscapeAPIVersion` fails when `REAL_API_KUBE_CONTEXT` and `REAL_API_VERSION` are both set and differ, or neither is set, so no run reads as proof for an API it didn't run.
- Terraform 1.16.0 to 1.16.4 can crash on one interrupt while two creates wait, and empty the state file (hashicorp/terraform#39287, fixed in 1.16.5). The cleanup interrupts Terraform and the state is all that says which hosts it made, so `newHardwareRun` refuses those versions.
- `cleanup` destroys against the deployment directly, not through the recorder, which may be gone. `summary` also asks the deployment for objects with this run's id, because state can miss what the platform made after a crash or kill.

## make live

- The create pins the oldest cluster type version, because the unversioned reference binds the latest and leaves nothing to upgrade to. The upgrade then pins the newest, which must update in place and never replace, and moves to the unversioned reference.
- The pool starts as low as the cluster type allows. The [API contract](../../internal/k0rdent/spec/openapi.yaml#L869) lists a missing infrastructure reservation as a reason for HTTP 422. The compute service can admit growth from zero before the first reservation exists. Whether the workflow can finish depends on the [deployed version](../guides/apply-lifecycle.md). To test a pool with existing nodes, set `LIVE_WORKERS=1` or higher.
- The runner skips scaling only when the platform reports HTTP 422 because the existing nodes have no reservation. A skip leaves scaling unverified. An empty pool that fails to grow fails the step.
- Import resolves the project the way the provider block does, so the id names its region and project. While the import step has the cluster out of state, cleanup imports it back first or the destroy can't find it.
- `writeKeptVars` saves a kept cluster's final variables so a later command doesn't plan it back to its starting size, type or version.
- `removeState` deletes state files after a destroy, so a later command can't read or destroy objects that no longer exist.
- `CheckDestroyedProject` reads the regional lists before the project is removed from state, since the gateway stops serving them once the project is gone.

## make live-storage

A kind stack (`MOCK_MODE=true`) hands over a kubeconfig for a mock server, so the run fails there by design. No `KUBE_*` variable or `KUBECONFIG` reaches Terraform, because with a null host the kubernetes provider falls back to them.

A full destroy opens the cluster's kubeconfig, which fails for a `failed` cluster. `destroyAll` then drops the kubernetes resources from state and destroys the cluster alone. A full destroy that fails on a healthy run is still reported as a finding.

## Local safety

`privateDir` refuses a symlink or another user's directory, which anyone can plant first under a shared `/tmp`, and reads the mode back after chmod because a filesystem that ignores modes lets chmod succeed and change nothing. Terraform runs in its own process group so a terminal's ctrl-C reaches only the runner, which sends one interrupt. Two make Terraform exit at once and can lose state.
