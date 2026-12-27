package provider

import (
	"context"
	"errors"
	"fmt"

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

func (r *vpcPeeringResource) planCreateConflict(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, derivedID string) {
	if resp.Plan.Raw.IsNull() || resp.Diagnostics.HasError() {
		return
	}
	if !req.State.Raw.IsNull() {
		r.recordPeeringBeingReplaced(ctx, req, resp)
		return
	}
	replaced, _ := peeringPlannedFromStateKey.get(ctx, req.Private)
	resp.Diagnostics.Append(peeringPlannedFromStateKey.clear(ctx, resp.Private)...)
	if resp.Diagnostics.HasError() {
		return
	}
	kind := ownedKind{
		kind: vpcPeeringKind, resourceName: ResourceName(vpcPeeringResourceSuffix), allowUnknownID: true,
		derivedID: derivedID, requireImport: true,
	}
	refuseOwnedCreate(ctx, r.meta, kind, func(ctx context.Context, target clusterTarget, id string) ownedCreate {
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
		return found
	}, req, resp)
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
			id: existingID, found: true, importID: nestedScopedImportID(target, vpc)(existingID),
		}
		if sameDirection {
			direction := vpcPeeringDirection{localVPC: vpc, remoteVPC: deref(peer.RemoteVpc)}
			found.advise = direction.adviseImport
			return found
		}
		idMatch = found
	}
	return idMatch
}

func (d vpcPeeringDirection) summary(id string) string {
	return fmt.Sprintf("The VPC peering %q already declares %q to %q", id, d.localVPC, d.remoteVPC)
}

func (d vpcPeeringDirection) recoveryAdvice(id, importID string) string {
	return fmt.Sprintf("VPC %q already has peering %q to remote VPC %q. The API refuses another peering in "+
		"this direction under any `id`. To manage it, set `id = %q`, or leave `id` out, then import it, %s:\n\n"+
		"    terraform import <address> %s",
		d.localVPC, id, d.remoteVPC, id, addressHint(ResourceName(vpcPeeringResourceSuffix)), importID)
}

func (d vpcPeeringDirection) adviseImport(diags *diag.Diagnostics, id, importID string, asError bool) {
	detail := d.recoveryAdvice(id, importID)
	if asError {
		diags.AddAttributeError(path.Root("id"), d.summary(id), redactDiagnosticText(detail))
		return
	}
	diags.AddAttributeWarning(path.Root("id"), d.summary(id), redactDiagnosticText(importRecoveryTaintCaveat+detail))
}

func (r *vpcPeeringResource) checkRemoteVPC(ctx context.Context, target clusterTarget, remote string, diags *diag.Diagnostics) {
	at, id, ok := remoteVPCTarget(target, remote)
	inScope := ok && at == target
	if !inScope || r.meta == nil || r.meta.Client == nil || vpcTeardownOf(r.meta).held(at, id) {
		return
	}
	if _, pending := r.meta.caches.pendingVPCOwners.Load(at); pending {
		return
	}
	_, resp, raw, err := vpcReader(r.meta, at, id)(ctx)
	if err == nil && isNotFound(resp, raw) {
		diags.AddAttributeError(path.Root(nameRemoteVPC), "Remote VPC not found",
			fmt.Sprintf("VPC %q does not exist in project %q of region %q. If its owner's teardown started, "+
				"run `terraform destroy` to finish it. Otherwise check the ID or reference the owning cluster or "+
				"instance group's vpc attribute.", id, at.project, at.region))
	}
}

// sameDirection finds a peering under another name that already connects the
// two VPCs. The platform allows one in each direction.
func (r *vpcPeeringResource) sameDirection(ctx context.Context, next, own plannedID, remote string) (createRefusal, error) {
	target := next.target()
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
		return createRefusal{direction.summary(at.id), direction.recoveryAdvice(at.id, nestedScopedImportID(target, next.parent)(at.id))}, nil
	}
	return createRefusal{}, err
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
	if _, pending := r.meta.caches.pendingVPCOwners.Load(at); pending {
		return createRefusal{}, nil
	}
	return readMissingVPC(ctx, r.meta, at, id)
}

func readMissingVPC(ctx context.Context, meta *Meta, at clusterTarget, id string) (createRefusal, error) {
	_, resp, raw, err := vpcReader(meta, at, id)(ctx)
	if err != nil || !isNotFound(resp, raw) {
		return createRefusal{}, err
	}
	return createRefusal{"Remote VPC not found", fmt.Sprintf("VPC %q does not exist in project %q of region %q. If its owner's teardown started, "+
		"run `terraform destroy` to finish it. Otherwise check the ID or reference the owning cluster or "+
		"instance group's vpc attribute.", id, at.project, at.region)}, nil
}
