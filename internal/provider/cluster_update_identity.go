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

// readConfirmedCluster is the only update preflight. It requires the held UID
// before a remote model can drive a write or be recorded as a result.
func (r *clusterResource) readConfirmedCluster(ctx context.Context, target clusterTarget, id string, prior clusterModel, held string) (clusterModel, string, bool, diag.Diagnostics) {
	var diags diag.Diagnostics
	if held == "" {
		got, found, ds := r.read(ctx, target, id, prior)
		return got, "", found, ds
	}
	raw, err := r.meta.Client.GetClusterWithResponse(ctx, target.region, target.project, id, nil)
	if err != nil {
		addAPIError(&diags, "read the cluster before updating it", nil, nil, err)
		return prior, "", false, diags
	}
	if raw.JSON200 == nil {
		addClusterIdentityError(&diags)
		return prior, "", false, diags
	}
	if identityErr := heldClusterReadError(uidOf(raw.JSON200.Uid), held, "update preflight"); identityErr != nil {
		diags.AddError("Could not confirm the cluster's identity", identityErr.Error())
		return prior, "", false, diags
	}
	got, found, ds := r.read(ctx, target, id, prior)
	diags.Append(ds...)
	if found {
		if identityErr := heldClusterReadError(got.uid, held, "update readback"); identityErr != nil {
			diags.AddError("Could not confirm the cluster's identity", identityErr.Error())
			return prior, "", found, diags
		}
	}
	return got, createTokenOf(presentMap(raw.JSON200.Tags)), found, diags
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
