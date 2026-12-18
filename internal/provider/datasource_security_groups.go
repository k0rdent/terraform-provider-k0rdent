package provider

import (
	"cmp"
	"context"
	"sort"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/securitygroup"
)

var (
	_ datasource.DataSource              = (*securityGroupsDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*securityGroupsDataSource)(nil)
	_ datasource.DataSource              = (*effectiveSecurityGroupsDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*effectiveSecurityGroupsDataSource)(nil)
	_ datasource.DataSource              = (*vpcPeeringsDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*vpcPeeringsDataSource)(nil)
)

const (
	securityGroupsDataSourceSuffix          = nameSecurityGroups
	effectiveSecurityGroupsDataSourceSuffix = "effective_security_groups"
	vpcPeeringsDataSourceSuffix             = "vpc_peerings"
)

func newSecurityGroupsDataSource() datasource.DataSource { return &securityGroupsDataSource{} }
func newEffectiveSecurityGroupsDataSource() datasource.DataSource {
	return &effectiveSecurityGroupsDataSource{}
}
func newVPCPeeringsDataSource() datasource.DataSource { return &vpcPeeringsDataSource{} }

type securityGroupsDataSource struct{ meta *Meta }
type effectiveSecurityGroupsDataSource struct{ meta *Meta }
type vpcPeeringsDataSource struct{ meta *Meta }

type securityGroupReadFields struct {
	RuleCount types.Int64  `tfsdk:"rule_count"`
	OwnerKind types.String `tfsdk:"owner_kind"`
	State     types.String `tfsdk:"state"`
	SelfLink  types.String `tfsdk:"self_link"`
}

func securityGroupFieldsFrom(g securitygroup.Group) securityGroupReadFields {
	return securityGroupReadFields{
		RuleCount: int64OrNull(g.RuleCount),
		OwnerKind: enumOrNull(g.OwnerKind),
		State:     enumOrNull(g.State),
		SelfLink:  stringOrNull(g.SelfLink),
	}
}

type securityGroupSummaryModel struct {
	ID          types.String `tfsdk:"id"`
	DisplayName types.String `tfsdk:"display_name"`
	Tags        types.Map    `tfsdk:"tags"`
	securityGroupReadFields
}

type securityGroupsModel struct {
	Region           types.String                `tfsdk:"region"`
	Project          types.String                `tfsdk:"project"`
	OnlyTenantOwned  types.Bool                  `tfsdk:"only_tenant_owned"`
	Tags             types.Map                   `tfsdk:"tags"`
	DisplayNameRegex types.String                `tfsdk:"display_name_regex"`
	State            types.String                `tfsdk:"state"`
	SecurityGroups   []securityGroupSummaryModel `tfsdk:"security_groups"`
	IDs              types.List                  `tfsdk:"ids"`
}

type effectiveGroupModel struct {
	ID       types.String `tfsdk:"id"`
	Source   types.String `tfsdk:"source"`
	SourceID types.String `tfsdk:"source_id"`
	Rules    types.Int64  `tfsdk:"rule_count"`
}

type effectiveVPCModel struct {
	ID             types.String          `tfsdk:"id"`
	SecurityGroups []effectiveGroupModel `tfsdk:"security_groups"`
}

type effectiveSecurityGroupsModel struct {
	Region     types.String        `tfsdk:"region"`
	Project    types.String        `tfsdk:"project"`
	ObjectKind types.String        `tfsdk:"object_kind"`
	ObjectID   types.String        `tfsdk:"object_id"`
	VPCs       []effectiveVPCModel `tfsdk:"vpcs"`
}

type peeringSummaryModel struct {
	peeringReadFields

	ID          types.String `tfsdk:"id"`
	DisplayName types.String `tfsdk:"display_name"`
	Tags        types.Map    `tfsdk:"tags"`
}

type vpcPeeringsModel struct {
	Region           types.String          `tfsdk:"region"`
	Project          types.String          `tfsdk:"project"`
	VPC              types.String          `tfsdk:"vpc"`
	Tags             types.Map             `tfsdk:"tags"`
	DisplayNameRegex types.String          `tfsdk:"display_name_regex"`
	State            types.String          `tfsdk:"state"`
	Peerings         []peeringSummaryModel `tfsdk:"peerings"`
}

