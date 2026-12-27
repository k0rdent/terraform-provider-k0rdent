package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/project"
)

var (
	_ resource.Resource                 = (*projectResource)(nil)
	_ resource.ResourceWithConfigure    = (*projectResource)(nil)
	_ resource.ResourceWithImportState  = (*projectResource)(nil)
	_ resource.ResourceWithIdentity     = (*projectResource)(nil)
	_ resource.ResourceWithModifyPlan   = (*projectResource)(nil)
	_ resource.ResourceWithUpgradeState = (*projectResource)(nil)
)

func newProjectResource() resource.Resource {
	return &projectResource{}
}

type projectResource struct{ resourceConfig }

type projectModel struct {
	UID            types.String   `tfsdk:"uid"`
	ID             types.String   `tfsdk:"id"`
	OrganizationID types.String   `tfsdk:"organization_id"`
	Region         types.String   `tfsdk:"region"`
	CreateToken    types.String   `tfsdk:"create_token"`
	DisplayName    types.String   `tfsdk:"display_name"`
	Description    types.String   `tfsdk:"description"`
	Status         types.String   `tfsdk:"status"`
	SelfLink       types.String   `tfsdk:"self_link"`
	Timeouts       timeouts.Value `tfsdk:"timeouts"`
	AllowReplace   types.Bool     `tfsdk:"allow_replace"`
}

func (m projectModel) metadata() tenantMetadata {
	return textMetadata(m.DisplayName, m.Description)
}

func (r *projectResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = ResourceName(projectResourceSuffix)
}

func (r *projectResource) UpgradeState(context.Context) map[int64]resource.StateUpgrader {
	return stateHistories[projectResourceSuffix].upgraders()
}

func (r *projectResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	defer rememberRefreshedCreateID(ctx, req, resp, r.meta, projectResourceSuffix)
	defer recordOptIn(ctx, req.State, &resp.State, &resp.Diagnostics)
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State, &req.State)
	state := decodeModel[projectModel](ctx, req.State.Get, &resp.Diagnostics)
	defer r.meta.countRefresh(ctx, state.UID.ValueString(), req, resp)()
	if resp.Diagnostics.HasError() {
		return
	}

	resp.Diagnostics.Append(restoreUID(ctx, state.UID.ValueString(), req.Private, resp.Private)...)
	defer recordOwnership(ctx, resp.Private, &resp.State, &resp.Diagnostics)
	id := state.ID.ValueString()
	scope := clusterTarget{project: id}
	got, diags := readObject(ctx, nameProject, checkedRead(scope, id, r.reader(state.OrganizationID.ValueString(), id)))
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	if got == nil {
		resp.State.RemoveResource(ctx)
		return
	}

	importing := explicitImport(ctx, req.Private)
	_, pending := unprovenCreate(ctx, req.Private)
	if !importing && !pending && heldUID(ctx, req.Private) == "" {
		resp.Diagnostics.AddWarning("Ownership is missing", errMissingProof.Error())
		resp.Diagnostics.Append(unsettledCreateKey.set(ctx, resp.Private, true)...)
		resp.State = req.State
		return
	}

	if importing && deref(got.Id) == "" && uidOf(got.Uid) != "" {
		got.Id = &id
	}
	if !pending && deref(got.Id) != id || conflicts(deref(got.Region), state.Region.ValueString()) {
		resp.Diagnostics.AddError("The project ID or region changed", errMissingProof.Error())
		return
	}
	if importing {
		resp.Diagnostics.Append(importingKey.clear(ctx, resp.Private)...)
	}
	out := projectStateFrom(*got, state)
	create := newUnprovenCreateID(ctx, req.Private, nameProject, projectResourceSuffix, id)
	if !create.confirmRead(ctx, req.Private, resp, out.ID.ValueString(), out.UID.ValueString()) {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &out)...)
}

