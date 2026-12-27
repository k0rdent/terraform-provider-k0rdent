package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func (r *projectResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	defer r.names().plan(ctx, req, resp, seenCreate{})
	defer r.meta.guardAdoptionPlan(ctx, req, resp)
	defer guardPlan(ctx, r, projectTenantState, req, resp)
	r.planRegion(ctx, req, resp)
	planHeldRow(ctx, req, resp, r.meta, projectResourceSuffix)
	defer planOneAddress(ctx, req, resp, r.meta, addressedKind{resourceType: projectResourceSuffix, project: nameOrganizationID})
	if resp.Diagnostics.HasError() || !req.State.Raw.IsNull() || resp.Plan.Raw.IsNull() {
		return
	}
	org, knownOrg := knownPlanString(ctx, resp.Plan, nameOrganizationID)
	region, knownRegion := knownPlanString(ctx, resp.Plan, nameRegion)
	if knownOrg && knownRegion {
		derived := planDerivedCreateID(ctx, req, resp, r.meta, derivedIDScope{clusterTarget{region: region, project: org}, projectResourceSuffix})
		if derived != "" && r.meta != nil && !r.meta.heldPlans.reuses(derived) {
			warnIfDerivedCreateExists(ctx, &resp.Diagnostics, derived, r.reader(org, derived))
		}
	}
}

func (r *projectResource) planRegion(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	at := path.Root(nameRegion)
	var config, state types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, at, &config)...)
	creating := req.State.Raw.IsNull()
	if !creating {
		resp.Diagnostics.Append(req.State.GetAttribute(ctx, at, &state)...)
	}
	if resp.Diagnostics.HasError() || config.IsUnknown() {
		return
	}
	if !creating && state.IsNull() {
		planLegacyProjectRegion(ctx, resp, config)
		return
	}

	deflt := providerScope(r.meta, nameRegion).ValueString()
	out := resolveScopeValue(config, state, deflt, false, creating)
	switch {
	case !out.Write && creating:
		resp.Diagnostics.AddAttributeError(at, "A project needs a region",
			redactDiagnosticText("A project is created in one region and locked to it, and neither this "+
				"resource's `region` nor the provider's `region` is set. Set one of them. "+whereProjectsGo(ctx, r.meta)))
		return
	case !out.Write:
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, at, state)...)
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, at, out.Value)...)
	if out.Replace {
		resp.RequiresReplace = append(resp.RequiresReplace, at)
	}
	if creating || out.Replace {
		checkProjectRegion(ctx, r.meta, out.Value.ValueString(), &resp.Diagnostics)
	}
}

func planLegacyProjectRegion(ctx context.Context, resp *resource.ModifyPlanResponse, config types.String) {
	at := path.Root(nameRegion)
	if config.IsNull() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, at, types.StringNull())...)
		return
	}
	// The platform refuses a region on an update.
	resp.Diagnostics.AddAttributeError(at, "This project has no region to set",
		fmt.Sprintf("The platform reports no region for this project: it was made before projects "+
			"were locked to a region, and its region can't be set afterwards. So remove `region` from "+
			"this resource, and the project keeps working as it is. A project in %q is a new "+
			"project, with a new id. If this plan ran with -refresh=false, state may not have "+
			"read the project's region yet: plan again with a refresh first.", config.ValueString()))
}
