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
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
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

func poolChanges(want, have map[string]int) (k0rdent.ClusterScaleRequest, k0rdent.ClusterScaleRequest) {
	return cluster.WireScaleRequests(want, have)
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

	var alreadyMet bool
	var scaled *cluster.Observation
	err := awaitAdmitted(ctx, r.meta.Wait, "the cluster to admit the scale",
		func(ctx context.Context) (*http.Response, []byte, error) {
			got, resp, raw, err := sdkResult(r.meta.clusterScope().Client.ScaleCluster(ctx, h.target.region, h.target.project, h.id, body))
			scaled = got
			return resp, raw, err
		},
		func(ctx context.Context, resp *http.Response, raw []byte) (bool, *k0rdent.APIError, error) {
			if resp != nil && resp.StatusCode == http.StatusUnprocessableEntity && confirmedClusterScale(h.get(ctx), body) {
				alreadyMet = true
				return true, nil, nil
			}
			return judgeClusterWrite(scaled != nil, resp, raw, func(refusal *k0rdent.APIError) bool {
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
	if alreadyMet {
		return diags
	}
	a := h.get(ctx)
	execution := executionOf(scaled)
	if execution == "" && len(body.NodePools) != 0 {
		confirmUntrackedScale(&diags, a, body)
	} else if a.accepted() && a.cluster != nil {
		addObservedScaleOutcomeError(&diags, execution, body, *a.cluster)
	}
	return diags
}

func confirmUntrackedScale(diags *diag.Diagnostics, a clusterAnswer, body k0rdent.ClusterScaleRequest) {
	if confirmedClusterScale(a, body) {
		return
	}
	detail := "The scale response omitted its execution ID and the platform did not confirm the requested counts."
	if a.accepted() && a.cluster != nil {
		detail += " The cluster reports " + scalePoolCounts(body, *a.cluster) + "."
	}
	diags.AddError("The scale could not be confirmed", redactDiagnosticText(detail+
		" Run a new plan to refresh the counts before retrying the scale."))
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
	pools := make(map[string]cluster.Pool, len(a.cluster.NodePools))
	for _, pool := range a.cluster.NodePools {
		pools[pool.Id] = pool
	}
	for _, want := range body.NodePools {
		if !poolHolds(pools, want.Id, int64(want.NodeCount)) {
			return false
		}
	}
	return true
}

func poolHolds(pools map[string]cluster.Pool, id string, size int64) bool {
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
	addObservedScaleOutcomeError(diags, execution, body, cluster.FromWire(after))
}

func addObservedScaleOutcomeError(diags *diag.Diagnostics, execution string, body k0rdent.ClusterScaleRequest, after cluster.Observation) {
	now := snapshotOfCluster(after)
	if execution == "" || now.execution != execution {
		return
	}
	var summary string
	switch {
	case now.status == k0rdent.OperationStatusCancelled:
		summary = "The scale was cancelled"
	case now.state == k0rdent.ClusterStateActive &&
		now.status == k0rdent.OperationStatusFailed && reasonString(after.Operation.Reason) == string(k0rdent.StateReasonTIMEOUT):
		summary = "The scale timed out"
	default:
		return
	}
	diags.AddError(summary, redactDiagnosticText(fmt.Sprintf(
		"The platform reports cluster `%s` as `%s` after scale `%s`, with %s. "+
			"Run a new plan to refresh the counts before retrying the scale.",
		after.Id, now.state, now.execution, scalePoolCounts(body, after))))
}

func scalePoolCounts(body k0rdent.ClusterScaleRequest, after cluster.Observation) string {
	counts := after.SettledSizes().ByID
	var pools []string
	for _, want := range body.NodePools {
		pools = append(pools, fmt.Sprintf("%d node(s) in `%s` (requested %d)", counts[want.Id], want.Id, want.NodeCount))
	}
	return strings.Join(pools, ", ")
}
