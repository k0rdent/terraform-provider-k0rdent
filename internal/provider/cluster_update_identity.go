package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

func clusterUpdateSettings(plan, state clusterModel) clusterModel {
	state.Timeouts = plan.Timeouts
	state.OnCreateTimeout = plan.OnCreateTimeout
	state.OnFailed = plan.OnFailed
	state.AdoptOnly = plan.AdoptOnly
	return state
}

func clusterUpdateResult(plan, state clusterModel) clusterModel {
	state = clusterUpdateSettings(plan, state)
	state.OnDestroyBusy = plan.OnDestroyBusy
	return state
}

// readConfirmedCluster is the only update preflight. One read, which must
// answer the held UID, is the model a write is computed from and recorded.
// Any refusal returns prior, never a partial model.
func (r *clusterResource) readConfirmedCluster(ctx context.Context, target clusterTarget, id string, prior clusterModel, held string) (clusterModel, string, bool, diag.Diagnostics) {
	var diags diag.Diagnostics
	raw, err := r.meta.Client.GetClusterWithResponse(ctx, target.region, target.project, id, nil)
	switch {
	case err != nil:
		addAPIError(&diags, "read the cluster before updating it", nil, nil, err)
		return prior, "", false, diags
	case isNotFound(raw.HTTPResponse, raw.Body):
		return prior, "", false, diags
	case raw.JSON200 == nil:
		addAPIError(&diags, "read the cluster before updating it", raw.HTTPResponse, raw.Body, nil)
		return prior, "", false, diags
	}
	if held != "" {
		if identityErr := heldClusterReadError(uidOf(raw.JSON200.Uid), held, "update preflight"); identityErr != nil {
			diags.AddError("Could not confirm the cluster's identity", identityErr.Error())
			return prior, "", true, diags
		}
	}
	got, ds := r.model(ctx, target, *raw.JSON200, prior)
	if diags.Append(ds...); diags.HasError() {
		return prior, "", true, diags
	}
	return got, createTokenOf(presentMap(raw.JSON200.Tags)), true, diags
}

// readHeld is read, refusing a cluster that answers without the held UID.
func (r *clusterResource) readHeld(ctx context.Context, target clusterTarget, id string, prior clusterModel, held, phase string) (clusterModel, bool, diag.Diagnostics) {
	got, found, diags := r.read(ctx, target, id, prior)
	if found && held != "" {
		if identityErr := heldClusterReadError(got.uid, held, phase); identityErr != nil {
			diags.AddError("Could not confirm the cluster's identity", identityErr.Error())
		}
	}
	return got, found, diags
}