func (d *securityGroupsDataSource) Metadata(_ context.Context, _ datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = ResourceName(securityGroupsDataSourceSuffix)
}

func (d *securityGroupsDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Every security group in a project, including the platform-owned " +
			"default group of each VPC.\n\n" +
			"A group with `owner_kind` set is the platform's. It cannot be modified or deleted, " +
			"and attaching it anywhere but its own VPC is refused.",
		Attributes: map[string]schema.Attribute{
			nameRegion:  dataSourceRegionAttribute(),
			nameProject: dataSourceProjectAttribute(),
			"only_tenant_owned": schema.BoolAttribute{
				Optional: true,
				MarkdownDescription: "Return only the groups with no `owner_kind`, which are the " +
					"ones a `" + ResourceName(securityGroupResourceSuffix) + "` can manage. " +
					"Filtered in the provider: the list operation takes no filter for it.",
			},
			"tags":               tagsFilterAttribute("groups"),
			nameDisplayNameRegex: displayNameRegexAttribute("groups"),
			nameState:            stateFilterAttribute("groups", nameState, securityGroupStatesFilter, true),
			nameSecurityGroups: schema.ListNestedAttribute{
				Computed: true,
				MarkdownDescription: "The groups, sorted by `id`, which is the group's name and never changes. The order survives an " +
					"upstream reorder. Inserting a group shifts every later index. Drive dependent resources with " +
					"`for_each`. An index such as `security_groups[0]` can point at another group later.",
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"id":            schema.StringAttribute{Computed: true, MarkdownDescription: "The group's name."},
						nameDisplayName: readDisplayNameAttribute(),
						"tags":          listedTagsAttribute(),
						nameRuleCount:   schema.Int64Attribute{Computed: true, MarkdownDescription: "Rules in the group, ingress plus egress."},
						nameOwnerKind:   schema.StringAttribute{Computed: true, MarkdownDescription: "`vpc` on a platform-owned default group, null on a tenant's own."},
						nameState:       readStateAttribute(),
						nameSelfLink:    readSelfLinkAttribute(),
					},
				},
			},
			"ids": schema.ListAttribute{
				Computed:    true,
				ElementType: types.StringType,
				MarkdownDescription: "Just the ids, for `for_each` and `contains`. Sorted by " +
					"`id`, the same positions as `security_groups`.",
			},
		},
	}
	documentDataSourceSchema(&resp.Schema)
}

