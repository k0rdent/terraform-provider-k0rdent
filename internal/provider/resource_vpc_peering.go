package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/peering"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/vpcref"
)

var (
	_ resource.Resource                 = (*vpcPeeringResource)(nil)
	_ resource.ResourceWithConfigure    = (*vpcPeeringResource)(nil)
	_ resource.ResourceWithImportState  = (*vpcPeeringResource)(nil)
	_ resource.ResourceWithIdentity     = (*vpcPeeringResource)(nil)
	_ resource.ResourceWithModifyPlan   = (*vpcPeeringResource)(nil)
	_ resource.ResourceWithUpgradeState = (*vpcPeeringResource)(nil)
)

func vpcPeeringResourceWith(defaults *providerDefaults) func() resource.Resource {
	return func() resource.Resource {
		r := &vpcPeeringResource{defaults: defaults}
		r.kind = r.ops
		return r
	}
}

func (r *vpcPeeringResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	replaceString := []planmodifier.String{stringplanmodifier.RequiresReplace()}

	resp.Schema = scopedCreateDeleteSchema(ctx, stateHistories[vpcPeeringResourceSuffix].version(),
		"One side of a peering between two VPCs in the same region.\n\n**Creating this does not connect "+
			"anything on its own.** The project that owns `remote_vpc` has to declare its own mirrored "+
			"peering pointing back, and until it does the peering is half-open. That is a normal state, not "+
			"an error, and this side's `state` can't show it. After create, the provider lists the peerings "+
			"on `remote_vpc`. It warns if it can't find an `active` peering pointing back. It reads only a "+
			"`remote_vpc` in this peering's own region and project. For one anywhere else, or one whose "+
			"read is refused, the warning says so and the far side has to be confirmed out of band.\n\n**A "+
			"peering outlives the VPC it points at.** If the remote VPC's owning cluster is deleted, this "+
			"object survives, still `active`, naming a VPC that is gone, carrying no traffic. The platform "+
			"will not remove it on the strength of another project's delete. Destroying it, or destroying "+
			"the owner of the local VPC, is what clears it.\n\nA cluster or instance group can take `vpc` or "+
			"`remote_vpc` with it during destroy. If the plan sees the owner deleting or failed after "+
			"teardown, it warns for each peering it would create on that VPC. If the VPC is still gone when "+
			"the apply runs, the apply fails with an error naming the VPC. Running `terraform destroy` "+
			"finishes the teardown.\n\nRequires `region` and `project` on the provider.",
		"Peering name, unique within the project. Set it, or set `create_token` and the provider derives it. "+
			"The same token and scope derive the same ID on a retry under the same `vpc`.",
		map[string]schema.Attribute{
			onCreateTimeoutAttribute: onCreateTimeoutSchemaAttributeFor("VPC peering"),
			adoptUIDAttribute:        adoptUIDSchemaAttribute(vpcPeeringKind, true),
			createTokenAttribute:     durableCreateTokenAttribute(vpcPeeringKind),
			"vpc": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Id of the local VPC this peering is declared under. Find it " +
					"with the `" + ResourceName(vpcsDataSourceSuffix) + "` data source: a VPC is " +
					"created with a cluster or instance group, never on its own.",
				PlanModifiers: replaceString,
				Validators:    []validator.String{urlSafeIdentifier},
			},
			nameRemoteVPC: schema.StringAttribute{
				Required: true,
				MarkdownDescription: "The counterpart VPC: its id, for one in this peering's own region and project, or its " +
					"`self_link`, for one anywhere else.\n\nName a VPC in the same project by id, through the `vpc` " +
					"attribute of the cluster or instance group that brought it. That stays known while the owner " +
					"changes, so renaming it replaces no peering. A `self_link` read from the `" +
					ResourceName(vpcDataSourceSuffix) +
					"` data source does not: If the VPC owner has a pending change, Terraform reads the data source " +
					"at apply. An unknown VPC ID at plan time forces replacement of the peering. The provider sends " +
					"an id as the URI the API takes, built from the contract's path for a VPC. An ID, `self_link`, " +
					"path or absolute URL can identify the same VPC. A create refuses an absolute URL on another host than the provider's `endpoint`. Switching between them plans an update in " +
					"place. Apply only reads the peering back.\n\nIt must be an `active` VPC in the same region, and " +
					"not the local one. It may be in a project you have no permission on, because declaring this " +
					"side is not by itself enough to establish the peering.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplaceIf(remoteVPCRequiresReplace,
					"Replaces the peering unless the new value names the same VPC.",
					"Replaces the peering unless the new value names the same VPC.")},
				Validators: []validator.String{remoteVPCReference},
			},
			nameDisplayName: metadataStringAttribute("Human-friendly name. The API has no update for a peering, so even this can't change in place.", replaceString...),
			nameDescription: metadataStringAttribute(descFreeForm, replaceString...),
			"tags": schema.MapAttribute{
				Optional:    true,
				ElementType: types.StringType,
				MarkdownDescription: "User-defined labels, settable only at creation. Terraform owns the whole map. " +
					"If a tag is set another way, the next apply replaces the peering to remove it.",
				PlanModifiers: []planmodifier.Map{replaceTagsIfTheyChange(r.defaults)},
				Validators:    tagValidators(),
			},
			tagsAllAttribute: tagsAllSchemaAttribute(" The API sets VPC peering tags only at creation. A change to `" +
				defaultTagsAttribute +
				"` reaches new peerings. The plan warns that existing peerings keep their tags."),

			nameLocalVPC: computedStringUseStateForUnknown("URI of the local VPC, as the platform resolved it from `vpc`. " +
				"Always in this resource's own project."),
			nameState: computedResourceString("Lifecycle state **of this side only**. `active` means this " +
				"declaration is applied on the fabric. It says nothing about whether the " +
				"counterpart has been declared or whether traffic flows."),
			"uid":        uidAttribute(vpcPeeringStates.name),
			nameSelfLink: computedStringUseStateForUnknown("Platform-defined reference to this peering."),
		})
	describeReplacement(&resp.Schema, "peering", &resp.Diagnostics)
}

