package provider

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/vpcref"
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

type clusterTarget struct {
	region  k0rdent.RegionPathParam
	project k0rdent.ProjectPathParam
}

func scopedImportID(target clusterTarget) func(string) string {
	return func(id string) string { return target.region + "/" + target.project + "/" + id }
}

func nestedScopedImportID(target clusterTarget, parent string) func(string) string {
	return func(id string) string {
		return target.region + "/" + target.project + "/" + parent + "/" + id
	}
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
			"so set `region` to %q here, or in the provider block.\n\n"+refusedDestroyAdvice, project, home, region, home)))
}

// absoluteURL parses an http or https URL that has a host.
func absoluteURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" {
		return nil, false
	}
	return u, true
}

func remoteVPCURI(target clusterTarget, remote string) string {
	if _, absolute := absoluteURL(remote); absolute {
		if ref, ok := vpcref.ParseReference(remote); ok {
			return ref.APIPath()
		}
	}
	return vpcref.ReferenceURI(target.region, target.project, remote)
}

func remoteVPCTarget(local clusterTarget, remote string) (clusterTarget, string, bool) {
	ref, ok := vpcref.ResolveReference(local.region, local.project, remote)
	return clusterTarget{region: ref.Region, project: ref.Project}, ref.ID, ok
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

// placeOf names an object by its kind, scope and ID. A create knows it before it
// knows the UID of what's there.
func placeOf(kind string, target clusterTarget, parent, id string) string {
	return strings.Join([]string{kind, target.region, target.project, parent, id}, "/")
}
