# Fake test mutation results

The mutations ran against the fake and were removed afterward. The CLI runs used Terraform 1.17.3 and OpenTofu 1.13.13 with `TF_ACC=1`. The unmodified object takeover and failed read tests exited 0 on both CLIs. For each mutation in those tests and in the CLI destroy tests, both CLIs exited 1 and reached the assertion listed below. The runner models and late value fixtures ran without `TF_ACC` and exited 1 with the mutation in place.

## Object takeover and state after a failed read

In `internal/provider/takeovers.go`, return `func() {}, true` before `takenOverKey.get` for IDs starting with `acc-order-claim-` or `acc-row-stay-`. Run these leaves with `go test ./internal/acceptance -count=1 -timeout=4m -parallel=3 -v -run`.

| Test filter | Observed failure on both CLIs |
| --- | --- |
| `^TestAccExplicitCreate_RenameAfterTheClaimKeepsTheObject$/^network$/^(looking\|under-way\|finished\|out-of-time)$` | All four phases reported a DELETE during the rename. The finished case returned success with the UID in state and no object on the platform. |
| `^TestAccTwoRows_AStoppedReplacementKeepsItsObject$/^network$/^(serial\|parallel)$` | Both leaves reported one DELETE, expected zero. |

In `internal/provider/cluster_create_outcome.go`, call `resp.State.RemoveResource(ctx)` and return when `resp.Diagnostics.HasError()` just before the check for an empty observed UID or null state. Run `^TestAccCreate_FailedReadKeepsTheObject$/^(first\|later)$/^cluster$` with the same command. Both leaves reported `no k0rdent_kubernetes_cluster.test in state` on both CLIs.

## Pipeline recovery and cleanup

| Planted fault | Test and observed failure |
| --- | --- |
| Drop the UID and token comparisons for the held create | `TestPipelineLostCreateRefusesUnconfirmedOwnership` reported `<nil>` for both a different UID and a different create token on both CLIs. |
| Report success after an accepted DELETE | `TestAccPipeline_RecoverAfterRunnerLoss` reported success with no confirming read and found the same UID still deleting on both CLIs. |
| Count a replan read as an apply read | `TestPipelineSavedPlanRetryRegeneratesPlan` found one read and one kind resume in the stub apply, expected neither. |
| Treat cleanup HTTP 504 as fatal | `TestPipelineCleanupRetriesUncertainDelete` stopped after three requests where the two leaves expected five and six. |
| Remove the deadline for a desk response | `TestARequestThatCannotBeAnsweredStopsItsCase/the_answer_can.t_be_written` hit the 35-second test timeout while the desk write was still pending. |

`TestExtraRunReportsUnfinishedHardwareWait` failed when the extra run exited 0 with cases still waiting. The wait is now reported after the sweep. Tests also check that accepting the wait leaves a failed sweep visible.

## Sweep inventory and receipt recording

`TestSweepProxyKeepsUnansweredCreateInInventory` and `TestSweepProxyRequiresTheRunEndpoint` failed before the recorder wrote a receipt before sending a create and required the run's private endpoint. `TestHardwareSweepResumesAfterReviewedCreate` proved that a committed create with a 502 and an empty inventory blocks the sweep until its original list records a review. The Linux test for a torn-list lock failed at seven seconds with the old blocking lock restored. The bounded lock passed at five seconds. The focused Windows test cross-compiled and needs a Windows runtime to check the same deadline there.

The old pipeline recorder test forwarded the 201 but reported zero receipt errors. It now removes the list after the fake receives the request and checks for one pending receipt, a reported scope and UID, and the unchanged 201. Removing the pre-request recording step made that test report zero errors again. It also made `TestTheRecorderRefusesCreateWithoutAPendingReceipt` report one create upstream and a 201 where it expected zero creates and a 503. Both tests passed with request recording restored.

## Checks for late values and lost writes

| Planted fault | Test and observed failure |
| --- | --- |
| Skip the final check after a quiet plan | `TestRestChecksQuietSnapshot` received `<nil>` after the fake supplied bad final values. |
| Accept incorrect late values | `TestRestChecksQuietSnapshot` and the late value tables rejected the result. The cases include API endpoint and CA, host and pool counts, VPC and peering data, and file store exports and grants. |
| Omit the receipt written before a create | `TestSweepKeepsInventoryWhenRecorderIsKilled` found an empty inventory after the fake committed the create and the recorder died before the answer. |

The operator-only export and 31-second read each failed before their fixes. The storage test now checks the preferred export against the provider's export selection. The read test checks that the settlement deadline reaches late reads.

## Server capacity and return timing

| Planted fault | Test and observed failure |
| --- | --- |
| Skip the resume drain before admitting more cases | `TestAResumeWaitsForItsEarlierServers` found the next case started at zero seconds, before the earlier servers were free. |
| Treat foreign usage as free or assign a lost create to another reservation | `TestLedger` and `TestLedgerCountsACommittedCreateWithoutItsAnswer` saw zero held servers, expected one. |
| Grow using a cached spare count while `used` is missing | `TestGrowthWaitsWhenQuotaOmitsUsage` saw the case take a second server immediately. The corrected model grows after a fresh reading. |
| Start the return clock early | `TestAReleaseIsTimedFromItsClustersAbsence` found it started at 1m1s instead of 7m or 4m in its fixtures. |
| Extend the quota outage deadline or remove the desk deadline | `TestAnOutageStopsTheRunAfterAnHour` reported no stop. See the desk response test under [Pipeline recovery and cleanup](#pipeline-recovery-and-cleanup). |

## Destroy checks and cleanup

| Planted fault | Test and observed failure |
| --- | --- |
| Report success after an accepted DELETE | `TestAccPipeline_DeleteWithARefusedVersion` found no read after the last DELETE and read the UID still deleting. `TestAccPipeline_ScaleAClusterFromThePreviousRelease/walkthrough/cluster/scale-token-move-and-destroy` caught the same fault when destroying from the original v0.1.0 state. The unmodified original-state replay exited 0 on both CLIs with `UPGRADE_TEST=1 UPGRADE_PACE=0`. |
| Refuse destroy when `adopt_only` is unset | `TestAccPipeline_DeleteWithARefusedVersion` failed the saved destroy apply with `Planted refused destroy`. |
| Force a retry after a healthy accepted DELETE | `TestAccNewCluster_ARealRefusalGetsOneMoreDestroy` reported that destroy failed although the platform accepted the delete. |
| Hide failure to clean up a short cluster or admit the next case anyway | `TestAFailedCleanupIsFoundInTheLog` failed when `the cleanup destroy FAILED` was ignored. `TestOnlyALeftoverStopsNewStartsPastTheGate` saw a later case run after a cleanup failure. |
| Allow a DELETE in the trace of an empty saved destroy plan | `TestAccNewCluster_EmptyDestroyRejectsAWriteOnTheWire` reported that the planted DELETE passed the request check. The test holds the running CLI at its backend lock while it injects the DELETE into the fake. Both CLIs passed after the check was fixed. |