func (r *vpcPeeringResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	defer settleRow(ctx, r.meta, req, resp)
	modifyScopePlan(ctx, r.meta, req, resp)
	_, derived := planScopedID(ctx, req, resp, r.meta, nestedUnder("vpc", vpcPeeringResourceSuffix))
	warnHeldVPCWrite(ctx, r.meta, req, resp, localVPC, remoteVPC)
	planTagsAllAtCreation(ctx, r.meta, vpcPeeringKind, req, resp)
	r.planRemoteVPCHost(ctx, req, resp)
	names := r.names()
	names.unmet = r.planRemoteVPCCheck(&resp.Diagnostics)
	names.plan(ctx, req, resp, r.planCreateConflict(ctx, req, resp, derived))
	if resp.Diagnostics.HasError() {
		return
	}
	planResume(ctx, req, resp)
	planSettledState(ctx, vpcPeeringStates.settle, req, resp)
	planStillFailed(ctx, vpcPeeringKind, "", req, resp)
}

// The platform assigns the VPC ID. Even a literal ID may depend on an
// owner being created in this scope, and the RPC omits depends_on edges.
func notePendingVPCOwner(ctx context.Context, meta *Meta, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if meta == nil || !req.State.Raw.IsNull() || resp.Plan.Raw.IsNull() {
		return
	}
	if target, _, ok := plannedTargetWithUnknownID(ctx, meta, resp.Plan, true); ok {
		meta.caches.pendingVPCOwners.Store(target, struct{}{})
	}
}

func (r *vpcPeeringResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	r.ops().runCreate(ctx, req, resp, r.createScoped)
}

