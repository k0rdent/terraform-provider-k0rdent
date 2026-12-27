package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/quota"
)

var (
	_ datasource.DataSource              = (*tenantQuotaDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*tenantQuotaDataSource)(nil)
	_ datasource.DataSource              = (*projectQuotaDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*projectQuotaDataSource)(nil)
)

const (
	tenantQuotaDataSourceSuffix  = "tenant_quota"
	projectQuotaDataSourceSuffix = "project_quota"
)

func newTenantQuotaDataSource() datasource.DataSource {
	return &tenantQuotaDataSource{dataSourceBase: dataSourceBase{suffix: tenantQuotaDataSourceSuffix}}
}
func newProjectQuotaDataSource() datasource.DataSource {
	return &projectQuotaDataSource{dataSourceBase: dataSourceBase{suffix: projectQuotaDataSourceSuffix}}
}

type tenantQuotaDataSource struct{ dataSourceBase }
type projectQuotaDataSource struct{ dataSourceBase }

type tenantQuotaModel struct {
	OrganizationID types.String                   `tfsdk:"organization_id"`
	Profile        types.String                   `tfsdk:"profile"`
	Dimensions     map[string]quotaDimensionModel `tfsdk:"dimensions"`
}

type projectQuotaModel struct {
	tenantQuotaModel
	ProjectID types.String `tfsdk:"project_id"`
}

type quotaDimensionModel struct {
	Unit         types.String      `tfsdk:"unit"`
	Enforced     types.Bool        `tfsdk:"enforced"`
	OverLimit    types.Bool        `tfsdk:"over_limit"`
	Headroom     types.Int64       `tfsdk:"headroom"`
	BindingScope types.String      `tfsdk:"binding_scope"`
	Scopes       []quotaScopeModel `tfsdk:"scopes"`
}

type quotaScopeModel struct {
	Scope     types.String `tfsdk:"scope"`
	TargetID  types.String `tfsdk:"target_id"`
	Limit     types.Int64  `tfsdk:"limit"`
	Used      types.Int64  `tfsdk:"used"`
	Headroom  types.Int64  `tfsdk:"headroom"`
	OverLimit types.Bool   `tfsdk:"over_limit"`
}

func quotaAttributes() map[string]schema.Attribute {
	return map[string]schema.Attribute{
		nameOrganizationID: requiredDataSourceID("Organization to read. The `" +
			ResourceName(projectsDataSourceSuffix) + "` data source reports it per project."),
		"profile": computedString("Name of the quota profile assigned at this view's own target. Null " +
			"when that target has no active assignment."),
		"dimensions": computedObjectMap("One entry per quota dimension that some scope limits, or that is "+
			"enforced and has recorded usage, keyed by dimension name, for example "+
			"`dimensions[\"node_count\"].headroom`.",
			map[string]schema.Attribute{
				"unit": computedString("Unit of every limit, usage and headroom figure in this entry."),
				"enforced": computedBool("Whether admission refuses past this dimension's limits. When " +
					"false the limits are recorded but nothing refuses past them, and `used` and " +
					"`headroom` are null at every scope: unmeasured is not zero."),
				nameOverLimit: computedBool("Whether usage exceeds at least one scope's limit."),
				nameHeadroom: computedInt64("How much more fits: the smallest headroom across the scopes " +
					"that cap this dimension. Null when no scope caps it or it is not enforced. " +
					"This is a limit, not availability: headroom does not mean the hardware is free."),
				"binding_scope": computedString("The scope `headroom` came from, `tenant` or `project`. Null " +
					"exactly when `headroom` is."),
				nameScopes: computedObjectList("The scopes that apply, broadest first, in the platform's "+
					"order: the organization (`tenant`) always, then the project when it has an "+
					"assignment of its own.",
					map[string]schema.Attribute{
						nameScope:     computedString("`tenant` for the organization, `project` for a project."),
						"target_id":   computedString("The organization or project the scope belongs to."),
						nameLimit:     computedInt64("The scope's cap. Null when the scope does not cap this dimension."),
						"used":        computedInt64("Usage recorded at this scope, summed across regions. Null when the dimension is not enforced."),
						nameHeadroom:  computedInt64("Remaining under this scope's limit. Null when there is no limit or the dimension is not enforced."),
						nameOverLimit: computedBool("Whether usage exceeds this scope's limit, which happens when a limit is lowered below current usage."),
					}),
			}),
	}
}

