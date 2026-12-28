package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

// runningOperation records the operation and cluster version observed when
// reading the cluster into state. If apply stops while the operation
// continues, the next apply must distinguish its progress from changes
// made by other callers.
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

// plannedOperation identifies the operation in progress when the provider read
// the cluster for the plan. It's empty if the cluster was settled.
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

// movedPool reports whether the operation moved the pool from its initial
// count toward or up to the planned target. A count beyond the target could
// turn planned growth into node removal.
func (op runningOperation) movedPool(live cluster.Observation, target, before, current int64) bool {
	return op.isLastOf(live) && (before < current && current <= target || target <= current && current < before)
}
