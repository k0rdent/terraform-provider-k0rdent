package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

// A 422 can describe an already satisfied request. The final poll must still
// show the requested sizes, even if an earlier read matched during an update.
func (r *clusterResource) confirmScaleOutcome(ctx context.Context, h heldCluster, body k0rdent.ClusterScaleRequest, scaled *cluster.Observation, refusalErr error) (*cluster.Observation, diag.Diagnostics) {
	var diags diag.Diagnostics
	if refusalErr == nil {
		noteSent(ctx, "scale request")
	}
	var last clusterAnswer
	read := func(ctx context.Context) (*cluster.Observation, *http.Response, []byte, error) {
		last = h.get(ctx)
		return last.pollResult(ctx, "scale poll")
	}
	if err := r.waitForCluster(ctx, h, "the cluster to finish scaling", afterAcceptedWrite(r.meta.Wait, read)); err != nil {
		addClusterWaitError(&diags, "The cluster did not settle after scaling", changeKeepsRunning, err)
		return nil, diags
	}
	if refusalErr != nil {
		if !confirmedClusterScale(last, body) {
			addWaitError(&diags, "The cluster settled at a different size", refusalErr)
		}
		return nil, diags
	}
	a := h.get(ctx)
	execution := executionOf(scaled)
	// An unreadable confirmation can't erase an operation change the wait saw.
	if a.kind == clusterUnreadable && execution != "" && last.snapshot().execution != execution {
		a = last
	}
	if execution == "" && len(body.NodePools) != 0 {
		confirmUntrackedScale(&diags, a, body)
	} else if a.accepted() && a.cluster != nil {
		addObservedScaleOutcomeError(&diags, execution, body, *a.cluster)
		if diags.HasError() {
			return a.cluster, diags
		}
	}
	return nil, diags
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
	return a.accepted() && a.cluster != nil && observedScaleCounts(*a.cluster, body)
}

func observedScaleCounts(after cluster.Observation, body k0rdent.ClusterScaleRequest) bool {
	if len(body.NodePools) == 0 || after.State == nil {
		return false
	}
	switch *after.State {
	case k0rdent.ClusterStateActive, k0rdent.ClusterStateUpdating:
	default:
		return false
	}
	pools := make(map[string]cluster.Pool, len(after.NodePools))
	for _, pool := range after.NodePools {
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

func addObservedScaleOutcomeError(diags *diag.Diagnostics, execution string, body k0rdent.ClusterScaleRequest, after cluster.Observation) {
	now := snapshotOfCluster(after)
	if execution == "" {
		return
	}
	if now.execution != execution {
		if !observedScaleCounts(after, body) {
			diags.AddError("The scale could not be confirmed", redactDiagnosticText(
				"The platform no longer reports the scale operation. The cluster reports "+scalePoolCounts(body, after)+
					". Run `terraform plan` to check the counts before retrying the scale."))
		}
		return
	}
	reason := reasonString(after.Operation.Reason)
	var summary string
	switch {
	case now.status == k0rdent.OperationStatusCancelled:
		summary = "The scale was cancelled"
	case now.state == k0rdent.ClusterStateActive && now.status == k0rdent.OperationStatusFailed:
		summary = "The scale was refused"
		if reason == string(k0rdent.StateReasonTIMEOUT) {
			summary = "The scale timed out"
		}
	default:
		return
	}
	detail := fmt.Sprintf(
		"The platform reports cluster `%s` as `%s` after scale `%s`, with %s. "+
			"The next plan shows any remaining change.",
		after.Id, now.state, now.execution, scalePoolCounts(body, after))
	message := deref(after.Operation.Message)
	if reason != "" {
		message = fmt.Sprintf("The platform reported `%s`. %s", reason, message)
	}
	if message != "" {
		detail = strings.TrimSpace(message) + "\n\n" + detail
	}
	diags.AddError(summary, redactDiagnosticText(detail))
}

func scalePoolCounts(body k0rdent.ClusterScaleRequest, after cluster.Observation) string {
	counts := after.SettledSizes().ByID
	var pools []string
	for _, want := range body.NodePools {
		if count, reported := counts[want.Id]; reported {
			pools = append(pools, fmt.Sprintf("%d node(s) in `%s` (requested %d)", count, want.Id, want.NodeCount))
		} else {
			pools = append(pools, fmt.Sprintf("no count for `%s` (requested %d)", want.Id, want.NodeCount))
		}
	}
	return strings.Join(pools, ", ")
}
