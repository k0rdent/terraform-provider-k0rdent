package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/kubeconfig"
)

var (
	_ datasource.DataSource              = (*clusterKubeconfigDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*clusterKubeconfigDataSource)(nil)
)

func newClusterKubeconfigDataSource() datasource.DataSource { return &clusterKubeconfigDataSource{} }

type clusterKubeconfigDataSource struct{ meta *Meta }

type clusterKubeconfigModel struct {
	Region    types.String `tfsdk:"region"`
	Project   types.String `tfsdk:"project"`
	ClusterID types.String `tfsdk:"cluster_id"`
	ID        types.String `tfsdk:"id"`
	IssuedFor types.String `tfsdk:"issued_for"`
	Status    types.String `tfsdk:"status"`
	Available types.Int64  `tfsdk:"available"`
}

func (d *clusterKubeconfigDataSource) Metadata(_ context.Context, _ datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = ResourceName(kubeconfigDataSourceSuffix)
}

func (d *clusterKubeconfigDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		DeprecationMessage: "This data source stops working when the platform moves to API 1.4, which removes kubeconfig records. " +
			"It's removed in v1.0.0. Move to the `" + ResourceName(kubeconfigDataSourceSuffix) + "` ephemeral resource's `raw` attribute " +
			"for the kubeconfig now. For readiness, use `state` on the `" + ResourceName(clusterResourceSuffix) + "` resource or data source.",
		MarkdownDescription: "**Deprecated:** This data source stops working when the platform moves to API 1.4, which " +
			"removes kubeconfig records. It's removed in v1.0.0. Move to the `" +
			ResourceName(kubeconfigDataSourceSuffix) +
			"` ephemeral resource's `raw` attribute for the kubeconfig now. For readiness, use `state` on " +
			"the `" +
			ResourceName(clusterResourceSuffix) +
			"` resource or data source.\n\n" +
			"Facts about a cluster's kubeconfig: which one, and whether it is " +
			"usable. For the kubeconfig itself use the ephemeral resource of the same name.\n\nThe platform " +
			"issues a cluster's kubeconfig shortly after the cluster becomes active. On an active cluster, " +
			"an empty kubeconfig list waits up to two minutes for issuance, within the provider's " +
			"`operation_timeout`. A nonempty list ends the wait at once. With no `id`, the first `active` " +
			"record is selected. If none is active, the data source returns the first record with a warning. " +
			"If the list is empty and the cluster is still creating, updating, or `failed`, the data source fails at once. " +
			"This keeps the plan from waiting for provisioning.\n\nSet `cluster_id = <cluster>.id` for a cluster created in the same " +
			"apply. That reference makes Terraform wait for the create before reading. A `depends_on` on " +
			"the cluster does the same for a cluster named some other way.",
		Attributes: map[string]schema.Attribute{
			nameClusterID: schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Id of the cluster whose kubeconfigs to read.",
				Validators:          []validator.String{urlSafeIdentifier},
			},
			nameRegion: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: descClusterRegion,
				Validators:          []validator.String{urlSafeIdentifier},
			},
			nameProject: schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: descClusterProject,
				Validators:          []validator.String{urlSafeIdentifier},
			},
			"id": schema.StringAttribute{
				Optional: true,
				Computed: true,
				MarkdownDescription: "Which kubeconfig. Omit it to take the first `active` one the " +
					"platform lists.",
				Validators: []validator.String{urlSafeIdentifier},
			},
			"issued_for": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "Who the stored kubeconfig record names. The record grants nothing " +
					"itself: the token in a kubeconfig is minted for whoever reads it.",
			},
			nameStatus: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "Lifecycle status: `active` is usable, `failed` is terminal. " +
					"The platform's list excludes `pending`, `revoking` and `revoked`.",
			},
			"available": schema.Int64Attribute{
				Computed: true,
				MarkdownDescription: "How many kubeconfig records the platform lists for this cluster, " +
					"including earlier attempts that failed. Use `status` to check whether the selected record is active.",
			},
		},
	}
	documentDataSourceSchema(&resp.Schema, &resp.Diagnostics)
}

