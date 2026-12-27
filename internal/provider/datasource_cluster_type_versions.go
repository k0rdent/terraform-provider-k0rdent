package provider

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

var (
	_ datasource.DataSource              = (*clusterTypeVersionsDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*clusterTypeVersionsDataSource)(nil)
	_ datasource.DataSource              = (*clusterTypeVersionDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*clusterTypeVersionDataSource)(nil)
)

const (
	clusterTypeVersionDataSourceSuffix = "cluster_type_version"
)

func newClusterTypeVersionsDataSource() datasource.DataSource {
	return &clusterTypeVersionsDataSource{}
}
func newClusterTypeVersionDataSource() datasource.DataSource {
	return &clusterTypeVersionDataSource{}
}

type clusterTypeVersionsDataSource struct{ meta *Meta }

type clusterTypeVersionsModel struct {
	ClusterType      types.String                   `tfsdk:"cluster_type"`
	Region           types.String                   `tfsdk:"region"`
	Status           types.String                   `tfsdk:"status"`
	DisplayNameRegex types.String                   `tfsdk:"display_name_regex"`
	Versions         []clusterTypeVersionEntryModel `tfsdk:"versions"`
}

type clusterTypeVersionEntryModel struct {
	VersionID   types.String `tfsdk:"version_id"`
	Version     types.Int64  `tfsdk:"version"`
	DisplayName types.String `tfsdk:"display_name"`
	Description types.String `tfsdk:"description"`
	Status      types.String `tfsdk:"status"`
	CreatedAt   types.String `tfsdk:"created_at"`
	K8sVersion  types.String `tfsdk:"kubernetes_version"`
	SelfLink    types.String `tfsdk:"self_link"`
}

func (d *clusterTypeVersionsDataSource) Metadata(_ context.Context, _ datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = ResourceName(clusterTypeVersionsDataSourceSuffix)
}

func (d *clusterTypeVersionsDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Every version of one ClusterType, oldest first.\n\n" +
			"This is the nearest thing the platform has to a catalogue of supported Kubernetes " +
			"versions. A tenant does not choose a Kubernetes version directly: it comes with the " +
			"ClusterType version a cluster is bound to, so the list to read is this one.\n\n" +
			"Each entry's `self_link` is version-scoped, which is what pins a cluster to an " +
			"immutable version instead of to whatever the latest one becomes.",
		Attributes: map[string]schema.Attribute{
			nameClusterType: schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "ClusterType slug whose history to read.",
				Validators:          []validator.String{urlSafeIdentifier},
			},
			nameRegion: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: descRegionRead,
				Validators:          []validator.String{urlSafeIdentifier},
			},
			nameStatus: schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Return only versions with this lifecycle status: " +
					enumProse(k0rdent.ClusterTypeVersionStatusValues()) + ". Omit it for all of them. " +
					"Only `available` can back a new cluster. Filtered by the platform.",
				Validators: []validator.String{oneOfEnum(k0rdent.ClusterTypeVersionStatusValues())},
			},
			nameDisplayNameRegex: func() schema.StringAttribute {
				a := displayNameRegexAttribute("versions")
				a.MarkdownDescription += " It runs before each kept version is read for its " +
					"`kubernetes_version`, so a narrow pattern also saves those reads."
				return a
			}(),
			"versions": schema.ListNestedAttribute{
				Computed: true,
				MarkdownDescription: "The history, oldest first. Sorted by `version`, then " +
					"`version_id`. A new version appends, but a `status` filter shifts every " +
					"index, so reach an entry with `for_each` over `version_id` rather than " +
					"`versions[0]`.",
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"version_id": schema.StringAttribute{
							Computed:            true,
							MarkdownDescription: "UUID of this version. Stable, and what pins a reference.",
						},
						nameVersion: schema.Int64Attribute{
							Computed:            true,
							MarkdownDescription: descSequentialVersion,
						},
						nameDisplayName: schema.StringAttribute{Computed: true, MarkdownDescription: descDisplayName},
						nameDescription: schema.StringAttribute{Computed: true, MarkdownDescription: descOptionalFreeForm},
						nameStatus: schema.StringAttribute{
							Computed: true,
							MarkdownDescription: "`available`, `draft` or `deprecated`. The progression is " +
								"forward-only and only `available` can back a new cluster.",
						},
						nameCreatedAt: schema.StringAttribute{
							Computed: true,
							MarkdownDescription: "When this version was created, as RFC 3339. This is a row " +
								"timestamp, not a support commitment: the platform publishes no " +
								"end-of-support date for a version.",
						},
						nameKubernetesVersion: schema.StringAttribute{
							Computed: true,
							MarkdownDescription: "The k0s version this version of the type provisions, as " +
								"`vX.Y.Z`. Null for a ClusterType that is not Kubernetes-flavoured. Two " +
								"entries can carry the same one: a new ClusterType version may change " +
								"node pools or CIDRs and leave Kubernetes where it was.",
						},
						nameSelfLink: schema.StringAttribute{
							Computed: true,
							MarkdownDescription: "Version-scoped reference, suitable for a cluster's " +
								"`cluster_type`. Binds this exact version, so a new one being published " +
								"does not move the cluster.",
						},
					},
				},
			},
		},
	}
	documentDataSourceSchema(&resp.Schema)
}

