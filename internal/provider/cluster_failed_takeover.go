package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

// createStages are the stages that a create has. The API contract lists them
// without saying that no other operation has them, so they prove a create only
// together with its start time.
var createStages = map[string]bool{
	string(k0rdent.ClusterRuntimeEventStageDeployingCluster):     true,
	string(k0rdent.ClusterRuntimeEventStageBootstrappingCluster): true,
}

// failedCluster is a failed cluster and its last operation, read with stages.
type failedCluster struct {
	*cluster.Observation
	readErr error
}

// readFailed returns the operation of the held failed cluster, or the read error.
func (h heldCluster) readFailed(ctx context.Context) failedCluster {
	includeStages := true
	reader := cluster.Client{Wire: h.client.ClientInterface}
	result, err := reader.GetCluster(ctx, h.target.region, h.target.project, h.id,
		&k0rdent.GetClusterParams{IncludeStages: &includeStages})
	if err != nil {
		return failedCluster{readErr: err}
	}
	got := &result.Value
	if !result.Decoded() || got.Id != h.id || uidOf(got.Uid) != h.uid || stateString(got.State) != failedState || got.Operation == nil {
		return failedCluster{}
	}
	return failedCluster{Observation: got}
}

// inCreate checks whether the specified execution shows a failed create. With
// "", it checks any execution. Missing or unrecognized stages are inconclusive.
// A create that finished didn't fail.
func (f failedCluster) inCreate(execution string) bool {
	if !f.startedWithTheCluster() || f.finishedItsCreate() || execution != "" && deref(f.Operation.ExecutionId) != execution {
		return false
	}
	var hasCreateStage bool
	for _, stage := range derefOrNil(f.Operation.Stages) {
		key := deref(stage.Key)
		// joining-workers is the legacy key for waiting for worker nodes.
		if !k0rdent.ClusterRuntimeEventStage(key).Valid() && key != "joining-workers" {
			return false
		}
		hasCreateStage = hasCreateStage || createStages[key]
	}
	return hasCreateStage
}

// ranStages reports whether the last operation lists stages. A security group
// change never does.
func (f failedCluster) ranStages() bool {
	return f.Observation != nil && len(derefOrNil(f.Operation.Stages)) != 0
}

// finishedItsCreate reports whether every stage of the cluster's create ended
// well, so the cluster was built and failed later. A create that failed, timed
// out or was cancelled lists a stage that isn't `done` or `skipped`.
func (f failedCluster) finishedItsCreate() bool {
	if !f.startedWithTheCluster() {
		return false
	}
	stages := derefOrNil(f.Operation.Stages)
	return len(stages) != 0 && !slices.ContainsFunc(stages, func(stage k0rdent.OperationStage) bool {
		return stage.Status == nil || *stage.Status != k0rdent.OperationStageStatusDone && *stage.Status != k0rdent.OperationStageStatusSkipped
	})
}

// wasReachable reports whether the platform shows a control plane that came up. It
// adds the endpoint of a standalone one once that's reachable. A hosted one can
// be without an endpoint, so its own block counts too.
func (f failedCluster) wasReachable() bool {
	return f.ControlPlane != nil && (f.ControlPlane.Endpoint != nil || f.ControlPlane.Hosted != nil)
}

// neverLeftItsCreate reports whether the cluster's last operation is its create
// although the platform no longer lists that operation's stages. Listed stages
// come first.
func (f failedCluster) neverLeftItsCreate() bool {
	return f.startedWithTheCluster() && len(derefOrNil(f.Operation.Stages)) == 0
}

// startedWithTheCluster checks whether the last operation's `startedAt` matches
// the cluster's `createdAt`. A match is evidence of the create operation.
// The API contract doesn't guarantee matching timestamps, so a missing or
// different timestamp leaves the operation unidentified by this check.
func (f failedCluster) startedWithTheCluster() bool {
	if f.Observation == nil {
		return false
	}
	started, created := f.Operation.StartedAt, f.CreatedAt
	return started != nil && created != nil && !created.IsZero() && started.Equal(*created)
}

// needsWholeWindow reports whether the takeover of a failed cluster reached
// `timeouts.create` without learning when the cluster failed. The recovery
// window then counts from this run's first read, and no row carries that time
// to the next apply. With a timeout shorter than the window, every apply would
// end the same way. This machine's clock can't date the failure, because a
// clock that's ahead would end the window early.
func (c clusterCreate) needsWholeWindow(waitErr error) bool {
	var failed failedClusterWait
	return c.model.OnFailed.ValueString() != failedKept && errors.As(waitErr, &failed) && failed.undated &&
		failedWhenStopped(waitErr) && !waitInterrupted(waitErr)
}

