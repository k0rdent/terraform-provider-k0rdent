package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

type scopeOutcome struct {
	Value   types.String
	Write   bool
	Replace bool
}

func resolveScopeValue(config, state types.String, deflt string, planIsNull, stateIsNull bool) scopeOutcome {
	if planIsNull || config.IsUnknown() {
		return scopeOutcome{}
	}

	resolved := config
	if config.IsNull() && deflt == "" {
		return scopeOutcome{}
	}
	if config.IsNull() {
		resolved = types.StringValue(deflt)
	}

	out := scopeOutcome{Value: resolved, Write: true}

	if stateIsNull || state.IsNull() || state.IsUnknown() {
		return out
	}

	out.Replace = !resolved.Equal(state)
	return out
}

func warnScopeMoves(diags *diag.Diagnostics, attr, stored, resolved string) {
	diags.AddWarning(
		"Repeat the scope in the resource block",
		fmt.Sprintf("This resource is in %s %q, but its configuration doesn't set %s, so the "+
			"provider block's %q applies and the plan destroys and recreates it there. "+
			"To keep it where it is, add to its configuration:\n\n    %s = %q",
			attr, stored, attr, resolved, attr, stored),
	)
}

func modifyScopePlan(ctx context.Context, meta *Meta, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || meta == nil {
		return
	}

	for _, attr := range []struct {
		name  string
		deflt string
	}{
		{nameRegion, meta.Region},
		{nameProject, meta.Project},
	} {
		p := path.Root(attr.name)
		field, ok := plannedScopeField(ctx, req, p, attr.deflt, &resp.Diagnostics)
		if !ok {
			return
		}
		if !field.outcome.Write {
			continue
		}
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, p, field.outcome.Value)...)
		if resp.Diagnostics.HasError() {
			return
		}
		if !field.outcome.Replace {
			continue
		}
		resp.RequiresReplace = append(resp.RequiresReplace, p)
		if field.usesDefault {
			warnScopeMoves(&resp.Diagnostics, attr.name, field.prior.ValueString(), field.outcome.Value.ValueString())
		}
	}
	if req.State.Raw.IsNull() || len(resp.RequiresReplace) > 0 {
		checkPlannedScope(ctx, meta, resp.Plan, &resp.Diagnostics)
	}
}

type scopePlanField struct {
	outcome     scopeOutcome
	prior       types.String
	usesDefault bool
}

func plannedScopeField(ctx context.Context, req resource.ModifyPlanRequest, p path.Path, fallback string, diags *diag.Diagnostics) (scopePlanField, bool) {
	var config, state types.String
	if req.Config.GetAttribute(ctx, p, &config).HasError() {
		return scopePlanField{}, true
	}
	noState := req.State.Raw.IsNull()
	if !noState {
		diags.Append(req.State.GetAttribute(ctx, p, &state)...)
		if diags.HasError() {
			return scopePlanField{}, false
		}
	}
	return scopePlanField{
		outcome:     resolveScopeValue(config, state, fallback, false, noState),
		prior:       state,
		usesDefault: config.IsNull(),
	}, true
}

func checkPlannedScope(ctx context.Context, meta *Meta, plan tfsdk.Plan, diags *diag.Diagnostics) {
	var region, project types.String
	if plan.GetAttribute(ctx, path.Root(nameRegion), &region).HasError() ||
		plan.GetAttribute(ctx, path.Root(nameProject), &project).HasError() {
		return
	}
	if !region.IsUnknown() && !project.IsUnknown() {
		checkRegionMatchesProject(ctx, meta, region.ValueString(), project.ValueString(), diags)
	}
}
