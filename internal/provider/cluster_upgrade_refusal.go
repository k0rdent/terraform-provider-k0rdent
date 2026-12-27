package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func refusedAtApply(bound string, waits bool) string {
	return fmt.Sprintf(" The apply checks this again. If it still holds, the apply fails before it changes "+
		"anything on this cluster. `terraform destroy` isn't affected. "+
		"To leave the version as it is, set `cluster_type` to %q, the version in state.", bound) + keepFailed(waits)
}

func keepFailed(waits bool) string {
	if !waits {
		return ""
	}
	return " Set `on_failed = \"keep\"` too, or the next apply waits for the `failed` cluster and fails if it " +
		"stays `failed`."
}

func sentNothing(bound string, waits bool) string {
	return fmt.Sprintf(" This apply sent nothing that changes the cluster. To apply the rest of the "+
		"configuration, set `cluster_type` back to %q, the version in state.", bound) + keepFailed(waits)
}

// upgradesFrom is the state the cluster is in when an update reaches its
// upgrade. A failed group change is sent again before that, which returns the
// cluster to `active`. If it fails again, the update stops there.
func upgradesFrom(ctx context.Context, private privateState, state, onFailed types.String) k0rdent.ClusterState {
	if repairsGroups(ctx, private, state, onFailed) {
		return k0rdent.ClusterStateActive
	}
	return k0rdent.ClusterState(state.ValueString())
}

func (r *clusterResource) refuseVersionChange(ctx context.Context, h heldCluster, plan, state clusterModel, private privateState, diags *diag.Diagnostics) bool {
	want, bound := plan.ClusterType.ValueString(), boundRef(state)
	change, refusal := classifyRefChange(want, bound, upgradesFrom(ctx, private, state.State, plan.OnFailed))
	if change == refUpgrade {
		wantPools, d := clusterPoolsFromModel(ctx, plan.NodePool)
		diags.Append(d...)
		if diags.HasError() {
			return true
		}
		have, ok := r.settledCounts(ctx, h, diags)
		if !ok {
			return true
		}
		if _, _, refusal, ok = r.checkRoute(ctx, h.target, want, bound, have, wantPools, diags); !ok {
			return true
		}
	}
	if refusal == "" {
		return false
	}
	waits := change == refRefused && advisesKeep(ctx, private, plan.OnFailed)
	diags.AddAttributeError(path.Root(nameClusterType), versionRefusal, redactDiagnosticText(refusal+sentNothing(bound, waits)))
	return true
}
