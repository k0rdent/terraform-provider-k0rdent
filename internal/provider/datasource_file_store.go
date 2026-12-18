package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/filestore"
)

var (
	_ datasource.DataSource              = (*fileStoreDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*fileStoreDataSource)(nil)
)

const fileStoreDataSourceSuffix = "file_store"

func newFileStoreDataSource() datasource.DataSource { return &fileStoreDataSource{} }

type fileStoreDataSource struct{ meta *Meta }

type fileStoreDataSourceModel struct {
	ID      types.String `tfsdk:"id"`
	Region  types.String `tfsdk:"region"`
	Project types.String `tfsdk:"project"`

	ShareType   types.String `tfsdk:"share_type"`
	DisplayName types.String `tfsdk:"display_name"`
	Description types.String `tfsdk:"description"`
	SelfLink    types.String `tfsdk:"self_link"`
	CapacityGiB types.Int64  `tfsdk:"capacity_gib"`

	State        types.String `tfsdk:"state"`
	StateReason  types.String `tfsdk:"state_reason"`
	StateMessage types.String `tfsdk:"state_message"`
	Reconciling  types.Bool   `tfsdk:"reconciling"`

	ExportLocations types.List   `tfsdk:"export_locations"`
	PreferredExport types.Object `tfsdk:"preferred_export_location"`
	ConsumerStatus  types.Map    `tfsdk:"consumer_status"`
}

type fileStoreDataConsumerModel struct {
	State             types.String `tfsdk:"state"`
	StateReason       types.String `tfsdk:"state_reason"`
	StateMessage      types.String `tfsdk:"state_message"`
	ResolvedAddresses types.Set    `tfsdk:"resolved_addresses"`
}

func fileStoreDataConsumerType() attr.Type {
	return types.ObjectType{AttrTypes: map[string]attr.Type{
		nameState:             types.StringType,
		nameStateReason:       types.StringType,
		nameStateMessage:      types.StringType,
		nameResolvedAddresses: types.SetType{ElemType: types.StringType},
	}}
}

func (d *fileStoreDataSource) Metadata(_ context.Context, _ datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = ResourceName(fileStoreDataSourceSuffix)
}

func (d *fileStoreDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	exportAttrs := map[string]schema.Attribute{
		"path":       schema.StringAttribute{Computed: true, MarkdownDescription: descExportPath},
		nameServer:   schema.StringAttribute{Computed: true, MarkdownDescription: descStorageServer},
		nameProtocol: schema.StringAttribute{Computed: true, MarkdownDescription: descExportProtocol},
		nameOptions:  schema.StringAttribute{Computed: true, MarkdownDescription: descMountOptions},
	}
	listedExportAttrs := map[string]schema.Attribute{
		namePreferred: schema.BoolAttribute{Computed: true, MarkdownDescription: "Whether this is the location to prefer."},
		nameAdminOnly: schema.BoolAttribute{
			Computed:            true,
			MarkdownDescription: "Whether this location is meant for the operator rather than for tenant hosts.",
		},
	}
	for k, v := range exportAttrs {
		listedExportAttrs[k] = v
	}

	resp.Schema = schema.Schema{
		MarkdownDescription: "One file store, read rather than managed.\n\nUse it to name a store another configuration owns, " +
			"from a state boundary that holds the things mounting it. `consumer_status` shows what the " +
			"storage backend enforces. A host can mount once its consumer entry reads `active`.\n\nThe " +
			"desired consumer list is not returned. That belongs to whoever manages the store.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "File store name.",
				Validators:          []validator.String{urlSafeIdentifier},
			},
			nameRegion:  dataSourceRegionAttribute(),
			nameProject: dataSourceProjectAttribute(),
			"share_type": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "The share type this store was provisioned from.",
			},
			nameDisplayName: readDisplayNameAttribute(),
			nameDescription: readDescriptionAttribute(),
			nameSelfLink: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Platform-defined reference to this store.",
			},
			nameCapacityGiB: schema.Int64Attribute{
				Computed: true,
				MarkdownDescription: "Declared capacity, in binary gibibytes. The size is for accounting. The storage backend " +
					"doesn't enforce it as a hard quota, so consumption can exceed that size.",
			},
			nameState: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Lifecycle state. `active` is settled and mountable.",
			},
			nameStateReason: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Machine-readable cause of the current state, when the platform gives one.",
			},
			nameStateMessage: schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "The platform's own explanation of the current state. Read it, do not branch on it.",
			},
			"reconciling": schema.BoolAttribute{
				Computed: true,
				MarkdownDescription: "Whether the platform is still bringing the store into line with " +
					"what was asked for.",
			},
			"export_locations": schema.ListNestedAttribute{
				Computed: true,
				MarkdownDescription: "Where the store can be mounted from, sorted by `server` and " +
					"then `path`. To mount, use `preferred_export_location`.",
				NestedObject: schema.NestedAttributeObject{Attributes: listedExportAttrs},
			},
			"preferred_export_location": schema.SingleNestedAttribute{
				Computed: true,
				MarkdownDescription: "The location a tenant host should mount: the one the platform " +
					"marks preferred and not operator-only. Null until the store is active. The " +
					"mount source is `<server>:<path>`.",
				Attributes: exportAttrs,
			},
			"consumer_status": schema.MapNestedAttribute{
				Computed: true,
				MarkdownDescription: "What the backing storage is enforcing, keyed by consumer `ref`. " +
					"A superset of the configured consumers while a revocation is in flight.\n\n" +
					"A `failed` entry whose `state_reason` is `GROUP_MEMBERSHIP_DRIFTED` still covers " +
					"the machines it was written against, so it is not necessarily an outage.",
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						nameState: schema.StringAttribute{
							Computed:            true,
							MarkdownDescription: "`creating`, `active`, `deleting` or `failed`.",
						},
						nameStateReason: schema.StringAttribute{
							Computed:            true,
							MarkdownDescription: "Machine-readable cause, upper-cased. Stable enough to branch on.",
						},
						nameStateMessage: schema.StringAttribute{
							Computed:            true,
							MarkdownDescription: "Why this consumer is in this state. Read it, do not branch on it.",
						},
						nameResolvedAddresses: schema.SetAttribute{
							Computed:    true,
							ElementType: types.StringType,
							MarkdownDescription: "The addresses this consumer resolved to, which is " +
								"what answers which machines the grant actually reached. IPv4 only.",
						},
					},
				},
			},
		},
	}
	documentDataSourceSchema(&resp.Schema)
}

