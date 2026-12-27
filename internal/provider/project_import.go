package provider

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/identityschema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func (r *projectResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resp.Diagnostics.Append(importingKey.set(ctx, resp.Private, true)...)
	raw := req.ID
	if raw == "" && req.Identity != nil && !req.Identity.Raw.IsNull() {
		raw = projectIdentityImportID(ctx, req.Identity, &resp.Diagnostics)
		if resp.Diagnostics.HasError() {
			return
		}
	}
	org, id, ok := splitProjectImportID(raw)
	if !ok {
		resp.Diagnostics.AddError(
			"The import id is not in the expected form",
			fmt.Sprintf("Importing a %s needs `organization/project` or a project id, and %q is "+
				"neither. Both halves are lower-case letters, digits and hyphens.",
				ResourceName(projectResourceSuffix), raw))
		return
	}
	if org == "" {
		if org, ok = findProjectOrganization(ctx, r.meta, id, &resp.Diagnostics); !ok {
			return
		}
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(nameOrganizationID), org)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
}

func projectIdentityImportID(ctx context.Context, identity *tfsdk.ResourceIdentity, diags *diag.Diagnostics) string {
	var org, id types.String
	diags.Append(identity.GetAttribute(ctx, path.Root(nameOrganizationID), &org)...)
	diags.Append(identity.GetAttribute(ctx, path.Root("id"), &id)...)
	for name, v := range map[string]string{nameOrganizationID: org.ValueString(), "id": id.ValueString()} {
		if strings.Contains(v, "/") {
			diags.AddAttributeError(path.Root(name), "The import identity is not in the expected form",
				fmt.Sprintf("`%s` is %q, and it's a single id, with no slash: lower-case letters, digits "+
					"and hyphens.", name, v))
		}
	}
	if diags.HasError() {
		return ""
	}
	if org.ValueString() == "" {
		return id.ValueString()
	}
	return org.ValueString() + "/" + id.ValueString()
}

func (r *projectResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = identityschema.Schema{Attributes: map[string]identityschema.Attribute{
		nameOrganizationID: identityschema.StringAttribute{
			OptionalForImport: true,
			Description: "Id of the organization that holds the project. Left out on import, it is " +
				"looked up, and an id more than one organization holds is refused.",
		},
		"id": identityschema.StringAttribute{
			RequiredForImport: true,
			Description:       "The project's id.",
		},
	}}
}

func splitProjectImportID(raw string) (org, id string, ok bool) {
	parts, counted, _ := splitImportID(raw, 1, 2)
	if !counted || slices.ContainsFunc(parts, func(part string) bool { return !pathSegment.MatchString(part) }) {
		return "", "", false
	}
	if len(parts) == 2 {
		return parts[0], parts[1], true
	}
	return "", parts[0], true
}

func findProjectOrganization(ctx context.Context, meta *Meta, id string, diags *diag.Diagnostics) (string, bool) {
	p, ok := findProject(ctx, meta, id, diags)
	return stateString(p.OrganizationId), ok
}

func findProject(ctx context.Context, meta *Meta, id string, diags *diag.Diagnostics) (k0rdent.Project, bool) {
	params := k0rdent.ListProjectsParams{Search: new(id)}
	rows, err := readProjects(ctx, meta, params)
	if err != nil {
		if unended, ok := errors.AsType[errListDidNotEnd](err); ok {
			diags.AddError("The list of projects did not end", projectOrganizationAdvice(unended.Error(), id))
		} else if unsettled, ok := errors.AsType[errListDidNotSettle](err); ok {
			diags.AddError("The list of projects could not be verified", projectOrganizationAdvice(unsettled.Error(), id))
		} else {
			addListError(diags, "projects", err)
		}
		return k0rdent.Project{}, false
	}
	var orgs []string
	var found k0rdent.Project
	for _, p := range rows {
		if o := stateString(p.OrganizationId); stateString(p.Id) == id && o != "" && !slices.Contains(orgs, o) {
			orgs = append(orgs, o)
			found = p
		}
	}
	slices.Sort(orgs)
	switch len(orgs) {
	case 1:
		return found, true
	case 0:
		diags.AddError(
			"No such project",
			fmt.Sprintf("No project with id %q is visible to this credential. Check the id, or name "+
				"the organization as well if the credential cannot list projects.", id))
	default:
		diags.AddError(
			"More than one organization has this project id",
			redactDiagnosticText(fmt.Sprintf("Project %q exists in %s. Name the organization: `organization/project` "+
				"when importing, or `organization_id` when reading it with the data source.",
				id, strings.Join(orgs, ", "))))
	}
	return k0rdent.Project{}, false
}

func projectOrganizationAdvice(err, id string) string {
	return fmt.Sprintf("%s So there's no telling whether another organization also holds %q. Name "+
		"the organization: `organization/project` when importing, or `organization_id` when "+
		"reading it with the data source.", err, id)
}
