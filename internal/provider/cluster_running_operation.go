package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

// runningOperation names the operation a cluster was running when it was read
// into state, and the version it was bound to then. A stopped apply leaves one
// behind. What that operation changes after the plan isn't a change somebody
// made since the plan.
type runningOperation struct {
	Execution string `json:"execution"`
	Binding   string `json:"binding"`
}

var clusterRunningKey = privateKey[runningOperation]{"running_operation", "the cluster's running operation"}

func recordRunningOperation(ctx context.Context, private privateWriter, c cluster.Observation) diag.Diagnostics {
	now := snapshotOfCluster(c)
	if now.state != k0rdent.ClusterStateUpdating || now.execution == "" {
		return clusterRunningKey.clear(ctx, private)
	}
	return clusterRunningKey.set(ctx, private, runningOperation{Execution: now.execution, Binding: deref(c.ClusterType)})
}

// plannedOperation is the operation that ran at the read the plan was made
// from. It's empty when that read found the cluster settled.
func plannedOperation(ctx context.Context, private privateState, prior clusterModel) runningOperation {
	op, _ := clusterRunningKey.get(ctx, private)
	if prior.State.ValueString() != updatingState || op.Binding != prior.ClusterTypeResolved.ValueString() {
		return runningOperation{}
	}
	return op
}

// isLastOf reports that the cluster has run no other operation since.
func (op runningOperation) isLastOf(live cluster.Observation) bool {
	return op.Execution != "" && op.Execution == executionOf(&live)
}

// movedPool reports that the operation took a pool from the plan's count part
// of the way to the planned one, or all of it. What's left then goes the way
// the plan showed. A count past the planned one would turn a growth into a
// removal of nodes.
func (op runningOperation) movedPool(live cluster.Observation, target, before, current int64) bool {
	return op.isLastOf(live) && (before < current && current <= target || target <= current && current < before)
}
