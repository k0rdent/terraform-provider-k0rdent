package provider

import (
	"context"
	"fmt"
	"os"
	"sync"

	"github.com/hashicorp/terraform-plugin-framework/action"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/ephemeral"
	"github.com/hashicorp/terraform-plugin-framework/list"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

var (
	_ provider.Provider                       = (*aiProvider)(nil)
	_ provider.ProviderWithEphemeralResources = (*aiProvider)(nil)
	_ provider.ProviderWithListResources      = (*aiProvider)(nil)
	_ provider.ProviderWithActions            = (*aiProvider)(nil)
)

// Unexported because the framework only sees it through New, and named for the
// product rather than the Terraform type name so a rename does not reach it.
type aiProvider struct {
	// Stamped at build time, and reported in the user agent the client sends.
	version string

	// Tests replace it, which is why it's a field rather than a second public
	// constructor.
	lookupEnv func(string) string

	// default_tags as Configure resolved the block, for this provider's resources'
	// plan modifiers. See providerDefaults.
	defaults     *providerDefaults
	defaultsOnce sync.Once
}

// Made on first use so a provider built in a test without New has one too.
func (p *aiProvider) sharedDefaults() *providerDefaults {
	p.defaultsOnce.Do(func() { p.defaults = &providerDefaults{} })
	return p.defaults
}

func (p *aiProvider) getenv() func(string) string {
	if p.lookupEnv != nil {
		return p.lookupEnv
	}
	return os.Getenv
}

// New returns the constructor Terraform's plugin server expects.
func New(version string) func() provider.Provider {
	return func() provider.Provider {
		return &aiProvider{version: version}
	}
}

// Metadata reports the type name from a single constant (names.go), since this
// decides what users write in `required_providers` and what every resource name
// starts with.
func (p *aiProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = ProviderTypeName
	resp.Version = p.version
}

// fallsBack says an attribute falls back to the variable named by suffix,
// then to def unless def is empty, as one clause of its description.
func fallsBack(suffix, def string) string {
	clause := "Falls back to the `" + EnvVar(suffix) + "` environment variable"
	if def != "" {
		clause += ", then to `" + def + "`"
	}
	return clause
}

// Schema declares the provider-level configuration block.
//
// Region and project are URL path segments; organization is neither, and is omitted
// because the caller never sends it: the gateway resolves the owning organization
// from the membership tree in the validated token, stripping any `x-k0r-*` header a
// client sets.
//
// Credentials have no attribute at all, since `Sensitive: true` controls display
// and not persistence. Reading them from the environment keeps the secret out of a
// `.tf` file and out of a plan saved by `terraform plan -out`, at the cost of not
// being wireable from a variable or a vault data source:
//
//	<PREFIX>_CLIENT_ID + <PREFIX>_CLIENT_SECRET   service account (supported)
//	<PREFIX>_API_KEY                              API key (discouraged)
func (p *aiProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages k0rdent AI infrastructure through the k0rdent AI API.\n\n" +
			"Credentials are read from the environment and cannot be set here — see the " +
			"provider documentation for why, and for how to obtain a service account.\n\n" +
			"A few values still have to be written as literals, because no read a tenant " +
			"credential can make supplies them. The [hardcoded values](" + HardcodedValuesIndexLink +
			") guide names each known gap and the side that has to change.",
		Attributes: map[string]schema.Attribute{
			"endpoint": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Base URL of the k0rdent AI API, for example `" + DefaultEndpoint + "`. " +
					fallsBack(envEndpoint, DefaultEndpoint) + ", which is the contract's declared server and has not been " +
					"verified against any landscape.",
			},
			nameRegion: schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Region id for regional resources, used as the `{region}` URL segment. " +
					fallsBack(envRegion, "") + ". " +
					"Ids are operator-declared and deployment-specific; read them from `" + regionsOperation + "`, " +
					"where each entry's `id` is this value. It's also the region a new `" +
					ResourceName(projectResourceSuffix) + "` defaults to, so in practice it's the region your " +
					"project lives in. `" + globalRegion + "` is the control-plane tier, which the provider " +
					"addresses on its own for authentication and IAM, and is a region only on an installation " +
					"that runs compute under it, where the regions list reports it with `hosts_projects`. " +
					"Optional, because discovering a valid id requires a configured provider.",
			},
			nameProject: schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Project slug for project-scoped resources, used as the `{project}` URL segment. " +
					fallsBack(envProject, "") + ". " +
					"This is the project's `id`, as the `" + ResourceName(projectsDataSourceSuffix) + "` data source reports it. " +
					"Optional, because the region-wide catalogs are not project-scoped.",
			},
			"operation_timeout": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "How long to wait for an asynchronous change — a cluster create, a scale, " +
					"a destroy — to settle before giving up. A Go duration string such as `45m`. " +
					fallsBack(envOperationTimeout, DefaultOperationTimeout.String()) + ".\n\n" +
					"Unset, a cluster's and an instance group's create and delete wait up to `" +
					shortDuration(DefaultLongOperationTimeout) + "` instead, because building or freeing hardware can take " +
					"more than 2 hours. Set, it applies to those too.\n\n" +
					"A wait that runs out stops nothing on the platform. A create that stops waiting fails " +
					"and Terraform taints it: `terraform untaint` and then `terraform apply` wait for it. A " +
					"delete that stops waiting stays in state, and the next `terraform destroy` waits for it.",
			},
			defaultTagsAttribute: schema.MapAttribute{
				Optional:    true,
				ElementType: types.StringType,
				MarkdownDescription: "Tags for every resource this provider manages that carries `tags`. " +
					"Each of those resources shows the result in its computed `tags_all`: these with the " +
					"resource's own `tags` on top, a resource tag winning over a default with the same key. " +
					"Changing one here updates each resource in place, and removing one removes it, except " +
					"on a VPC peering, whose tags the API sets only at creation, and on a network or security " +
					"group the platform owns, which keeps its tags, with a warning. A value that isn't known " +
					"until apply is allowed. It leaves `tags_all` unknown in the plan, so every cluster, and every " +
					"network and security group the platform doesn't own, plans an in-place update, and at apply " +
					"one whose tags come out the same as before sends nothing. A VPC peering plans nothing. The key `" +
					createTokenTag() + "` is the provider's own and is refused.",
				Validators: []validator.Map{reservedTags},
			},
			deleteNonemptyAttribute: schema.BoolAttribute{
				Optional: true,
				MarkdownDescription: "Let a destroy delete a `" + ResourceName(projectResourceSuffix) + "` that still " +
					"holds clusters, instance groups, networks, security groups or file stores. " +
					fallsBack(envDeleteNonempty, "false") + ".\n\n" +
					"Left `false`, a project's destroy first lists what the project holds and fails, naming each " +
					"object, when anything is left. A VPC's default security group and a cluster's own network go " +
					"with their owner and don't count. It also fails when a list can't be read. Terraform deletes " +
					"what a configuration manages before the project, so whatever is left was most likely made " +
					"outside it.\n\n" +
					"It exists because deleting a project doesn't delete what it holds. The API keeps a deleted " +
					"project's objects under its id, a project made again with that id gets them back, and " +
					"deleting the project doesn't free the quota they use. Set it to `true` to delete the " +
					"project anyway. The destroy then names what's left in a warning and carries on.\n\n" +
					"It's read when the destroy runs, so it can be set in the same run as the destroy, without " +
					"an apply first.",
			},
			"poll_interval": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "How often to re-read a resource while waiting for it to settle. A Go " +
					"duration string such as `10s`. " + fallsBack(envPollInterval, DefaultPollInterval.String()) + ".",
			},
		},
	}
}

