package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func (r *networkResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	set, unknown := fabricBlocksIn(ctx, req.Config.GetAttribute, &resp.Diagnostics)
	switch {
	case resp.Diagnostics.HasError(), len(set) == 1, unknown && len(set) < 2:
		return
	case len(set) == 0:
		resp.Diagnostics.AddError(
			"A network needs a fabric",
			"Set exactly one of `evpn`, `infiniband` or `nvlink`. The one you set decides the "+
				"network's `type`, which is why there is no `type` to write.",
		)
	default:
		names := make([]string, len(set))
		for i, f := range set {
			names[i] = f.block
		}
		detail := fmt.Sprintf("`%s` are all set. Choose one fabric for this network.", joinWithAnd(names))
		for _, name := range names {
			resp.Diagnostics.AddAttributeError(path.Root(name), "A network has one fabric, not several", detail)
		}
	}
}

type networkFabric struct{ block, kind string }

var networkFabrics = []networkFabric{
	{nameEVPNFabric, string(k0rdent.NetworkEVPNTypeEvpn)},
	{nameInfiniBandFabric, string(k0rdent.NetworkInfiniBandTypeInfiniband)},
	{nameNVLinkFabric, string(k0rdent.NetworkNVLinkTypeNvlink)},
}

func fabricBlocksIn(ctx context.Context, read func(context.Context, path.Path, any) diag.Diagnostics, diags *diag.Diagnostics) (set []networkFabric, unknown bool) {
	for _, f := range networkFabrics {
		var block types.Object
		diags.Append(read(ctx, path.Root(f.block), &block)...)
		switch {
		case diags.HasError():
			return nil, false
		case block.IsUnknown():
			unknown = true
		case !block.IsNull():
			set = append(set, f)
		}
	}
	return set, unknown
}

func (r *networkResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	defer r.names().plan(ctx, req, resp, seenCreate{})
	defer r.meta.guardAdoptionPlan(ctx, req, resp)
	defer guardPlan(ctx, r, networkTenantState, req, resp)
	modifyScopePlan(ctx, r.meta, req, resp)
	_, derived := planScopedDerivedCreateID(ctx, req, resp, r.meta, networkResourceSuffix)
	planOneAddress(ctx, req, resp, r.meta, projectScoped(networkResourceSuffix))
	planExplicitID(ctx, req, resp, r.meta, networkResourceSuffix)
	planTagsAllOwned(ctx, r.meta, nameNetwork, nameClusterID, "", req, resp)
	refusePlatformOwned(ctx, nameClusterID, "", []string{nameDisplayName, nameDescription, "tags"}, req, resp)
	kind := ownedKind{
		kind: nameNetwork, resourceName: ResourceName(networkResourceSuffix), attribute: nameClusterID, configuredToken: true,
		derivedID: derived,
		matchingTokenAdvice: "Apply adopts the network if the create token still matches and updates its display name, description and tags. " +
			"Apply refuses changes to `evpn`, `infiniband` or `nvlink` that require replacement before making any updates.",
	}
	refuseOwnedCreate(ctx, r.meta, kind, func(ctx context.Context, target clusterTarget, id string) ownedCreate {
		view, _, _, err := r.reader(target, id)(ctx)
		if err != nil || view == nil {
			return ownedCreate{}
		}
		found := ownedCreate{
			found: true, importID: scopedImportID(target)(id), state: view.State,
			token: view.createProof(createKey{id: id, durableToken: true}, id),
		}
		if stateString(view.ClusterID) != "" {
			found.owner, found.platformOwned = *view.ClusterID, true
		}
		return found
	}, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}

	if req.State.Raw.IsNull() && !resp.Plan.Raw.IsNull() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameClusterID), types.StringNull())...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("vpc"), types.StringNull())...)
	}

	planNetworkResume(ctx, req, resp)
	planSettledState(ctx, networkStates.settle, req, resp)
}

func planNetworkResume(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	keep := knownNetworkFabric(ctx, req, resp)
	if req.State.Raw.IsNull() || resp.Plan.Raw.IsNull() || len(resp.RequiresReplace) != 0 ||
		(priorState(ctx, req.State) != creatingState && !createUnsettled(ctx, req.Private)) {
		planResumeWithLink(ctx, req, resp, keep...)
		return
	}
	if _, owned := platformOwner(ctx, nameClusterID, "", req.State); owned {
		planResumeWithLink(ctx, req, resp, keep...)
		return
	}

	keep, known := resumeTagFields(ctx, req, resp, keep...)
	if !known {
		// Unresolved defaults can turn the wait into an edit.
		planResume(ctx, req, resp, keep...)
		return
	}
	planResumeWithLink(ctx, req, resp, keep...)
}

// A network keeps its fabric type for its lifetime. A replacement can
// select a different fabric, so only keep a type the platform confirmed.
func knownNetworkFabric(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) []string {
	if req.State.Raw.IsNull() || resp.Plan.Raw.IsNull() {
		return nil
	}
	set, unknown := fabricBlocksIn(ctx, resp.Plan.GetAttribute, &resp.Diagnostics)
	if unknown || len(set) != 1 {
		return nil
	}
	var prior types.String
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("type"), &prior)...)
	if prior.ValueString() == set[0].kind {
		return []string{"type"}
	}
	return nil
}
