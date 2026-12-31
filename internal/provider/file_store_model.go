package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
)

const nameMountPath = "mount_path"

type fileStoreModel struct {
	UID         types.String `tfsdk:"uid"`
	settlement  createSettlement
	undelivered bool
	stopped     bool
	ID          types.String `tfsdk:"id"`
	Region      types.String `tfsdk:"region"`
	Project     types.String `tfsdk:"project"`
	CreateToken types.String `tfsdk:"create_token"`
	AdoptUID    types.String `tfsdk:"adopt_uid"`
	ShareType   types.String `tfsdk:"share_type"`
	CapacityGiB types.Int64  `tfsdk:"capacity_gib"`
	DisplayName types.String `tfsdk:"display_name"`
	Description types.String `tfsdk:"description"`

	CapacityDecrease types.String `tfsdk:"planned_capacity_decrease"`

	// Framework collections rather than Go ones: a Go map or slice cannot hold
	// unknown, and `consumers` is unknown whenever configuration builds a key
	// from another resource's attributes. Read it through consumersOf.
	Consumers       types.Map      `tfsdk:"consumers"`
	ConsumerStatus  types.Map      `tfsdk:"consumer_status"`
	ExportLocations types.List     `tfsdk:"export_locations"`
	PreferredExport types.Object   `tfsdk:"preferred_export_location"`
	State           types.String   `tfsdk:"state"`
	Etag            types.String   `tfsdk:"etag"`
	SelfLink        types.String   `tfsdk:"self_link"`
	Timeouts        timeouts.Value `tfsdk:"timeouts"`
	OnCreateTimeout types.String   `tfsdk:"on_create_timeout"`
	AllowReplace    types.Bool     `tfsdk:"allow_replace"`
}

type fileStoreConsumerModel struct {
	Type        types.String                   `tfsdk:"type"`
	AccessLevel types.String                   `tfsdk:"access_level"`
	MountPath   types.String                   `tfsdk:"mount_path"`
	Network     *fileStoreConsumerNetworkModel `tfsdk:"network"`
}

type fileStoreConsumerNetworkModel struct {
	Type       types.String `tfsdk:"type"`
	MacAddress types.String `tfsdk:"mac_address"`
	GUID       types.String `tfsdk:"guid"`
}

type fileStoreConsumerStatusModel struct {
	State             types.String `tfsdk:"state"`
	StateReason       types.String `tfsdk:"state_reason"`
	ResolvedAddresses types.Set    `tfsdk:"resolved_addresses"`
}

type fileStoreExportLocationModel struct {
	Path      types.String `tfsdk:"path"`
	Server    types.String `tfsdk:"server"`
	Protocol  types.String `tfsdk:"protocol"`
	Options   types.String `tfsdk:"options"`
	Preferred types.Bool   `tfsdk:"preferred"`
	AdminOnly types.Bool   `tfsdk:"admin_only"`
}

type keyedConsumer struct {
	ref string
	fileStoreConsumerModel
}

func fileStoreConsumerType() attr.Type {
	return types.ObjectType{AttrTypes: map[string]attr.Type{
		"type":         types.StringType,
		"access_level": types.StringType,
		nameMountPath:  types.StringType,
		nameNetwork: types.ObjectType{AttrTypes: map[string]attr.Type{
			"type":         types.StringType,
			nameMACAddress: types.StringType,
			"guid":         types.StringType,
		}},
	}}
}

func consumersOf(ctx context.Context, m types.Map, diags *diag.Diagnostics) []keyedConsumer {
	if m.IsNull() || m.IsUnknown() {
		return nil
	}
	elems := m.Elements()
	out := make([]keyedConsumer, 0, len(elems))
	for _, ref := range sortedKeys(elems) {
		obj, ok := elems[ref].(types.Object)
		if !ok || obj.IsNull() || obj.IsUnknown() || obj.Attributes()[nameNetwork].IsUnknown() {
			continue
		}
		c := keyedConsumer{ref: ref}
		diags.Append(obj.As(ctx, &c.fileStoreConsumerModel, basetypes.ObjectAsOptions{})...)
		out = append(out, c)
	}
	return out
}

func fileStoreConsumerStatusType() types.ObjectType {
	return types.ObjectType{AttrTypes: map[string]attr.Type{
		nameState:             types.StringType,
		nameStateReason:       types.StringType,
		nameResolvedAddresses: types.SetType{ElemType: types.StringType},
	}}
}

func preferredExportType() types.ObjectType {
	return types.ObjectType{AttrTypes: map[string]attr.Type{
		"path":       types.StringType,
		nameServer:   types.StringType,
		nameProtocol: types.StringType,
		nameOptions:  types.StringType,
	}}
}

func fileStoreExportLocationType() attr.Type {
	location := preferredExportType()
	location.AttrTypes[namePreferred] = types.BoolType
	location.AttrTypes[nameAdminOnly] = types.BoolType
	return location
}

// keepingConsumers pairs the takeover plan with the store it's compared
// against. If the configuration omits consumers, the plan retains the store's
// current consumers without their status. This prevents the takeover from
// retrying failed grants.
func (m fileStoreModel) keepingConsumers(ctx context.Context, live fileStoreModel) (plan, from fileStoreModel) {
	if leftOut(m.Consumers) {
		m.Consumers, live.ConsumerStatus = live.Consumers, types.MapNull(live.ConsumerStatus.ElementType(ctx))
	}
	return m, live
}