func (d *clusterKubeconfigDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (d *clusterKubeconfigDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data clusterKubeconfigModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	target, ok := resolveScope(d.meta, data.Region, data.Project, &resp.Diagnostics)
	if !ok {
		return
	}
	clusterID := data.ClusterID.ValueString()

	items, diags := listKubeconfigs(ctx, d.meta, target, clusterID)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	data.Available = types.Int64Value(int64(len(items)))

	chosen, diags := pickKubeconfig(items, data.ID, clusterID)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	data.ID = stringOrNull(chosen.ID)
	data.IssuedFor = stringOrNull(chosen.IssuedFor)
	data.Status = enumOrNull(chosen.Status)

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func metadataReadError(err error) error {
	failure, ok := errors.AsType[*k0rdent.APIError](err)
	if !ok || (failure.StatusCode != http.StatusNotFound && failure.StatusCode != http.StatusGone) {
		return err
	}
	return kubeconfigFailure{
		summary: "Could not read kubeconfig metadata",
		detail: "Check the cluster ID, project and region. If the platform no longer serves kubeconfig records, remove the k0rdent_cluster_kubeconfig data source. " +
			"For the kubeconfig, read raw from the k0rdent_cluster_kubeconfig ephemeral resource. For readiness, check the cluster state on k0rdent_kubernetes_cluster. " +
			"There is no replacement for id, issued_for, status or available.",
		api: failure,
	}
}

func listKubeconfigs(ctx context.Context, meta *Meta, target clusterTarget, clusterID string) (kubeconfig.MetadataList, diag.Diagnostics) {
	var diags diag.Diagnostics
	var items kubeconfig.MetadataList
	cfg := meta.Wait
	cfg.Raise = "`operation_timeout` in the provider block"
	err := waitFor(ctx, cfg, fmt.Sprintf("the kubeconfig of cluster %q", clusterID), func(ctx context.Context) (bool, error) {
		listed, err := readKubeconfigList(ctx, meta, target, clusterID)
		if err != nil {
			return false, unlessDeadline(ctx, metadataReadError(err))
		}
		// The metadata list omits pending issuance, so an empty list can still mean pending.
		if len(listed) > 0 {
			items = listed
			return true, nil
		}
		return false, kubeconfigIsComing(ctx, meta, target, clusterID, false)
	})
	if err != nil {
		addKubeconfigError(&diags, "Could not list the cluster's kubeconfigs", err)
		return nil, diags
	}
	return items, diags
}

func downloadKubeconfig(ctx context.Context, meta *Meta, target clusterTarget, clusterID string) (string, diag.Diagnostics) {
	var diags diag.Diagnostics
	var raw string
	cfg := meta.Wait
	cfg.Raise = "`timeouts.open` on this ephemeral resource, or `operation_timeout` in the provider block"
	err := waitFor(ctx, cfg, fmt.Sprintf("the kubeconfig of cluster %q", clusterID), func(ctx context.Context) (bool, error) {
		body, issued, err := fetchKubeconfig(ctx, meta, target, clusterID)
		if err != nil || issued {
			raw = body
			return issued, err
		}
		return false, kubeconfigIsComing(ctx, meta, target, clusterID, true)
	})
	if err != nil {
		addKubeconfigError(&diags, "Could not download the kubeconfig", err)
		return "", diags
	}
	return raw, diags
}

func fetchKubeconfig(ctx context.Context, meta *Meta, target clusterTarget, clusterID string) (string, bool, error) {
	body, err := meta.kubeconfigScope().Client.GetClusterKubeconfig(ctx, target.region, target.project, clusterID)
	if err == nil {
		return string(body), true, nil
	}
	failure, ok := errors.AsType[*k0rdent.APIError](err)
	if !ok || failure.Operation != getClusterKubeconfigOperation || ctx.Err() != nil {
		return "", false, unlessDeadline(ctx, err)
	}
	switch {
	case failure.IsServiceNotFound():
		return "", false, nil
	case failure.StatusCode == http.StatusNotFound:
		return "", false, kubeconfigFailure{
			summary: "The platform has no route for the kubeconfig read",
			detail: "This landscape doesn't serve the kubeconfig read this provider uses, and " +
				"waiting won't change that.",
			api: failure,
		}
	case failure.StatusCode == http.StatusServiceUnavailable:
		// A 503 can be permanent for this caller, so it does not extend the issuance wait.
		return "", false, kubeconfigFailure{
			summary: "The platform could not mint a token for the kubeconfig",
			detail: "The platform answers this while it cannot mint tokens, and also for a caller it " +
				"will not mint for, such as one with no membership in the cluster's organization. " +
				"The two look the same, so this is reported rather than waited on.",
			api: failure,
		}
	default:
		return "", false, err
	}
}

func kubeconfigIsComing(ctx context.Context, meta *Meta, target clusterTarget, clusterID string, waitForProvisioning bool) error {
	got, response, raw, err := sdkResult(meta.clusterScope().Client.GetCluster(ctx, target.region, target.project, clusterID, nil))
	if err != nil {
		return unlessDeadline(ctx, fmt.Errorf("the request did not complete: %w", err))
	}
	if isNotFound(response, raw) {
		return kubeconfigFailure{
			summary: "The cluster does not exist",
			detail: fmt.Sprintf("cluster %q does not exist in project %q of region %q, so it has no kubeconfig.",
				clusterID, target.project, target.region),
			api: apiErrorOf(response, raw),
		}
	}
	if got == nil {
		return responseError(response, raw)
	}
	if got.State == nil {
		return fmt.Errorf("the platform returned cluster %q with no state, which the contract requires", clusterID)
	}
	state := *got.State
	notYet := kubeconfigFailure{
		summary: "The cluster has no kubeconfig yet",
		detail: fmt.Sprintf("Cluster %q is %s. The platform issues a kubeconfig once a cluster is active. "+
			"This data source is read during plan and does not wait for a cluster to provision. "+
			"The ephemeral resource of the same name does.", clusterID, state),
	}
	switch kubeconfigOutlookFor(state) {
	case kubeconfigIssuing:
		return provisionalFailure{err: notIssued(clusterID)}
	case kubeconfigAfterProvisioning:
		if waitForProvisioning {
			return nil
		}
		return notYet
	case kubeconfigNotWhileFailed:
		failed := fmt.Errorf("the platform reports cluster %q as failed%s, and issues a kubeconfig only "+
			"to an active cluster", clusterID, stateDetail(got.StateMessage, reasonString(got.StateReason)))
		if waitForProvisioning {
			return provisionalFailure{err: failed}
		}
		return failed
	case kubeconfigNever:
		return kubeconfigFailure{
			summary: "The cluster is being deleted",
			detail:  fmt.Sprintf("Cluster %q is %s, so the platform will not issue it a kubeconfig.", clusterID, state),
		}
	default:
		return unknownStateError(nameCluster, string(state))
	}
}

func notIssued(clusterID string) error {
	return kubeconfigFailure{
		summary: "The platform has not issued the cluster a kubeconfig",
		detail:  fmt.Sprintf("cluster %q is active and the platform has not issued it a kubeconfig. Retry the download later.", clusterID),
	}
}

type kubeconfigScope struct{ Client kubeconfig.Reader }

func (m *Meta) kubeconfigScope() kubeconfigScope {
	return kubeconfigScope{Client: kubeconfig.Reader{Wire: m.Client.ClientInterface}}
}

func readKubeconfigList(ctx context.Context, meta *Meta, target clusterTarget, clusterID string) (kubeconfig.MetadataList, error) {
	scope := meta.kubeconfigScope()
	read := kubeconfig.PageReader(func(ctx context.Context, query *k0rdent.ListKubeconfigsParams) (kubeconfig.Page, error) {
		return scope.Client.ListKubeconfigs(ctx, target.region, target.project, clusterID, query, false)
	})
	all, err := read.ReadCatalog(ctx, catalog.size, catalog.maxPages)
	return all, catalogLimitError(err, kubeconfig.ErrPageLimit, "kubeconfigs", catalog.maxPages)
}

// The wait owns the deadline diagnostic, so it discards a request error from that deadline.
func unlessDeadline(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return nil //nolint:nilerr // waitFor sees the same deadline and reports it
	}
	return err
}

type kubeconfigFailure struct {
	summary, detail string
	api             *k0rdent.APIError
}

func (f kubeconfigFailure) Error() string { return f.detail }

func addKubeconfigError(diags *diag.Diagnostics, summary string, err error) {
	var f kubeconfigFailure
	if !errors.As(err, &f) {
		addWaitError(diags, summary, err)
		return
	}
	detail := f.detail
	if f.api != nil {
		detail += "\n\n" + apiErrorDetail(f.api)
	}
	diags.AddError(f.summary, redactDiagnosticText(detail))
}

func pickKubeconfig(items kubeconfig.MetadataList, want types.String, clusterID string) (kubeconfig.Selection, diag.Diagnostics) {
	var diags diag.Diagnostics
	id := want.ValueString()
	chosen := items.Select(id)
	switch chosen.Outcome {
	case kubeconfig.NoKubeconfigs:
		diags.AddError(
			"The cluster has no kubeconfig",
			fmt.Sprintf("The platform lists no kubeconfig for %q. One is created when the "+
				"cluster becomes active, so a cluster still provisioning has none yet.", clusterID),
		)
	case kubeconfig.RequestedIDMissing:
		diags.AddError(
			"No such kubeconfig on the cluster",
			fmt.Sprintf("Cluster %q lists %d kubeconfig(s), none with id %q.", clusterID, len(items), id),
		)
	case kubeconfig.FirstListedKubeconfig:
		diags.AddWarning(
			"No active kubeconfig on the cluster",
			fmt.Sprintf("Cluster %q lists %d kubeconfig(s) and none is `active`. Reporting the first. "+
				"The data source of this name reports each one's `status`.", clusterID, len(items)),
		)
	}
	return chosen, diags
}
