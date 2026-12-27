package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const emptyPoolScaleSummary = "Cannot scale a cluster pool up from zero"

func EmptyPoolScaleAffected(version string) bool {
	switch strings.TrimPrefix(version, "v") {
	case "1.3.1-rc.2", "1.3.1-rc.3", "1.3.1-rc.4":
		return true
	}
	return false
}

func (r *clusterResource) guardsEmptyPoolScale() bool {
	return r.meta != nil && EmptyPoolScaleAffected(r.meta.apiVersion)
}

func (r *clusterResource) warnEmptyPoolScale(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if !r.guardsEmptyPoolScale() || resp.Diagnostics.HasError() || len(resp.RequiresReplace) != 0 {
		return
	}
	var prior, planned types.Map
	root := path.Root(nameNodePool)
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, root, &prior)...)
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, root, &planned)...)
	if resp.Diagnostics.HasError() {
		return
	}
	want, wantDiags := clusterPoolsFromModel(ctx, planned)
	have, haveDiags := clusterPoolsFromModel(ctx, prior)
	resp.Diagnostics.Append(wantDiags...)
	resp.Diagnostics.Append(haveDiags...)
	for _, pool := range emptyPoolsGrowing(want, have) {
		resp.Diagnostics.AddAttributeWarning(root.AtMapKey(pool), emptyPoolScaleSummary,
			emptyPoolScaleAdvice(pool)+" Apply will refuse before changing the cluster.")
	}
}

func emptyPoolsGrowing(want, have map[string]int) []string {
	var blocked []string
	for _, pool := range sortedKeys(want) {
		if count, known := have[pool]; known && count == 0 && want[pool] > 0 {
			blocked = append(blocked, pool)
		}
	}
	return blocked
}

func emptyPoolScaleAdvice(pool string) string {
	return fmt.Sprintf("The platform can't scale pool %q up from zero yet. Set a positive node count at create, or recreate the pool with a positive count.", pool)
}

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
	var alreadyMet bool
	err := awaitAdmitted(ctx, r.meta.Wait, "the cluster to admit the scale",
		func(ctx context.Context) (*http.Response, []byte, error) {
			var err error
			scaled, err = r.meta.Client.ScaleClusterWithResponse(ctx, h.target.region, h.target.project, h.id, body)
			return rawWriteResult(scaled, err)
		},
		func(ctx context.Context, resp *http.Response, raw []byte) (bool, *k0rdent.APIError, error) {
			if resp != nil && resp.StatusCode == http.StatusUnprocessableEntity && confirmedClusterScale(h.get(ctx), body) {
				alreadyMet = true
				return true, nil, nil
			}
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
	if !alreadyMet {
		noteSent(ctx, "scale request")
	}
	if err := r.waitForCluster(ctx, h, "the cluster to finish scaling", h.reader("scale poll")); err != nil {
		addClusterWaitError(&diags, "The cluster did not settle after scaling", changeKeepsRunning, err)
		return diags
	}
	execution := ""
	if scaled.JSON200 != nil {
		execution = snapshotOfCluster(*scaled.JSON200).execution
	}
	if a := h.get(ctx); !alreadyMet && a.accepted() && a.cluster != nil {
		addScaleOutcomeError(&diags, execution, body, *a.cluster)
	}
	return diags
}

func confirmedClusterScale(a clusterAnswer, body k0rdent.ClusterScaleRequest) bool {
	if len(body.NodePools) == 0 || !a.accepted() || a.cluster == nil || a.cluster.State == nil {
		return false
	}
	switch *a.cluster.State {
	case k0rdent.ClusterStateActive, k0rdent.ClusterStateUpdating:
	default:
		return false
	}
	pools := make(map[string]k0rdent.ClusterNodePool, len(a.cluster.NodePools))
	for _, pool := range a.cluster.NodePools {
		pools[pool.Id] = pool
	}
	for _, want := range body.NodePools {
		if !poolHolds(pools, want.Id, want.NodeCount) {
			return false
		}
	}
	return true
}

func poolHolds(pools map[string]k0rdent.ClusterNodePool, id string, size int) bool {
	pool, ok := pools[id]
	if !ok || pool.NodeCount != size || (pool.TargetNodeCount != nil && *pool.TargetNodeCount != size) {
		return false
	}
	return pool.Progress == nil || pool.Progress.Servers == nil || pool.Progress.Servers.Total == size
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

func addScaleOutcomeError(diags *diag.Diagnostics, execution string, body k0rdent.ClusterScaleRequest, after k0rdent.Cluster) {
	now := snapshotOfCluster(after)
	if execution != "" && now.execution != execution {
		return
	}
	var summary string
	switch {
	case now.status == k0rdent.OperationStatusCancelled:
		summary = "The scale was cancelled"
	case execution != "" && now.state == k0rdent.ClusterStateActive &&
		now.status == k0rdent.OperationStatusFailed && reasonString(after.Operation.Reason) == string(k0rdent.StateReasonTIMEOUT):
		summary = "The scale timed out"
	default:
		return
	}
	counts := map[string]int{}
	for _, pool := range after.NodePools {
		counts[pool.Id] = pool.NodeCount
	}
	var pools []string
	for _, want := range body.NodePools {
		pools = append(pools, fmt.Sprintf("%d node(s) in `%s` (requested %d)", counts[want.Id], want.Id, want.NodeCount))
	}
	diags.AddError(summary, redactDiagnosticText(fmt.Sprintf(
		"The platform reports cluster `%s` as `%s` after scale `%s`, with %s. "+
			"Run a new plan to refresh the counts before retrying the scale.",
		after.Id, now.state, now.execution, strings.Join(pools, ", "))))
}
