package provider

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/ephemeral/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/ephemeral"
	"github.com/hashicorp/terraform-plugin-framework/ephemeral/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

const msgKubeconfigRelayStartFailed = "Could not start the kubeconfig relay"

var (
	_ ephemeral.EphemeralResource              = (*clusterKubeconfigEphemeral)(nil)
	_ ephemeral.EphemeralResourceWithConfigure = (*clusterKubeconfigEphemeral)(nil)
	_ ephemeral.EphemeralResourceWithClose     = (*clusterKubeconfigEphemeral)(nil)
)

func newClusterKubeconfigEphemeral() ephemeral.EphemeralResource {
	return &clusterKubeconfigEphemeral{}
}

type clusterKubeconfigEphemeral struct{ meta *Meta }

type clusterKubeconfigEphemeralModel struct {
	Region    types.String   `tfsdk:"region"`
	Project   types.String   `tfsdk:"project"`
	ClusterID types.String   `tfsdk:"cluster_id"`
	Raw       types.String   `tfsdk:"raw"`
	Timeouts  timeouts.Value `tfsdk:"timeouts"`
	Relay     types.Bool     `tfsdk:"relay"`

	Host                 types.String `tfsdk:"host"`
	ClusterCACertificate types.String `tfsdk:"cluster_ca_certificate"`
	Token                types.String `tfsdk:"token"`
	ClientCertificate    types.String `tfsdk:"client_certificate"`
	ClientKey            types.String `tfsdk:"client_key"`
}

func (e *clusterKubeconfigEphemeral) Metadata(_ context.Context, _ ephemeral.MetadataRequest, resp *ephemeral.MetadataResponse) {
	resp.TypeName = ResourceName(kubeconfigDataSourceSuffix)
}

