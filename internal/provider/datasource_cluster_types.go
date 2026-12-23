package provider

import (
	"cmp"
	"context"
	"net/http"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster/template"
)

var (
	_ datasource.DataSource                   = (*clusterTypesDataSource)(nil)
	_ datasource.DataSourceWithConfigure      = (*clusterTypesDataSource)(nil)
	_ datasource.DataSourceWithValidateConfig = (*clusterTypesDataSource)(nil)
	_ datasource.DataSource                   = (*clusterTypeDataSource)(nil)
	_ datasource.DataSourceWithConfigure      = (*clusterTypeDataSource)(nil)
)

const (
	clusterTypesDataSourceSuffix = "cluster_types"
)

func newClusterTypesDataSource() datasource.DataSource {
	return &clusterTypesDataSource{dataSourceBase: dataSourceBase{suffix: clusterTypesDataSourceSuffix}}
}
func newClusterTypeDataSource() datasource.DataSource {
	return &clusterTypeDataSource{dataSourceBase: dataSourceBase{suffix: clusterTypeDataSourceSuffix}}
}

type clusterTypesDataSource struct{ dataSourceBase }

type clusterTypesModel struct {
	Region            types.String            `tfsdk:"region"`
	IncludeDeprecated types.Bool              `tfsdk:"include_deprecated"`
	DisplayNameRegex  types.String            `tfsdk:"display_name_regex"`
	Status            types.String            `tfsdk:"status"`
	ClusterTypes      []clusterTypeEntryModel `tfsdk:"cluster_types"`
}

type clusterTypeEntryModel struct {
	ID          types.String `tfsdk:"id"`
	DisplayName types.String `tfsdk:"display_name"`
	Description types.String `tfsdk:"description"`
	Status      types.String `tfsdk:"status"`
	Version     types.Int64  `tfsdk:"version"`
	SelfLink    types.String `tfsdk:"self_link"`
}

func (d *clusterTypesDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Every ClusterType available in a region.\n\n" +
			"This is the catalog a cluster is created from: an entry's `self_link` is what a " +
			"`" + ResourceName(clusterResourceSuffix) + "` resource's `cluster_type` takes. " +
			"It needs a region but no project: the catalog is region-wide and scoped only by the " +
			"token.",
		Attributes: map[string]schema.Attribute{
			nameRegion: optionalDataSourceID("Region to read. Defaults to the provider's `region`. " +
				"Region ids come from `" + regionsOperation + "`."),
			"include_deprecated": optionalDataSourceBool("Include the `deprecated` ClusterTypes the platform hides by default. If it lists types at " +
				"their latest `available` version, this also includes types with no `available` version."),
			nameDisplayNameRegex: displayNameRegexAttribute("ClusterTypes"),
			nameStatus: func() schema.StringAttribute {
				a := stateFilterAttribute("ClusterTypes", nameStatus, clusterTypeStatusesFilter, false)
				a.MarkdownDescription += " `draft` and `deprecated` ask the platform for the types it hides " +
					"by default too, so neither needs `include_deprecated` beside it. " +
					"`include_deprecated = false` beside `deprecated` is refused at plan, since the pair can " +
					"only answer an empty list."
				return a
			}(),
			"cluster_types": computedObjectList("The catalog. Sorted by `id`, then `self_link`. The order holds across reads. Inserting an "+
				"entry shifts all later indexes. Use `for_each` for stable keys. An index such as "+
				"`cluster_types[0]` can refer to a different entry later.",
				map[string]schema.Attribute{
					"id":            computedString(descClusterTypeID),
					nameDisplayName: computedString(descDisplayName),
					nameDescription: computedString(descOptionalFreeForm),
					nameStatus:      computedString("Lifecycle status of the version reported by the API: `available`, `draft` or `deprecated`."),
					nameVersion:     computedInt64(descSequentialVersion),
					nameSelfLink: computedString("Reference to this ClusterType, suitable for a cluster's " +
						"`cluster_type`. Head-scoped, so a create binds the latest `available` version."),
				}),
		},
	}
	documentDataSourceSchema(&resp.Schema, &resp.Diagnostics)
}

