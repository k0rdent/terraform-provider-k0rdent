package provider

import (
	"context"
	"net/http"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// What may happen to a cluster in each state, and what a `cluster_type` edit asks
// of it. Every decision made from a cluster's state is made here, so plan and
// apply share one classification. Before, each copied the same predicate, and a
// fix to one would have planned an upgrade that the apply ran as a scale.

// clusterStates is what a cluster's waits make of each state it reports.
var clusterStates = stateKind[k0rdent.Cluster]{
	name:     nameCluster,
	resource: clusterResourceSuffix,
	long:     true,
	// DeleteCluster soft-deletes the SSH users as it moves the cluster to
	// `deleting`, and a failed teardown leaves them gone. See teardown_read.go.
	released: []string{string(k0rdent.ClusterStateDeleting), string(k0rdent.ClusterStateFailed),
		string(k0rdent.ClusterStateDeleted)},
	state: func(c k0rdent.Cluster) (string, bool) {
		if c.State == nil {
			return "", false
		}
		return string(*c.State), true
	},
	detail: func(c k0rdent.Cluster) string {
		return stateDetail(c.StateMessage, reasonString(c.StateReason))
	},
	// A cancel's `failed` is a stop the tenant asked for, which the plan
	// already treats as final (cluster_failed.go).
	final: func(c k0rdent.Cluster) bool {
		return !failedRead{Reason: reasonString(c.StateReason)}.waits()
	},
	// The failed operation's completion, so the window a later run reads
	// isn't restarted by a create timeout shorter than it.
	failedSince: func(c k0rdent.Cluster) time.Time {
		if now := snapshotOfCluster(c); now.status == k0rdent.OperationStatusFailed {
			return now.completed
		}
		return time.Time{}
	},
	settle: stateTable{
		// Required by the contract, absent in practice: there is nothing to
		// wait on, so treat the read as settled rather than spin.
		missing: stateRule{verdict: settled},
		states: map[string]stateRule{
			string(k0rdent.ClusterStateActive):   {verdict: settled},
			string(k0rdent.ClusterStateCreating): {verdict: keepWaiting},
			string(k0rdent.ClusterStateUpdating): {verdict: keepWaiting},
			string(k0rdent.ClusterStateDeleting): {verdict: keepWaiting},
			// The contract says `failed` "is not a stop condition for a poller": a
			// watchdog-force-failed cluster may still return to `active`. Waiting for
			// good would hang an apply on a cluster the platform has given up on, so
			// it is held for the provisional window and then reported, or at once after
			// a cancel (final, above). Nobody has watched the real sequence: record
			// the transition trace first when a landscape exists.
			string(k0rdent.ClusterStateFailed):  {verdict: failsProvisionally, detail: true},
			string(k0rdent.ClusterStateDeleted): {verdict: failsTerminally},
		},
	},
	delete: stateTable{
		missing: stateRule{verdict: keepWaiting},
		states: map[string]stateRule{
			string(k0rdent.ClusterStateDeleting): {verdict: keepWaiting},
			// The contract calls `deleted` "a short-lived tombstone" and says "clients
			// should treat a subsequent 404 as the canonical end state", so 404 is
			// what is waited for.
			string(k0rdent.ClusterStateDeleted): {verdict: keepWaiting},
			// Ignoring `state` here once made every answer "keep polling", so a
			// refused delete reported a timeout instead of the refusal.
			string(k0rdent.ClusterStateFailed):   {verdict: failsTerminally, detail: true},
			string(k0rdent.ClusterStateActive):   {verdict: failsTerminally, says: afterDelete},
			string(k0rdent.ClusterStateCreating): {verdict: failsTerminally, says: afterDelete},
			string(k0rdent.ClusterStateUpdating): {verdict: failsTerminally, says: afterDelete},
		},
	},
}

// refChange is what moving `cluster_type` from the bound reference to the
// configured one asks of a cluster.
type refChange int

const (
	// refUnchanged is the same binding, perhaps spelled differently: an origin
	// added or dropped, or the head of the bound version. It needs no call.
	refUnchanged refChange = iota
	// refUpgrade is another version of the same ClusterType, which the platform
	// reaches in place. Whether it can be reached needs the version list.
	refUpgrade
	// refRefused is an upgrade the cluster's state does not admit.
	refRefused
	// refReplace is another ClusterType, which only a new cluster can have.
	refReplace
)

// classifyRefChange says what configured asks of a cluster bound to bound, and
// for a refusal, why. The replacement guard has no state to give and passes "",
// which never refuses.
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

// clusterTypeVersionGuard is clusterTypeRefReplacement for a cluster: another
// version of the same ClusterType is never a replacement, since that would destroy
// the cluster to change its version. Whether it is an upgrade or a refusal needs the
// version list, so the resource's ModifyPlan decides, and nothing here asks it.
func clusterTypeVersionGuard() planmodifier.String {
	const desc = "replaced only when the new reference names a different ClusterType, and " +
		"another version of the same one is upgraded in place or refused"
	return stringplanmodifier.RequiresReplaceIf(func(ctx context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
		if isAdoptOnly(ctx, req.Config) || req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
			return
		}
		resp.RequiresReplace = destructiveTypeChange(req.ConfigValue, req.StateValue, storedResolvedRef(ctx, req.State))
	}, desc, desc)
}

