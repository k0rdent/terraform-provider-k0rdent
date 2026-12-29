package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/network"
)

type subnetResource struct {
	resourceConfig
	scopedResource[subnetModel, network.Subnet]
}

type subnetModel struct {
	UID             types.String `tfsdk:"uid"`
	settlement      createSettlement
	ID              types.String   `tfsdk:"id"`
	CreateToken     types.String   `tfsdk:"create_token"`
	AdoptUID        types.String   `tfsdk:"adopt_uid"`
	Region          types.String   `tfsdk:"region"`
	Project         types.String   `tfsdk:"project"`
	Network         types.String   `tfsdk:"network"`
	AddressPool     types.String   `tfsdk:"address_pool"`
	PrefixLength    types.Int64    `tfsdk:"prefix_length"`
	AllocateGateway types.Bool     `tfsdk:"allocate_gateway"`
	ExcludeRanges   types.List     `tfsdk:"exclude_ranges"`
	DisplayName     types.String   `tfsdk:"display_name"`
	Description     types.String   `tfsdk:"description"`
	CIDR            types.String   `tfsdk:"cidr"`
	Gateway         types.String   `tfsdk:"gateway"`
	IPVersion       types.String   `tfsdk:"ip_version"`
	State           types.String   `tfsdk:"state"`
	SelfLink        types.String   `tfsdk:"self_link"`
	ClusterID       types.String   `tfsdk:"cluster_id"`
	Timeouts        timeouts.Value `tfsdk:"timeouts"`
	OnCreateTimeout types.String   `tfsdk:"on_create_timeout"`
	AllowReplace    types.Bool     `tfsdk:"allow_replace"`
}

func (m subnetModel) scoped() scopedFields {
	return scopedFields{m.Region, m.Project, m.ID.ValueString(), m.UID.ValueString(), m.State, m.Timeouts, m.settlement}
}

var subnetStates = stateKind[network.Subnet]{
	name:     nameSubnet,
	resource: subnetResourceSuffix,
	uid:      func(n network.Subnet) string { return uidOf(n.Uid) },
	deleting: string(k0rdent.SubnetStateDeleting),
	busy:     []string{string(k0rdent.SubnetStateCreating)},
	state: func(n network.Subnet) (string, bool) {
		state := stateString(n.State)
		return state, state != ""
	},
	detail: func(n network.Subnet) string {
		return stateDetail(n.StateMessage, reasonString(n.StateReason))
	},
	reason: func(n network.Subnet) string { return reasonString(n.StateReason) },
	settle: networkSettleTable(
		k0rdent.SubnetStateActive, k0rdent.SubnetStateCreating,
		k0rdent.SubnetStateDeleting, k0rdent.SubnetStateFailed,
	),
	delete: networkDeleteTable(
		failsTerminally, k0rdent.SubnetStateActive, k0rdent.SubnetStateCreating,
		k0rdent.SubnetStateDeleting, k0rdent.SubnetStateFailed,
	),
}

func subnetState(ctx context.Context, s network.Subnet, networkID string, prior subnetModel) (subnetModel, diag.Diagnostics) {
	var diags diag.Diagnostics
	observed := subnetSummary(s)
	out := subnetModel{
		ID:              observed.ID,
		CreateToken:     types.StringNull(),
		Region:          prior.Region,
		Project:         prior.Project,
		Timeouts:        prior.Timeouts,
		OnCreateTimeout: prior.OnCreateTimeout,
		AdoptUID:        prior.AdoptUID,
		Network:         types.StringValue(networkID),
		PrefixLength:    observed.PrefixLength,
		AllocateGateway: prior.AllocateGateway,
		DisplayName:     answeredString(s.DisplayName, prior.DisplayName),
		Description:     answeredString(s.Description, prior.Description),
		CIDR:            observed.CIDR,
		Gateway:         observed.Gateway,
		IPVersion:       enumOrNull(s.IpVersion),
		State:           observed.State,
		SelfLink:        observed.SelfLink,
		ClusterID:       observed.ClusterID,
	}

	if prior.AllocateGateway.IsNull() || prior.AllocateGateway.IsUnknown() {
		out.AllocateGateway = types.BoolNull()
		if observed.Gateway.ValueString() != "" {
			out.AllocateGateway = types.BoolValue(true)
		}
	}

	// A cluster-provisioned subnet reads back with no `addressPool`.
	out.AddressPool = keepConfigured(prior.AddressPool, s.AddressPool)

	ranges, d := stringListOrNull(ctx, presentList(s.ExcludeRanges))
	diags.Append(d...)
	out.ExcludeRanges = ranges
	if !prior.ExcludeRanges.IsNull() && !prior.ExcludeRanges.IsUnknown() {
		out.ExcludeRanges = prior.ExcludeRanges
	}

	return out, diags
}