func (r *projectResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	defer preservePlannedValues(ctx, req.Plan, &resp.State, &resp.Diagnostics)
	defer recordUpdatedOwnership(ctx, resp)
	defer recordUpdatedOptIn(ctx, r.meta, req, resp)
	if onlyOptIn(req) {
		return
	}
	plan, state := decodeChange[projectModel](ctx, req.Plan, req.State, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(restoreUID(ctx, state.UID.ValueString(), req.Private, resp.Private)...)
	id := state.ID.ValueString()
	create := newUnprovenCreateID(ctx, req.Private, nameProject, projectResourceSuffix, id)
	read := readNamed(nameProject, r.reader(state.OrganizationID.ValueString(), id), projectIdentity)
	if !provenForUpdate[projectModel](ctx, req, resp, create, read) {
		return
	}
	if !confirmUpdateIdentity(ctx, resp.Private, nameProject, id, &resp.Diagnostics, read) {
		return
	}

	md, changed, diags := plan.metadata().patch(ctx, state.metadata())
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	state.Timeouts = plan.Timeouts
	if changed {
		ctx = r.projectPermit(ctx, state, resp.Private, true)
		got, httpResp, body, err := projectResult(managedWrite(ctx, func(ctx context.Context) (project.Receipt, error) {
			return r.meta.projectScope().Client.UpdateProjectInOrg(ctx, state.OrganizationID.ValueString(),
				id, k0rdent.ProjectUpdateRequest{DisplayName: md.DisplayName, Description: md.Description})
		}))
		if got == nil {
			addAPIError(&resp.Diagnostics, "update the project", httpResp, body, err)
			return
		}
		if !confirmedProject(ctx, resp.Private, state, got) {
			resp.Diagnostics.AddError("Project identity changed", errMissingProof.Error())
			return
		}
		state = projectStateFrom(*got, plan)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *projectResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	state := decodeModel[projectModel](ctx, req.State.Get, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(restoreUID(ctx, state.UID.ValueString(), req.Private)...)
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
	create := newUnprovenCreateID(ctx, req.Private, nameProject, projectResourceSuffix, id)
	if !provenForDelete(ctx, req.Private, create,
		readNamed(nameProject, r.reader(org, id), projectIdentity), &resp.Diagnostics) {
		return
	}
	identity := deleteIdentity{id: id, uid: heldUID(ctx, req.Private)}
	if r.names().stops(ctx, req, &resp.Diagnostics) {
		return
	}
	done, ours := r.meta.startDelete(ctx, nameProject, identity, req, resp)
	defer done()
	if !ours {
		return
	}
	guard, ok := checkDerivedDelete(ctx, r.meta, identity, req.Private, &resp.Diagnostics)
	if !ok {
		return
	}
	owned := projectStates.deleteTarget(identity, r.reader(org, id))
	ctx = r.projectPermit(ctx, state, req.Private, false)
	send := func(ctx context.Context) (*http.Response, []byte, error) {
		if err := checkOwnProjectDelete(ctx, r.meta, region, owned, &resp.Diagnostics); err != nil {
			return nil, nil, err
		}
		return sdkHTTPResult(managedWrite(ctx, func(ctx context.Context) (behavior.Response, error) {
			return r.meta.projectScope().Client.DeleteProjectInOrg(ctx, org, id)
		}))
	}
	started := projectStates.destroyTarget(ctx, r.meta.Wait, deleteRequest{path: path, send: send}, owned, &resp.Diagnostics)
	if started == deleteGone || started == deleteAccepted {
		guard.confirm(derivedIDScope{clusterTarget{region: region, project: org}, projectResourceSuffix}, &resp.Diagnostics)
	}
}

func checkOwnProjectDelete(ctx context.Context, meta *Meta, region string, owned deleteTarget[k0rdent.Project], diags *diag.Diagnostics) error {
	var checked diag.Diagnostics
	refused := checkProjectDelete(ctx, meta, region, owned.identity.id, &checked)
	moved := owned.verify(ctx)
	var another anotherObject
	if errors.Is(moved, errDeleteTargetGone) || errors.As(moved, &another) {
		return moved
	}
	diags.Append(checked...)
	return cmp.Or(refused, moved)
}

func projectIdentity(p k0rdent.Project) (string, string) {
	return deref(p.Id), uidOf(p.Uid)
}

func (r *projectResource) reader(org, id string) stateRead[k0rdent.Project] {
	return func(ctx context.Context) (*k0rdent.Project, *http.Response, []byte, error) {
		got, resp, raw, err := r.meta.readProject(ctx, org, id)
		if got != nil && !matchesProjectRoute(*got, org, id) {
			return nil, resp, raw, errors.New("the project ID or organization differs from the request")
		}
		return got, resp, raw, err
	}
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

func projectStateFrom(p k0rdent.Project, prior projectModel) projectModel {
	entry := projectEntryFrom(p, prior.metadata())
	if entry.OrganizationID.IsNull() {
		entry.OrganizationID = prior.OrganizationID
	}
	if entry.Region.ValueString() == "" {
		entry.Region = prior.Region
	}
	return projectModel{
		ID:             entry.ID,
		CreateToken:    types.StringNull(),
		OrganizationID: entry.OrganizationID,
		Region:         entry.Region,
		DisplayName:    entry.DisplayName,
		Description:    entry.Description,
		Status:         entry.Status,
		SelfLink:       entry.SelfLink,
		Timeouts:       prior.Timeouts,
		UID:            uidValue(p.Uid),
	}
}

func (r *projectResource) projectPermit(ctx context.Context, state projectModel, private privateState, editing bool) context.Context {
	org, id := state.OrganizationID.ValueString(), state.ID.ValueString()
	p := heldPin(ctx, private, clusterTarget{project: id}, id, "")
	p.importID = org + "/<id>"
	return withPermit(ctx, func(ctx context.Context) error {
		return verifyLive(ctx, p, r.reader(org, id), func(row k0rdent.Project) error {
			status, _ := projectStates.state(row)
			if conflicts(deref(row.OrganizationId), org) || conflicts(deref(row.Region), state.Region.ValueString()) || status == projectStates.deleting || editing && status != string(k0rdent.ProjectStatusActive) {
				return errMissingProof
			}
			return nil
		})
	})
}

func confirmedProject(ctx context.Context, private privateState, state projectModel, got *k0rdent.Project) bool {
	return uidOf(got.Uid) == heldUID(ctx, private) && matchesProjectScope(*got, state.OrganizationID.ValueString(), state.ID.ValueString()) &&
		!conflicts(deref(got.Region), state.Region.ValueString()) && stateString(got.Status) == string(k0rdent.ProjectStatusActive)
}

// Projects live on the global organization route. Their region field
// separately names the region used by tenant resources.
func matchesProjectScope(row k0rdent.Project, org, id string) bool {
	return deref(row.Id) == id && matchesProjectRoute(row, org, id)
}
func matchesProjectRoute(row k0rdent.Project, org, id string) bool {
	if conflicts(deref(row.OrganizationId), org) {
		return false
	}
	if link := deref(row.SelfLink); link != "" {
		u, err := url.Parse(link)
		req, buildErr := k0rdent.NewGetProjectInOrgRequest("https://api.invalid", org, id)
		if err != nil || buildErr != nil {
			return false
		}
		return u.Path == req.URL.Path && u.RawQuery == "" && u.Fragment == ""
	}
	return true
}

func (r *projectResource) names() nameView {
	at := addressedKind{resourceType: projectResourceSuffix, project: nameOrganizationID}
	v := viewNames(at, r.meta, projectStates, func(at plannedID) stateRead[k0rdent.Project] {
		return r.reader(at.project, at.id)
	}, func(_ plannedID, p *k0rdent.Project) createLookup {
		l := namedCreateLookup(projectIdentity(*p))
		l.state = stateString(p.Status)
		return l
	})
	v.importID = func(at plannedID) string { return at.project + "/" + at.id }
	refuses := func(ctx context.Context, p *plannedCreate, _ plannedID, got *k0rdent.Project) (ds diag.Diagnostics) {
		region, _ := knownPlanString(ctx, p.plan, nameRegion)
		refuseProjectTakeover(&ds, *got, p.decided(ctx, fixedSetting{path.Root(nameRegion), !conflicts(deref(got.Region), region)})...)
		return ds
	}
	return comparing(v, projectStates, comparison[k0rdent.Project]{refuses, func(_ context.Context, _ plannedID, got *k0rdent.Project, _ bool) (any, error) {
		return []any{got.Region, got.Status}, nil
	}})
}

func refuseProjectTakeover(ds *diag.Diagnostics, live k0rdent.Project, settings ...fixedSetting) {
	refuseDifferentSettings(ds, nameProject, settings...)
	if status := stateString(live.Status); status != string(k0rdent.ProjectStatusActive) {
		ds.AddError("The project isn't active", redactDiagnosticText(fmt.Sprintf(
			"The provider found project %q by its create token or `adopt_uid`, and the platform reports it as %q. Nothing was changed.", deref(live.Id), status)))
	}
}