func (e *clusterKubeconfigEphemeral) Schema(ctx context.Context, _ ephemeral.SchemaRequest, resp *ephemeral.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A kubeconfig for a cluster, fetched for the length of the run and never written to state.\n\n" +
			"See [the kubeconfig migration](../guides/compatibility.md#kubeconfig-metadata) if you use the data source today.\n\nFor " +
			"a cluster created in the same apply, pass `cluster_id = <cluster>.state != null ? <cluster>.id " +
			": null`. Terraform opens an ephemeral resource at plan time when its arguments are known, even " +
			"with `depends_on`. The cluster's `id` comes from configuration. A plain `.id` reference can " +
			"open the resource before the cluster exists. `state` is unknown until the create runs, which " +
			"holds the open until the apply.\n\nThe platform mints a token for the caller as the resource " +
			"opens. It lasts minutes and carries the caller's roles. With an API key, those are the key's " +
			"roles. The platform can't renew it, and Terraform can't hand a new one to a kubernetes or helm " +
			"provider it has already configured. The lifetime starts when the resource opens. During " +
			"cluster creation, this happens as soon as the cluster becomes active. In-cluster work may " +
			"start later. So without `relay`, in-cluster work that runs past it fails with `401 " +
			"Unauthorized`, and the next run opens a new one.\n\nWith `relay = true`, this provider runs a " +
			"proxy on `127.0.0.1` for the length of the run, and `host`, `cluster_ca_certificate`, `token` " +
			"and `raw` point at it. It sends each request to the cluster with the platform's current token, " +
			"so the kubernetes and helm providers keep working after the first token expires. Set it when " +
			"in-cluster work can run past the token, such as a long Helm install or a rollout wait. It " +
			"needs nothing installed on the cluster or this machine.\n\nA request triggers a new kubeconfig " +
			"fetch in the last minute of the token's lifetime. For lifetimes under 4 minutes, it uses the " +
			"last quarter instead. Requests keep the current token until the new one arrives. Only a " +
			"request after the token has expired waits.\n\nIf the API server still refuses the token with " +
			"`401`, the relay fetches once and resends the request. The relay won't retry if the `401` " +
			"could arrive after the request ran. This includes replies from a pod, service or node on a " +
			"`proxy` path, or an admission webhook. It also skips retry for bodies over 4 MiB or when it " +
			"fetched a token after `401` less than a minute ago.\n\nIf the platform won't issue a new " +
			"kubeconfig, for example because the credential was revoked, the request fails with `502` and " +
			"the platform's reason. Each fetch uses the open timeout from `timeouts.open` or " +
			"`operation_timeout`. Fetches are at least 10 seconds apart, or a quarter of the token lifetime " +
			"apart if that interval is shorter.\n\nThe kubernetes and helm providers work through the relay, " +
			"and so do `kubectl` and `helm` run from `local-exec`, including watches, `exec`, `attach` and " +
			"`port-forward`. The relay connects with the kubeconfig's CA, client certificate, " +
			"`tls-server-name` and `proxy-url` (else `HTTPS_PROXY` and `NO_PROXY`), and always checks the " +
			"cluster's certificate, even with `insecure-skip-tls-verify`.\n\nThe relay works only on the " +
			"machine running Terraform. A container started from `local-exec`, or anything run by " +
			"`remote-exec`, can't reach it. The relay stops when Terraform closes the resource. Each plan " +
			"and apply starts its own relay. A kubeconfig saved from `raw` stops working after the run. A " +
			"kubeconfig with only a client certificate isn't relayed: the result connects to the cluster " +
			"directly, with a warning.\n\nThe relay listens only on `127.0.0.1` and uses TLS with a CA made " +
			"for the run. It accepts requests carrying `token`, a secret generated for that run. The " +
			"platform's token never leaves this provider, and neither it nor the secret is logged. During " +
			"the run, any process on this machine holding `token` can reach the cluster with your roles.\n\n" +
			"The provider parses `host`, `cluster_ca_certificate` and `token` from the current kubeconfig " +
			"context. Use the values as arguments of the same name in the Kubernetes and Helm providers. " +
			"With no `current-context`, a kubeconfig with exactly one context uses that one, a leniency " +
			"kubectl doesn't share.\n\nThe parse fails closed. Only a CA bundle without a valid certificate fails the open. All parsed " +
			"attributes, including `host`, are null if the context or credential can't be used. A context " +
			"may be missing, ambiguous or refer to a missing cluster or user. Unsupported credentials " +
			"include exec plugins, auth providers and token or certificate files. Terraform warns with the " +
			"reason. A null `host` prevents this configuration from sending a local credential to this " +
			"cluster. Given a null `host`, the Kubernetes and Helm providers fall back to environment " +
			"settings. These include `KUBE_HOST`, `KUBE_TOKEN`, `KUBE_CONFIG_PATH(S)` and `KUBE_CTX`. Those " +
			"settings can point to another cluster. To stop the run instead, give this block `lifecycle { " +
			"postcondition { condition = self.host != null && self.token != null } }` (with an " +
			"`error_message`). For an exec plugin, wire the kubernetes provider's own `exec` block from " +
			"`yamldecode(raw)`. `raw` is set whatever the parse makes of it.\n\nThe platform issues a " +
			"kubeconfig shortly after a cluster becomes active. The resource waits while the cluster is " +
			"creating or updating, up to `timeouts.open` or the provider's `operation_timeout`. When " +
			"`cluster_id` is known at plan time this opens during the plan, so that bound holds a plan too.\n" +
			"\nAn active cluster with no kubeconfig, and a `failed` cluster, are tolerated for two minutes " +
			"and then reported. The resource fails immediately if the cluster is missing or being deleted. " +
			"It also fails immediately if the platform can't mint a token. A 404 without the service error " +
			"envelope fails immediately because the request never reached the service.\n\nWhen the cluster's API answers `401 " +
			"Unauthorized` to this kubeconfig, the kubernetes or helm provider reports it. Without `relay`, " +
			"this provider never sees it: a run that outlives the token gets that answer, and running again " +
			"opens a new one. A `401` on a fresh token: report it to your platform operator with the " +
			"cluster's id and the time.\n\nIt can't be imported, because there's nothing to import into: an " +
			"ephemeral resource keeps no state. Open it again in each run instead.",
		Blocks: map[string]schema.Block{
			nameTimeouts: timeouts.Block(ctx),
		},
		Attributes: map[string]schema.Attribute{
			nameClusterID: schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "The cluster to fetch a kubeconfig for.",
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
			"relay": schema.BoolAttribute{
				Optional: true,
				MarkdownDescription: "Reach the cluster through a relay on `127.0.0.1` that keeps the token " +
					"current for the whole run. Off when unset. When on and the kubeconfig carries a token, " +
					"`host`, `cluster_ca_certificate`, `token` and `raw` point at the relay, and " +
					"`client_certificate` and `client_key` are null.",
			},
			"raw": schema.StringAttribute{
				Computed:  true,
				Sensitive: true,
				MarkdownDescription: "The kubeconfig YAML. With `relay`, a kubeconfig for the relay. It keeps the " +
					"platform's cluster, context and user names, for `kubectl` and `helm` in `local-exec`.",
			},
			"host": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "The API server URL of the kubeconfig's current context, for the `host` of the kubernetes and " +
					"helm providers. Null whenever there's no credential to go with it. When the value is null, " +
					"those providers fall back to `KUBE_HOST` and other `KUBE_*` variables. Require a non-null " +
					"value in a postcondition to prevent a connection to another cluster. With `relay`, the relay's " +
					"`https://127.0.0.1:<port>`, which works only on this machine.",
			},
			"cluster_ca_certificate": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "The cluster's CA certificate, PEM-encoded and ready for the " +
					"`cluster_ca_certificate` of the kubernetes and helm providers, with no `base64decode`. " +
					"Only PEM CERTIFICATE blocks that parse as X.509 are kept. A nonempty bundle without one is an error. " +
					"Null when the kubeconfig carries no CA, and then those providers trust the system roots. " +
					"Null too whenever `host` is. With `relay`, the certificate authority made for the relay.",
			},
			"token": schema.StringAttribute{
				Computed:  true,
				Sensitive: true,
				MarkdownDescription: "The bearer token of the current context's user, for the `token` " +
					"of the kubernetes and helm providers. This is the credential the platform mints, so " +
					"it carries the same short lifetime. With `relay`, the relay's secret instead, which " +
					"works until the run ends. Null when the user carries none.",
			},
			"client_certificate": schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "The current context's client certificate, PEM-encoded, for the " +
					"`client_certificate` of the kubernetes and helm providers. Null unless the kubeconfig " +
					"authenticates with a client certificate. The platform's kubeconfig carries a token instead. " +
					"Null with `relay`, which presents the certificate itself.",
			},
			"client_key": schema.StringAttribute{
				Computed:  true,
				Sensitive: true,
				MarkdownDescription: "The private key of `client_certificate`, PEM-encoded, for the " +
					"`client_key` of the kubernetes and helm providers. Null whenever `client_certificate` is.",
			},
		},
	}
	documentEphemeralSchema(&resp.Schema, &resp.Diagnostics)
}

