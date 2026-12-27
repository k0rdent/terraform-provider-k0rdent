package provider

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func regionAttribute() schema.StringAttribute {
	return schema.StringAttribute{
		Optional: true,
		Computed: true,
		MarkdownDescription: "Region this resource lives in. Defaults to the provider's `region`. " +
			"It's part of the resource's API path, so a resource can't move between regions.",
		Validators: []validator.String{urlSafeIdentifier},
	}
}

func projectAttribute() schema.StringAttribute {
	return schema.StringAttribute{
		Optional: true,
		Computed: true,
		MarkdownDescription: "Project this resource belongs to. Defaults to the provider's " +
			"`project`. It's part of the resource's API path, so a resource can't move between " +
			"projects.",
		Validators: []validator.String{urlSafeIdentifier},
	}
}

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

func setImportedScope(ctx context.Context, meta *Meta, region, project string, state *tfsdk.State, diags *diag.Diagnostics) {
	if meta != nil {
		region = cmp.Or(region, meta.Region)
		project = cmp.Or(project, meta.Project)
	}
	if region != "" {
		diags.Append(state.SetAttribute(ctx, path.Root(nameRegion), region)...)
	}
	if project != "" {
		diags.Append(state.SetAttribute(ctx, path.Root(nameProject), project)...)
	}
}

// Before the wait: a tainted row without its scope refreshes elsewhere and is dropped.
func setCreatedScope(ctx context.Context, target clusterTarget, state *tfsdk.State, diags *diag.Diagnostics) {
	diags.Append(state.SetAttribute(ctx, path.Root(nameRegion), target.region)...)
	diags.Append(state.SetAttribute(ctx, path.Root(nameProject), target.project)...)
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

type clusterTarget struct {
	region  k0rdent.RegionPathParam
	project k0rdent.ProjectPathParam
}

func resolveScope(meta *Meta, region, project types.String, diags *diag.Diagnostics) (clusterTarget, bool) {
	if !providerConfigured(meta, diags) {
		return clusterTarget{}, false
	}
	t := clusterTarget{
		region:  ownOrProvider(region, meta.RequireRegion, diags),
		project: ownOrProvider(project, meta.RequireProject, diags),
	}
	diags.Append(validateRegion(t.region)...)
	diags.Append(validateProject(t.project)...)
	if diags.HasError() {
		return clusterTarget{}, false
	}
	return t, true
}

func knownTarget(meta *Meta, region, project types.String) (clusterTarget, bool) {
	if region.IsUnknown() || project.IsUnknown() {
		return clusterTarget{}, false
	}
	var ignored diag.Diagnostics
	return resolveScope(meta, region, project, &ignored)
}

func resolveRegion(meta *Meta, region types.String, diags *diag.Diagnostics) (string, bool) {
	if !providerConfigured(meta, diags) {
		return "", false
	}
	r := ownOrProvider(region, meta.RequireRegion, diags)
	diags.Append(validateRegion(r)...)
	if diags.HasError() {
		return "", false
	}
	return r, true
}

func ownOrProvider(own types.String, provider func() (string, diag.Diagnostics), diags *diag.Diagnostics) string {
	if v := own.ValueString(); v != "" {
		return v
	}
	v, d := provider()
	diags.Append(d...)
	return v
}

func (m *Meta) projectRegion(ctx context.Context, project string) (string, bool) {
	answer, _ := m.projectRegions.get(project, func() (projectRegionAnswer, bool) {
		search := project
		rows, err := readProjects(ctx, m, k0rdent.ListProjectsParams{Search: &search})
		if err != nil {
			tflog.Debug(ctx, "could not read the project list for the project's region",
				map[string]any{nameProject: project, nameError: redactDiagnosticText(err.Error())})
			return projectRegionAnswer{}, false
		}
		answer := projectRegionAnswer{}
		for _, p := range rows {
			if deref(p.Id) != project || deref(p.Region) == "" {
				continue
			}
			if answer.known && answer.region != deref(p.Region) {
				return projectRegionAnswer{}, true
			}
			answer = projectRegionAnswer{region: deref(p.Region), known: true}
		}
		return answer, true
	})
	return answer.region, answer.known
}

func checkRegionMatchesProject(ctx context.Context, meta *Meta, region, project string, diags *diag.Diagnostics) {
	if meta == nil || meta.Client == nil || region == "" || project == "" {
		return
	}
	home, ok := meta.projectRegion(ctx, project)
	if !ok || home == region {
		return
	}
	diags.AddAttributeError(path.Root(nameRegion), "This resource's region isn't its project's",
		redactDiagnosticText(fmt.Sprintf("Project %q is in region %q, and this resource would be created in "+
			"%q. A project is locked to one region, and the platform refuses every request for it in another, "+
			"so set `region` to %q here, or in the provider block.", project, home, region, home)))
}

var vpcRoute = routeOf("getVPC")

func remoteVPCURI(target clusterTarget, remote string) string {
	if strings.Contains(remote, "/") {
		return remote
	}
	return vpcRoute.path(map[string]string{nameRegion: target.region, nameProject: target.project, "id": remote})
}

func remoteVPCTarget(local clusterTarget, remote string) (clusterTarget, string, bool) {
	p, ok := vpcRoute.params(remoteVPCURI(local, remote))
	if !ok {
		return clusterTarget{}, "", false
	}
	return clusterTarget{region: p[nameRegion], project: p[nameProject]}, p["id"], true
}
