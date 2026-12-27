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
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/createrun"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

var (
	_ provider.Provider                       = (*aiProvider)(nil)
	_ provider.ProviderWithEphemeralResources = (*aiProvider)(nil)
	_ provider.ProviderWithListResources      = (*aiProvider)(nil)
	_ provider.ProviderWithActions            = (*aiProvider)(nil)
)

type aiProvider struct {
	version string

	lookupEnv func(string) string

	defaults     *providerDefaults
	defaultsOnce sync.Once
	derivedIDs   derivedCreateIDs
}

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

func New(version string) func() *aiProvider {
	return func() *aiProvider {
		return &aiProvider{version: version}
	}
}

// NewForCLI shares derived create reservations among the providers started by
// one Terraform or OpenTofu process.
func NewForCLI(version string) (func() provider.Provider, func() error) {
	return cliReservationStore(version, createrun.Open)
}

// Cache a successful open only. Derived creates stop if the shared store
// is unavailable, and the next operation can retry.
func cliReservationStore(version string, open func() (*createrun.Run, error)) (func() provider.Provider, func() error) {
	var mu sync.Mutex
	var store *createrun.Run
	run := func() (*createrun.Run, error) {
		mu.Lock()
		defer mu.Unlock()
		if store != nil {
			return store, nil
		}
		r, err := open()
		if err == nil && r != nil {
			store = r
		}
		return r, err
	}
	return func() provider.Provider {
			p := New(version)()
			p.derivedIDs.run = run
			return p
		}, func() error {
			mu.Lock()
			defer mu.Unlock()
			if store == nil {
				return nil
			}
			return store.Close()
		}
}

func (p *aiProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = ProviderTypeName
	resp.Version = p.version
}

func fallsBack(suffix, def string) string {
	clause := "Falls back to the `" + EnvVar(suffix) + "` environment variable"
	if def != "" {
		clause += ", then to `" + def + "`"
	}
	return clause
}