func (d *fileStoreDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (d *fileStoreDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data fileStoreDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	target, ok := resolveScope(d.meta, data.Region, data.Project, &resp.Diagnostics)
	if !ok {
		return
	}

	f, _, err := d.meta.fileStoreScope().Client.GetFileStore(ctx, target.region, target.project, data.ID.ValueString())
	if err != nil {
		addTypedAPIError(&resp.Diagnostics, "read the file store", err)
		return
	}

	shared := fileStoreSummaryFrom(ctx, f, &resp.Diagnostics)
	data.Region = types.StringValue(target.region)
	data.Project = types.StringValue(target.project)
	data.ShareType = shared.ShareType
	data.DisplayName = stringOrNull(f.DisplayName)
	data.Description = stringOrNull(f.Description)
	data.SelfLink = shared.SelfLink
	data.CapacityGiB = shared.CapacityGiB
	data.State = shared.State
	data.StateMessage = stringOrNull(f.StateMessage)
	data.Reconciling = boolOrNull(f.Reconciling)
	data.StateReason = enumOrNull(f.StateReason)
	data.ExportLocations, data.PreferredExport = shared.ExportLocations, shared.PreferredExport

	m, ds := fileStoreConsumerObservations(ctx, f.ConsumerStatus)
	resp.Diagnostics.Append(ds...)
	data.ConsumerStatus = m

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func fileStoreDataConsumers(ctx context.Context, f k0rdent.FileStore) (types.Map, diag.Diagnostics) {
	return fileStoreConsumerObservations(ctx, filestore.FromWire(f).ConsumerStatus)
}

func fileStoreConsumerObservations(ctx context.Context, observed filestore.ConsumerStatuses) (types.Map, diag.Diagnostics) {
	var diags diag.Diagnostics
	statuses := map[string]fileStoreDataConsumerModel{}
	for ref, c := range observed.ByRef() {
		shared := fileStoreConsumerStateFrom(ctx, c, &diags)
		statuses[ref] = fileStoreDataConsumerModel{
			State:             shared.State,
			StateReason:       shared.StateReason,
			StateMessage:      stringOrNull(c.StateMessage),
			ResolvedAddresses: shared.ResolvedAddresses,
		}
	}
	m, ds := types.MapValueFrom(ctx, fileStoreDataConsumerType(), statuses)
	diags.Append(ds...)
	return m, diags
}