func (c clusterCreate) warnWholeWindow(id string) {
	window := c.r.meta.Wait.ProvisionalFailureWindow
	c.resp.Diagnostics.AddWarning("The apply waited longer than `timeouts.create`", redactDiagnosticText(fmt.Sprintf(
		"An earlier apply created cluster %q, and the platform reports it as `failed`. This apply couldn't tell when it failed. "+
			"The platform can bring a failed cluster back within %s, so this apply waited up to %s more to learn whether the failure is final.", id, shortDuration(window), shortDuration(wholeWindowLimit(window)))))
}

// finishFailedTakeover decides whether to record a failed cluster from an
// earlier run. With `on_failed = "keep"`, the provider records it unchanged.
// Without a prior row, the provider can't confirm a group change failed, so it
// sends no groups. If the recovery window remains open, the provider saves no
// row on error. Terraform would taint that row and could replace
// a recovered cluster.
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
	built := c.observed.sawActive || live.finishedItsCreate()
	c.observed.neverActive = !built && (c.observed.sawFailedCreate() || live.inCreate("") && !live.wasReachable())
	if !built && (c.observed.sawFailedCreate() || live.inCreate("") || live.neverLeftItsCreate()) {
		failed, keep := createVerdict{state: failedState}, ""
		if !c.observed.sawFailedCreate() {
			keep = keepFailedAdvice
		}
		addFailedCreateError(&failed.diagnostics, nameCluster, h.id, v.failure, keep)
		return failed
	}
	unknown := createVerdict{clear: true}
	if live.readErr != nil {
		addUnreadFailedError(&unknown.diagnostics, h.id, v.failure, live.readErr)
		return unknown
	}
	cause := unknownFailedCause
	if built {
		cause = "Its create had finished, so a later failure is no reason to replace it."
	}
	addUnknownFailedError(&unknown.diagnostics, nameCluster, h.id, v.failure, cause, c.groupsAdvice(ctx, h, live)+
		"To record it as it is, set `on_failed = \"keep\"` and apply again. Once it's in state, you can replace or delete it. "+
		replaceAdvice(nameCluster, ResourceName(clusterResourceSuffix)))
	return unknown
}

// keepFailedAdvice says how to keep a cluster whose failure looks like its
// create's. A run that didn't watch the create can't rule out
// that the cluster was in use before.
var keepFailedAdvice = "\n\nIf the cluster was in use before it failed, keep it. First set `on_failed = \"keep\"` on this resource, and leave it set. " +
	"Then run " + shellCommands("terraform untaint '<address>'") + ", " + addressHint(ResourceName(clusterResourceSuffix)) + ", and apply again. Either step alone doesn't keep it."

// addUnreadFailedError reports a failed cluster whose last read, which shows what
// failed, got no usable answer.
func addUnreadFailedError(diags *diag.Diagnostics, id, failure string, readErr error) {
	const keep = " To record the cluster as it is, set `on_failed = \"keep\"` and apply again."
	next := "Apply again later." + keep
	if answer, ok := errors.AsType[*k0rdent.APIError](readErr); ok {
		switch {
		case answer.IsServiceNotFound():
			next = "The cluster is gone now, so the next apply creates it."
		case answer.StatusCode == http.StatusForbidden || answer.StatusCode == http.StatusUnauthorized:
			next = "Check that this credential can read the cluster, then apply again." + keep
		}
	}
	addAdvisedError(diags, "Could not read the failed cluster", redactDiagnosticText(fmt.Sprintf(
		"An earlier apply created cluster %q, and the platform reported it as failed: %s\n\nThe read that shows whether its create failed didn't succeed. "+
			"No state was recorded, and nothing was changed or deleted. %s", id, failure, next)), readErr)
}

// failureIsFinal reports whether the wait returned a cluster failure without
// stopping while recovery was still possible.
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
	if live.Observation == nil || live.ranStages() {
		return ""
	}
	held, diags := types.ListValueFrom(ctx, types.StringType, live.SecurityGroups)
	if diags.HasError() {
		return ""
	}
	return unknownFailureAdvice(h.target, h.id, hasKnownValue(c.model.SecurityGroups), held)
}