func (p *aiProvider) Schema(ctx context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages k0rdent AI infrastructure through the k0rdent AI API.\n\n" +
			"A few values still have to be written as literals, because no read a tenant " +
			"credential can make supplies them. The [hardcoded values](" + HardcodedValuesIndexLink +
			") guide names each known gap and the side that has to change.",
		Attributes: map[string]schema.Attribute{
			adoptOnlyAttribute: schema.BoolAttribute{
				Optional: true,
				MarkdownDescription: "Refuse creates, replacements and deletes for every resource using this provider configuration, " +
					"including instances missing from configuration. Defaults to `false`. Use the same plan-time variable " +
					"for this setting and the cluster's `adopt_only`. Set it to `false` for intentional destroy.",
			},
			"endpoint": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Base URL of the k0rdent AI API, for example `" + DefaultEndpoint + "`. " +
					fallsBack(envEndpoint, DefaultEndpoint) + ". This default comes from the API contract. The default hasn't been verified against a deployment.",
			},
			"api_version": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Deployed API version used for version-specific platform behavior, for example `v1.4.0`. " +
					"Set it on each provider alias that targets an installation running a different version. " +
					fallsBack(envAPIVersion, "") + ".",
			},
			nameRegion: schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Region id for regional resources, used as the `{region}` URL segment. " +
					fallsBack(envRegion, "") +
					". Operators define IDs for each deployment. Read the available IDs from `" +
					regionsOperation +
					"`, where each entry's `id` is this value. It's also the region a new `" +
					ResourceName(projectResourceSuffix) +
					"` defaults to, so in practice it's the region your project lives in. `" +
					globalRegion +
					"` is the control-plane tier. The provider uses it directly for authentication and IAM. It's a " +
					"region only on installations that run compute there. The regions list then reports it with " +
					"`hosts_projects`. Optional, because discovering a valid id requires a configured provider.",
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
				MarkdownDescription: "How long to wait for an asynchronous operation to settle. A Go duration string such as `45m`. " +
					fallsBack(envOperationTimeout, DefaultOperationTimeout.String()) +
					".\n\nWhen unset, cluster and instance group creates and deletes wait up to `" +
					shortDuration(DefaultLongOperationTimeout) +
					"`. Building or freeing hardware can take more than 2 hours. Set, it applies to those too.\n\nA " +
					"wait that runs out stops nothing on the platform. An interrupted create with a verified UID keeps its row untainted by default, and the next apply waits for it. A create that times out taints a retained row by default. To keep a tainted row, verify its UID and run `terraform untaint <address>` before applying. A claim with no new row needs a retry with the original token. " +
					"With `on_create_timeout = \"keep\"`, an accepted create can also retain its UID and last observed lifecycle state, normally `creating`, after a timeout without taint. " +
					"An empty plan does not prove readiness. A cancelled cluster or an ordinary update can have an empty plan. Create recovery ends when the object is ready and no ownership work remains, or when the create reaches a terminal state. An active store can still be reconciling grants. Use an active-state postcondition to require cluster readiness. After an accepted delete, the next `terraform destroy` waits for that deletion. A busy wait can expire before acceptance.",
			},
			defaultTagsAttribute: schema.MapAttribute{
				Optional:    true,
				ElementType: types.StringType,
				MarkdownDescription: "Tags for every resource this provider manages that carries `tags`. Each resource reports the " +
					"merged tags in `tags_all`. When its own `tags` share a key with a default tag, the resource's " +
					"value wins. Changing or removing a default tag updates each resource in place, with two " +
					"exceptions. The API sets VPC peering tags only at creation. A platform-owned network or security " +
					"group keeps its tags and the plan warns. A value that isn't known until apply is allowed. The " +
					"plan leaves `tags_all` unknown. It plans updates for clusters and for networks and security " +
					"groups that the platform doesn't own. Apply sends an update only if the resolved tags differ. " +
					"A VPC peering plans nothing. " + reservedTags.MarkdownDescription(ctx) + " No value is null.",
				Validators: tagValidators(),
			},
			deleteNonemptyAttribute: schema.BoolAttribute{
				Optional: true,
				MarkdownDescription: "Let a destroy delete a `" +
					ResourceName(projectResourceSuffix) +
					"` that still holds clusters, instance groups, networks, security groups or file stores. " +
					fallsBack(envDeleteNonempty, "false") +
					".\n\nLeft `false`, a project's destroy first lists what the project holds and fails, naming each " +
					"object, when anything is left. A VPC's default security group and a cluster's own network go " +
					"with their owner and don't count. It also fails when a list can't be read. Terraform deletes " +
					"what a configuration manages before the project only when resource references or `depends_on` " +
					"create that graph edge. Missing graph dependencies can also leave objects for this refusal to name." +
					"\n\nIt exists because deleting a project doesn't delete what it holds. The API keeps " +
					"a deleted project's objects under its ID, and they still count against quota. Creating a " +
					"project with the same ID in the original organization and region restores access to those " +
					"objects. For a legacy project with no assigned region, recreate it with that ID in the original " +
					"organization and recover each holding in its own region. Set it to `true` to delete the " +
					"project anyway. The destroy then names what's left in a warning and carries on.\n\nIt's read " +
					"when the destroy runs, so it can be set in the same run as the destroy, without an apply first.",
			},
			"poll_interval": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "How often to re-read a resource while waiting for it to settle. A Go " +
					"duration string such as `10s`. " + fallsBack(envPollInterval, DefaultPollInterval.String()) + ".",
			},
		},
	}
}

func (p *aiProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var block providerBlock

	// Decoding a null configuration object itself produces a framework error.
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
		resp.Diagnostics.AddError(
			"Could not build the API client",
			fmt.Sprintf("Endpoint %q: %s", settings.Endpoint, err),
		)
		return
	}

	meta.DefaultTags, diags = defaultTagsFrom(ctx, block.DefaultTags)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	p.sharedDefaults().store(meta.DefaultTags)
	meta.derivedIDs = &p.derivedIDs
	meta.adoptOnly = block.AdoptOnly.ValueBool()

	resp.ResourceData = meta
	resp.DataSourceData = meta
	resp.EphemeralResourceData = meta
	resp.ListResourceData = meta
	resp.ActionData = meta
}