// Configure resolves the provider block against the environment, builds the
// generated client once, and hands it to resources and data sources.
//
// Nothing else: ADR D4 keeps waiting, polling, retrying and collapsed 404s out of
// the client, and the transport already holds the token and shares one mint, so
// there is no token handling here either.
func (p *aiProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var block providerBlock

	// A null configuration object is not a block with null attributes: decoding it
	// produces the framework's "always an error in the provider" diagnostic, which
	// tells the user to report a bug.
	if !req.Config.Raw.IsNull() {
		resp.Diagnostics.Append(req.Config.Get(ctx, &block)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}

	values, ok := block.values(&resp.Diagnostics)
	if !ok {
		return
	}

	getenv := p.getenv()
	settings, diags := resolveSettings(values, getenv)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	meta, err := newMeta(settings, UserAgent(p.version, req.TerraformVersion, getenv(appendUserAgentEnv)))
	if err != nil {
		// Local: nothing has been sent yet, so there is no upstream code.
		resp.Diagnostics.AddError(
			"Could not build the API client",
			fmt.Sprintf("Endpoint %q: %s", settings.Endpoint, err),
		)
		return
	}

	// An unknown here is allowed, and leaves each resource's tags_all unknown until
	// apply rather than failing the plan.
	meta.DefaultTags, diags = defaultTagsFrom(ctx, block.DefaultTags)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	p.sharedDefaults().store(meta.DefaultTags)

	resp.ResourceData = meta
	resp.DataSourceData = meta
	resp.EphemeralResourceData = meta
	resp.ListResourceData = meta
	resp.ActionData = meta
}

// providerBlock mirrors the schema. A Terraform configuration model, not an API
// type, so ADR D1 does not reach it.
type providerBlock struct {
	Endpoint         types.String `tfsdk:"endpoint"`
	Region           types.String `tfsdk:"region"`
	Project          types.String `tfsdk:"project"`
	OperationTimeout types.String `tfsdk:"operation_timeout"`
	PollInterval     types.String `tfsdk:"poll_interval"`
	DefaultTags      types.Map    `tfsdk:"default_tags"`

	DeleteNonemptyProjects types.Bool `tfsdk:"delete_nonempty_projects"`
}

// values flattens the block to plain strings, reporting any attribute whose value
// is not known yet.
//
// An unknown means a reference to something that does not exist until apply, where
// Terraform's own message is generic: naming the attribute and the environment
// variable that sidesteps it is the difference between a one-minute fix and a
// bisect.
func (b providerBlock) values(diags *diag.Diagnostics) (blockValues, bool) {
	unknown := func(name, envSuffix string, v interface{ IsUnknown() bool }) bool {
		if !v.IsUnknown() {
			return false
		}
		diags.AddAttributeError(
			path.Root(name),
			"Unknown provider configuration value",
			fmt.Sprintf(
				"`%s` is not known until apply, so the provider cannot be configured during plan.\n\n"+
					"Either give it a value that is known at plan time, or leave the attribute out and "+
					"set the %s environment variable instead.",
				name, EnvVar(envSuffix),
			),
		)
		return true
	}

	bad := unknown("endpoint", envEndpoint, b.Endpoint)
	bad = unknown(nameRegion, envRegion, b.Region) || bad
	bad = unknown(nameProject, envProject, b.Project) || bad
	bad = unknown("operation_timeout", envOperationTimeout, b.OperationTimeout) || bad
	bad = unknown("poll_interval", envPollInterval, b.PollInterval) || bad
	bad = unknown(deleteNonemptyAttribute, envDeleteNonempty, b.DeleteNonemptyProjects) || bad
	if bad {
		return blockValues{}, false
	}

	return blockValues{
		Endpoint:         b.Endpoint.ValueString(),
		Region:           b.Region.ValueString(),
		Project:          b.Project.ValueString(),
		OperationTimeout: b.OperationTimeout.ValueString(),
		PollInterval:     b.PollInterval.ValueString(),

		DeleteNonemptyProjects: b.DeleteNonemptyProjects.ValueBoolPointer(),
	}, true
}

// Resources returns every managed resource.
//
// Each entry's Metadata names itself with ResourceName("<suffix>"), never a literal,
// which is the rule the name audit enforces.
func (p *aiProvider) Resources(_ context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		newClusterResource,
		newInstanceGroupResource,
		newNetworkResource,
		newSubnetResource,
		newSecurityGroupResource,
		vpcPeeringResourceWith(p.sharedDefaults()),
		newVPCSecurityGroupsResource,
		newFileStoreResource,
		newProjectResource,
		newWebhookSubscriptionResource,
	}
}

