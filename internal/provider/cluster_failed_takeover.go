package provider

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

// createStages are only in an operation that created a cluster.
var createStages = map[string]bool{
	string(k0rdent.ClusterRuntimeEventStageDeployingCluster):     true,
	string(k0rdent.ClusterRuntimeEventStageBootstrappingCluster): true,
}

// failedCluster is a failed cluster and its last operation, read with stages.
type failedCluster struct{ *cluster.Observation }

// readFailed is empty if the held cluster can't be read or isn't failed.
func (h heldCluster) readFailed(ctx context.Context) failedCluster {
	includeStages := true
	reader := cluster.Client{Wire: h.client.ClientInterface}
	got, _, _, err := sdkResult(reader.GetCluster(ctx, h.target.region, h.target.project, h.id,
		&k0rdent.GetClusterParams{IncludeStages: &includeStages}))
	if err != nil || got == nil || got.Id != h.id || uidOf(got.Uid) != h.uid || stateString(got.State) != failedState || got.Operation == nil {
		return failedCluster{}
	}
	return failedCluster{got}
}

// inCreate reports whether the platform shows that the create is what failed,
// in the given execution or in any for "". Missing stages prove nothing: a
// failed group change has none, and the platform drops the record of an old
// operation.
func (f failedCluster) inCreate(execution string) bool {
	if f.Observation == nil || execution != "" && deref(f.Operation.ExecutionId) != execution {
		return false
	}
	for _, stage := range derefOrNil(f.Operation.Stages) {
		if createStages[deref(stage.Key)] {
			return true
		}
	}
	return false
}

// sawFailedCreate reports whether this run watched the create run and then fail.
// Only a create leaves a cluster `creating`.
func (o *clusterCreateObservation) sawFailedCreate() bool {
	return o.firstExecution != "" && o.latest.uid == o.uid && o.latest.state == k0rdent.ClusterStateFailed && o.latest.execution == o.firstExecution
}

// finishFailedTakeover decides the row of a cluster of an earlier run that has
// failed. `on_failed = "keep"` asks for it as it is. Without a row nothing
// recorded that a group change is what failed, so no groups are sent. A
// takeover that ended while the cluster could still come back saves no row
// either. Terraform would taint it, and the next plan would replace a cluster
// that's ready by then.
func (c clusterCreate) finishFailedTakeover(ctx context.Context, h heldCluster, v createVerdict, waitErr error) createVerdict {
	if c.model.OnFailed.ValueString() == failedKept {
		return v
	}
	if !failureIsFinal(waitErr) {
		open := createVerdict{clear: true}
		addFailingTakeoverError(ctx, &open.diagnostics, h.id, v.failure, c.r.meta.Wait.ProvisionalFailureWindow)
		return open
	}
	h.uid = c.observed.uid
	live := h.readFailed(ctx)
	if c.observed.sawFailedCreate() || live.inCreate("") {
		failed := createVerdict{state: failedState}
		addFailedCreateError(&failed.diagnostics, nameCluster, h.id, v.failure)
		return failed
	}
	unknown := createVerdict{clear: true}
	addUnknownFailedError(&unknown.diagnostics, nameCluster, h.id, v.failure, c.groupsAdvice(ctx, h, live)+
		"To record it as it is, set `on_failed = \"keep\"` and apply again. Once it's in state, you can replace or delete it. "+
		replaceAdvice(nameCluster, ResourceName(clusterResourceSuffix)))
	return unknown
}

// failureIsFinal reports whether the wait ended because the cluster stayed
// failed for the whole window, or for a reason that no cluster comes back from.
func failureIsFinal(waitErr error) bool {
	var failed failedClusterWait
	return errors.As(waitErr, &failed) && !failedWhenStopped(waitErr)
}

func addFailingTakeoverError(ctx context.Context, diags *diag.Diagnostics, id, failure string, window time.Duration) {
	diags.AddError(takeoverStoppedSummary(nameCluster), redactDiagnosticText(fmt.Sprintf(
		"An earlier apply created cluster %q, and the platform reports it as `failed`: %s\n\nThe platform can still bring it back, and this apply ended before that time was over. "+
			"No state was recorded, and nothing was deleted. %s Apply again with the same configuration. That apply takes the cluster over if it's ready by then. "+
			"To let one apply wait until the failure is final, set `timeouts.create` to more than %s.", id, failure, writtenSoFar(ctx), shortDuration(window))))
}

func (c clusterCreate) groupsAdvice(ctx context.Context, h heldCluster, live failedCluster) string {
	if live.Observation == nil {
		return ""
	}
	held, diags := types.ListValueFrom(ctx, types.StringType, live.SecurityGroups)
	if diags.HasError() {
		return ""
	}
	return unknownFailureAdvice(h.target, h.id, hasKnownValue(c.model.SecurityGroups), held)
}
