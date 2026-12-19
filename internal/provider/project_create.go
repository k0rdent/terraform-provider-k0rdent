package provider

import (
	"cmp"
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/project"
)

func (r *projectResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	defer recordOptIn(ctx, req.Plan, &resp.State, &resp.Diagnostics)
	defer recordOwnership(ctx, resp.Private, &resp.State, &resp.Diagnostics)
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	plan := decodeModel[projectModel](ctx, req.Plan.Get, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	org := plan.OrganizationID.ValueString()
	target := clusterTarget{region: plan.Region.ValueString(), project: org}
	key, ok := scopedCreateKey(ctx, req.Config, plan.ID, scopedCreateTarget{meta: r.meta, target: target, resourceType: projectResourceSuffix}, &resp.Diagnostics)
	if !ok {
		return
	}
	body := k0rdent.ProjectCreateRequest{
		Id:          &key.id,
		Region:      plan.Region.ValueString(),
		DisplayName: optionalString(plan.DisplayName),
		Description: optionalString(plan.Description),
	}

	importID := func(id string) string { return org + "/" + id }
	var got *k0rdent.Project
	create := projectStates.newCreate(operationCreateProjectInOrg, key, importID)
	create.requireImport = true
	create.send = func(ctx context.Context) (answer createAnswer) {
		answer, got = r.sendProjectCreate(ctx, org, body, key.generated)
		return answer
	}
	create.lookup = func(ctx context.Context, id string) createLookup {
		return lookupCreate(ctx, r.reader(org, id), func(found *k0rdent.Project) createLookup {
			got = found
			// A generated ID is the project's only proof, so the body must name that ID.
			return namedCreateLookup(projectIdentity(*found))
		})
	}
	outcome, made, diags := create.run(ctx)
	resp.Diagnostics.Append(diags...)
	switch {
	case outcome == createFailed:
		return
	case outcome == createUnconfirmed || got == nil:
		resp.Diagnostics.Append(recordUnconfirmed(ctx, req.Plan, &resp.State, made.id)...)
		resp.Diagnostics.Append(recordUID(ctx, resp.Private, made.uid)...)
		key.reservation.record(ctx, resp.Private, &resp.Diagnostics)
		resp.Diagnostics.Append(markUnprovenCreate(ctx, resp.State, resp.Private, importID)...)
		if outcome == createDone {
			resp.Diagnostics.AddError("The new project could not be read",
				fmt.Sprintf("`createProjectInOrg` answered %q without a project body.", made.id))
		}
		return
	}
	out := projectStateFrom(*got, plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &out)...)
	resp.Diagnostics.Append(recordUID(ctx, resp.Private, out.UID.ValueString())...)
	key.reservation.record(ctx, resp.Private, &resp.Diagnostics)
	key.reservation.confirm(out.UID.ValueString(), &resp.Diagnostics)
	warnProjectInherits(ctx, r.meta, out.Region.ValueString(), out.ID.ValueString(), org, &resp.Diagnostics)
}

func (r *projectResource) sendProjectCreate(ctx context.Context, org string, body k0rdent.ProjectCreateRequest, generated bool) (createAnswer, *k0rdent.Project) {
	receipt, sendErr := managedWrite(ctx, func(ctx context.Context) (project.Receipt, error) {
		return r.meta.projectScope().Client.CreateProjectInOrg(ctx, org, body)
	})
	if receipt.IdentityMismatch || receipt.Project.Id != nil && (!matchesProjectScope(receipt.Project, org, deref(body.Id)) || conflicts(deref(receipt.Project.Region), body.Region)) {
		return createAnswer{rejected: cmp.Or(sendErr, errMissingProof)}, nil
	}
	response, raw, err := sdkHTTPResult(receipt.Answer, sendErr)
	answer := createAnswer{id: deref(receipt.Project.Id), uid: uidOf(receipt.Project.Uid), resp: response, body: raw, err: err}
	if statusOf(receipt.Answer.HTTP)/100 != 2 {
		return answer, nil
	}
	if sendErr != nil || answer.id == "" || answer.uid == "" {
		missing := answeredWithout(receipt.Answer.HTTP, "confirmed project ID and UID in the create receipt")
		if generated {
			// The id is one this create generated, so reading it back can prove the project is this one.
			return createAnswer{resp: response, body: raw, err: missing}, nil
		}
		return createAnswer{rejected: fmt.Errorf(
			"%w. Check whether the project exists. If it belongs to this configuration, import it using %q before retrying",
			missing, org+"/"+deref(body.Id))}, nil
	}
	return answer, &receipt.Project
}

func (r *projectResource) refuseExisting(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config, diags *diag.Diagnostics) {
	id, knownID := knownPlanString(ctx, plan, "id")
	org, knownOrg := knownPlanString(ctx, plan, nameOrganizationID)
	if !knownID || !knownOrg || r.meta == nil || r.meta.Client == nil {
		return
	}
	if region, ok := knownPlanString(ctx, plan, nameRegion); ok &&
		matchesDerivedPlanID(ctx, config, clusterTarget{region: region, project: org}, projectResourceSuffix, id) {
		return
	}
	got, _, _, err := r.reader(org, id)(ctx)
	if err != nil || got == nil || stateString(got.Status) == projectStates.deleting {
		return
	}
	existing{kind: nameProject, resourceName: ResourceName(projectResourceSuffix), id: id}.warnImportRecovery(
		diags, org+"/"+id, false)
}