func (d *clusterTypesDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data clusterTypesModel
	if !getDataSourceConfig(ctx, req.Config, &data, &resp.Diagnostics) {
		return
	}
	region, ok := resolveRegion(d.meta, data.Region, &resp.Diagnostics)
	if !ok {
		return
	}

	filter, diags := readObjectFilter(ctx, types.MapNull(types.StringType), data.DisplayNameRegex, data.Status)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	catalog := d.meta.clusterTypeScope()
	read := template.CatalogReader(func(ctx context.Context, params *k0rdent.ListClusterTypesParams) (k0rdent.ClusterTypePage, error) {
		return catalog.Client.ListClusterTypes(ctx, region, params)
	})
	selection := template.CatalogSelection{
		DisplayName:       filter.displayName,
		Status:            k0rdent.ClusterTypeVersionStatus(filter.state),
		IncludeDeprecated: optionalBool(data.IncludeDeprecated),
	}
	p := cappedPager(OffsetPageLimit)
	listed, stable, err := read.Select(ctx, selection, p.size, p.maxPages, 1+offsetRereads)
	listed, ok = reportOffsetCatalog(&resp.Diagnostics, "cluster types", listed, stable, err)
	if !ok {
		return
	}
	data.ClusterTypes = make([]clusterTypeEntryModel, 0, len(listed))
	for _, ct := range listed {
		data.ClusterTypes = append(data.ClusterTypes, clusterTypeEntryModel{
			ID:          stringOrNull(ct.Id),
			DisplayName: types.StringValue(ct.DisplayName),
			Description: stringOrNull(ct.Description),
			Status:      types.StringValue(string(ct.Status)),
			SelfLink:    stringOrNull(ct.SelfLink),
			Version:     int64OrNull(ct.Version),
		})
	}

	data.Region = types.StringValue(region)
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

type clusterTypeDataSource struct{ dataSourceBase }

type clusterTypeModel struct {
	ID     types.String `tfsdk:"id"`
	Region types.String `tfsdk:"region"`
	clusterTypeDetails
}

type clusterTypeDetails struct {
	ControlPlaneType       types.String                `tfsdk:"control_plane_type"`
	K0sNetworkProvider     types.String                `tfsdk:"k0s_network_provider"`
	NetworkOperatorProfile types.String                `tfsdk:"network_operator_profile"`
	DisplayName            types.String                `tfsdk:"display_name"`
	Description            types.String                `tfsdk:"description"`
	Status                 types.String                `tfsdk:"status"`
	Version                types.Int64                 `tfsdk:"version"`
	SelfLink               types.String                `tfsdk:"self_link"`
	K8sVersion             types.String                `tfsdk:"kubernetes_version"`
	NodePools              []clusterTypePoolEntryModel `tfsdk:"node_pools"`
}

type clusterTypePoolEntryModel struct {
	ID               types.String      `tfsdk:"id"`
	DisplayName      types.String      `tfsdk:"display_name"`
	Role             types.String      `tfsdk:"role"`
	MachineType      types.String      `tfsdk:"machine_type"`
	NodeCountDefault types.Int64       `tfsdk:"node_count_default"`
	NodeCountMin     types.Int64       `tfsdk:"node_count_min"`
	NodeCountMax     types.Int64       `tfsdk:"node_count_max"`
	Labels           map[string]string `tfsdk:"labels"`
	Taints           []nodeTaintModel  `tfsdk:"taints"`
}

func (d *clusterTypeDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "One ClusterType, including its node pools.\n\nThe catalog list omits node pools. This data " +
			"source gives the pool IDs, purposes and allowed node counts. Use the IDs as keys in the " +
			"cluster's `node_pool` map.\n\nThe provider reads the latest `available` version. " +
			"If API 1.3 returns a newer draft or deprecated version, the provider checks the version history. " +
			"When no version is available, the data source shows the latest version for inspection only.\n\nThe `self_link` points to the ClusterType. " +
			"A cluster created from that link uses the latest available version at creation time. " +
			"To select a specific version, use the version link from `k0rdent_cluster_type_version`.",
		Attributes: map[string]schema.Attribute{
			"id":            requiredDataSourceID(descClusterTypeID),
			nameRegion:      optionalDataSourceID(descRegionRead),
			nameDisplayName: computedString(descDisplayName),
			nameDescription: computedString(descOptionalFreeForm),
			nameStatus: computedString("Lifecycle status of the version read: `available`, or `draft` or " +
				"`deprecated` for a ClusterType with no `available` version, which a cluster " +
				"can't be created from."),
			nameVersion: computedInt64("Sequential number of the version read, for display: the latest " +
				"`available` version, or the latest version when none is `available`."),
			nameSelfLink: computedString("Reference to this ClusterType, for a cluster's `cluster_type`. " +
				"Head-scoped: a cluster created from it binds the latest `available` version " +
				"at create time. While the ClusterType has no `available` version, a create " +
				"from it is refused."),
			nameKubernetesVersion: computedString("The k0s version specified by the version read, as `vX.Y.Z` or `vX.Y.Z+k0s.N`. Null for a ClusterType that does not use Kubernetes."),
			nameNodePools:         computedObjectList("Node pools defined at the version read. Sorted by `id`.", clusterTypePoolAttributes()),
		},
	}
	addClusterTypeSettings(resp.Schema.Attributes)
	documentDataSourceSchema(&resp.Schema, &resp.Diagnostics)
}

