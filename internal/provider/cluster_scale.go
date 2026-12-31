package provider

import (
	"context"
	"errors"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

func poolChanges(want, have map[string]int) (k0rdent.ClusterScaleRequest, k0rdent.ClusterScaleRequest) {
	return cluster.WireScaleRequests(want, have)
}

func (r *clusterResource) scaleEach(ctx context.Context, h heldCluster, requests ...k0rdent.ClusterScaleRequest) (failed *cluster.Observation, partial bool, diags diag.Diagnostics) {
	completedWrite := false
	// WireScaleRequests supplies growth first, even when that request is empty.
	for i, body := range requests {
		if len(body.NodePools) == 0 {
			continue
		}
		check := scaleCheck{request: body, growing: i == 0}
		if !check.growing {
			check.growBeforeShrink = requests[0].NodePools
		}
		failed, accepted, d := r.scaleOnce(context.WithValue(ctx, scaleRequestKey{}, check), h, body)
		if accepted && completedWrite {
			noteSent(ctx, "request to shrink the node pools")
		}
		diags.Append(d...)
		if diags.HasError() {
			return failed, completedWrite || accepted, diags
		}
		completedWrite = completedWrite || accepted
		if base := upgradePoolBaseFrom(ctx); base != nil {
			for _, pool := range body.NodePools {
				base.recordSize(pool.Id, int64(pool.NodeCount))
			}
		}
	}
	return nil, false, diags
}

func (r *clusterResource) scaleOnce(ctx context.Context, h heldCluster, body k0rdent.ClusterScaleRequest) (failed *cluster.Observation, accepted bool, diags diag.Diagnostics) {
	if check, ok := ctx.Value(scaleRequestKey{}).(scaleCheck); ok && upgradePoolBaseFrom(ctx) != nil {
		check.sent = new(bool)
		ctx = context.WithValue(ctx, scaleRequestKey{}, check)
	}
	ctx = k0rdent.WithRequestOperation(ctx, "scaleCluster")
	var refusalErr error
	var scaled *cluster.Observation
	err := awaitAdmitted(ctx, r.meta.Wait, "the cluster to admit the scale",
		func(ctx context.Context) (*http.Response, []byte, error) {
			got, resp, raw, err := r.sendScale(ctx, h, &body)
			scaled = got
			return resp, raw, err
		},
		func(ctx context.Context, resp *http.Response, raw []byte) (bool, *k0rdent.APIError, error) {
			if resp != nil && resp.StatusCode == http.StatusUnprocessableEntity && confirmedClusterScale(h.get(ctx), body) {
				refusalErr = k0rdent.CheckResponse(resp, raw)
				return true, nil, nil
			}
			return judgeClusterWrite(scaled != nil, resp, raw, func(refusal *k0rdent.APIError) bool {
				return scaleMayRetry(refusal, func() (k0rdent.ClusterState, bool) {
					a := h.get(ctx)
					return a.snapshot().state, a.accepted()
				})
			})
		})
	var satisfied satisfiedScalePools
	if errors.As(err, &satisfied) {
		return nil, false, diags
	}
	if err != nil {
		addWaitError(&diags, "Could not scale the cluster", err)
		return nil, false, diags
	}
	failed, diags = r.confirmScaleOutcome(ctx, h, body, scaled, refusalErr)
	return failed, refusalErr == nil, diags
}

func (r *clusterResource) sendScale(ctx context.Context, h heldCluster, body *k0rdent.ClusterScaleRequest) (*cluster.Observation, *http.Response, []byte, error) {
	check, checked := ctx.Value(scaleRequestKey{}).(scaleCheck)
	for {
		writeCtx := ctx
		if checked {
			check.request = *body
			writeCtx = context.WithValue(ctx, scaleRequestKey{}, check)
		}
		got, resp, raw, err := sdkResult(managedWrite(writeCtx, func(ctx context.Context) (behavior.Result[cluster.Observation], error) {
			if check.sent != nil {
				*check.sent = true
			}
			return r.meta.clusterScope().Client.ScaleCluster(ctx, h.target.region, h.target.project, h.id, *body)
		}))
		var satisfied satisfiedScalePools
		if !errors.As(err, &satisfied) {
			return got, resp, raw, err
		}
		if len(satisfied.remaining.NodePools) == 0 {
			return nil, nil, nil, err
		}
		*body = satisfied.remaining
	}
}
