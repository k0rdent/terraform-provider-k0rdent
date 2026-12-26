package provider

import (
	"context"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

func (u groupUpdate) patchGroupMetadata(diags *diag.Diagnostics) (synchronous, leftFailed bool) {
	if !u.changed {
		return false, false
	}
	target, prior := u.target, u.prior
	result, sendErr := managedWrite(u.ctx, func(ctx context.Context) (behavior.Result[instancegroup.Group], error) {
		return u.group.r.meta.instanceGroupScope().Client.UpdateInstanceGroup(ctx, target.region, target.project, prior.ID.ValueString(),
			k0rdent.InstanceGroupUpdateRequest{
				DisplayName: u.metadata.DisplayName,
				Description: u.metadata.Description,
			})
	})
	updated, response, raw, err := sdkResult(result, sendErr)
	if updated == nil {
		addAPIError(diags, "update the instance group", response, raw, err)
		return false, false
	}
	synchronous = statusOf(response) == http.StatusOK
	// The PATCH leaves a failed group failed. One that failed since the plan is still waited on.
	leftFailed = prior.State.ValueString() == string(k0rdent.InstanceGroupStateFailed) &&
		synchronous && updated.State != nil && *updated.State == k0rdent.InstanceGroupStateFailed
	return
}