// createPlace lists peerings to the same remote VPC. A peering to a different
// VPC can't duplicate the requested connection.
func (r *vpcPeeringResource) createPlace(target clusterTarget, plan vpcPeeringModel) scopedCreateTarget {
	vpc, remote := plan.VPC.ValueString(), plan.RemoteVPC.ValueString()
	return scopedCreateTarget{
		target: target, resourceType: vpcPeeringResourceSuffix, tagged: true, meta: r.meta, kind: vpcPeeringKind,
		parent: vpc + "/" + remote,
		list: leftoversIn(func(ctx context.Context, _ *diag.Diagnostics) ([]k0rdent.VPCPeering, bool) {
			rows, err := readVPCPeerings(ctx, r.meta, target, vpc)
			return rows, err == nil
		}, func(p k0rdent.VPCPeering) leftover {
			if !sameRemoteVPC(target, remote, deref(p.RemoteVpc)) {
				return leftover{}
			}
			return leftover{id: deref(p.Id), uid: uidOf(p.Uid), token: createTokenOf(p.Tags), state: stateString(p.State)}
		}),
	}
}

func (r *vpcPeeringResource) createScoped(ctx context.Context, target clusterTarget, plan vpcPeeringModel, req resource.CreateRequest, resp *resource.CreateResponse) {
	md, diags := plan.metadata().create(ctx)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	if r.refuseRemoteVPCHost(plan.RemoteVPC.ValueString(), &resp.Diagnostics) {
		return
	}
	place := r.createPlace(target, plan)
	key, ok := scopedCreateKey(ctx, req.Config, plan.ID, place, &resp.Diagnostics)
	if !ok {
		return
	}

	if r.refuseMissingRemoteVPC(ctx, target, plan.RemoteVPC.ValueString(), &resp.Diagnostics) {
		return
	}

	vpc := plan.VPC.ValueString()
	remote := remoteVPCURI(target, plan.RemoteVPC.ValueString())
	body := k0rdent.VPCPeeringCreateRequest{
		Id:          &key.id,
		RemoteVpc:   remote,
		DisplayName: md.DisplayName,
		Description: md.Description,
		Tags:        key.tagged(md.Tags),
	}
	importID := nestedScopedImportID(target, vpc)
	held := &heldAnswer[k0rdent.VPCPeering]{}
	create := vpcPeeringStates.newCreate(operationCreateVPCPeering, key, importID)
	create.retryWait = r.meta.Wait
	create.place = place
	create.waitDeleting = func(ctx context.Context, id string) error {
		return vpcPeeringStates.awaitNameFree(ctx, r.meta.Wait, vpcPeeringReader(r.meta, target, vpc, id))
	}
	create.send = func(ctx context.Context) createAnswer {
		receipt, err := managedWrite(ctx, func(ctx context.Context) (peering.CreateReceipt, error) {
			return r.meta.peeringScope().Client.CreateVPCPeering(ctx, target.region, target.project, vpc, body)
		})
		if conflict, mismatch := errors.AsType[*peering.CreateIdentityError](err); mismatch {
			return createAnswer{rejected: conflict}
		}
		response, raw, err := sdkHTTPResult(receipt.Answer, err)
		var answered k0rdent.VPCPeering
		if err == nil && uidOf(receipt.UID) != "" && json.Unmarshal(raw, &answered) == nil {
			held.answeredWith(&answered, uidOf(receipt.UID), nil)
		}
		return createAnswer{id: receipt.ID, uid: uidOf(receipt.UID), resp: response, body: raw, err: err}
	}
	create.lookup = func(ctx context.Context, id string) createLookup {
		return held.lookup(ctx, vpcPeeringReader(r.meta, target, vpc, id), func(found *k0rdent.VPCPeering) createLookup {
			return createLookup{token: createTokenOf(found.Tags), uid: uidOf(found.Uid), state: stateString(found.State)}
		})
	}
	create.conflictAdvice = func(ctx context.Context, diags *diag.Diagnostics) {
		found := findVPCPeeringConflict(ctx, r.meta, target, vpcPeeringQuery{vpc: vpc, id: key.id, remote: plan.RemoteVPC.ValueString(), remoteKnown: true}, replacedPeering{})
		if found.advise != nil {
			found.advise(diags, key, found, true)
		}
	}
	create.busy = newBusyRetry(create.operation, r.meta.Wait, r.dependencies(target, vpc, remote)...)
	create.refused = func(diags *diag.Diagnostics, resp *http.Response, body []byte) bool {
		const what = "create the VPC peering"
		refusal := apiErrorOf(resp, body)
		return localVPC.addMissingVPCError(diags, what, target, refusal, vpc) ||
			remoteVPC.addMissingVPCError(diags, what, target, refusal, remote)
	}
	finish := nestedCreateFinish(target, plan, "vpc", vpc, func(ctx context.Context, target clusterTarget, vpc, id string) error {
		return r.waitForSettled(ctx, target, vpc, id, held)
	}, r.read)
	finish.waitSummary = "This side of the VPC peering did not become active"
	finish.keepOnTimeout = keepsOnTimeout(plan.OnCreateTimeout)
	finish.held = heldCreateOf(held, vpcPeeringStates, func(_ context.Context, got k0rdent.VPCPeering) (vpcPeeringModel, diag.Diagnostics) {
		out, diags := r.projectVPCPeering(target, got, vpc, plan)
		out.settlement = observedSettlement(vpcPeeringStates, got)
		return out, diags
	})
	finish.claimWait = func(ctx context.Context, made createdAs) error {
		return r.awaitPeering(ctx, held.through(claimedVPCPeering(r.meta, target, vpc, made, key)))
	}
	finish.claimed = func(ctx context.Context, made createdAs) (vpcPeeringModel, diag.Diagnostics, diag.Diagnostics) {
		return r.readClaimedPeering(ctx, target, plan, claimedVPCPeering(r.meta, target, vpc, made, key))
	}
	created, ok := finish.run(ctx, create, createRecordingOf(r.meta, req, resp))
	local := vpcref.Reference{Region: target.region, Project: target.project, ID: vpc}
	if peering.RemoteVPCConflicts(local, remote, optionalString(created.RemoteVPC)) {
		resp.Diagnostics.AddError("The new VPC peering points to another remote VPC",
			"The final read returned a different remote VPC from the one requested. Check the peering before retrying.")
		return
	}
	if ok {
		r.counterpart(ctx, &resp.Diagnostics, target, vpc, created.ID.ValueString(), remote)
	}
}