func (d *clusterTypeVersionsDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (d *clusterTypeVersionsDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data clusterTypeVersionsModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	region, ok := resolveRegion(d.meta, data.Region, &resp.Diagnostics)
	if !ok {
		return
	}
	clusterType := data.ClusterType.ValueString()

	filter, diags := readObjectFilter(ctx, types.MapNull(types.StringType), data.DisplayNameRegex, types.StringNull())
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	var params k0rdent.ListClusterTypeVersionsParams
	if status, ok := known(data.Status); ok {
		value := k0rdent.ClusterTypeVersionStatus(status)
		params.Status = &value
	}

	got, err := d.meta.Client.ListClusterTypeVersionsWithResponse(ctx, region, clusterType, &params)
	if err != nil || got.JSON200 == nil {
		httpResp, body := got.HTTPResult()
		addAPIError(&resp.Diagnostics, "list the cluster type's versions", httpResp, body, err)
		return
	}

	versions := slices.DeleteFunc(got.JSON200.Versions, func(v k0rdent.ClusterTypeVersion) bool {
		return !filter.keeps(filterSubject{displayName: &v.DisplayName})
	})
	data.Versions = make([]clusterTypeVersionEntryModel, 0, len(versions))
	for _, v := range versions {
		entry, ok := d.versionEntry(ctx, region, clusterType, v, &resp.Diagnostics)
		if !ok {
			return
		}
		data.Versions = append(data.Versions, entry)
	}

	slices.SortStableFunc(data.Versions, func(a, b clusterTypeVersionEntryModel) int {
		return cmp.Or(cmp.Compare(a.Version.ValueInt64(), b.Version.ValueInt64()),
			cmp.Compare(a.VersionID.ValueString(), b.VersionID.ValueString()))
	})

	data.Region = types.StringValue(region)
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func (d *clusterTypeVersionsDataSource) versionEntry(ctx context.Context, region, clusterType string, version k0rdent.ClusterTypeVersion, diags *diag.Diagnostics) (clusterTypeVersionEntryModel, bool) {
	entry := clusterTypeVersionEntryModel{
		Version:     int64OrNull(version.Version),
		VersionID:   uidValue(version.VersionId),
		DisplayName: types.StringValue(version.DisplayName),
		Description: stringOrNull(version.Description),
		Status:      types.StringValue(string(version.Status)),
		CreatedAt:   types.StringNull(),
		K8sVersion:  types.StringNull(),
		SelfLink:    types.StringNull(),
	}
	if version.CreatedAt != nil {
		entry.CreatedAt = types.StringValue(version.CreatedAt.Format(time.RFC3339))
	}
	if version.VersionId == nil {
		return entry, true
	}
	snapshot, ok := readVersion(ctx, d.meta, region, clusterType, *version.VersionId, diags)
	if !ok {
		return clusterTypeVersionEntryModel{}, false
	}
	entry.SelfLink = stringOrNull(snapshot.SelfLink)
	if snapshot.K8s != nil {
		entry.K8sVersion = types.StringValue(snapshot.K8s.K0sVersion)
	}
	return entry, true
}

func readVersion(ctx context.Context, m *Meta, region, clusterType string, versionID openapi_types.UUID, diags *diag.Diagnostics) (k0rdent.ClusterType, bool) {
	got, err := m.Client.GetClusterTypeVersionWithResponse(ctx, region, clusterType, versionID)
	if err != nil || got.JSON200 == nil {
		httpResp, body := got.HTTPResult()
		addAPIError(diags, "read that version of the cluster type", httpResp, body, err)
		return k0rdent.ClusterType{}, false
	}
	return *got.JSON200, true
}

func boundKubernetesVersion(ctx context.Context, m *Meta, region, ref string, diags *diag.Diagnostics) types.String {
	typeID, versionID := refTypeAndVersion(ref)
	id, err := uuid.Parse(versionID)
	if typeID == "" || err != nil {
		return types.StringNull()
	}
	got, err := m.Client.GetClusterTypeVersionWithResponse(ctx, region, typeID, id)
	var failed diag.Diagnostics
	switch {
	case err != nil:
		addAPIError(&failed, "read the cluster's version of the cluster type", nil, nil, err)
	case isNotFound(got.HTTPResponse, got.Body):
		return types.StringNull()
	case got.JSON200 == nil:
		addAPIError(&failed, "read the cluster's version of the cluster type", got.HTTPResponse, got.Body, nil)
	case got.JSON200.K8s == nil || got.JSON200.K8s.K0sVersion == "":
		return types.StringNull()
	default:
		return types.StringValue(got.JSON200.K8s.K0sVersion)
	}
	for _, e := range failed.Errors() {
		diags.AddWarning("Could not read the cluster's Kubernetes version",
			"Reading the ClusterType version the cluster is bound to failed, so `kubernetes_version` "+
				"reads null. Nothing else in state depends on it.\n\n"+e.Summary()+"\n\n"+e.Detail())
	}
	return types.StringNull()
}

type clusterTypeVersionDataSource struct{ meta *Meta }

type clusterTypeVersionModel struct {
	ClusterType types.String                `tfsdk:"cluster_type"`
	VersionID   types.String                `tfsdk:"version_id"`
	Region      types.String                `tfsdk:"region"`
	DisplayName types.String                `tfsdk:"display_name"`
	Description types.String                `tfsdk:"description"`
	Status      types.String                `tfsdk:"status"`
	Version     types.Int64                 `tfsdk:"version"`
	SelfLink    types.String                `tfsdk:"self_link"`
	K8sVersion  types.String                `tfsdk:"kubernetes_version"`
	NodePools   []clusterTypePoolEntryModel `tfsdk:"node_pools"`
}

func (d *clusterTypeVersionDataSource) Metadata(_ context.Context, _ datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = ResourceName(clusterTypeVersionDataSourceSuffix)
}

func (d *clusterTypeVersionDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "One version of a ClusterType, as it was at that version.\n\n" +
			"The difference from `" + ResourceName(clusterTypeDataSourceSuffix) + "` is that this " +
			"reads a named version rather than the latest, and its `self_link` is version-scoped. " +
			"A cluster created against that link stays on this version when a newer one is " +
			"published; one created against the head link does not.",
		Attributes: map[string]schema.Attribute{
			nameClusterType: schema.StringAttribute{
				Required:            true,
				MarkdownDescription: descClusterTypeID,
				Validators:          []validator.String{urlSafeIdentifier},
			},
			"version_id": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "UUID of the version to read, from `" +
					ResourceName(clusterTypeVersionsDataSourceSuffix) + "`.",
				Validators: []validator.String{versionIDCheck},
			},
			nameRegion: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: descRegionRead,
				Validators:          []validator.String{urlSafeIdentifier},
			},
			nameDisplayName: schema.StringAttribute{Computed: true, MarkdownDescription: descDisplayName},
			nameDescription: schema.StringAttribute{Computed: true, MarkdownDescription: descOptionalFreeForm},
			nameStatus: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "Lifecycle status of this version. A `deprecated` or `draft` " +
					"version cannot back a new cluster, and this is the attribute to assert on " +
					"before pinning to one.",
			},
			nameVersion: schema.Int64Attribute{
				Computed:            true,
				MarkdownDescription: descSequentialVersion,
			},
			nameSelfLink: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "Version-scoped reference, for a cluster's `cluster_type`. This is " +
					"the pinned form.",
			},
			nameKubernetesVersion: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "The k0s version this version provisions, as `vX.Y.Z`. Null for a " +
					"ClusterType that is not Kubernetes-flavoured.",
			},
			nameNodePools: schema.ListNestedAttribute{
				Computed:            true,
				MarkdownDescription: "Node pools as they were defined at this version. Sorted by `id`.",
				NestedObject:        schema.NestedAttributeObject{Attributes: clusterTypePoolAttributes()},
			},
		},
	}
	documentDataSourceSchema(&resp.Schema)
}

func (d *clusterTypeVersionDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (d *clusterTypeVersionDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data clusterTypeVersionModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	region, ok := resolveRegion(d.meta, data.Region, &resp.Diagnostics)
	if !ok {
		return
	}

	versionID, err := uuid.Parse(data.VersionID.ValueString())
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("version_id"), "Not a version id",
			fmt.Sprintf("%q is not a UUID. Version ids come from `%s`.",
				data.VersionID.ValueString(), ResourceName(clusterTypeVersionsDataSourceSuffix)))
		return
	}

	ct, ok := readVersion(ctx, d.meta, region, data.ClusterType.ValueString(), versionID, &resp.Diagnostics)
	if !ok {
		return
	}

	state := clusterTypeState(data.ClusterType, region, ct)
	data.Region = state.Region
	data.DisplayName = state.DisplayName
	data.Description = state.Description
	data.Status = state.Status
	data.Version = state.Version
	data.SelfLink = state.SelfLink
	data.K8sVersion = state.K8sVersion
	data.NodePools = state.NodePools
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}