func (d *securityGroupsDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (d *securityGroupsDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data securityGroupsModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	target, ok := resolveScope(d.meta, data.Region, data.Project, &resp.Diagnostics)
	if !ok {
		return
	}

	filter, diags := readObjectFilter(ctx, data.Tags, data.DisplayNameRegex, data.State)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	var params k0rdent.ListSecurityGroupsParams
	if filter.state != "" {
		state := k0rdent.ListSecurityGroupsParamsState(filter.state)
		params.State = &state
	}

	groups, ok := listSecurityGroups(ctx, d.meta, target, params, &resp.Diagnostics)
	if !ok {
		return
	}

	data.Region = types.StringValue(target.region)
	data.Project = types.StringValue(target.project)
	data.SecurityGroups = []securityGroupSummaryModel{}
	for _, g := range securitygroup.SelectByID(groups, data.OnlyTenantOwned.ValueBool()) {
		tags := tagAnswerOfRequired(g.Tags)
		if !filter.keeps(filterSubject{tags: tags.tags, displayName: g.DisplayName, state: stateString(g.State)}) {
			continue
		}
		data.SecurityGroups = append(data.SecurityGroups, securityGroupSummaryModel{
			ID:                      types.StringValue(g.Id),
			DisplayName:             stringOrNull(g.DisplayName),
			Tags:                    tags.forList(),
			securityGroupReadFields: securityGroupFieldsFrom(g),
		})
	}

	list, diags := listedIDs(ctx, data.SecurityGroups, func(g securityGroupSummaryModel) types.String { return g.ID })
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	data.IDs = list

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func (d *effectiveSecurityGroupsDataSource) Metadata(_ context.Context, _ datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = ResourceName(effectiveSecurityGroupsDataSourceSuffix)
}

func (d *effectiveSecurityGroupsDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "The security groups that actually filter one object's interfaces, merged and in the order the " +
			"fabric applies them.\n\nA `cluster` or `instance_group` read returns the merged set: the " +
			"object's own binding plus the floor of every VPC created with it. A `vpc` read returns only " +
			"that VPC's own binding, because the owner's groups filter traffic there too and are read from " +
			"the owner.\n\nAn empty list for a VPC means nothing filters interfaces in it. An empty result is " +
			"valid. Fabrics without security group support always return empty, because they can't enforce " +
			"either binding.",
		Attributes: map[string]schema.Attribute{
			nameRegion:  dataSourceRegionAttribute(),
			nameProject: dataSourceProjectAttribute(),
			"object_kind": schema.StringAttribute{
				Required: true,
				MarkdownDescription: enumProse(k0rdent.ListSecurityGroupsEffectiveParamsObjectKindValues()) +
					". Both this and `object_id` are required: the answer is only meaningful for one named object.",
				Validators: []validator.String{oneOfEnum(k0rdent.ListSecurityGroupsEffectiveParamsObjectKindValues())},
			},
			"object_id": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Id of the object to report on.",
				Validators:          idValidators(),
			},
			"vpcs": schema.ListNestedAttribute{
				Computed:            true,
				MarkdownDescription: "One block per VPC the object's interfaces sit in, sorted by `id`.",
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"id": schema.StringAttribute{Computed: true, MarkdownDescription: "The VPC's id."},
						nameSecurityGroups: schema.ListNestedAttribute{
							Computed: true,
							MarkdownDescription: "The groups reaching interfaces in this VPC, " +
								"owner-bound first and then the VPC's own, deduplicated. Order is " +
								"precedence, so this is the one list here the provider does not " +
								"sort: an earlier group wins over a later one.",
							NestedObject: schema.NestedAttributeObject{
								Attributes: map[string]schema.Attribute{
									"id": schema.StringAttribute{Computed: true, MarkdownDescription: "The group's id."},
									"source": schema.StringAttribute{
										Computed: true,
										MarkdownDescription: "What bound it: `cluster`, `instance_group` or `vpc`. " +
											"This is how you tell a group you attached to the VPC from one the owner carries.",
									},
									"source_id":   schema.StringAttribute{Computed: true, MarkdownDescription: "Id of the object that bound it."},
									nameRuleCount: schema.Int64Attribute{Computed: true, MarkdownDescription: "Rules in the group."},
								},
							},
						},
					},
				},
			},
		},
	}
	documentDataSourceSchema(&resp.Schema)
}

func (d *effectiveSecurityGroupsDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (d *effectiveSecurityGroupsDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data effectiveSecurityGroupsModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	target, ok := resolveScope(d.meta, data.Region, data.Project, &resp.Diagnostics)
	if !ok {
		return
	}

	params := k0rdent.ListSecurityGroupsEffectiveParams{
		ObjectKind: k0rdent.ListSecurityGroupsEffectiveParamsObjectKind(data.ObjectKind.ValueString()),
		ObjectId:   data.ObjectID.ValueString(),
	}
	got, err := d.meta.networkScope().Client.ListSecurityGroupsEffective(ctx, target.region, target.project, &params)
	bindings := got.GetJSON200()
	if err != nil || bindings == nil {
		httpResp, body := got.HTTPResult()
		addAPIError(&resp.Diagnostics, "read the effective security groups", httpResp, body, err)
		return
	}

	data.Region = types.StringValue(target.region)
	data.Project = types.StringValue(target.project)
	data.VPCs = []effectiveVPCModel{}
	sort.SliceStable(bindings.Vpcs, func(i, j int) bool {
		return bindings.Vpcs[i].Id < bindings.Vpcs[j].Id
	})
	for _, v := range bindings.Vpcs {
		entry := effectiveVPCModel{
			ID:             types.StringValue(v.Id),
			SecurityGroups: []effectiveGroupModel{},
		}
		for _, g := range v.SecurityGroups {
			entry.SecurityGroups = append(entry.SecurityGroups, effectiveGroupModel{
				ID:       types.StringValue(g.Id),
				Source:   types.StringValue(string(g.Source)),
				SourceID: types.StringValue(g.SourceId),
				Rules:    types.Int64Value(g.RuleCount),
			})
		}
		data.VPCs = append(data.VPCs, entry)
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func (d *vpcPeeringsDataSource) Metadata(_ context.Context, _ datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = ResourceName(vpcPeeringsDataSourceSuffix)
}

func (d *vpcPeeringsDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Every peering declared under one VPC.\n\n**Only the ones this project created.** The remote " +
			"project's peering does not appear in this list, even when it points to your VPC. The list " +
			"can't confirm whether both sides exist.",
		Attributes: map[string]schema.Attribute{
			nameRegion:  dataSourceRegionAttribute(),
			nameProject: dataSourceProjectAttribute(),
			"vpc": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Id of the local VPC whose peerings to read.",
				Validators:          []validator.String{urlSafeIdentifier},
			},
			"tags":               tagsFilterAttribute("peerings"),
			nameDisplayNameRegex: displayNameRegexAttribute("peerings"),
			nameState:            stateFilterAttribute("peerings", nameState, peeringStatesFilter, false),
			"peerings": schema.ListNestedAttribute{
				Computed: true,
				MarkdownDescription: "The peerings, sorted by `id`, then `remote_vpc`. Stable " +
					"under a reorder upstream but not under an insertion, so reach a peering " +
					"with `for_each` rather than `peerings[0]`.",
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"id":            schema.StringAttribute{Computed: true, MarkdownDescription: "The peering's name."},
						nameDisplayName: readDisplayNameAttribute(),
						"tags":          listedTagsAttribute(),
						nameRemoteVPC:   schema.StringAttribute{Computed: true, MarkdownDescription: "Reference to the counterpart VPC."},
						nameState: schema.StringAttribute{
							Computed:            true,
							MarkdownDescription: "State of this side only. `active` does not mean traffic flows.",
						},
						nameSelfLink: readSelfLinkAttribute(),
					},
				},
			},
		},
	}
	documentDataSourceSchema(&resp.Schema)
}

func (d *vpcPeeringsDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (d *vpcPeeringsDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data vpcPeeringsModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	target, ok := resolveScope(d.meta, data.Region, data.Project, &resp.Diagnostics)
	if !ok {
		return
	}
	vpc := data.VPC.ValueString()

	peerings, ok := listVPCPeerings(ctx, d.meta, target, vpc, &resp.Diagnostics)
	if !ok {
		return
	}

	filter, diags := readObjectFilter(ctx, data.Tags, data.DisplayNameRegex, data.State)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	data.Region = types.StringValue(target.region)
	data.Project = types.StringValue(target.project)
	data.Peerings = []peeringSummaryModel{}
	sort.SliceStable(peerings, func(i, j int) bool {
		return cmp.Or(
			cmp.Compare(deref(peerings[i].Id), deref(peerings[j].Id)),
			cmp.Compare(deref(peerings[i].RemoteVpc), deref(peerings[j].RemoteVpc)),
		) < 0
	})
	for _, p := range peerings {
		tags := tagAnswerOf(p.Tags)
		if !filter.keeps(filterSubject{tags: tags.tags, displayName: p.DisplayName, state: stateString(p.State)}) {
			continue
		}
		data.Peerings = append(data.Peerings, peeringSummaryModel{
			ID:                types.StringValue(deref(p.Id)),
			DisplayName:       stringOrNull(p.DisplayName),
			Tags:              tags.forList(),
			peeringReadFields: peeringFieldsFrom(p),
		})
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}
