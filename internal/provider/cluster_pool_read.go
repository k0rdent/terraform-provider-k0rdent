package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

const opReadCluster = "read the cluster"

func (r *clusterResource) settledCounts(ctx context.Context, h heldCluster, diags *diag.Diagnostics) (map[string]int, bool) {
	return nodeCountsOf(ctx, h.get(ctx), diags)
}

func nodeCountsOf(ctx context.Context, a clusterAnswer, diags *diag.Diagnostics) (map[string]int, bool) {
	switch a.kind {
	case clusterGone, clusterUnreadable:
		addAPIError(diags, opReadCluster, a.response, a.raw, a.transport)
		return nil, false
	case clusterAnother, clusterNoUID:
		diags.AddError("Could not confirm the cluster's identity", a.identityError(ctx, "node count read").Error())
		return nil, false
	}
	observed := a.cluster.SettledSizes().ByID
	counts := make(map[string]int, len(observed))
	for id, total := range observed {
		count, ok := clusterPoolSizeForWrite(id, total, diags)
		if !ok {
			return nil, false
		}
		counts[id] = count
	}
	return counts, true
}
