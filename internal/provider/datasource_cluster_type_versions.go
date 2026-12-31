package provider

import (
	"context"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster/template"
)

var (
	_ datasource.DataSource              = (*clusterTypeVersionsDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*clusterTypeVersionsDataSource)(nil)
	_ datasource.DataSource              = (*clusterTypeVersionDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*clusterTypeVersionDataSource)(nil)
)

func newClusterTypeVersionsDataSource() datasource.DataSource {
	return &clusterTypeVersionsDataSource{dataSourceBase: dataSourceBase{suffix: clusterTypeVersionsDataSourceSuffix}}
}
func newClusterTypeVersionDataSource() datasource.DataSource {
	return &clusterTypeVersionDataSource{dataSourceBase: dataSourceBase{suffix: clusterTypeVersionDataSourceSuffix}}
}

type clusterTypeVersionsDataSource struct{ dataSourceBase }

type clusterTypeVersionsModel struct {
	Version          types.Int64                    `tfsdk:"version"`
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

func (d *clusterTypeVersionsDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Every version of one ClusterType, oldest first.\n\nUse the type's slug and `version` to select a snapshot. " +
			"Two versions can share a Kubernetes release and have different worker pool bounds. " +
			"Pass the matching `version_id` to `" + ResourceName(clusterTypeVersionDataSourceSuffix) + "` to inspect the pools.\n\n" +
			"Use the version's `self_link` to pin a cluster to that snapshot.",
		Attributes: map[string]schema.Attribute{
			nameClusterType: requiredDataSourceID("ClusterType slug whose history to read."),
			nameRegion:      optionalDataSourceID(descRegionRead),
			nameVersion: schema.Int64Attribute{
				Optional: true,
				MarkdownDescription: "Match this exact ClusterType version number within `cluster_type`. The provider applies this filter before reading snapshots. " +
					"All filters must match. If no version matches, the list is empty.",
				Validators: []validator.Int64{int64validator.Between(1, math.MaxInt32)},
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
			"versions": computedObjectList("The history, oldest first. Sorted by `version`, then "+
				"`version_id`. A new version appends, but a `status` filter shifts every "+
				"index, so reach an entry with `for_each` over `version_id` rather than "+
				"`versions[0]`.",
				map[string]schema.Attribute{
					"version_id":    computedString("UUID of this version. Stable, and what pins a reference."),
					nameVersion:     computedInt64(descSequentialVersion),
					nameDisplayName: computedString(descDisplayName),
					nameDescription: computedString(descOptionalFreeForm),
					nameStatus: computedString("`available`, `draft` or `deprecated`. The progression is " +
						"forward-only and only `available` can back a new cluster."),
					nameCreatedAt: computedString("When this version was created, as RFC 3339. This is a row " +
						"timestamp, not a support commitment: the platform publishes no " +
						"end-of-support date for a version."),
					nameKubernetesVersion: computedString("The k0s version this version of the type provisions, as " +
						"`vX.Y.Z`. Null for a ClusterType that is not Kubernetes-flavoured. Two " +
						"entries can carry the same one: a new ClusterType version may change " +
						"node pools or CIDRs and leave Kubernetes where it was."),
					nameSelfLink: computedString("Version-scoped reference, suitable for a cluster's " +
						"`cluster_type`. Binds this exact version, so a new one being published " +
						"does not move the cluster."),
				}),
		},
	}
	documentDataSourceSchema(&resp.Schema, &resp.Diagnostics)
}

func (d *clusterTypeVersionsDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data clusterTypeVersionsModel
	if !getDataSourceConfig(ctx, req.Config, &data, &resp.Diagnostics) {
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

	versions, complete := listVersions(ctx, d.meta, region, clusterType, &params, &resp.Diagnostics)
	if !complete {
		return
	}

	if number := optionalInt64(data.Version); number != nil {
		versions = slices.DeleteFunc(versions, func(row k0rdent.ClusterTypeVersion) bool {
			return row.Version == nil || int64(*row.Version) != *number
		})
	}

	reader := d.meta.clusterTypeScope().Client
	details, err := reader.DescribeVersions(ctx, region, clusterType, versions, filter.displayName)
	if err != nil {
		addWaitError(&resp.Diagnostics, versionReadMessage, err)
		return
	}
	data.Versions = make([]clusterTypeVersionEntryModel, 0, len(details))
	for _, detail := range details {
		data.Versions = append(data.Versions, versionEntry(detail))
	}
	data.Region = types.StringValue(region)
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func versionEntry(detail template.VersionDetails) clusterTypeVersionEntryModel {
	version := detail.History
	entry := clusterTypeVersionEntryModel{
		Version:     int64OrNull(version.Version),
		VersionID:   uidValue(version.VersionId),
		DisplayName: types.StringValue(version.DisplayName),
		Description: stringOrNull(version.Description),
		Status:      types.StringValue(string(version.Status)),
		CreatedAt:   types.StringNull(),
		K8sVersion:  stringOrNull(detail.K0sVersion),
		SelfLink:    stringOrNull(detail.SelfLink),
	}
	if version.CreatedAt != nil {
		entry.CreatedAt = types.StringValue(version.CreatedAt.Format(time.RFC3339))
	}
	return entry
}

func boundKubernetesVersion(ctx context.Context, m *Meta, region, ref string, diags *diag.Diagnostics) types.String {
	typeID, versionID := refTypeAndVersion(ref)
	id, err := uuid.Parse(versionID)
	if typeID == "" || err != nil {
		return types.StringNull()
	}
	got, err := m.clusterTypeScope().Client.GetClusterTypeVersion(ctx, region, typeID, id)
	if errors.Is(err, k0rdent.ErrNotFound) {
		return types.StringNull()
	}
	if err == nil {
		if version := deref(got.K0sVersion()); version != "" {
			return types.StringValue(version)
		}
		return types.StringNull()
	}
	var failed diag.Diagnostics
	addWaitError(&failed, "Could not read the cluster's version of the cluster type", err)
	for _, e := range failed.Errors() {
		diags.AddWarning("Could not read the cluster's Kubernetes version",
			"Reading the ClusterType version the cluster is bound to failed, so `kubernetes_version` "+
				"reads null. Nothing else in state depends on it.\n\n"+e.Summary()+"\n\n"+e.Detail())
	}
	return types.StringNull()
}

type clusterTypeVersionDataSource struct{ dataSourceBase }

type clusterTypeVersionModel struct {
	ClusterType      types.String `tfsdk:"cluster_type"`
	VersionID        types.String `tfsdk:"version_id"`
	Region           types.String `tfsdk:"region"`
	AllowUnavailable types.Bool   `tfsdk:"allow_unavailable"`
	clusterTypeDetails
}

func (d *clusterTypeVersionDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "One version of a ClusterType, as it was at that version.\n\n" +
			"The difference from `" + ResourceName(clusterTypeDataSourceSuffix) + "` is that this " +
			"reads a named version rather than the latest, and its `self_link` is version-scoped. " +
			"A cluster created against that link stays on this version when a newer one is " +
			"published. The head link can resolve to a later version.",
		Attributes: map[string]schema.Attribute{
			nameClusterType: requiredDataSourceID(descClusterTypeID),
			"version_id": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "UUID of the version to read, from `" +
					ResourceName(clusterTypeVersionsDataSourceSuffix) + "`.",
				Validators: []validator.String{versionIDCheck},
			},
			nameRegion: optionalDataSourceID(descRegionRead),
			"allow_unavailable": schema.BoolAttribute{
				Optional: true,
				MarkdownDescription: "Warn and return null details if the version cannot be read. Use `self_link` to check whether the read succeeded. " +
					"This lets a resource precondition require the result for plan and apply while allowing destroy to proceed. The default is false.",
			},
			nameDisplayName: computedString(descDisplayName),
			nameDescription: computedString(descOptionalFreeForm),
			nameStatus: computedString("Lifecycle status of this version. A `deprecated` or `draft` " +
				"version cannot back a new cluster, and this is the attribute to assert on " +
				"before pinning to one."),
			nameVersion: computedInt64(descSequentialVersion),
			nameSelfLink: computedString("Version-scoped reference, for a cluster's `cluster_type`. This is " +
				"the pinned form."),
			nameKubernetesVersion: computedString("The k0s version this version provisions, as `vX.Y.Z`. Null for a " +
				"ClusterType that is not Kubernetes-flavoured."),
			nameNodePools: computedObjectList("Node pools as they were defined at this version. Sorted by `id`.", clusterTypePoolAttributes()),
		},
	}
	addClusterTypeSettings(resp.Schema.Attributes)
	documentDataSourceSchema(&resp.Schema, &resp.Diagnostics)
}

func (d *clusterTypeVersionDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data clusterTypeVersionModel
	if !getDataSourceConfig(ctx, req.Config, &data, &resp.Diagnostics) {
		return
	}
	region, ok := resolveRegion(d.meta, data.Region, &resp.Diagnostics)
	if !ok {
		return
	}

	versionID, err := uuid.Parse(data.VersionID.ValueString())
	if err != nil {
		summary, detail := versionIDCheck.check(data.VersionID.ValueString())
		resp.Diagnostics.AddAttributeError(path.Root("version_id"), summary, detail)
		return
	}

	var readDiags diag.Diagnostics
	ct, ok := readVersion(ctx, d.meta, region, data.ClusterType.ValueString(), template.SnapshotRef{ID: versionID}, &readDiags)
	if !ok && !data.AllowUnavailable.ValueBool() {
		resp.Diagnostics.Append(readDiags...)
		return
	}
	data.Region = types.StringValue(region)
	if ok {
		d.meta.rememberPoolCatalog(ct)
		data.clusterTypeDetails = clusterTypeDetailsFrom(ct)
	} else {
		for _, diagnostic := range readDiags {
			resp.Diagnostics.AddWarning(diagnostic.Summary(), diagnostic.Detail())
		}
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}