func (r *vpcPeeringResource) counterpart(ctx context.Context, diags *diag.Diagnostics, target clusterTarget, vpc, id, remote string) {
	const halfOpen = "This peering carries traffic only once the other side is declared"
	warn := func(detail string) { diags.AddWarning(halfOpen, redactDiagnosticText(detail)) }
	unchecked := func(why string) {
		warn(fmt.Sprintf("%q is now declared on %q. Traffic flows only when the "+
			"project owning %q creates its own mirrored peering pointing back at this VPC. %s, so "+
			"confirm it out of band: a half-open peering stays `active` and reports no error.",
			id, vpc, remote, why))
	}

	peerVPC, ok := vpcref.ParseReference(remote)
	if !ok {
		unchecked(fmt.Sprintf("%q isn't a VPC's self_link, so its peerings couldn't be listed", remote))
		return
	}
	if !peerVPC.InScope(target.region, target.project) {
		unchecked(fmt.Sprintf("That VPC is in project %q of region %q, outside the region and project "+
			"this peering is in, which is all the provider reads, so its peerings weren't listed", peerVPC.Project, peerVPC.Region))
		return
	}
	listed, err := readVPCPeerings(ctx, r.meta, target, peerVPC.ID)
	if err != nil {
		unchecked(fmt.Sprintf("Listing that VPC's peerings to check failed (%s)",
			strings.TrimSuffix(strings.TrimSpace(err.Error()), ".")))
		return
	}

	local := vpcref.Reference{Region: target.region, Project: target.project, ID: vpc}
	mirror, found := peering.FindMirror(listed, local.MatchesLink)
	if mirror.Active() {
		return
	}
	if found {
		warn(fmt.Sprintf("%q is now declared on %q, and %q has its mirror, %q, which reads `%s`. "+
			"Traffic flows once both sides are `active`.",
			id, vpc, remote, mirror.ID, mirror.State))
		return
	}
	warn(fmt.Sprintf("%q is now declared on %q, and %q lists no peering pointing "+
		"back at it, so no traffic flows yet. Declare the mirrored peering on that VPC, with `remote_vpc` "+
		"naming this one: a half-open peering stays `active` and reports no error.", id, vpc, remote))
}