func (d *tenantQuotaDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "What an organization is allowed and what it has used, per quota " +
			"dimension. There is no capacity read on the public API, so this is a limit, not " +
			"availability.",
		Attributes: quotaAttributes(),
	}
	documentDataSourceSchema(&resp.Schema, &resp.Diagnostics)
}

func (d *projectQuotaDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	attrs := quotaAttributes()
	attrs["project_id"] = requiredDataSourceID("Project to read, within `organization_id`.")
	resp.Schema = schema.Schema{
		MarkdownDescription: "A project's quota: the organization's scope and, when the project has " +
			"an assignment of its own, the project's. The two are independent gates, so " +
			"`headroom` is the smaller of them and `binding_scope` names which.",
		Attributes: attrs,
	}
	documentDataSourceSchema(&resp.Schema, &resp.Diagnostics)
}

type quotaScope struct{ Client quota.Catalog }

func (m *Meta) quotaScope() quotaScope {
	return quotaScope{Client: quota.Catalog{Wire: m.Client.ClientInterface}}
}

func (d *tenantQuotaDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data tenantQuotaModel
	if !getDataSourceConfig(ctx, req.Config, &data, &resp.Diagnostics) || !providerConfigured(d.meta, &resp.Diagnostics) {
		return
	}
	view, err := d.meta.quotaScope().Client.GetTenantQuota(ctx, data.OrganizationID.ValueString())
	if err != nil {
		addWaitError(&resp.Diagnostics, "Could not read the tenant quota", err)
		return
	}
	data.Profile, data.Dimensions = quotaViewFrom(view)
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func (d *projectQuotaDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data projectQuotaModel
	if !getDataSourceConfig(ctx, req.Config, &data, &resp.Diagnostics) || !providerConfigured(d.meta, &resp.Diagnostics) {
		return
	}
	view, err := d.meta.quotaScope().Client.GetProjectQuota(ctx, data.OrganizationID.ValueString(), data.ProjectID.ValueString())
	if err != nil {
		addWaitError(&resp.Diagnostics, "Could not read the project quota", err)
		return
	}
	data.Profile, data.Dimensions = quotaViewFrom(view)
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func quotaViewFrom(view k0rdent.TenantQuotaView) (types.String, map[string]quotaDimensionModel) {
	dimensions := map[string]quotaDimensionModel{}
	for _, row := range view.Dimensions {
		scopes := make([]quotaScopeModel, 0, len(row.Scopes))
		for _, s := range row.Scopes {
			scopes = append(scopes, quotaScopeModel{
				Scope:     types.StringValue(string(s.Scope)),
				TargetID:  types.StringValue(s.TargetId),
				Limit:     int64OrNull(s.Limit),
				Used:      int64OrNull(s.Used),
				Headroom:  int64OrNull(s.Headroom),
				OverLimit: types.BoolValue(s.OverLimit),
			})
		}
		dimensions[row.Dimension] = quotaDimensionModel{
			Unit:         types.StringValue(row.Unit),
			Enforced:     types.BoolValue(row.Enforced),
			OverLimit:    types.BoolValue(row.OverLimit),
			Headroom:     int64OrNull(row.Headroom),
			BindingScope: enumOrNull(row.BindingScope),
			Scopes:       scopes,
		}
	}
	return stringOrNull(quota.ProfileDisplayName(view)), dimensions
}
