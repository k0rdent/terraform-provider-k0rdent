package provider

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/identityschema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func scopedIdentitySchema(key, parent string) identityschema.Schema {
	attrs := map[string]identityschema.Attribute{
		nameRegion: identityschema.StringAttribute{
			OptionalForImport: true,
			Description:       "Region the resource lives in. Defaults to the provider's `region` on import.",
		},
		nameProject: identityschema.StringAttribute{
			OptionalForImport: true,
			Description:       "Project the resource lives in. Defaults to the provider's `project` on import.",
		},
		key: identityschema.StringAttribute{
			RequiredForImport: true,
			Description:       identityKeyDescription(key),
		},
	}
	if parent != "" {
		attrs[parent] = identityschema.StringAttribute{
			RequiredForImport: true,
			Description:       fmt.Sprintf("Id of the %s this resource lives under.", identityNoun(parent)),
		}
	}
	return identityschema.Schema{Attributes: attrs}
}

func identityKeyDescription(key string) string {
	if key == "id" {
		return "The resource's id."
	}
	return fmt.Sprintf("Id of the %s, which is what names this resource.", identityNoun(key))
}

func identityNoun(attr string) string {
	if attr == "vpc" {
		return "VPC"
	}
	return attr
}

// A Read that removes state still owes Terraform an identity. See ADR 5.
func syncIdentity(ctx context.Context, meta *Meta, identity *tfsdk.ResourceIdentity, diags *diag.Diagnostics, states ...*tfsdk.State) {
	held := slices.IndexFunc(states, func(s *tfsdk.State) bool { return !s.Raw.IsNull() })
	if identity == nil || held < 0 {
		return
	}
	values := map[string]types.String{}
	for name := range identity.Schema.GetAttributes() {
		var v types.String
		d := states[held].GetAttribute(ctx, path.Root(name), &v)
		if v.IsNull() {
			v = providerScope(meta, name)
		}
		if d.HasError() || v.IsNull() || v.IsUnknown() {
			return
		}
		values[name] = v
	}
	for name, v := range values {
		diags.Append(identity.SetAttribute(ctx, path.Root(name), v)...)
	}
}

func providerScope(meta *Meta, name string) types.String {
	if meta == nil {
		return types.StringNull()
	}
	switch {
	case name == nameRegion && meta.Region != "":
		return types.StringValue(meta.Region)
	case name == nameProject && meta.Project != "":
		return types.StringValue(meta.Project)
	}
	return types.StringNull()
}

type importForm struct {
	resource string
	key      string
	parent   string
	example  string
}

func importScoped(ctx context.Context, meta *Meta, form importForm, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	parts, region, project, diags := form.parse(ctx, req)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	for _, name := range []string{form.parent, form.key} {
		if name != "" {
			resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(name), parts[name])...)
		}
	}
	setImportedScope(ctx, meta, region, project, &resp.State, &resp.Diagnostics)
}

func (f importForm) parse(ctx context.Context, req resource.ImportStateRequest) (parts map[string]string, region, project string, diags diag.Diagnostics) {
	if req.ID == "" && req.Identity != nil && !req.Identity.Raw.IsNull() {
		return f.parseIdentity(ctx, req.Identity)
	}
	parts = map[string]string{}
	if f.parent == "" {
		var id string
		id, region, project, diags = importID(req.ID, f.resource)
		parts[f.key] = id
		return parts, region, project, diags
	}
	var parent, id string
	parent, id, region, project, diags = nestedImportID(req.ID, f.resource, f.parent, f.example)
	parts[f.key], parts[f.parent] = id, parent
	return parts, region, project, diags
}

func (f importForm) parseIdentity(ctx context.Context, identity *tfsdk.ResourceIdentity) (parts map[string]string, region, project string, diags diag.Diagnostics) {
	parts = map[string]string{}
	read := func(name string) string {
		var v types.String
		diags.Append(identity.GetAttribute(ctx, path.Root(name), &v)...)
		return v.ValueString()
	}
	region, project = read(nameRegion), read(nameProject)
	for _, name := range []string{f.parent, f.key} {
		if name == "" {
			continue
		}
		v := read(name)
		if strings.TrimSpace(v) == "" || strings.Contains(v, "/") {
			diags.AddAttributeError(path.Root(name), "Incomplete import identity",
				fmt.Sprintf("Importing %s by identity needs `%s`, and %q isn't one: it's a single "+
					"id, with no slash.", f.resource, name, v))
		}
		parts[name] = v
	}
	if region != "" {
		diags.Append(validateRegion(region)...)
	}
	if project != "" {
		diags.Append(validateProject(project)...)
	}
	return parts, region, project, diags
}