type providerBlock struct {
	AdoptOnly        types.Bool   `tfsdk:"adopt_only"`
	Endpoint         types.String `tfsdk:"endpoint"`
	APIVersion       types.String `tfsdk:"api_version"`
	Region           types.String `tfsdk:"region"`
	Project          types.String `tfsdk:"project"`
	OperationTimeout types.String `tfsdk:"operation_timeout"`
	PollInterval     types.String `tfsdk:"poll_interval"`
	DefaultTags      types.Map    `tfsdk:"default_tags"`

	DeleteNonemptyProjects types.Bool `tfsdk:"delete_nonempty_projects"`
}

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
	bad = unknown("api_version", envAPIVersion, b.APIVersion) || bad
	bad = unknown(nameRegion, envRegion, b.Region) || bad
	bad = unknown(nameProject, envProject, b.Project) || bad
	bad = unknown("operation_timeout", envOperationTimeout, b.OperationTimeout) || bad
	bad = unknown("poll_interval", envPollInterval, b.PollInterval) || bad
	bad = unknown(deleteNonemptyAttribute, envDeleteNonempty, b.DeleteNonemptyProjects) || bad
	if b.AdoptOnly.IsUnknown() {
		diags.AddAttributeError(path.Root(adoptOnlyAttribute), "Unknown provider configuration value",
			"Set `adopt_only` to a value known at plan time so the provider can check every planned create and delete.")
		bad = true
	}
	if bad {
		return blockValues{}, false
	}

	return blockValues{
		Endpoint:         b.Endpoint.ValueString(),
		APIVersion:       b.APIVersion.ValueString(),
		Region:           b.Region.ValueString(),
		Project:          b.Project.ValueString(),
		OperationTimeout: b.OperationTimeout.ValueString(),
		PollInterval:     b.PollInterval.ValueString(),

		DeleteNonemptyProjects: b.DeleteNonemptyProjects.ValueBoolPointer(),
	}, true
}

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

func (p *aiProvider) EphemeralResources(_ context.Context) []func() ephemeral.EphemeralResource {
	return []func() ephemeral.EphemeralResource{
		newClusterKubeconfigEphemeral,
	}
}

func (p *aiProvider) ListResources(_ context.Context) []func() list.ListResource {
	return listResources()
}

func (p *aiProvider) Actions(_ context.Context) []func() action.Action {
	return []func() action.Action{
		newClusterCancelOperationAction,
		newInstancePowerAction,
	}
}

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

func newMeta(s Settings, userAgent string) (*Meta, error) {
	mismatch := &regionMismatchTransport{}
	client, err := k0rdent.New(s.Endpoint,
		k0rdent.WithCredential(s.Credential.build()),
		// Keep rate limiting outside request logging so each retry is logged.
		k0rdent.WithTransport(mismatch),
		k0rdent.WithUserAgent(userAgent),
	)
	if err != nil {
		return nil, err
	}
	retry := newRateLimitTransport(loggingTransport{base: createAnswerTransport{
		base: k0rdent.NewCredentialTransport(NewPlatformTransport()), grace: createAnswerGrace,
	}})
	retry.stampWith(client)
	mismatch.next = retry
	meta := &Meta{
		Client:                 client,
		Endpoint:               s.Endpoint,
		apiVersion:             s.apiVersion,
		Region:                 s.Region,
		Project:                s.Project,
		DeleteNonemptyProjects: s.DeleteNonemptyProjects,
		Wait: waitConfig{
			Timeout:                  s.OperationTimeout,
			Long:                     s.LongOperationTimeout,
			Interval:                 s.PollInterval,
			ProvisionalFailureWindow: ProvisionalFailureWindow,
			LeftoverWindow:           DefaultLeftoverWindow,
			OwnedVPCWindow:           DefaultOwnedVPCWindow,
			OwnedVPCInterval:         DefaultOwnedVPCInterval,
		},
	}
	mismatch.lookup = meta.projectRegion
	return meta, nil
}