// destructiveTypeChange says whether requested names another ClusterType than
// the cluster's binding, the resolved reference or else the stored one, so that
// only a new cluster can have it. The same ClusterType at another version is
// not: the plan upgrades it in place or refuses it.
func destructiveTypeChange(requested, stored, resolved types.String) bool {
	if !refNamesAnotherBinding(requested, stored, resolved) {
		return false
	}
	// The binding the platform reported, as planVersionChange and the apply
	// compare with, so the three agree on another version.
	bound := stored.ValueString()
	if r := resolved.ValueString(); r != "" {
		bound = r
	}
	return !sameClusterType(requested.ValueString(), bound)
}

// upgradeRefusal says why a cluster in state cannot start an upgrade, or "" when
// it can. A busy cluster can: the upgrade waits for it to settle first.
func upgradeRefusal(state k0rdent.ClusterState) string {
	if state == k0rdent.ClusterStateFailed {
		return "The cluster is `failed`, and the platform does not retry an upgrade from `failed`: it admits " +
			"one only from `active`, and has no call to resume one."
	}
	return ""
}

// scaleMayRetry says whether a refused scale is worth sending again. A 409 on an
// active cluster with no reason (API v1.3), or with CONFLICT_STATE or
// CONFLICT_VERSION (v1.4), is quota accounting catching up or an operation that
// has finished, and the contract says to retry. The same 409 on a busy or `failed`
// cluster, or one with another reason such as QUOTA_EXCEEDED, is the answer. state
// reads the cluster, and ok is false when the read did not say.
func scaleMayRetry(refusal *k0rdent.APIError, state func() (k0rdent.ClusterState, bool)) bool {
	if refusal.StatusCode != http.StatusConflict || !onlyReasons(refusal, conflictState, conflictVersion) {
		return false
	}
	now, ok := state()
	return ok && now == k0rdent.ClusterStateActive
}

// cancellable says whether a cluster in state is running an operation a cancel
// stops. A refused cancel on one that no longer is means the operation ended on
// its own, or another delete started.
func cancellable(state k0rdent.ClusterState) bool {
	return state == k0rdent.ClusterStateCreating || state == k0rdent.ClusterStateUpdating
}

// cancelStep is what the cancel action does with a cluster it has read.
type cancelStep int

const (
	// cancelUnrecognised is a state the contract does not name.
	cancelUnrecognised cancelStep = iota
	// cancelSends is an operation in flight that the action was asked to
	// stop, named by the cluster's `operation.executionId`.
	cancelSends
	// cancelNothingRunning is a settled cluster. That's the outcome a cancel
	// is for, so there is nothing to do but say nothing was cancelled.
	cancelNothingRunning
	// cancelAlreadyCancelled is a cluster a cancel has settled already: the
	// operation asked about, or the last one when none was named, reads
	// `cancelled`.
	cancelAlreadyCancelled
	// cancelOtherOperation is an operation in flight other than the one the
	// action was asked to stop.
	cancelOtherOperation
	// cancelNoExecution is an operation in flight that the cluster doesn't
	// name, which the platform can't cancel without an id.
	cancelNoExecution
	// cancelDeleting is a delete in flight, which has no cancel.
	cancelDeleting
)

// cancelStepFor says what the cancel action does with a cluster read as now, when
// asked to stop the operation named want, or whatever is running when want is "".
// It only ever stops the operation it was asked about, unlike a destroy, which
// chases one that moved on: the action is the user asking for one operation to
// stop, and one that started since is unlooked at.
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

// settledAfterCancel is what the wait after a cancel makes of state, and the wait
// for an operation a destroy was told not to cancel. Unlike a settle, `failed`
// ends it, since a cancelled operation leaves the cluster `failed` and so does a
// delete, which the destroy then waits for. Either way the delete can be asked
// again.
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

// kubeconfigOutlook is what a cluster's state says about a kubeconfig that a
// read did not find.
type kubeconfigOutlook int

const (
	// kubeconfigUnrecognised is a state the contract does not name.
	kubeconfigUnrecognised kubeconfigOutlook = iota
	// kubeconfigIssuing is an active cluster. The platform issues once, on the
	// settle that made it active, within thirty seconds, and drops a failed issue
	// until the next lifecycle change, so a long wait is not issuance.
	kubeconfigIssuing
	// kubeconfigAfterProvisioning is a cluster still creating or updating,
	// which is issued one once it is active.
	kubeconfigAfterProvisioning
	// kubeconfigNotWhileFailed is a failed cluster, which may yet return to
	// active.
	kubeconfigNotWhileFailed
	// kubeconfigNever is a cluster being deleted.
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
