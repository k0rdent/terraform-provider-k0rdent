package provider

import (
	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

type fileStoreModel struct {
	ID          types.String `tfsdk:"id"`
	Region      types.String `tfsdk:"region"`
	Project     types.String `tfsdk:"project"`
	ShareType   types.String `tfsdk:"share_type"`
	CapacityGiB types.Int64  `tfsdk:"capacity_gib"`
	DisplayName types.String `tfsdk:"display_name"`
	Description types.String `tfsdk:"description"`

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
	AllowReplace    types.Bool     `tfsdk:"allow_replace"`

	uid string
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