// EphemeralResources returns every ephemeral resource. Secret-bearing surfaces
// live here: nothing in this list is written to state.
func (p *aiProvider) EphemeralResources(_ context.Context) []func() ephemeral.EphemeralResource {
	return []func() ephemeral.EphemeralResource{
		newClusterKubeconfigEphemeral,
	}
}

// ListResources returns every list resource, one for each managed resource whose
// platform type has a list operation a tenant can call. Each shares its managed
// resource's name, which is how Terraform pairs a `list` block's results with the
// resource and identity schemas.
func (p *aiProvider) ListResources(_ context.Context) []func() list.ListResource {
	return listResources()
}

// Actions returns every action. One runs only when a configuration invokes it, or
// binds it with `action_trigger`, which is what makes it the place for a side
// effect such as cancelling an operation. Needs Terraform 1.14.
func (p *aiProvider) Actions(_ context.Context) []func() action.Action {
	return []func() action.Action{
		newClusterCancelOperationAction,
		newInstancePowerAction,
	}
}

// DataSources returns every data source.
func (p *aiProvider) DataSources(_ context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{
		newRegionsDataSource,
		newProjectsDataSource,
		newProjectDataSource,
		newServiceAccountDataSource,
		newServiceAccountsDataSource,
		newServiceAccountCredentialsDataSource,
		newRolesDataSource,
		newOrganizationsDataSource,
		newOrganizationDataSource,
		newClusterDataSource,
		newClusterCandidatesDataSource,
		newInstanceGroupDataSource,
		newInstancesDataSource,
		newInstanceDataSource,
		newFileStoreDataSource,
		newNetworkDataSource,
		newSubnetDataSource,
		newSecurityGroupDataSource,
		newVPCPeeringDataSource,
		newClusterTypesDataSource,
		newClusterTypeDataSource,
		newClusterTypeVersionsDataSource,
		newClusterTypeVersionDataSource,
		newClusterKubeconfigDataSource,
		newVPCsDataSource,
		newVPCDataSource,
		newTenantQuotaDataSource,
		newProjectQuotaDataSource,
		newNetworksDataSource,
		newSubnetsDataSource,
		newSecurityGroupsDataSource,
		newEffectiveSecurityGroupsDataSource,
		newVPCPeeringsDataSource,
		newAddressPoolsDataSource,
		newAddressPoolDataSource,
		newShareTypesDataSource,
		newShareTypeDataSource,
		newWebhookSubscriptionDataSource,
		newWebhookSubscriptionsDataSource,
		newWebhookDeliveriesDataSource,
	}
}

