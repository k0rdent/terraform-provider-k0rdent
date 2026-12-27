package provider

import (
	"context"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/network"
)

type networkOwnership struct {
	prior    networkModel
	held     bool
	observed networkModel
}

func (r *networkResource) patchNetworkMetadata(ctx context.Context, target clusterTarget, ownership networkOwnership,
	md metadataFields, diags *diag.Diagnostics) (*network.Network, *http.Response) {
	id := ownership.prior.ID.ValueString()
	if !r.keepNetworkOwnershipTags(ctx, target, ownership, &md, diags) {
		return nil, nil
	}
	updated, httpResp, respBody, err := sdkResult(managedWrite(ctx, func(ctx context.Context) (behavior.Result[network.Network], error) {
		return r.meta.networkScope().Client.UpdateNetwork(ctx, target.region, target.project, id,
			k0rdent.NetworkUpdateRequest{DisplayName: md.DisplayName, Description: md.Description, Tags: md.Tags})
	}))
	if updated == nil {
		addAPIError(diags, "update the network", httpResp, respBody, err)
	}
	return updated, httpResp
}

// The PATCH leaves a failed network failed, so only a new failure is waited on.
func networkMetadataKeptFailure(prior networkModel, updated *network.Network) bool {
	answer, err := knownNetwork(*updated)
	return err == nil && answer.State == string(k0rdent.NetworkEVPNStateFailed) &&
		prior.State.ValueString() == string(k0rdent.NetworkEVPNStateFailed)
}

// A tag PATCH replaces the map, so retain the provider's tags in the update.
func (r *networkResource) keepNetworkOwnershipTags(ctx context.Context, target clusterTarget, ownership networkOwnership,
	md *metadataFields, diags *diag.Diagnostics) bool {
	id, held, observed := ownership.prior.ID.ValueString(), ownership.held, ownership.observed
	if md.Tags == nil {
		return true
	}
	if !held {
		view := readTagUpdateTarget(ctx, nameNetwork, id, r.reader(target, id), diags)
		if view == nil {
			return false
		}
		observed.createToken = createTokenOf(view.Tags)
		observed.receipt = ownershipReceipt(view.Tags)
	}
	md.Tags = keepCreateToken(md.Tags, observed.createToken)
	if observed.receipt != "" {
		md.Tags = withOwnershipReceipt(md.Tags, observed.receipt)
	}
	return true
}