func (e *clusterKubeconfigEphemeral) Configure(_ context.Context, req ephemeral.ConfigureRequest, resp *ephemeral.ConfigureResponse) {
	e.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

func (e *clusterKubeconfigEphemeral) Open(ctx context.Context, req ephemeral.OpenRequest, resp *ephemeral.OpenResponse) {
	var data clusterKubeconfigEphemeralModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	target, ok := resolveScope(e.meta, data.Region, data.Project, &resp.Diagnostics)
	if !ok {
		return
	}
	clusterID := data.ClusterID.ValueString()

	fetchTimeout := configuredTimeout(ctx, data.Timeouts.Open, e.meta.Wait.Timeout, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()

	raw, diags := downloadKubeconfig(ctx, e.meta, target, clusterID)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	data.Raw = types.StringValue(raw)
	conn, warnings, names := parseKubeconfigDetails(raw, data.Relay.ValueBool())
	for _, w := range warnings {
		resp.Diagnostics.AddWarning("The kubeconfig's connection is incomplete", redactDiagnosticText(w))
	}
	data.Host = textOrNull(&conn.Host)
	data.ClusterCACertificate = textOrNull(&conn.ClusterCACertificate)
	data.Token = textOrNull(&conn.Token)
	data.ClientCertificate = textOrNull(&conn.ClientCertificate)
	data.ClientKey = textOrNull(&conn.ClientKey)

	var relayID string
	if data.Relay.ValueBool() {
		relay, relayDiags := e.openRelay(ctx, conn, target, clusterID, fetchTimeout)
		resp.Diagnostics.Append(relayDiags...)
		if relay != nil {
			relayID = e.recordRelay(ctx, relay, names, &data, resp)
		}
	}
	// Terraform calls Close only after a successful open.
	if relayID != "" {
		defer func() {
			if resp.Diagnostics.HasError() {
				relayRegistryFor(ctx, e.meta).close(relayID)
			}
		}()
	}
	if resp.Diagnostics.HasError() {
		return
	}

	ca, caErr := clusterCAValue(data.ClusterCACertificate.ValueString())
	if caErr != nil {
		resp.Diagnostics.AddError("Invalid cluster CA certificate", caErr.Error())
		return
	}
	data.ClusterCACertificate = ca
	resp.Diagnostics.Append(resp.Result.Set(ctx, &data)...)
}

const relayPrivateKey = "relay"

func (e *clusterKubeconfigEphemeral) openRelay(ctx context.Context, conn kubeconfigConnection, target clusterTarget, clusterID string, fetchTimeout time.Duration) (*kubeconfigRelay, diag.Diagnostics) {
	var startupDiags diag.Diagnostics
	switch {
	case conn.Host == "":
		return nil, startupDiags
	case conn.Token == "":
		startupDiags.AddWarning("The kubeconfig is not relayed",
			fmt.Sprintf("The kubeconfig of cluster %q uses a client certificate and no token, so the "+
				"relay has nothing to renew. The result connects to the cluster directly.", clusterID))
		return nil, startupDiags
	}
	meta := e.meta
	fetch := func(ctx context.Context) (kubeconfigConnection, error) {
		raw, diags := downloadKubeconfig(ctx, meta, target, clusterID)
		if diags.HasError() {
			d := diags.Errors()[0]
			return kubeconfigConnection{}, fmt.Errorf("%s: %s", d.Summary(), d.Detail())
		}
		next, warnings, _ := parseKubeconfigDetails(raw, true)
		if next.Token == "" {
			why := "The new kubeconfig carries no token."
			if len(warnings) > 0 {
				why = warnings[0]
			}
			return kubeconfigConnection{}, errors.New(redactDiagnosticText(why))
		}
		return next, nil
	}
	relay, err := startKubeconfigRelayAt(ctx, conn, fetch, fetchTimeout, time.Now)
	if err != nil {
		startupDiags.AddError(msgKubeconfigRelayStartFailed,
			fmt.Sprintf("The relay for cluster %q didn't start: %s. Set `relay = false` to connect "+
				"directly.", clusterID, redactDiagnosticText(err.Error())))
	}
	return relay, startupDiags
}

func (e *clusterKubeconfigEphemeral) recordRelay(ctx context.Context, relay *kubeconfigRelay, names kubeconfigNames, data *clusterKubeconfigEphemeralModel, resp *ephemeral.OpenResponse) string {
	raw, err := relayKubeconfig(names, relay.host, relay.caPEM, relay.secret)
	if err != nil {
		relay.close()
		resp.Diagnostics.AddError(msgKubeconfigRelayStartFailed,
			"The kubeconfig for the relay could not be written: "+err.Error())
		return ""
	}
	id, err := relayRegistryFor(ctx, e.meta).add(ctx, relay)
	if err != nil {
		relay.close()
		resp.Diagnostics.AddError(msgKubeconfigRelayStartFailed, err.Error())
		return ""
	}
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, relayPrivateKey, []byte(strconv.Quote(id)))...)

	data.Raw = types.StringValue(raw)
	data.Host = types.StringValue(relay.host)
	data.ClusterCACertificate = types.StringValue(relay.caPEM)
	data.Token = types.StringValue(relay.secret)
	data.ClientCertificate = types.StringNull()
	data.ClientKey = types.StringNull()
	return id
}

func (e *clusterKubeconfigEphemeral) Close(ctx context.Context, req ephemeral.CloseRequest, resp *ephemeral.CloseResponse) {
	b, diags := req.Private.GetKey(ctx, relayPrivateKey)
	resp.Diagnostics.Append(diags...)
	if len(b) == 0 || e.meta == nil {
		return
	}
	id, err := strconv.Unquote(string(b))
	if err != nil {
		return
	}
	relayRegistryFor(ctx, e.meta).close(id)
}

func relayRegistryFor(ctx context.Context, meta *Meta) *relayRegistry {
	if registry, ok := ctx.Value(relayRegistryKey{}).(*relayRegistry); ok {
		return registry
	}
	return relaysOf(meta)
}

func relaysOf(m *Meta) *relayRegistry { return &m.caches.relays }
