package provider

import (
	"context"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func (r *projectResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	defer recordOptIn(ctx, req.State, &resp.State, &resp.Diagnostics)
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State, &req.State)
	var state projectModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	got, diags := readObject(ctx, nameProject, r.reader(state.OrganizationID.ValueString(), state.ID.ValueString()))
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	if got == nil {
		resp.State.RemoveResource(ctx)
		return
	}

	out := projectStateFrom(*got, state)
	if !refreshedOwnObject(ctx, req.Private, resp, nameProject, state.ID.ValueString(), out.uid) {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &out)...)
}

func (r *projectResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	defer recordUpdatedOptIn(ctx, req, resp)
	if onlyOptIn(req) {
		return
	}
	var plan, state projectModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id := state.ID.ValueString()
	if !confirmUpdateIdentity(ctx, req.Private, nameProject, id, &resp.Diagnostics,
		func(ctx context.Context) (string, bool, diag.Diagnostics) {
			got, readDiags := readObject(ctx, nameProject, r.reader(state.OrganizationID.ValueString(), id))
			if got == nil {
				return "", false, readDiags
			}
			return uidOf(got.Uid), true, readDiags
		}) {
		return
	}

	md, changed, diags := plan.metadata().patch(ctx, state.metadata())
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	state.Timeouts = plan.Timeouts
	if changed {
		got, httpResp, body, err := projectResult(r.meta.projectScope().Client.UpdateProjectInOrg(ctx, state.OrganizationID.ValueString(),
			state.ID.ValueString(), k0rdent.ProjectUpdateRequest{DisplayName: md.DisplayName, Description: md.Description}))
		if got == nil {
			addAPIError(&resp.Diagnostics, "update the project", httpResp, body, err)
			return
		}
		state = projectStateFrom(*got, plan)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *projectResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var state projectModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := withTimeout(ctx, state.Timeouts.Delete, projectStates.timeout(r.meta.Wait), &resp.Diagnostics)
	defer cancel()
	if resp.Diagnostics.HasError() {
		return
	}
	org, id := state.OrganizationID.ValueString(), state.ID.ValueString()
	region := state.Region.ValueString()
	path, err := deleteRequestPath(k0rdent.NewDeleteProjectInOrgRequest(deleteRequestOrigin(r.meta.Endpoint), org, id))
	if err != nil {
		addAPIError(&resp.Diagnostics, "delete the project", nil, nil, err)
		return
	}
	identity := deleteIdentity{id: id, uid: heldUID(ctx, req.Private)}
	owned := projectStates.deleteTarget(identity, r.reader(org, id))
	projectStates.destroy(ctx, r.meta.Wait, path, func(ctx context.Context) (*http.Response, []byte, error) {
		if err := checkOwnProjectDelete(ctx, r.meta, region, owned, &resp.Diagnostics); err != nil {
			return nil, nil, err
		}
		return sdkHTTPResult(r.meta.projectScope().Client.DeleteProjectInOrg(ctx, org, id))
	}, owned.read, identity, &resp.Diagnostics)
}

func (r *projectResource) refuseExisting(ctx context.Context, plan tfsdk.Plan, _ tfsdk.Config, diags *diag.Diagnostics) {
	id, knownID := knownPlanString(ctx, plan, "id")
	org, knownOrg := knownPlanString(ctx, plan, nameOrganizationID)
	if !knownID || !knownOrg || r.meta == nil || r.meta.Client == nil {
		return
	}
	got, _, _, err := r.reader(org, id)(ctx)
	if err != nil || got == nil || stateString(got.Status) == projectStates.deleting {
		return
	}
	existing{kind: nameProject, resourceName: ResourceName(projectResourceSuffix), id: id}.warnImport(diags, org+"/"+id)
}

var projectStates = stateKind[k0rdent.Project]{
	name:     nameProject,
	resource: projectResourceSuffix,
	uid:      func(p k0rdent.Project) string { return uidOf(p.Uid) },
	deleting: string(k0rdent.ProjectStatusDeleting),
	state: func(p k0rdent.Project) (string, bool) {
		return stateString(p.Status), stateString(p.Status) != ""
	},
	delete: stateTable{
		states: map[string]stateRule{
			string(k0rdent.ProjectStatusDeleting):  {verdict: keepWaiting},
			string(k0rdent.ProjectStatusActive):    {verdict: failsTerminally, says: afterDelete},
			string(k0rdent.ProjectStatusSuspended): {verdict: failsTerminally, says: afterDelete},
			string(k0rdent.ProjectStatusDisabled):  {verdict: failsTerminally, says: afterDelete},
		},
	},
}
