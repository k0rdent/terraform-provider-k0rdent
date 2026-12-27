package provider

import (
	"context"
	"net/http"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

var clusterStates = clusterStateKind(cluster.FromWire)

var clusterReadStates = clusterStateKind(func(c cluster.Observation) cluster.Observation {
	return c
})

func clusterStateKind[T any](observe func(T) cluster.Observation) stateKind[T] {
	return stateKind[T]{
		name:     nameCluster,
		resource: clusterResourceSuffix,
		long:     true,
		released: []string{string(k0rdent.ClusterStateDeleting), string(k0rdent.ClusterStateFailed),
			string(k0rdent.ClusterStateDeleted)},
		state: func(c T) (string, bool) {
			state := observe(c).State
			if state == nil {
				return "", false
			}
			return string(*state), true
		},
		detail: func(c T) string {
			view := observe(c)
			return stateDetail(view.StateMessage, reasonString(view.StateReason))
		},
		reason: func(c T) string { return reasonString(observe(c).StateReason) },
		final: func(c T) bool {
			return observe(c).HasFinalFailure()
		},
		failedSince: func(c T) time.Time {
			return observe(c).FailedAt()
		},
		settle: stateTable{
			// The contract requires state. Without it there's nothing to wait on.
			missing: stateRule{verdict: settled},
			states: map[string]stateRule{
				string(k0rdent.ClusterStateActive):   {verdict: settled},
				string(k0rdent.ClusterStateCreating): {verdict: keepWaiting},
				string(k0rdent.ClusterStateUpdating): {verdict: keepWaiting},
				string(k0rdent.ClusterStateDeleting): {
					verdict: failsTerminally, detail: true,
					says: createTeardownSays,
				},
				string(k0rdent.ClusterStateFailed):  {verdict: failsProvisionally, detail: true},
				string(k0rdent.ClusterStateDeleted): {verdict: failsTerminally},
			},
		},
		delete: stateTable{
			missing: stateRule{verdict: keepWaiting},
			states: map[string]stateRule{
				string(k0rdent.ClusterStateDeleting): {verdict: keepWaiting},
				// The contract ends a delete on the 404 that follows this "short-lived tombstone".
				string(k0rdent.ClusterStateDeleted):  {verdict: keepWaiting},
				string(k0rdent.ClusterStateFailed):   {verdict: failsTerminally, detail: true},
				string(k0rdent.ClusterStateActive):   {verdict: failsTerminally, says: afterDelete},
				string(k0rdent.ClusterStateCreating): {verdict: failsTerminally, says: afterDelete},
				string(k0rdent.ClusterStateUpdating): {verdict: failsTerminally, says: afterDelete},
			},
		},
	}
}

type refChange int

const (
	refUnchanged refChange = iota
	refUpgrade
	refRefused
	refReplace
)

func classifyRefChange(configured, bound string, state k0rdent.ClusterState) (refChange, string) {
	switch {
	case clusterTypeRefEquivalent(configured, bound) != refMismatch:
		return refUnchanged, ""
	case !sameClusterType(configured, bound):
		return refReplace, ""
	}
	if refusal := upgradeRefusal(state); refusal != "" {
		return refRefused, refusal
	}
	return refUpgrade, ""
}

func clusterTypeVersionGuard() planmodifier.String {
	const desc = "only a different ClusterType can replace the cluster. A new version of the same ClusterType " +
		"upgrades in place or is refused"
	return stringplanmodifier.RequiresReplaceIf(func(ctx context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
		if isAdoptOnly(ctx, req.Config) {
			return
		}
		resp.RequiresReplace = destructiveTypeChange(req.ConfigValue, req.StateValue, storedResolvedRef(ctx, req.State))
	}, desc, desc)
}

func destructiveTypeChange(requested, stored, resolved types.String) bool {
	if !refNamesAnotherBinding(requested, stored, resolved) {
		return false
	}
	bound := stored.ValueString()
	if r := resolved.ValueString(); r != "" {
		bound = r
	}
	return !sameClusterType(requested.ValueString(), bound)
}

func upgradeRefusal(state k0rdent.ClusterState) string {
	if state == k0rdent.ClusterStateFailed {
		return "The cluster is `failed`, and the platform does not retry an upgrade from `failed`: it admits " +
			"one only from `active`, and has no call to resume one."
	}
	return ""
}

func scaleMayRetry(refusal *k0rdent.APIError, state func() (k0rdent.ClusterState, bool)) bool {
	if refusal.StatusCode != http.StatusConflict || !onlyReasons(refusal, conflictState, conflictVersion) {
		return false
	}
	now, ok := state()
	return ok && (now == k0rdent.ClusterStateActive || now == k0rdent.ClusterStateCreating || now == k0rdent.ClusterStateUpdating)
}

func cancellable(state k0rdent.ClusterState) bool {
	return state == k0rdent.ClusterStateCreating || state == k0rdent.ClusterStateUpdating
}

type cancelStep int

const (
	cancelUnrecognised cancelStep = iota
	cancelSends
	cancelNothingRunning
	cancelAlreadyCancelled
	cancelOtherOperation
	cancelNoExecution
	cancelDeleting
)

func cancelStepFor(now clusterNow, want string) cancelStep {
	switch now.state {
	case k0rdent.ClusterStateCreating, k0rdent.ClusterStateUpdating:
		switch {
		case now.execution == "":
			return cancelNoExecution
		case want != "" && want != now.execution:
			return cancelOtherOperation
		}
		return cancelSends
	case k0rdent.ClusterStateActive, k0rdent.ClusterStateFailed:
		if now.status == k0rdent.OperationStatusCancelled && (want == "" || want == now.execution) {
			return cancelAlreadyCancelled
		}
		return cancelNothingRunning
	case k0rdent.ClusterStateDeleting, k0rdent.ClusterStateDeleted:
		return cancelDeleting
	default:
		return cancelUnrecognised
	}
}

type clusterCancelReply int

const (
	clusterCancelRefused clusterCancelReply = iota
	clusterCancelAccepted
	clusterCancelGone
	clusterCancelConflict
	clusterCancelUnanswered
)

func cancelCluster(ctx context.Context, client *k0rdent.ClientWithResponses, target clusterTarget, id, execution string) (clusterCancelReply, *http.Response, error) {
	scope := clusterScope{Client: cluster.Client{Wire: client.ClientInterface}}
	result, sendErr := managedWrite(ctx, func(ctx context.Context) (behavior.Result[cluster.Observation], error) {
		return scope.Client.CancelCluster(ctx, target.region, target.project, id, k0rdent.CancelClusterRequest{ExecutionId: execution})
	})
	resp, raw, err := sdkHTTPResult(result.Answer, sendErr)
	switch {
	case err != nil:
		return clusterCancelUnanswered, resp, err
	case result.Decoded():
		return clusterCancelAccepted, resp, nil
	case statusOf(resp)/100 == 2:
		return clusterCancelUnanswered, resp, sendErr
	case isNotFound(resp, raw):
		return clusterCancelGone, resp, nil
	case statusOf(resp) == http.StatusConflict:
		return clusterCancelConflict, resp, k0rdent.CheckResponse(resp, raw)
	}
	return clusterCancelRefused, resp, k0rdent.CheckResponse(resp, raw)
}

func waitForClusterOperation(ctx context.Context, cfg waitConfig, what string, read clusterNowRead, observe func(clusterNow)) (clusterNow, error) {
	var final clusterNow
	err := waitFor(ctx, cfg, what, func(ctx context.Context) (bool, error) {
		after, err := read(ctx)
		if err != nil {
			return false, err
		}
		final = after
		if !after.found {
			return true, nil
		}
		if observe != nil {
			observe(after)
		}
		return probeVerdict(settledAfterCancel(after.state))
	})
	return final, err
}

func settledAfterCancel(state k0rdent.ClusterState) (verdict, error) {
	switch state {
	case k0rdent.ClusterStateActive, k0rdent.ClusterStateFailed,
		k0rdent.ClusterStateDeleting, k0rdent.ClusterStateDeleted:
		return settled, nil
	case k0rdent.ClusterStateCreating, k0rdent.ClusterStateUpdating:
		return keepWaiting, nil
	default:
		return unrecognised, unknownStateError(nameCluster, string(state))
	}
}

type kubeconfigOutlook int

const (
	kubeconfigUnrecognised kubeconfigOutlook = iota
	kubeconfigIssuing
	kubeconfigAfterProvisioning
	kubeconfigNotWhileFailed
	kubeconfigNever
)

func kubeconfigOutlookFor(state k0rdent.ClusterState) kubeconfigOutlook {
	switch state {
	case k0rdent.ClusterStateActive:
		return kubeconfigIssuing
	case k0rdent.ClusterStateCreating, k0rdent.ClusterStateUpdating:
		return kubeconfigAfterProvisioning
	case k0rdent.ClusterStateFailed:
		return kubeconfigNotWhileFailed
	case k0rdent.ClusterStateDeleting, k0rdent.ClusterStateDeleted:
		return kubeconfigNever
	default:
		return kubeconfigUnrecognised
	}
}
