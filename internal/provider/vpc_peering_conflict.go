package provider

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

type replacedPeering struct {
	ImportID  string
	RemoteVPC string
}

func (p replacedPeering) matches(target clusterTarget, vpc, id, remote string) bool {
	if p.ImportID == "" || p.RemoteVPC == "" {
		return false
	}
	priorVPC, priorID, region, project, diags := nestedImportID(
		p.ImportID, ResourceName(vpcPeeringResourceSuffix), "vpc", "vpc-training/to-inference")
	if diags.HasError() || region != target.region || project != target.project {
		return false
	}
	return priorVPC == vpc && priorID == id && sameRemoteVPC(target, p.RemoteVPC, remote)
}

var peeringPlannedFromStateKey = privateKey[replacedPeering]{"peering_planned_from_state", "the replaced peering identity"}

func (r *vpcPeeringResource) planCreateConflict(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, derivedID string) seenCreate {
	if resp.Plan.Raw.IsNull() || resp.Diagnostics.HasError() {
		return seenCreate{}
	}
	if !req.State.Raw.IsNull() {
		r.recordPeeringBeingReplaced(ctx, req, resp)
		return seenCreate{}
	}
	replaced, _ := peeringPlannedFromStateKey.get(ctx, req.Private)
	resp.Diagnostics.Append(peeringPlannedFromStateKey.clear(ctx, resp.Private)...)
	if resp.Diagnostics.HasError() {
		return seenCreate{}
	}
	kind := ownedKind{
		kind: vpcPeeringKind, allowUnknownID: true, derivedID: derivedID, takes: takesOverUnchanged(vpcPeeringKind),
	}
	return warnOwnedCreate(ctx, r.meta, kind, func(ctx context.Context, target clusterTarget, id string) ownedCreate {
		var vpc types.String
		if resp.Plan.GetAttribute(ctx, path.Root("vpc"), &vpc).HasError() || vpc.IsUnknown() {
			return ownedCreate{}
		}
		remote, remoteKnown := knownPlanString(ctx, resp.Plan, nameRemoteVPC)
		if id == "" && !remoteKnown {
			return ownedCreate{}
		}
		found := findVPCPeeringConflict(ctx, r.meta, target, vpcPeeringQuery{vpc: vpc.ValueString(), id: id, remote: remote, remoteKnown: remoteKnown}, replaced)
		if remoteKnown && !found.found {
			r.checkRemoteVPC(ctx, target, remote, &resp.Diagnostics)
		}
		found.taken = func(*diag.Diagnostics) { r.planKeptTags(ctx, found.tags, resp) }
		return found
	}, req, resp)
}

// sameDirection finds a peering under another name that already connects the
// two VPCs. The platform allows one in each direction.
func (r *vpcPeeringResource) sameDirection(ctx context.Context, next, own plannedID, remote string) (createRefusal, error) {
	target := next.target()
	if why := r.meta.otherAPIHost(remote); !why.none() {
		return why, nil
	}
	listed, err := readVPCPeerings(ctx, r.meta, target, next.parent)
	if page, answered := errors.AsType[pageResponse](err); answered && isNotFound(page.resp, page.body) {
		return createRefusal{}, nil // A VPC that isn't there yet has no peerings.
	}
	for _, peer := range listed {
		at := next
		at.id = deref(peer.Id)
		if at == next || at == own || goingAway(stateString(peer.State)) || !sameRemoteVPC(target, remote, deref(peer.RemoteVpc)) {
			continue
		}
		direction := vpcPeeringDirection{localVPC: next.parent, remoteVPC: deref(peer.RemoteVpc)}
		return createRefusal{direction.summary(at.id), "The existing peering already connects these VPCs in this direction. " +
			"Restore this resource's previous peering settings and plan again."}, nil
	}
	return createRefusal{}, err
}

// planKeptTags leaves `tags_all` unknown when only the provider's default tags
// differ. This lets the takeover record the peering's actual tags. Recording
// the planned tags could cause refresh to misclassify a live tag as a resource
// tag and trigger replacement on the following plan.
func (r *vpcPeeringResource) planKeptTags(ctx context.Context, held map[string]string, resp *resource.ModifyPlanResponse) {
	var own, want types.Map
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root("tags"), &own)...)
	resp.Diagnostics.Append(resp.Plan.GetAttribute(ctx, path.Root(tagsAllAttribute), &want)...)
	if resp.Diagnostics.HasError() || want.IsUnknown() || maps.Equal(stringElements(want), held) ||
		!r.meta.defaultTags().onlyTheyDiffer(held, stringElements(own)) {
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(tagsAllAttribute), types.MapUnknown(types.StringType))...)
	resp.Diagnostics.AddAttributeWarning(path.Root(tagsAllAttribute), tagsKeptSummary(vpcPeeringKind),
		fmt.Sprintf("If this plan lists a create for it, apply takes the peering over with the tags it has, %s. The provider's `%s` "+
			"would give it %s. The API sets a peering's tags only when it's created. Once state holds the peering, "+
			shellCommands("terraform apply -replace='<address>'")+" recreates it with the new tags.",
			describeTags(types.MapValueMust(types.StringType, mapElements(held))), defaultTagsAttribute, describeTags(want)))
}