func (r *vpcPeeringResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	resp.Diagnostics.Append(peeringPlannedFromStateKey.clear(ctx, resp.Private)...)
	state, kept := r.ops().Read(ctx, req, resp)
	if kept {
		warnPeeringFailure(&resp.Diagnostics, state.ID.ValueString(), state.VPC.ValueString(), state.State, state.stateMessage)
	}
}

func warnPeeringFailure(diags *diag.Diagnostics, id, vpc string, state types.String, message string) {
	if state.ValueString() != string(k0rdent.VPCPeeringStateFailed) {
		return
	}
	detail := fmt.Sprintf("The platform reports VPC peering %q on VPC %q as failed.", id, vpc)
	if message != "" {
		detail += " " + message
	}
	diags.AddWarning("VPC peering reported failed", redactDiagnosticText(detail+" Check the peering and its counterpart on the platform."))
}

func (r *vpcPeeringResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	defer preservePlannedValues(ctx, req.Plan, &resp.State, &resp.Diagnostics)
	defer recordUpdatedOwnership(ctx, resp)
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	resp.Diagnostics.Append(peeringPlannedFromStateKey.clear(ctx, resp.Private)...)
	if onlyLocalWhileDeleting(ctx, req) {
		return
	}
	r.ops().updateWithoutWrite(ctx, req, resp,
		"The VPC peering did not finish provisioning", "The VPC peering did not settle")
}

func (r *vpcPeeringResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	r.ops().Delete(ctx, req, resp, func(t clusterTarget, at vpcPeeringModel) (string, error) {
		return deleteRequestPath(k0rdent.NewDeleteVPCPeeringRequest(deleteRequestOrigin(r.meta.Endpoint), t.region, t.project, at.VPC.ValueString(), at.ID.ValueString()))
	}, scopedDelete(func(ctx context.Context, t clusterTarget, at vpcPeeringModel) (behavior.Response, error) {
		return managedDelete(ctx, func(ctx context.Context) (behavior.Response, error) {
			return r.meta.peeringScope().Client.DeleteVPCPeering(ctx, t.region, t.project, at.VPC.ValueString(), at.ID.ValueString())
		})
	}))
}

func (r *vpcPeeringResource) ops() scopedOps[vpcPeeringModel, k0rdent.VPCPeering] {
	return scopedOps[vpcPeeringModel, k0rdent.VPCPeering]{
		meta: r.meta, states: vpcPeeringStates, provisioning: "this side of the peering to be applied", parent: "vpc", example: "vpc-training/to-inference", addressed: r.names().addressedKind, stops: r.names().stops,
		reader: func(t clusterTarget, at vpcPeeringModel) stateRead[k0rdent.VPCPeering] {
			return vpcPeeringReader(r.meta, t, at.VPC.ValueString(), at.ID.ValueString())
		},
		read: func(ctx context.Context, t clusterTarget, at, prior vpcPeeringModel) (vpcPeeringModel, bool, diag.Diagnostics) {
			return r.read(ctx, t, at.VPC.ValueString(), at.ID.ValueString(), prior)
		},
		afterCreateRead: func(ctx context.Context, t clusterTarget, got vpcPeeringModel) diag.Diagnostics {
			var diags diag.Diagnostics
			r.counterpart(ctx, &diags, t, got.VPC.ValueString(), got.ID.ValueString(), got.RemoteVPC.ValueString())
			return diags
		},
	}
}

func (m vpcPeeringModel) scoped() scopedFields {
	return scopedFields{m.Region, m.Project, m.ID.ValueString(), m.UID.ValueString(), m.State, m.Timeouts, m.settlement}
}

func (r *vpcPeeringResource) read(ctx context.Context, target clusterTarget, vpc, id string, prior vpcPeeringModel) (vpcPeeringModel, bool, diag.Diagnostics) {
	got, diags := readObject(ctx, vpcPeeringKind, vpcPeeringReader(r.meta, target, vpc, id))
	if got == nil {
		return vpcPeeringModel{}, false, diags
	}
	out, d := r.projectVPCPeering(target, *got, vpc, prior)
	out.settlement = observedSettlement(vpcPeeringStates, *got)
	diags.Append(d...)
	return out, true, diags
}