// newMeta builds the client from resolved settings.
//
// It makes no API call: a probe here would turn every `terraform plan` into a network
// round trip and a mint, and would spend one of the ten mints a credential is allowed
// per minute before any resource has asked for anything.
func newMeta(s Settings, userAgent string) (*Meta, error) {
	// Outermost, so a 409 it reads is the final answer after any retry. It names
	// a refused project's region, through the client it's part of.
	mismatch := &regionMismatchTransport{}
	client, err := k0rdent.New(s.Endpoint,
		k0rdent.WithCredential(s.Credential.build()),
		// The order is load-bearing: rate limit handling is outermost so a retried
		// request is logged as the separate request it is.
		k0rdent.WithTransport(mismatch),
		// Terraform, the provider and their versions, on every request including the
		// mint. Version skew between a pinned provider and a moving platform is normal
		// here, so a server-side log saying which provider version sent a request is
		// worth one header.
		k0rdent.WithUserAgent(userAgent),
	)
	if err != nil {
		return nil, err
	}
	// One pool per configured provider, cloned rather than shared. See
	// NewPlatformTransport.
	retry := newRateLimitTransport(loggingTransport{base: NewPlatformTransport()})
	retry.stampWith(client)
	mismatch.next = retry
	meta := &Meta{
		Client:                 client,
		Endpoint:               s.Endpoint,
		Region:                 s.Region,
		Project:                s.Project,
		DeleteNonemptyProjects: s.DeleteNonemptyProjects,
		Wait: waitConfig{
			Timeout:                  s.OperationTimeout,
			Long:                     s.LongOperationTimeout,
			Interval:                 s.PollInterval,
			ProvisionalFailureWindow: ProvisionalFailureWindow,
			LeftoverWindow:           DefaultLeftoverWindow,
		},
	}
	mismatch.lookup = meta.projectRegion
	return meta, nil
}