func (r *vpcPeeringResource) recordPeeringBeingReplaced(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	replaced := replacedPeering{}
	prior := decodeModel[vpcPeeringModel](ctx, req.State.Get, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	if target, ok := knownTarget(r.meta, prior.Region, prior.Project); ok {
		replaced = replacedPeering{
			ImportID:  nestedScopedImportID(target, prior.VPC.ValueString())(prior.ID.ValueString()),
			RemoteVPC: prior.RemoteVPC.ValueString(),
		}
	}
	resp.Diagnostics.Append(peeringPlannedFromStateKey.set(ctx, resp.Private, replaced)...)
}

type vpcPeeringDirection struct {
	localVPC, remoteVPC string
}

type vpcPeeringQuery struct {
	vpc, id, remote string
	remoteKnown     bool
}

func findVPCPeeringConflict(ctx context.Context, meta *Meta, target clusterTarget, query vpcPeeringQuery, replaced replacedPeering) ownedCreate {
	vpc, id, remote, remoteKnown := query.vpc, query.id, query.remote, query.remoteKnown
	listed, err := readVPCPeerings(ctx, meta, target, vpc)
	if err != nil {
		return ownedCreate{}
	}
	var idMatch ownedCreate
	for _, peer := range listed {
		existingID := deref(peer.Id)
		if replaced.matches(target, vpc, existingID, deref(peer.RemoteVpc)) {
			continue
		}
		sameID := id != "" && existingID == id
		sameDirection := remoteKnown && sameRemoteVPC(target, remote, deref(peer.RemoteVpc))
		if !sameID && !sameDirection {
			continue
		}
		found := ownedCreate{
			id: existingID, uid: uidOf(peer.Uid), found: true, importID: nestedScopedImportID(target, vpc)(existingID),
			token: createTokenOf(peer.Tags), state: stateString(peer.State), tags: tagAnswerOf(peer.Tags).tags, object: &peer,
		}
		if sameDirection {
			direction := vpcPeeringDirection{localVPC: vpc, remoteVPC: deref(peer.RemoteVpc)}
			found.advise = direction.advise
			return found
		}
		idMatch = found
	}
	return idMatch
}

func (d vpcPeeringDirection) summary(id string) string {
	return fmt.Sprintf("The VPC peering %q already declares %q to %q", id, d.localVPC, d.remoteVPC)
}

// onePeeringAdvice is for a direction that already has its only peering.
const onePeeringAdvice = "Only one address can manage this direction. Remove this resource if it's new, or give it back the settings that it had"

// recoveryAdvice says how to get to the peering that's there. otherToken is the
// create token it carries, if that isn't the configured one. occupied says that
// this address has another peering in the state.
func (d vpcPeeringDirection) recoveryAdvice(id, uid, otherToken string, occupied bool) string {
	taken := fmt.Sprintf("VPC %q already has peering %q to remote VPC %q. The API refuses another peering in "+
		"this direction under any `id`. ", d.localVPC, id, d.remoteVPC)
	if otherToken != "" {
		return taken + "It carries another create token. " + movedAdviceOr(vpcPeeringKind, occupied, onePeeringAdvice) + "\n\n" + otherTokenAdvice(id, uid, otherToken)
	}
	return taken + fmt.Sprintf("To manage it here, first put its `id` in the resource:\n\n    id = %q\n\n", id) +
		movedAdviceOr(vpcPeeringKind, occupied, onePeeringAdvice) + "\n\nIf no other address, configuration, or workspace manages it, take it over with this line too, and apply again:\n\n" + adoptLine(uid)
}

func (d vpcPeeringDirection) advise(diags *diag.Diagnostics, key createKey, found ownedCreate, asError bool) {
	otherToken := ""
	if key.contradicts(found.token) {
		otherToken = found.token
	}
	detail := fmt.Sprintf("This is about VPC peering %q. ", found.importID) + d.recoveryAdvice(found.id, found.uid, otherToken, key.from.needsStateRM(found.uid))
	if asError {
		diags.AddAttributeError(path.Root("id"), d.summary(found.id), redactDiagnosticText(detail))
		return
	}
	diags.AddAttributeWarning(path.Root("id"), d.summary(found.id), redactDiagnosticText(detail+"\n\n"+taintCaveat))
}

// checkRemoteVPC only warns, because the VPC can go away under an unchanged
// configuration, and `terraform destroy` makes this plan first. The apply
// refuses the create.
func (r *vpcPeeringResource) checkRemoteVPC(ctx context.Context, target clusterTarget, remote string, diags *diag.Diagnostics) {
	why, err := r.missingRemoteVPC(ctx, plannedID{region: target.region, project: target.project}, remote)
	if err != nil || why.none() {
		return
	}
	r.meta.caches.missingRemoteVPCs.Store(remoteVPCURI(target, remote), struct{}{})
	// A pending owner in this project can provide even a literal VPC ID.
	// Keep the apply-time check, when an explicit dependency has already run.
	if r.meta.pendingVPCOwner(ctx, target) {
		diags.AddAttributeWarning(path.Root(nameRemoteVPC), "This plan could not verify the remote VPC",
			fmt.Sprintf("VPC %q is absent at plan time. A cluster or instance group planned in this project may create it. "+
				"Check the literal ID, or reference the owner's `vpc` attribute so Terraform orders the creates.", remote))
		return
	}
	diags.AddAttributeWarning(path.Root(nameRemoteVPC), why.Summary,
		"The VPC must exist before the platform can create this peering. "+why.Detail)
}

// A planned owner might create this VPC, so warn conditionally for a
// replacement. The delete checks the exact VPC again at apply.
func (r *vpcPeeringResource) planRemoteVPCCheck(diags *diag.Diagnostics) func(context.Context, plannedID, string) (createRefusal, error) {
	return func(ctx context.Context, next plannedID, remote string) (createRefusal, error) {
		why, err := r.missingRemoteVPC(ctx, next, remote)
		if err != nil || why.none() || !r.meta.localPendingVPCOwner(next.target()) {
			return why, err
		}
		diags.AddAttributeWarning(path.Root(nameRemoteVPC), why.Summary,
			"If this VPC is still missing when the replacement is applied, the existing peering stays. "+why.Detail)
		return createRefusal{}, nil
	}
}

// missingRemoteVPC refuses a remote VPC in the peering's own project that isn't
// there. The provider can't read one in another project.
func (r *vpcPeeringResource) missingRemoteVPC(ctx context.Context, next plannedID, remote string) (createRefusal, error) {
	target := next.target()
	at, id, ok := remoteVPCTarget(target, remote)
	inScope := ok && at == target
	if !inScope || r.meta == nil || r.meta.Client == nil || vpcTeardownOf(r.meta).held(at, id) {
		return createRefusal{}, nil
	}
	return readMissingVPC(ctx, r.meta, at, id)
}

func readMissingVPC(ctx context.Context, meta *Meta, at clusterTarget, id string) (createRefusal, error) {
	_, resp, raw, err := vpcReader(meta, at, id)(ctx)
	switch {
	case err != nil:
		return createRefusal{}, err
	case statusOf(resp) >= http.StatusInternalServerError:
		return createRefusal{}, responseError(resp, raw)
	case !isNotFound(resp, raw):
		return createRefusal{}, nil
	}
	return createRefusal{"Remote VPC not found", fmt.Sprintf("VPC %q does not exist in project %q of region %q. If its owner's teardown started, "+
		"run `terraform destroy` to finish it. Otherwise correct `remote_vpc` or reference the owning cluster or "+
		"instance group's `vpc` attribute, then run `terraform apply`.", id, at.project, at.region)}, nil
}

// refuseMissingRemoteVPC reads the remote VPC again if this apply's own plan of
// the create didn't find it.
func (r *vpcPeeringResource) refuseMissingRemoteVPC(ctx context.Context, target clusterTarget, remote string, diags *diag.Diagnostics) bool {
	if _, missing := r.meta.caches.missingRemoteVPCs.Load(remoteVPCURI(target, remote)); !missing {
		return false
	}
	at, id, _ := remoteVPCTarget(target, remote)
	why, err := readMissingVPC(ctx, r.meta, at, id)
	if err != nil || why.none() {
		return false // The platform decides.
	}
	diags.AddAttributeError(path.Root(nameRemoteVPC), why.Summary, why.Detail)
	return true
}
