package provider

import (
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

// Region and project address the resource, so they belong on it. Read only from
// the provider block, a changed block silently retargets everything in state.
//
// Three things this gets wrong if done the obvious way:
//   - Static RequiresReplace fires when prior state has no value, e.g. under
//     -refresh=false. So replacement is decided here and a null is ignored.
//   - Optional+Computed without writing the resolved value back produces no plan
//     at all, as google_storage_bucket does on project.
//   - Scope in the id string leaks into HCL. Scaleway shipped two functions to
//     undo that. Keep it in its own attributes.
//
// No organization attribute: the gateway takes it from the token.

// Optional+Computed because it falls back to the provider block and must be
// known after apply. The modifier lives in ModifyPlan, not here: the schema is
// built before Configure runs, so an attribute modifier cannot reach Meta.
func regionAttribute() schema.StringAttribute {
	return schema.StringAttribute{
		Optional: true,
		Computed: true,
		MarkdownDescription: "Region this resource lives in. Defaults to the provider's `region`. " +
			"It's part of the resource's API path, so a resource can't move between regions.",
		Validators: []validator.String{urlSafeIdentifier},
	}
}

// See regionAttribute.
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
	Value types.String
	// Write is false when the attribute was left alone: a destroy plan, or
	// nothing to default from.
	Write   bool
	Replace bool
}

// resolveScopeValue decides one attribute, with no framework plumbing so the
// cases stay a table.
func resolveScopeValue(config, state types.String, deflt string, planIsNull, stateIsNull bool) scopeOutcome {
	if planIsNull {
		return scopeOutcome{}
	}

	// An unknown is a value the configuration has and has not resolved yet, not
	// a value it lacks. Defaulting it plans against a guess: on a create the
	// real value arrives at apply and Terraform reports an inconsistent final
	// plan, and on an update the comparison below would replace a live resource
	// over a value nobody wrote.
	if config.IsUnknown() {
		return scopeOutcome{}
	}

	resolved := config
	if resolved.IsNull() {
		if deflt == "" {
			// Let RequireRegion/RequireProject report it. They can name the
			// resource and both places the value can be set.
			return scopeOutcome{}
		}
		resolved = types.StringValue(deflt)
	}

	// Writing this back is what makes a changed provider default show up.
	out := scopeOutcome{Value: resolved, Write: true}

	if stateIsNull {
		return out
	}

	// No prior value: older state, or -refresh=false. Replacing here would
	// destroy live infrastructure over a bookkeeping gap.
	if state.IsNull() || state.IsUnknown() {
		return out
	}

	out.Replace = !resolved.Equal(state)
	return out
}

// setImportedScope writes the scope an imported resource belongs to, falling
// back to the provider's configuration when the bare-id import form was used.
//
// Every resource resolves its API path from state first, then from the provider
// block, so a resource with no scope in state follows whatever the provider is
// configured for at the time. Ids are caller-chosen slugs, so a same-named
// resource in another scope is a real collision. Recording the scope at import
// is also what lets modifyScopePlan see a later move: it declines to replace on
// a null prior value.
func setImportedScope(ctx context.Context, meta *Meta, region, project string, state *tfsdk.State, diags *diag.Diagnostics) {
	if meta != nil {
		if region == "" {
			region = meta.Region
		}
		if project == "" {
			project = meta.Project
		}
	}
	if region != "" {
		diags.Append(state.SetAttribute(ctx, path.Root(nameRegion), region)...)
	}
	if project != "" {
		diags.Append(state.SetAttribute(ctx, path.Root(nameProject), project)...)
	}
}

// setCreatedScope writes the scope a create used beside its id, before the
// wait. A failed wait leaves a tainted row, and without the scope the next
// refresh reads the provider's project and drops a resource that still exists.
func setCreatedScope(ctx context.Context, target clusterTarget, state *tfsdk.State, diags *diag.Diagnostics) {
	diags.Append(state.SetAttribute(ctx, path.Root(nameRegion), target.region)...)
	diags.Append(state.SetAttribute(ctx, path.Root(nameProject), target.project)...)
}

// warnScopeMoves fires when a plan moves a resource only because its
// configuration leaves the scope to the provider block.
func warnScopeMoves(diags *diag.Diagnostics, attr, stored, resolved string) {
	diags.AddWarning(
		"Repeat the scope in the resource block",
		fmt.Sprintf("This resource is in %s %q, but its configuration doesn't set %s, so the "+
			"provider block's %q applies and the plan destroys and recreates it there. "+
			"To keep it where it is, add to its configuration:\n\n    %s = %q",
			attr, stored, attr, resolved, attr, stored),
	)
}

