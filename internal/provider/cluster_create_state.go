package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
)

type clusterCreate struct {
	r        *clusterResource
	model    clusterModel
	observed *clusterCreateObservation
	resp     *resource.CreateResponse
}

func (c clusterCreate) claim(h heldCluster) clusterClaim {
	return clusterClaim{r: c.r, h: h, plan: c.model, observed: c.observed}
}

// matchesAtStop appends the comparison diagnostics only when the cluster can be kept.
// If the checks fail, a later takeover reports the problem.
func (c clusterCreate) matchesAtStop(h heldCluster) func(context.Context) bool {
	return func(ctx context.Context) bool {
		var ds diag.Diagnostics
		answer := h.get(ctx)
		if !confirmClusterClaim(ctx, h, answer, c.observed.token, &ds) || !keepableState(stateString(answer.cluster.State)) ||
			!c.claim(h).confirmInputs(ctx, *answer.cluster, &ds) {
			return false
		}
		c.resp.Diagnostics.Append(ds...)
		return true
	}
}