func (r *vpcPeeringResource) projectVPCPeering(target clusterTarget, got k0rdent.VPCPeering, vpc string, prior vpcPeeringModel) (vpcPeeringModel, diag.Diagnostics) {
	out, diags := vpcPeeringStateFrom(got, vpc, prior, r.meta.defaultTags())
	if !prior.RemoteVPC.IsNull() && !prior.RemoteVPC.IsUnknown() && !out.RemoteVPC.IsNull() &&
		sameRemoteVPC(target, prior.RemoteVPC.ValueString(), out.RemoteVPC.ValueString()) {
		out.RemoteVPC = prior.RemoteVPC
	}
	return out, diags
}

func (r *vpcPeeringResource) dependencies(target clusterTarget, vpc, remote string) []dependency {
	deps := []dependency{vpcDependency(r.meta, target, vpc)}
	if peerVPC, ok := vpcref.ParseReference(remote); ok && peerVPC.InScope(target.region, target.project) && peerVPC.ID != vpc {
		deps = append(deps, vpcDependency(r.meta, target, peerVPC.ID))
	}
	return deps
}

func remoteVPCRequiresReplace(ctx context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
	if req.PlanValue.IsUnknown() || req.PlanValue.IsNull() || req.StateValue.IsNull() {
		resp.RequiresReplace = true
		return
	}
	var region, project types.String
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root(nameRegion), &region)...)
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root(nameProject), &project)...)
	if resp.Diagnostics.HasError() {
		return
	}
	target := clusterTarget{region: region.ValueString(), project: project.ValueString()}
	resp.RequiresReplace = !sameRemoteVPC(target, req.StateValue.ValueString(), req.PlanValue.ValueString())
}

var remoteVPCReference = stringCheck{
	described: "an id must be lower-case letters, digits and hyphens, starting with a letter and not " +
		"ending with a hyphen. An absolute URL is sent as a VPC path",
	check: func(raw string) (string, string) {
		if strings.Contains(raw, "/") {
			return "", ""
		}
		return urlSafeIdentifier.check(raw)
	},
}

func (r *vpcPeeringResource) waitForSettled(ctx context.Context, target clusterTarget, vpc, id string, held *heldAnswer[k0rdent.VPCPeering]) error {
	return r.awaitPeering(ctx, held.through(vpcPeeringReader(r.meta, target, vpc, id)))
}

func (r *vpcPeeringResource) awaitPeering(ctx context.Context, read stateRead[k0rdent.VPCPeering]) error {
	return vpcPeeringStates.awaitSettled(ctx, r.meta.Wait, "this side of the peering to be applied", read)
}

func claimedVPCPeering(meta *Meta, target clusterTarget, vpc string, made createdAs, key createKey) stateRead[k0rdent.VPCPeering] {
	return claimedCreateReader(vpcPeeringReader(meta, target, vpc, made.id), key, made, func(p *k0rdent.VPCPeering) (string, string, string) {
		return deref(p.Id), uidOf(p.Uid), createTokenOf(p.Tags)
	})
}

// keepsTags reports whether the peering can retain its tags without triggering
// replacement on the next plan. If a default tag differs from the live value,
// the plan must have seen the peering and left `tags_all` unknown.
func (r *vpcPeeringResource) keepsTags(plan, have vpcPeeringModel) bool {
	defaults := r.meta.defaultTags()
	return !tagsChangeReplaces(have.Tags, have.TagsAll, plan.Tags, defaults) ||
		plan.TagsAll.IsUnknown() && defaults.onlyTheyDiffer(stringElements(have.TagsAll), stringElements(plan.Tags))
}

// readClaimedPeering compares every setting a peering has, because the API
// can't update one. A changed default tag reaches new peerings only.
func (r *vpcPeeringResource) readClaimedPeering(ctx context.Context, target clusterTarget, plan vpcPeeringModel,
	read stateRead[k0rdent.VPCPeering]) (have vpcPeeringModel, differs, failed diag.Diagnostics) {
	got, failed := readObject(ctx, vpcPeeringKind, read)
	if failed.HasError() {
		return have, nil, failed
	}
	have, projected := r.projectVPCPeering(target, *got, plan.VPC.ValueString(), plan)
	have.settlement = observedSettlement(vpcPeeringStates, *got)
	failed.Append(projected...)
	refuseDifferentSettings(&differs, vpcPeeringKind, vpcPeeringFixedSettings(target, plan, *got, r.keepsTags(plan, have))...)
	return have, differs, failed
}