// modifyScopePlan resolves region and project in the plan and flags replacement
// when either moves. No-op on a destroy.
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

		var config, state types.String
		if d := req.Config.GetAttribute(ctx, p, &config); d.HasError() {
			continue // not an attribute on this resource
		}
		if !req.State.Raw.IsNull() {
			resp.Diagnostics.Append(req.State.GetAttribute(ctx, p, &state)...)
			if resp.Diagnostics.HasError() {
				return
			}
		}

		out := resolveScopeValue(config, state, attr.deflt, false, req.State.Raw.IsNull())
		if !out.Write {
			continue
		}
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, p, out.Value)...)
		if resp.Diagnostics.HasError() {
			return
		}
		if out.Replace {
			resp.RequiresReplace = append(resp.RequiresReplace, p)
			if config.IsNull() {
				warnScopeMoves(&resp.Diagnostics, attr.name, state.ValueString(), out.Value.ValueString())
			}
		}
	}

	// A create, or a move, in a region its project isn't in is refused here
	// when the project list says where the project is. See region_mismatch.go.
	if req.State.Raw.IsNull() || len(resp.RequiresReplace) > 0 {
		var region, project types.String
		if resp.Plan.GetAttribute(ctx, path.Root(nameRegion), &region).HasError() ||
			resp.Plan.GetAttribute(ctx, path.Root(nameProject), &project).HasError() {
			return
		}
		if !region.IsUnknown() && !project.IsUnknown() {
			checkRegionMatchesProject(ctx, meta, region.ValueString(), project.ValueString(), &resp.Diagnostics)
		}
	}
}

// clusterTarget is the region and project pair every project-scoped request
// needs.
type clusterTarget struct {
	region  k0rdent.RegionPathParam
	project k0rdent.ProjectPathParam
}

// resolveScope picks the region and project a request goes to. Resources and
// data sources both come through here, so the two cannot drift apart.
//
// A value on the block itself wins over the provider's: from state or plan on
// a resource, from the optional override on a data source. Both results are
// validated because configuration, state and the import id all arrive here
// without passing the provider's validators, and both become segments of the
// request URL. Every missing or bad half is reported at once, so fixing one
// does not uncover the other on the next run.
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

// knownTarget is resolveScope for a plan-time read, which reports nothing: it's
// false while either value is unknown, and where resolveScope would fail the
// later step reports that.
func knownTarget(meta *Meta, region, project types.String) (clusterTarget, bool) {
	if region.IsUnknown() || project.IsUnknown() {
		return clusterTarget{}, false
	}
	var ignored diag.Diagnostics
	return resolveScope(meta, region, project, &ignored)
}

// resolveRegion is resolveScope for the region-wide catalogs, which are not
// project-scoped and must still read on a provider with no project.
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

// ownOrProvider takes the block's own value, or the provider's when the block
// has none. Null, unknown and empty all count as none: a data source left the
// override out, a plan has not resolved it yet, or state predates the
// attribute.
func ownOrProvider(own types.String, provider func() (string, diag.Diagnostics), diags *diag.Diagnostics) string {
	if v := own.ValueString(); v != "" {
		return v
	}
	v, d := provider()
	diags.Append(d...)
	return v
}

// projectRegion is the region project is locked to, when the project list
// shows it in exactly one region. It's false for a project the list doesn't
// show, one made before regions were required, and one whose id two
// organizations hold in different regions: the platform decides those.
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

// checkRegionMatchesProject refuses at plan time a create in a region its
// project isn't in, when the project list says where the project is. Only a
// create asks: a resource that exists is in its project's region already, or
// every read of it would have been refused.
func checkRegionMatchesProject(ctx context.Context, meta *Meta, region, project string, diags *diag.Diagnostics) {
	if meta == nil || meta.Client == nil || region == "" || project == "" {
		return
	}
	home, ok := meta.projectRegion(ctx, project)
	if !ok || home == region {
		return
	}
	// Local: decided from the project list, which the platform answered.
	diags.AddAttributeError(path.Root(nameRegion), "This resource's region isn't its project's",
		redactDiagnosticText(fmt.Sprintf("Project %q is in region %q, and this resource would be created in "+
			"%q. A project is locked to one region, and the platform refuses every request for it in another, "+
			"so set `region` to %q here, or in the provider block.", project, home, region, home)))
}

// vpcRoute is getVPC's route, which a VPC's self_link is: region, project
// and id.
var vpcRoute = routeOf("getVPC")

// remoteVPCURI is the URI the API takes for what `remote_vpc` names. A bare
// id is a VPC in the peering's own region and project, the same as `vpc`, and
// its URI is getVPC's path filled in from the contract's route, which is the
// shape the create request documents. Anything with a slash is a URI already
// and goes as written.
func remoteVPCURI(target clusterTarget, remote string) string {
	if strings.Contains(remote, "/") {
		return remote
	}
	return vpcRoute.path(map[string]string{nameRegion: target.region, nameProject: target.project, "id": remote})
}

// remoteVPCTarget is the scope and id of the VPC `remote_vpc` names, read
// against the peering's own scope.
func remoteVPCTarget(local clusterTarget, remote string) (clusterTarget, string, bool) {
	p, ok := vpcRoute.params(remoteVPCURI(local, remote))
	if !ok {
		return clusterTarget{}, "", false
	}
	return clusterTarget{region: p[nameRegion], project: p[nameProject]}, p["id"], true
}
