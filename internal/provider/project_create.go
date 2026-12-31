package provider

import (
	"cmp"
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/project"
)

func (r *projectResource) createPlace(target clusterTarget) scopedCreateTarget {
	return scopedCreateTarget{
		target: target, resourceType: projectResourceSuffix, meta: r.meta, kind: nameProject,
		list: leftoversIn(func(ctx context.Context, _ *diag.Diagnostics) ([]k0rdent.Project, bool) {
			return projectsSeen(ctx, r.meta, k0rdent.ListProjectsParams{OrganizationId: &target.project})
		}, func(p k0rdent.Project) leftover {
			if deref(p.Region) != target.region {
				return leftover{}
			}
			return leftover{id: deref(p.Id), uid: uidOf(p.Uid), state: stateString(p.Status)}
		}),
	}
}

func (r *projectResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var looks *search
	defer func() { r.meta.endCreate(ctx, looks, resp) }()
	defer preservePlannedValues(ctx, req.Plan, &resp.State, &resp.Diagnostics)
	defer recordOptIn(ctx, req.Plan, &resp.State, &resp.Diagnostics)
	defer recordOwnership(ctx, resp.Private, &resp.State, &resp.Diagnostics)
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	plan := decodeModel[projectModel](ctx, req.Plan.Get, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	org := plan.OrganizationID.ValueString()
	target := clusterTarget{region: plan.Region.ValueString(), project: org}
	place := r.createPlace(target)
	key, ok := scopedCreateKey(ctx, req.Config, plan.ID, place, &resp.Diagnostics)
	if !ok {
		return
	}
	body := k0rdent.ProjectCreateRequest{
		Id:          &key.id,
		Region:      plan.Region.ValueString(),
		DisplayName: optionalString(plan.DisplayName),
		Description: optionalString(plan.Description),
	}

	looks = r.meta.takeovers.lookFor(ctx, placeOf(nameProject, target, "", key.id))
	ctx = withSearch(ctx, looks)
	importID := func(id string) string { return org + "/" + id }
	var got *k0rdent.Project
	create := projectStates.newCreate(operationCreateProjectInOrg, key, importID)
	create.retryWait = r.meta.Wait
	create.place = place
	create.waitDeleting = func(ctx context.Context, id string) error {
		return projectStates.awaitNameFree(ctx, r.meta.Wait, r.reader(org, id))
	}
	create.send = func(ctx context.Context) (answer createAnswer) {
		answer, got = r.sendProjectCreate(ctx, org, body, key.derived || key.madeUp)
		return answer
	}
	create.lookup = func(ctx context.Context, id string) createLookup {
		return lookupCreate(ctx, r.reader(org, id), func(found *k0rdent.Project) createLookup {
			got = found
			// The ID is the project's only proof, so the body must name it.
			l := namedCreateLookup(projectIdentity(*found))
			l.state = stateString(found.Status)
			return l
		})
	}
	recording := createRecordingOf(r.meta, req, resp)
	outcome, made, diags := create.runReserved(ctx, recording, func(createdAs) bool { return true }, nil)
	resp.Diagnostics.Append(diags...)
	uid := made.uid
	if got != nil {
		uid = uidOf(got.Uid)
	}
	switch {
	case outcome == createFailed || made.rejectsUID(nameProject, uid, &resp.Diagnostics):
		return
	case got == nil:
		resp.Diagnostics.Append(recordUnconfirmed(ctx, req.Plan, &resp.State, made.id)...)
		resp.Diagnostics.Append(recordUID(ctx, resp.Private, made.uid)...)
		resp.Diagnostics.AddError("The new project could not be read",
			fmt.Sprintf("`createProjectInOrg` answered %q without a project body.", made.id))
		return
	}
	if made.claimed {
		if got = r.takeOver(ctx, plan, *got, made.uid, &resp.Diagnostics); got == nil {
			return
		}
	}
	out := projectStateFrom(*got, plan)
	resp.Diagnostics.Append(resp.State.Set(ctx, &out)...)
	resp.Diagnostics.Append(recordUID(ctx, resp.Private, out.UID.ValueString())...)
	warnProjectInherits(ctx, r.meta, out.Region.ValueString(), out.ID.ValueString(), org, &resp.Diagnostics)
}

// takeOver finishes a project that an earlier run created. It returns the
// project with the planned name and description, or nil if anything stopped it.
func (r *projectResource) takeOver(ctx context.Context, plan projectModel, live k0rdent.Project, uid string, ds *diag.Diagnostics) *k0rdent.Project {
	refuseProjectTakeover(ds, live, fixedSetting{path.Root(nameRegion), !conflicts(deref(live.Region), plan.Region.ValueString())})
	prior := projectStateFrom(live, plan)
	md, changed, d := plan.metadata().takeover(ctx, prior.metadata())
	ds.Append(d...)
	held, err := setPrivateValue(nil, uidKey.name, uid)
	if err != nil {
		ds.AddError("Could not prepare the project's update", err.Error())
	}
	if ds.HasError() {
		return nil
	}
	if !changed {
		return &live
	}
	updated := r.sendProjectUpdate(ctx, prior, md, rawPrivate(held), ds)
	if updated != nil {
		_, differs, d := plan.metadata().takeover(ctx, projectStateFrom(*updated, plan).metadata())
		ds.Append(d...)
		if differs {
			ds.AddError("The claimed project did not reach the planned settings", "The platform still reports another name or description after the update.")
		}
	}
	if ds.HasError() {
		warnClaimRetry(ds)
		return nil
	}
	return updated
}

// sendProjectCreate rejects a successful response that lacks a project ID or
// UID unless the ID was derived. For a derived ID, the caller can verify the
// project with a read.
func (r *projectResource) sendProjectCreate(ctx context.Context, org string, body k0rdent.ProjectCreateRequest, provesByID bool) (createAnswer, *k0rdent.Project) {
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
		if provesByID {
			return answer, nil
		}
		missing := answeredWithout(receipt.Answer.HTTP, "confirmed project ID and UID in the create's answer")
		return createAnswer{rejected: fmt.Errorf(
			"%w. Check whether project %q exists. If it belongs to this configuration, %s", missing, org+"/"+deref(body.Id), takeOverAdvice(answer.uid))}, nil
	}
	return answer, &receipt.Project
}

func (r *projectResource) refuseExisting(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config, diags *diag.Diagnostics) (seen seenCreate) {
	id, knownID := knownPlanString(ctx, plan, "id")
	org, knownOrg := knownPlanString(ctx, plan, nameOrganizationID)
	if !knownID || !knownOrg || r.meta == nil || r.meta.Client == nil {
		return seen
	}
	got, _, _, err := r.reader(org, id)(ctx)
	if err != nil || got == nil || goingAway(stateString(got.Status)) {
		return seen
	}
	region, _ := knownPlanString(ctx, plan, nameRegion)
	derived := matchesDerivedPlanID(ctx, config, clusterTarget{region: region, project: org}, projectResourceSuffix, id)
	live := namedCreateLookup(projectIdentity(*got))
	live.found, live.state, live.object = true, stateString(got.Status), got
	key, known := plannedKey(ctx, config, id, derived, false, diags)
	seen = seenCreate{key: key, undecided: !known, live: live, importID: org + "/" + id}
	if known {
		foundObject{kind: nameProject, key: key, live: live, importID: seen.importID,
			takes: "Apply adopts the project and updates its display name and description."}.warn(diags)
	} else if !diags.HasError() {
		foundObject{kind: nameProject, key: key, live: live}.warnUndecided(diags)
	}
	return seen
}
