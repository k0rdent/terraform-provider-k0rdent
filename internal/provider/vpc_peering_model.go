package provider

import (
	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/vpcref"
)

const vpcPeeringKind = "VPC peering"

type vpcPeeringResource struct {
	resourceConfig
	scopedResource[vpcPeeringModel, k0rdent.VPCPeering]

	defaults *providerDefaults
}

type vpcPeeringModel struct {
	UID        types.String `tfsdk:"uid"`
	settlement createSettlement
	peeringReadFields

	ID              types.String   `tfsdk:"id"`
	CreateToken     types.String   `tfsdk:"create_token"`
	Region          types.String   `tfsdk:"region"`
	Project         types.String   `tfsdk:"project"`
	VPC             types.String   `tfsdk:"vpc"`
	LocalVPC        types.String   `tfsdk:"local_vpc"`
	DisplayName     types.String   `tfsdk:"display_name"`
	Description     types.String   `tfsdk:"description"`
	Tags            types.Map      `tfsdk:"tags"`
	TagsAll         types.Map      `tfsdk:"tags_all"`
	Timeouts        timeouts.Value `tfsdk:"timeouts"`
	OnCreateTimeout types.String   `tfsdk:"on_create_timeout"`

	stateMessage string
}

type peeringReadFields struct {
	RemoteVPC types.String `tfsdk:"remote_vpc"`
	State     types.String `tfsdk:"state"`
	SelfLink  types.String `tfsdk:"self_link"`
}

func sameRemoteVPC(target clusterTarget, a, b string) bool {
	return vpcref.SameReference(target.region, target.project, a, b)
}
