package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// The API refuses a request that mixes increases with decreases.
func poolChanges(want, have map[string]int) (up, down k0rdent.ClusterScaleRequest) {
	for _, poolID := range sortedKeys(want) {
		wanted := want[poolID]
		current, known := have[poolID]
		if known && current == wanted {
			continue
		}
		entry := zeroElem(up.NodePools)
		entry.Id = poolID
		entry.NodeCount = wanted
		if known && wanted < current {
			down.NodePools = append(down.NodePools, entry)
		} else {
			up.NodePools = append(up.NodePools, entry)
		}
	}
	return up, down
}

func (r *clusterResource) scaleEach(ctx context.Context, h heldCluster, requests ...k0rdent.ClusterScaleRequest) diag.Diagnostics {
	var diags diag.Diagnostics
	for _, body := range requests {
		if len(body.NodePools) == 0 {
			continue
		}
		diags.Append(r.scaleOnce(ctx, h, body)...)
		if diags.HasError() {
			return diags
		}
	}
	return diags
}

func (r *clusterResource) scaleOnce(ctx context.Context, h heldCluster, body k0rdent.ClusterScaleRequest) diag.Diagnostics {
	var diags diag.Diagnostics

	var scaled *k0rdent.ScaleClusterResponse
	err := awaitAdmitted(ctx, r.meta.Wait, "the cluster to admit the scale",
		func(ctx context.Context) (*http.Response, []byte, error) {
			var err error
			scaled, err = r.meta.Client.ScaleClusterWithResponse(ctx, h.target.region, h.target.project, h.id, body)
			return rawWriteResult(scaled, err)
		},
		func(ctx context.Context, resp *http.Response, raw []byte) (bool, *k0rdent.APIError, error) {
			return judgeClusterWrite(scaled.JSON200 != nil, resp, raw, func(refusal *k0rdent.APIError) bool {
				return scaleMayRetry(refusal, func() (k0rdent.ClusterState, bool) {
					a := h.get(ctx)
					return a.snapshot().state, a.accepted()
				})
			})
		})
	if err != nil {
		addWaitError(&diags, "Could not scale the cluster", err)
		return diags
	}
	noteSent(ctx, "scale request")
	if err := r.waitForCluster(ctx, h, "the cluster to finish scaling", h.reader("scale poll")); err != nil {
		addClusterWaitError(&diags, "The cluster did not settle after scaling", changeKeepsRunning, err)
		return diags
	}
	execution := ""
	if scaled.JSON200 != nil {
		execution = snapshotOfCluster(*scaled.JSON200).execution
	}
	if a := h.get(ctx); a.accepted() && a.cluster != nil {
		addScaleCancelledError(&diags, execution, body, *a.cluster)
	}
	return diags
}

func judgeClusterWrite(taken bool, resp *http.Response, raw []byte, mayRetry func(*k0rdent.APIError) bool) (bool, *k0rdent.APIError, error) {
	if taken {
		return true, nil, nil
	}
	checked := k0rdent.CheckResponse(resp, raw)
	var refusal *k0rdent.APIError
	if errors.As(checked, &refusal) && mayRetry(refusal) {
		return false, refusal, nil
	}
	if checked == nil {
		checked = answeredWithout(resp, nameCluster)
	}
	return false, nil, checked
}

func addScaleCancelledError(diags *diag.Diagnostics, execution string, body k0rdent.ClusterScaleRequest, after k0rdent.Cluster) {
	now := snapshotOfCluster(after)
	if now.status != k0rdent.OperationStatusCancelled || (execution != "" && now.execution != execution) {
		return
	}
	counts := map[string]int{}
	for _, pool := range after.NodePools {
		counts[pool.Id] = pool.NodeCount
	}
	var pools []string
	for _, want := range body.NodePools {
		pools = append(pools, fmt.Sprintf("%d node(s) in `%s`, not %d", counts[want.Id], want.Id, want.NodeCount))
	}
	diags.AddError("The scale was cancelled",
		redactDiagnosticText(fmt.Sprintf("The platform stopped the scale (`%s`) before it changed the cluster: its "+
			"operation reads `cancelled`, and cluster `%s` is `%s` and still has %s. Someone else cancelled it, "+
			"with the `%s` action, the console or the API, since the provider never cancels a scale it waits "+
			"for. Nothing else was undone. State keeps the counts the cluster has. The next plan asks for the "+
			"scale again, and applying it scales the cluster.", now.execution, after.Id, now.state,
			strings.Join(pools, ", "), ResourceName(clusterCancelOperationActionSuffix))))
}