func addClusterTypeSettings(attrs map[string]schema.Attribute) {
	attrs["control_plane_type"] = computedString("Control plane topology. `hcp` runs in a management cluster and `standalone` uses dedicated nodes in the workload cluster. Null when omitted.")
	attrs["k0s_network_provider"] = computedString("Network provider (CNI) configured for k0s. Null when omitted.")
	attrs["network_operator_profile"] = computedString("Network operator profile for this version. Null when the version specifies no profile.")
}

func clusterTypePoolAttributes() map[string]schema.Attribute {
	return map[string]schema.Attribute{
		"id": computedString("Pool slug. This is the key a cluster's or instance group's " +
			"`node_pool` map uses."),
		nameDisplayName: computedString("Optional display name."),
		"role": computedString("`control-plane` or `worker`. Control-plane pools can't be " +
			"scaled."),
		"machine_type": computedString("Reference to the MachineType backing this pool." +
			knownGap("A name only. A tenant can't read what hardware or image it is.")),
		"node_count_default": computedInt64("Count used when a cluster does not override this pool. " +
			"Null means a cluster must supply one."),
		"node_count_min": computedInt64("Lowest count this pool accepts. Null means no floor above zero."),
		"node_count_max": computedInt64("Highest count this pool accepts. Null means unbounded."),
		nameLabels:       computedStringMap("Kubernetes labels defined for this pool in the ClusterType version. Null if none are defined."),
		nameTaints: computedObjectList("Kubernetes taints defined for this pool in the ClusterType version. Null if none are defined.", map[string]schema.Attribute{
			nameTaintKey:   computedString("Kubernetes taint key defined for this pool in the ClusterType version."),
			nameTaintValue: computedString("Value associated with the taint key. Null when the taint has no value."),
			nameTaintEffect: computedString("What happens to pods that don't tolerate this taint: " +
				"`NoSchedule`, `PreferNoSchedule` or `NoExecute`."),
		}),
	}
}

