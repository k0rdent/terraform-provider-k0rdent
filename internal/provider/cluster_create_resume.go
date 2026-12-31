package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func (u *clusterUpdate) finishPending(ctx context.Context, editContext func() context.Context) (resumed resumable[clusterModel], done bool) {
	r, plan, resp := u.r, u.plan, u.resp
	if u.unconfirmed && u.state.State.ValueString() == stateDeleting {
		resp.Diagnostics.Append(tearingDownCluster(stateDeleting).diagnostics...)
		return resumable[clusterModel]{}, true
	}
	failureWatch := u.failureWatch()
	classified := false
	resumed = resumable[clusterModel]{
		kind: nameCluster, resourceName: ResourceName(clusterResourceSuffix),
		timeout: plan.Timeouts.Create, fallback: clusterStates.timeout(r.meta.Wait),
		wait: func(ctx context.Context) error {
			return u.waitForCreateRecovery(ctx, failureWatch)
		},
		// Keep the confirmed state until the planned edits succeed.
		observationOnly: u.mixed || u.retag,
		read:            u.resumeRead,
		errorState:      u.resumeErrorState,
		waitsOutFailed:  clusterWaitsOutFailed(plan.OnFailed.ValueString() != failedKept),
		identityError:   reportClusterIdentityError,
		classify:        u.classifyClusterResume,
		afterRead:       u.afterResumeRead,
		resumeUnknown:   u.unconfirmed && u.state.State.IsNull(),
		replace: func(ctx context.Context) string {
			return u.unknownFailureAdvice(ctx) + failedAdvice(u.record.recoversUnattended(plan.OnCreateTimeout))
		},
		reportWait: func(err error) bool {
			if failureWatch.state == stateDeleting {
				resp.Diagnostics.Append(tearingDownCluster(failureWatch.state).diagnostics...)
				return true
			}
			event := stoppedCreateWait{err: err, latest: failureWatch.latest, sawActive: u.wasBuilt() || u.createSucceeded}
			advanced := advance(createEvidence(u.record), event)
			classified = u.record.pending() && advanced.finding == createProvenFailed
			u.record = advanced.record
			v := resumedFailureVerdict(event, advanced, classified, resumedFailure{sent: writtenSoFar(ctx),
				window: r.meta.Wait.ProvisionalFailureWindow, kept: plan.OnFailed.ValueString() == failedKept,
				timeout: configuredTimeout(ctx, plan.Timeouts.Create, clusterStates.timeout(r.meta.Wait), &resp.Diagnostics),
				needed:  wholeWindowTimeout(r.meta.Wait)})
			resp.Diagnostics.Append(v.diagnostics...)
			return len(v.diagnostics) != 0
		},
	}

	if u.resumesCreate() {
		if !resumed.finish(ctx, *u.req, resp) {
			// Preflight may already have seen settlement. Confirm that
			// observation before calculating any edits against it.
			return resumed, u.unconfirmed && u.stopOnChangedSettlement(ctx, editContext, resumed)
		}
		done = u.stopAfterRecovery(ctx, editContext, &resumed, classified)
		return resumed, done
	}
	// A new create token still has to be written, once the cluster is back.
	return resumed, !u.mixed && !u.retag && resumed.finish(ctx, *u.req, resp)
}

func (u *clusterUpdate) classifyClusterResume(_ context.Context, got clusterModel) (string, bool, error) {
	state := got.State.ValueString()
	switch state {
	case settledState:
		return state, false, nil
	case creatingState, updatingState:
		return state, true, nil
	case failedState:
		if u.keepCancellation(got.failed.Reason) {
			u.resp.Diagnostics.AddWarning("The cluster create was cancelled", "`on_failed` is `keep`, so the cluster stays in state as failed with reason CANCELLED."+createFailurePostcondition)
			return state, false, nil
		}
		err := fmt.Errorf("the cluster reads `failed`%s", got.failed.Detail)
		return state, false, failedClusterWait{error: err, reason: got.failed.Reason}
	case stateDeleting, deletedState:
		return state, false, platformRefusal{fmt.Sprintf("the platform reports the cluster as %q", state)}
	default:
		return state, false, fmt.Errorf("the final create readback reports no usable lifecycle state")
	}
}

func (u *clusterUpdate) afterResumeRead(ctx context.Context, got *clusterModel) diag.Diagnostics {
	var diags diag.Diagnostics
	u.observed = *got
	if !u.mixed && !u.retag && got.State.ValueString() == settledState {
		diags.Append(u.checkRecoveryEvidence(ctx, *got, false)...)
	}
	return diags
}

func (u *clusterUpdate) waitForCreateRecovery(ctx context.Context, watch *clusterCreateObservation) error {
	what := "the cluster to finish creating"
	if u.state.State.ValueString() == failedState {
		what = "the cluster to come back from `failed`"
	}
	err := u.r.waitForCluster(ctx, u.h, what, afterAcceptedWrite(u.r.meta.Wait, watch.read(u.h)))
	u.sawBinding = u.sawBinding || watch.sawBinding
	u.sawActive = u.sawActive || watch.sawActive
	if watch.createSucceeded && watch.firstExecution == u.successExecution {
		u.createSucceeded = true
	}
	var failed failedClusterWait
	if errors.As(err, &failed) && u.keepCancellation(failed.reason) {
		// Confirm the same terminal verdict before reporting retention.
		return nil
	}
	return err
}

// keepCancellation reports a cancelled create that `on_failed = "keep"` asks to
// keep. Otherwise the apply fails, and the next plan replaces the cluster.
func (u *clusterUpdate) keepCancellation(reason string) bool {
	if reason != string(k0rdent.StateReasonCANCELLED) || u.plan.OnFailed.ValueString() != failedKept {
		return false
	}
	return u.h.uid != "" && !u.retag && !u.mixed
}

func (u *clusterUpdate) failureWatch() *clusterCreateObservation {
	watch := &clusterCreateObservation{uid: u.h.uid, createdHere: true}
	watch.firstExecution = u.successExecution
	return watch
}

func (u *clusterUpdate) resumeRead(ctx context.Context) (clusterModel, bool, diag.Diagnostics) {
	a := u.h.get(ctx)
	u.observeRecoveryAnswer(a)
	prior := u.observed
	// A refused edit must not leave a pool in state that the cluster lacks.
	if len(addedPoolIDs(u.plan.NodePool.Elements(), prior.NodePool.Elements())) != 0 &&
		len(addedPoolIDs(u.plan.NodePool.Elements(), u.confirmedPoolCounts)) == 0 {
		prior.NodePool = u.plan.NodePool
	}
	got, readback, diags := u.r.projectAnswer(ctx, a, prior, clusterAnswerProjection{phase: "readback", action: "read the cluster", waitVPC: true}, u.resp.Private)
	if a.kind == clusterSame && got.State.IsNull() {
		diags.AddError("Could not confirm the resumed cluster is ready",
			"The cluster read returned no lifecycle state. Nothing was written. Plan again to retry readiness.")
	}
	if readback && !diags.HasError() && !u.mixed && !u.retag {
		diags.Append(recordUnmanagedPoolCounts(ctx, u.resp.Private, got, a.cluster)...)
	}
	return got, readback, diags
}

func (u *clusterUpdate) resumeErrorState(ctx context.Context, st *tfsdk.State, last string) diag.Diagnostics {
	var diags diag.Diagnostics
	diags.Append(st.Set(ctx, clusterUpdateResult(u.plan, u.observed))...)
	if last != "" {
		diags.Append(st.SetAttribute(ctx, path.Root(nameState), types.StringValue(last))...)
	}
	return diags
}
