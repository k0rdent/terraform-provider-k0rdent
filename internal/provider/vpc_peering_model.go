package provider

import (
	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/diag"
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
	AdoptUID        types.String   `tfsdk:"adopt_uid"`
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

func peeringFieldsFrom(row k0rdent.VPCPeering) peeringReadFields {
	return peeringReadFields{
		RemoteVPC: stringOrNull(row.RemoteVpc),
		State:     enumOrNull(row.State),
		SelfLink:  stringOrNull(row.SelfLink),
	}
}

func (m vpcPeeringModel) metadata() tenantMetadata {
	return taggedMetadata(m.DisplayName, m.Description, m.Tags, m.TagsAll)
}

var vpcPeeringStates = stateKind[k0rdent.VPCPeering]{
	name:     vpcPeeringKind,
	resource: vpcPeeringResourceSuffix,
	uid:      func(p k0rdent.VPCPeering) string { return uidOf(p.Uid) },
	subject:  "this side of the peering",
	deleting: string(k0rdent.VPCPeeringStateDeleting),
	busy:     []string{string(k0rdent.VPCPeeringStateCreating)},
	state: func(p k0rdent.VPCPeering) (string, bool) {
		value := stateString(p.State)
		return value, value != ""
	},
	detail: func(p k0rdent.VPCPeering) string { return stateDetail(p.StateMessage, "") },
	settle: networkSettleTable(
		k0rdent.VPCPeeringStateActive, k0rdent.VPCPeeringStateCreating,
		k0rdent.VPCPeeringStateDeleting, k0rdent.VPCPeeringStateFailed,
	),
	delete: networkDeleteTable(
		failsTerminally, k0rdent.VPCPeeringStateActive, k0rdent.VPCPeeringStateCreating,
		k0rdent.VPCPeeringStateDeleting, k0rdent.VPCPeeringStateFailed,
	),
}

func vpcPeeringStateFrom(p k0rdent.VPCPeering, vpc string, prior vpcPeeringModel, defaults defaultTags) (vpcPeeringModel, diag.Diagnostics) {
	md, diags := prior.metadata().readTagged(p.DisplayName, p.Description, tagAnswerOf(p.Tags), defaults)

	out := vpcPeeringModel{
		ID:                types.StringValue(deref(p.Id)),
		CreateToken:       types.StringNull(),
		Region:            prior.Region,
		Project:           prior.Project,
		Timeouts:          prior.Timeouts,
		OnCreateTimeout:   prior.OnCreateTimeout,
		AdoptUID:          prior.AdoptUID,
		VPC:               types.StringValue(vpc),
		LocalVPC:          stringOrNull(p.LocalVpc),
		peeringReadFields: peeringFieldsFrom(p),
		DisplayName:       md.DisplayName,
		Description:       md.Description,
		Tags:              md.Tags,
		TagsAll:           md.TagsAll,
		UID:               uidValue(p.Uid),
		stateMessage:      deref(p.StateMessage),
	}

	return out, diags
}
