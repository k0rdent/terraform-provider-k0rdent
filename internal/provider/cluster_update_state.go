package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/resource"
)

type clusterUpdate struct {
	r                  *clusterResource
	req                *resource.UpdateRequest
	resp               *resource.UpdateResponse
	h                  heldCluster
	plan               clusterModel
	state, observed    clusterModel
	record, loaded     createRecord
	unconfirmed, retag bool
	token, remoteToken string

	metadataChanged, queued, leftFailed bool
}

func (u *clusterUpdate) confirm(ctx context.Context) bool {
	if !u.readConfirmed(ctx, false) {
		return false
	}
	u.recordObserved(ctx)
	return true
}

func (u *clusterUpdate) recordObserved(ctx context.Context) {
	u.state = clusterUpdateSettings(u.plan, u.observed)
	u.resp.Diagnostics.Append(u.req.State.Set(ctx, &u.state)...)
	u.resp.Diagnostics.Append(u.resp.State.Set(ctx, clusterUpdateResult(u.plan, u.state))...)
}

func (u *clusterUpdate) readConfirmed(ctx context.Context, initial bool) bool {
	resp := u.resp
	got, found, ds := u.r.projectAnswer(ctx, u.h.target, u.h.get(ctx), u.state, "update preflight", "read the cluster before updating it", false)
	if resp.Diagnostics.Append(ds...); resp.Diagnostics.HasError() {
		if initial {
			resp.Diagnostics.Append(resp.State.Set(ctx, clusterUpdateResult(u.plan, u.state))...)
		}
		return false
	}
	if !found {
		addClusterIdentityError(ctx, &resp.Diagnostics)
		return false
	}
	u.observed, u.remoteToken = got, got.createToken
	return true
}