func vpcPeeringFixedSettings(target clusterTarget, plan vpcPeeringModel, got k0rdent.VPCPeering, keepsTags bool) []fixedSetting {
	return []fixedSetting{
		{path.Root(nameRemoteVPC), sameRemoteVPC(target, plan.RemoteVPC.ValueString(), deref(got.RemoteVpc))},
		{path.Root(nameDisplayName), sameAsConfigured(plan.DisplayName, got.DisplayName)},
		{path.Root(nameDescription), sameAsConfigured(plan.Description, got.Description)},
		{path.Root("tags"), keepsTags},
	}
}

func vpcPeeringReader(meta *Meta, target clusterTarget, vpc, id string) stateRead[k0rdent.VPCPeering] {
	local := vpcref.Reference{Region: target.region, Project: target.project, ID: vpc}
	return checkedRead(target, id, sdkHTTPReader(func(ctx context.Context) (*k0rdent.VPCPeering, behavior.Response, error) {
		return meta.peeringScope().Client.GetVPCPeering(ctx, local, id)
	}))
}

func (r *vpcPeeringResource) names() nameView {
	v := viewNames(nestedUnder("vpc", vpcPeeringResourceSuffix), r.meta, vpcPeeringStates, func(at plannedID) stateRead[k0rdent.VPCPeering] {
		return vpcPeeringReader(r.meta, at.target(), at.parent, at.id)
	}, func(_ plannedID, p *k0rdent.VPCPeering) createLookup {
		return createLookup{token: createTokenOf(p.Tags), uid: uidOf(p.Uid), state: stateString(p.State)}
	})
	v.tagged, v.blocked, v.unmet = true, r.sameDirection, r.missingRemoteVPC
	v.needs = func(ctx context.Context, plan tfsdk.Plan, _ tfsdk.Config, _ plannedID) string {
		return plannedString(ctx, plan, nameRemoteVPC)
	}
	v.parentCheck = &replacementParent{
		kind: "VPC",
		lookup: func(ctx context.Context, at plannedID) createLookup {
			return lookupCreate(ctx, vpcReader(r.meta, at.target(), at.parent), func(got *k0rdent.VPC) createLookup {
				return createLookup{state: stateString(got.State)}
			})
		},
		pendingOwner: r.pendingVPCOwner,
	}
	return comparing(v, vpcPeeringStates, comparison[k0rdent.VPCPeering]{r.refusesTakeover, peeringTakeoverSettings})
}

func (r *vpcPeeringResource) refusesTakeover(ctx context.Context, p *plannedCreate, at plannedID, got *k0rdent.VPCPeering) (ds diag.Diagnostics) {
	var failed diag.Diagnostics
	want := decodeModel[vpcPeeringModel](ctx, p.plan.Get, &failed)
	have, d := r.projectVPCPeering(at.target(), *got, at.parent, want)
	if failed.Append(d...); failed.HasError() {
		p.open = true
		return nil
	}
	if p.first && stateString(got.State) != failedState {
		// The create's own plan sees the peering and leaves `tags_all` unknown.
		want.TagsAll = types.MapUnknown(types.StringType)
	}
	settings := p.decided(ctx, vpcPeeringFixedSettings(at.target(), want, *got, r.keepsTags(want, have))...)
	if r.meta.defaultTags().unknown {
		p.open = true
		settings = slices.DeleteFunc(settings, func(s fixedSetting) bool { return s.at.Equal(path.Root("tags")) })
	}
	refuseDifferentSettings(&ds, vpcPeeringKind, settings...)
	return ds
}

func peeringTakeoverSettings(_ context.Context, _ plannedID, got *k0rdent.VPCPeering, _ bool) (any, error) {
	return []any{got.RemoteVpc, got.DisplayName, got.Description, got.Tags}, nil
}