func (d *clusterTypeDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data clusterTypeModel
	if !getDataSourceConfig(ctx, req.Config, &data, &resp.Diagnostics) {
		return
	}
	region, ok := resolveRegion(d.meta, data.Region, &resp.Diagnostics)
	if !ok {
		return
	}

	got, answer, err := d.meta.clusterTypeScope().Client.GetClusterType(ctx, region, data.ID.ValueString(), includeUnavailable)
	httpResp, body, err := sdkHTTPResult(answer, err)
	if err != nil || got == nil {
		addAPIError(&resp.Diagnostics, "read the cluster type", httpResp, body, err)
		return
	}
	data.Region = types.StringValue(region)
	if got.Status == k0rdent.ClusterTypeVersionStatusDraft || got.Status == k0rdent.ClusterTypeVersionStatusDeprecated {
		// API v1.3.1 returns the literal head. Unpinned creates bind the newest
		// available version. Unpaged history is complete and oldest first.
		status := k0rdent.ClusterTypeVersionStatusAvailable
		params := k0rdent.ListClusterTypeVersionsParams{Status: &status}
		id := data.ID.ValueString()
		versions, complete := listVersions(ctx, d.meta, region, id, &params, &resp.Diagnostics)
		if !complete {
			return
		}
		if len(versions) > 0 {
			snapshot, ok := readHistoryVersion(ctx, d.meta, region, id, versions[len(versions)-1], &resp.Diagnostics)
			if !ok {
				return
			}
			snapshot.SelfLink = got.SelfLink
			got = &snapshot
		}
	}
	d.meta.rememberPoolCatalog(*got)
	data.clusterTypeDetails = clusterTypeDetailsFrom(*got)
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func clusterTypeDetailsFrom(ct template.ClusterType) clusterTypeDetails {
	var data clusterTypeDetails
	data.DisplayName = types.StringValue(ct.DisplayName)
	data.Description = stringOrNull(ct.Description)
	data.Status = types.StringValue(string(ct.Status))
	data.SelfLink = stringOrNull(ct.SelfLink)
	data.Version = int64OrNull(ct.Version)
	data.K8sVersion = stringOrNull(ct.K0sVersion())
	if k8s := ct.K8s; k8s != nil {
		topology := string(k8s.ControlPlane.Type)
		data.ControlPlaneType = textOrNull(&topology)
		data.K0sNetworkProvider = textOrNull(&k8s.K0sNetworkProvider)
		data.NetworkOperatorProfile = textOrNull(k8s.NetworkOperatorProfile)
	}

	data.NodePools = make([]clusterTypePoolEntryModel, 0, len(ct.NodePools))
	for _, p := range ct.NodePools {
		data.NodePools = append(data.NodePools, clusterTypePoolEntryModel{
			ID:               types.StringValue(p.Id),
			DisplayName:      stringOrNull(p.DisplayName),
			Role:             types.StringValue(string(p.Role)),
			MachineType:      types.StringValue(p.MachineType),
			NodeCountDefault: int64OrNull(p.NodeCountDefault),
			NodeCountMin:     int64OrNull(p.NodeCountMin),
			NodeCountMax:     int64OrNull(p.NodeCountMax),
			Labels:           nodeLabelsFromAPI(p.Labels),
			Taints:           nodeTaintsFromAPI(p.Taints),
		})
	}
	slices.SortStableFunc(data.NodePools, func(a, b clusterTypePoolEntryModel) int {
		return cmp.Compare(a.ID.ValueString(), b.ID.ValueString())
	})
	return data
}

// API v1.3.2 and later report the latest available version and hide types
// without one unless explicitly requested.
func includeUnavailable(_ context.Context, req *http.Request) error {
	q := req.URL.Query()
	q.Set("includeUnavailable", "true")
	req.URL.RawQuery = q.Encode()
	return nil
}

func (d *clusterTypesDataSource) ValidateConfig(ctx context.Context, req datasource.ValidateConfigRequest, resp *datasource.ValidateConfigResponse) {
	var data clusterTypesModel
	if !getDataSourceConfig(ctx, req.Config, &data, &resp.Diagnostics) {
		return
	}
	asksForDeprecatedOnly := !data.Status.IsUnknown() && data.Status.ValueString() == string(k0rdent.ClusterTypeVersionStatusDeprecated)
	if !asksForDeprecatedOnly || !hasKnownValue(data.IncludeDeprecated) || data.IncludeDeprecated.ValueBool() {
		return
	}
	resp.Diagnostics.AddAttributeError(path.Root("include_deprecated"), "Deprecated types excluded and asked for",
		"`status = \"deprecated\"` asks for deprecated types only, and `include_deprecated = false` "+
			"leaves them out, so the list would always be empty. Remove `include_deprecated`: "+
			"`status = \"deprecated\"` already asks the platform for them.")
}
