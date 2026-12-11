package provider

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// DefaultEndpoint is the API base URL used when neither the provider block nor
// the environment names one. It is the contract's declared server, so pointing
// this provider at any other installation takes `endpoint`.
const DefaultEndpoint = "https://api.k0rdent.ai"

// The literal control-plane tier segment, taken from the generated enum so it
// tracks the contract.
var globalRegion = string(k0rdent.RegionTypeGlobal)

// How the region-discovery call is named in the messages that tell a user where
// valid region ids come from. Help text, never a request the provider builds, and
// contract paths move, so one constant beats a grep.
const regionsOperation = "GET /v1/regions"

// An illustrative `clusterType` value for the schema descriptions that have to show
// one. Documentation, not a path the provider builds, and the region and ClusterType
// slug are both made up.
const exampleClusterTypeRef = "/v1/regions/us-texas-1/compute/cluster-types/gpu-training"

// The form a ClusterType reference takes, as the platform's create reads it.
// Documentation, not a path the provider builds.
const clusterTypeRefFormText = "/v1/regions/{region}/compute/cluster-types/{id}, " +
	"with an optional /versions/{version_id} to pin a version"

// The prefix of a ClusterType reference, as the platform's create parses one. Never
// built into a request URL: the plan-time form check reads it out of a configured
// `cluster_type` value.
const clusterTypeRefRegionsPrefix = "/v1/regions/"

// DefaultOperationTimeout and DefaultPollInterval bound the provider's waiters.
//
// The waiter lives here rather than in the client on purpose: ADR D4 says the client
// "never waits, polls, retries", yet a cluster create returns `201` with
// `state: creating` while Terraform's contract says the resource exists when apply
// returns. The provider engine is the layer that knows which lifecycle it is in.
const (
	DefaultOperationTimeout = 2 * time.Hour
	// DefaultLongOperationTimeout is the default for a cluster's and an instance
	// group's create and delete, which build or free hardware.
	//
	// That has taken more than 2 hours, so these wait up to 3h, and a run that
	// outlasts it loses nothing: the next apply or destroy picks up the same
	// operation (resume.go). `operation_timeout`, once set, applies here too.
	DefaultLongOperationTimeout = 3 * time.Hour
	DefaultPollInterval         = 10 * time.Second

	// MinPollInterval is the floor under poll_interval. See resolveSettings.
	MinPollInterval = time.Second

	// DefaultProvisionalFailureWindow is how long a cluster may sit in `failed`, or a
	// network keep its state after a delete, before the provider reports it: long
	// enough for a watchdog-forced failure to be overtaken by a workflow that
	// converges, short enough that a real failure does not cost the whole timeout.
	DefaultProvisionalFailureWindow = 2 * time.Minute

	// DefaultLeftoverWindow is how long a project's destroy waits for the
	// platform to remove a VPC, network or group whose owner it no longer
	// lists. On hardware a cluster's VPC stayed listed for about a minute after
	// the cluster's delete finished, then went by itself.
	DefaultLeftoverWindow = 3 * time.Minute
)

// ProvisionalFailureWindow is the window every new provider waits. Only the
// acceptance suite lowers it, in process, since its fake never recovers a failed
// object. Not keyed on a loopback endpoint: a kind stack serves the real platform on
// localhost.
var ProvisionalFailureWindow = linkedWindow(linkedProvisionalFailureWindow)

// Set only with -ldflags -X. Release builds leave it empty, which keeps the
// default.
var linkedProvisionalFailureWindow string

func linkedWindow(s string) time.Duration {
	if d, err := time.ParseDuration(s); err == nil {
		return d
	}
	return DefaultProvisionalFailureWindow
}

// Settings is the fully resolved provider configuration: every value that reaches
// the client, after the provider block, the environment and the defaults have been
// reconciled.
type Settings struct {
	// Endpoint is the API base URL.
	Endpoint string

	// Region is the `{region}` URL segment for regional resources. May be
	// empty; see the note on RequireRegion.
	Region string

	// Project is the `{project}` URL segment for project-scoped resources.
	// May be empty; see the note on RequireProject.
	Project string

	// OperationTimeout bounds one asynchronous lifecycle change, and PollInterval is
	// how often it re-reads while waiting.
	OperationTimeout time.Duration
	PollInterval     time.Duration
	// LongOperationTimeout bounds a cluster's and an instance group's create
	// and delete: DefaultLongOperationTimeout, or OperationTimeout once the
	// provider block or the environment sets one.
	LongOperationTimeout time.Duration

	// DeleteNonemptyProjects lets a project's destroy go ahead while the
	// project still holds objects. See project_holdings.go.
	DeleteNonemptyProjects bool

	// Credential is which machine grant the provider will mint with, and the
	// secret material for it. It never comes from the provider block.
	Credential CredentialSource
}

// CredentialKind is which of the two machine grants a credential uses.
type CredentialKind string

const (
	// ServiceAccountCredential is the `client_credentials` grant, the supported
	// choice for a pipeline: the account is its own principal, holds its own
	// roles, and survives its creator being off-boarded.
	ServiceAccountCredential CredentialKind = "service account"

	// APIKeyCredential is the `api_key` grant. Supported because a tenant may
	// only be able to issue one, not because it is a good fit: it mints under the
	// creating user's identity.
	APIKeyCredential CredentialKind = "API key"
)

// CredentialSource is the resolved credential, kept as plain fields so the
// resolution logic can be tested without constructing a client.
type CredentialSource struct {
	Kind         CredentialKind
	ClientID     string
	ClientSecret string
	APIKey       string
}

// build turns the resolved source into the client's Credential. No scope narrowing
// is requested, since it isn't supported, and project targeting does not need it:
// `{project}` is a URL segment.
func (c CredentialSource) build() k0rdent.Credential {
	switch c.Kind {
	case APIKeyCredential:
		return k0rdent.NewAPIKeyCredential(c.APIKey, nil)
	case ServiceAccountCredential:
		return k0rdent.NewServiceAccountCredential(c.ClientID, c.ClientSecret, nil)
	default:
		// Unreachable: resolveSettings returns an error diagnostic rather
		// than a Settings with no credential kind.
		return nil
	}
}

// blockValues is the provider block after Terraform has decoded it, with null and
// unknown already handled by the caller.
type blockValues struct {
	Endpoint         string
	Region           string
	Project          string
	OperationTimeout string
	PollInterval     string
	// DeleteNonemptyProjects is nil when the block leaves it out, so the
	// environment can set it.
	DeleteNonemptyProjects *bool
}

// resolveSettings reconciles the provider block, the environment and the defaults
// into one Settings.
//
// Precedence is the `provider` block, then the environment variable, then the
// built-in default, which only `endpoint` has. A value that is empty or
// whitespace-only counts as absent at every layer, so `region = var.region` with an
// unset variable falls through to the environment.
//
// Secrets are environment-only: there is no `client_secret` or `api_key` attribute,
// which is the "no credential in a file" requirement taken literally. getenv is
// injected so this can be tested in parallel without mutating the environment.
func resolveSettings(block blockValues, getenv func(string) string) (Settings, diag.Diagnostics) {
	var diags diag.Diagnostics

	env := func(suffix string) string { return strings.TrimSpace(getenv(EnvVar(suffix))) }

	s := Settings{
		Endpoint: firstNonEmpty(strings.TrimSpace(block.Endpoint), env(envEndpoint), DefaultEndpoint),
		Region:   firstNonEmpty(strings.TrimSpace(block.Region), env(envRegion)),
		Project:  firstNonEmpty(strings.TrimSpace(block.Project), env(envProject)),
	}

	diags.Append(validateEndpoint(s.Endpoint)...)
	diags.Append(validateRegion(s.Region)...)
	diags.Append(validateProject(s.Project)...)

	operationTimeout := firstNonEmpty(strings.TrimSpace(block.OperationTimeout), env(envOperationTimeout))
	s.OperationTimeout = resolveDuration(
		"operation_timeout", envOperationTimeout, operationTimeout, DefaultOperationTimeout, &diags,
	)
	s.LongOperationTimeout = DefaultLongOperationTimeout
	if operationTimeout != "" {
		s.LongOperationTimeout = s.OperationTimeout
	}
	s.PollInterval = resolveDuration(
		"poll_interval", envPollInterval,
		firstNonEmpty(strings.TrimSpace(block.PollInterval), env(envPollInterval)),
		DefaultPollInterval, &diags,
	)
	// A floor, not just "positive": `1ns` parses and is positive, and waitFor has
	// no backoff, so a tiny interval is back-to-back GETs until the gateway answers
	// 429 and the apply fails looking like a broken credential. Loopback is exempt
	// so the local fake can be polled fast.
	if s.PollInterval > 0 && s.PollInterval < MinPollInterval && !endpointIsLoopback(s.Endpoint) {
		diags.AddError(
			"Poll interval too short",
			fmt.Sprintf(
				"`poll_interval` is %s, and the minimum against a remote endpoint is %s.\n\n"+
					"The provider does not back off between polls, so a shorter interval is a "+
					"request flood rather than a faster answer. Set it with the `poll_interval` "+
					"attribute or the %s environment variable. A loopback endpoint, which is what "+
					"the local fake runs on, has no floor.",
				s.PollInterval, MinPollInterval, EnvVar(envPollInterval),
			),
		)
		s.PollInterval = DefaultPollInterval
	}

	s.DeleteNonemptyProjects = resolveBool(deleteNonemptyAttribute, envDeleteNonempty,
		block.DeleteNonemptyProjects, env(envDeleteNonempty), &diags)

	cred, credDiags := resolveCredential(env)
	diags.Append(credDiags...)
	s.Credential = cred

	return s, diags
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// resolveDuration parses a Go duration string, falling back to a default when it is
// absent. An unparseable value is an error rather than a silent default: someone who
// writes `operation_timeout = "30"` meant something, and guessing minutes would be
// inventing intent.
func resolveDuration(attr, envSuffix, raw string, fallback time.Duration, diags *diag.Diagnostics) time.Duration {
	if raw == "" {
		return fallback
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		diags.AddError(
			"Invalid duration",
			fmt.Sprintf(
				"`%s` is not a duration: %q.\n\n"+
					"Give a Go duration string with a unit, for example \"45m\", \"90s\" or \"1h30m\". "+
					"Set it with the `%s` attribute in the provider block or the %s environment "+
					"variable. The default is %s.",
				attr, raw, attr, EnvVar(envSuffix), fallback,
			),
		)
		return fallback
	}
	if d <= 0 {
		diags.AddError(
			"Invalid duration",
			fmt.Sprintf("`%s` must be positive; got %q.", attr, raw),
		)
		return fallback
	}
	return d
}

// resolveBool takes the block's value when it sets one, then the environment's,
// then false. An environment value that isn't a boolean is an error rather than
// false: someone who exported it meant something.
func resolveBool(attr, envSuffix string, block *bool, raw string, diags *diag.Diagnostics) bool {
	if block != nil {
		return *block
	}
	if raw == "" {
		return false
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		diags.AddError(
			"Invalid boolean",
			fmt.Sprintf(
				"The %s environment variable is %q, which isn't a boolean.\n\n"+
					"Set it to \"true\" or \"false\", or set the `%s` attribute in the provider block, "+
					"which wins over the environment. The default is false.",
				EnvVar(envSuffix), raw, attr,
			),
		)
		return false
	}
	return v
}

// apiVersionSegment matches a path segment that looks like an API version.
var apiVersionSegment = regexp.MustCompile(`^v[0-9]+$`)

// validateEndpoint checks that the endpoint is a base URL and nothing more.
//
// `endpoint` supplies an origin; every path, the API version included, comes from the
// generated client. Over v1.0.1 to v1.2.0 the contract removed nine public paths with
// no deprecation window, the whole `compute/networks` family among them, so anything
// that restates a path silently stops matching.
func validateEndpoint(endpoint string) diag.Diagnostics {
	var diags diag.Diagnostics

	invalid := func(problem string) {
		diags.AddError(
			"Invalid API endpoint",
			fmt.Sprintf(
				"%s Got %q.\n\n"+
					"The endpoint is the API's base URL — scheme and host, for example %q. "+
					"Set it with the `endpoint` attribute in the provider block or the %s "+
					"environment variable.",
				problem, endpoint, DefaultEndpoint, EnvVar(envEndpoint),
			),
		)
	}

	u, err := url.Parse(endpoint)
	if err != nil {
		invalid("The endpoint is not a URL.")
		return diags
	}
	if u.Scheme != "http" && u.Scheme != schemeHTTPS {
		invalid("The endpoint must be an absolute http:// or https:// URL.")
		return diags
	}
	if u.Host == "" {
		invalid("The endpoint has no host.")
		return diags
	}
	// http is allowed to a loopback address and nowhere else: the credential is sent
	// in the body of the token mint, so cleartext puts the client secret on the wire.
	// This is CVE-2019-19316 exactly, where Terraform sent a SAS token and a state
	// snapshot over cleartext because the SDK took whatever scheme it was handed.
	if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		diags.AddError(
			"The API endpoint is not encrypted",
			fmt.Sprintf(
				"%q is http, and the credential is sent in the body of the token request, so it "+
					"would go over the wire in cleartext.\n\n"+
					"Use https. http is accepted only for a loopback address, which is what the "+
					"local fake runs on.",
				endpoint,
			),
		)
		return diags
	}
	if u.RawQuery != "" || u.Fragment != "" {
		invalid("The endpoint must not carry a query string or fragment.")
		return diags
	}

	for _, segment := range strings.Split(u.Path, "/") {
		if !apiVersionSegment.MatchString(segment) {
			continue
		}
		diags.AddError(
			"API endpoint includes a version segment",
			fmt.Sprintf(
				"The endpoint %q contains the path segment %q, which looks like an API version.\n\n"+
					"Give the base URL only, for example %q. Operation paths — including the "+
					"version — come from the generated client, so a version here is sent twice and "+
					"every request 404s.\n\n"+
					"A base path that is not a version is fine, for a landscape served under one.",
				endpoint, segment, DefaultEndpoint,
			),
		)
		return diags
	}

	return diags
}

// Whether an endpoint points at this machine. A value that does not parse is treated
// as remote, which is the cautious direction.
func endpointIsLoopback(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return false
	}
	return isLoopbackHost(u.Hostname())
}

// Whether a host is the local machine. The literal name is here because net.ParseIP
// does not resolve it, and a DNS lookup during validation would be both slow and
// spoofable.
func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// pathSegment is the shape every URL path segment this provider builds has to
// have: the contract's own id pattern, anchored at both ends.
var pathSegment = regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)

// validatePathSegment refuses a value that would edit the request URL rather than
// fill a slot in it, at plan time, so the error names the attribute that set it.
//
// The client percent-escapes a path parameter, so `/` cannot inject a segment, but it
// does not escape `.` and the builder resolves the path per RFC 3986, which removes
// dot segments: region `..` built /v1/networking/address-pools. The client now also
// refuses an empty value, `.` and `..` as a *k0rdent.PathParamError; this check is
// stricter, the contract's id shape for every segment, and it's here for the message.
func validatePathSegment(what, value string) diag.Diagnostics {
	var diags diag.Diagnostics
	if value == "" || pathSegment.MatchString(value) {
		return diags
	}
	diags.AddError(
		fmt.Sprintf("Invalid %s", what),
		fmt.Sprintf(
			"`%s` is %q, which is not a valid identifier.\n\n"+
				"It has to match `[a-z]([-a-z0-9]*[a-z0-9])?`: lower-case letters, digits and "+
				"hyphens, starting with a letter. It becomes a segment of the request URL, and a "+
				"value carrying `.`, `..`, `/`, `?` or `#` rewrites that URL instead of filling "+
				"the segment.",
			what, value,
		),
	)
	return diags
}

// validateRegion checks the region is a usable URL segment.
//
// `global` is not refused: on the all-in-one install compute runs under it, and
// whether it is a region on a given installation is the platform's to say. A project
// placed in it is checked against the region list at plan time (checkProjectRegion).
func validateRegion(region string) diag.Diagnostics {
	return validatePathSegment(nameRegion, region)
}

// validateProject checks the project is a usable URL segment. A generated project id
// starts `proj-`, so that prefix is an ordinary id.
func validateProject(project string) diag.Diagnostics {
	return validatePathSegment(nameProject, project)
}

// resolveCredential picks the machine grant from the environment.
//
// Ambiguity is an error rather than a silent precedence rule: a fifty-fifty guess
// about which identity a `terraform apply` runs as is not a defensible default.
func resolveCredential(env func(string) string) (CredentialSource, diag.Diagnostics) {
	var diags diag.Diagnostics

	clientID := env(envClientID)
	clientSecret := env(envClientSecret)
	apiKey := env(envAPIKey)

	sa := clientID != "" || clientSecret != ""

	switch {
	case sa && apiKey != "":
		diags.AddError(
			"Ambiguous credentials",
			fmt.Sprintf(
				"Both a service account (%s / %s) and an API key (%s) are set in the environment, "+
					"and they are different identities.\n\n"+
					"Unset whichever one you did not mean to use. The service account is the "+
					"supported choice for a pipeline.",
				EnvVar(envClientID), EnvVar(envClientSecret), EnvVar(envAPIKey),
			),
		)
		return CredentialSource{}, diags

	case sa && clientID == "":
		diags.AddError(
			"Incomplete service account credential",
			fmt.Sprintf(
				"%s is set but %s is not. The `client_credentials` grant needs both.",
				EnvVar(envClientSecret), EnvVar(envClientID),
			),
		)
		return CredentialSource{}, diags

	case sa && clientSecret == "":
		diags.AddError(
			"Incomplete service account credential",
			fmt.Sprintf(
				"%s is set but %s is not. The `client_credentials` grant needs both.\n\n"+
					"The client secret is shown once, when the credential is issued, and cannot be "+
					"retrieved again. If it has been lost, a tenant administrator issues a new one — "+
					"a service account supports up to five concurrent credentials, so this does not "+
					"require downtime.",
				EnvVar(envClientID), EnvVar(envClientSecret),
			),
		)
		return CredentialSource{}, diags

	case sa:
		return CredentialSource{
			Kind:         ServiceAccountCredential,
			ClientID:     clientID,
			ClientSecret: clientSecret,
		}, diags

	case apiKey != "":
		diags.AddWarning(
			"Authenticating with an API key",
			fmt.Sprintf(
				"%s is set, so the provider will mint tokens with the `api_key` grant.\n\n"+
					"An API key mints under its creating user's identity: its privileges are the "+
					"intersection of the key's roles and that person's current roles, so it stops "+
					"working when they leave or their roles change.\n\n"+
					"Ask a tenant administrator for a service account instead, and set %s and %s.",
				EnvVar(envAPIKey), EnvVar(envClientID), EnvVar(envClientSecret),
			),
		)
		return CredentialSource{Kind: APIKeyCredential, APIKey: apiKey}, diags

	default:
		diags.AddError(
			"No credential",
			fmt.Sprintf(
				"The provider found no credential in the environment.\n\n"+
					"Set %s and %s for a service account, which is the supported choice.\n\n"+
					"There is no `client_secret` attribute and no credentials file: the secret is "+
					"read from the environment and nowhere else, so that it cannot be committed to a "+
					"repository or written into a saved plan.\n\n"+
					"The provider cannot create its own credential, and neither can any other "+
					"machine principal — the platform denies that by design. A tenant administrator "+
					"issues the service account once, by hand, and hands over the client id and "+
					"secret.",
				EnvVar(envClientID), EnvVar(envClientSecret),
			),
		)
		return CredentialSource{}, diags
	}
}

// Meta is what Configure hands to every resource and data source: the client and the
// two targeting values. Deliberately no cached lookup, region list or retry policy:
// ADR D4 keeps that behaviour out of the client, and one layer up would be the same
// mistake with a different address.
type Meta struct {
	// Client is the generated client, wired to mint and attach bearer tokens.
	Client *k0rdent.ClientWithResponses

	// Endpoint is the base URL the client was built for, for error messages.
	Endpoint string

	// Region and Project are the resolved targeting values, either of which
	// may be empty. Read them through RequireRegion and RequireProject.
	Region  string
	Project string

	// DefaultTags is the provider block's default_tags, which every resource that
	// carries tags merges into its tags_all. See tags.go.
	DefaultTags defaultTags

	// Wait bounds every lifecycle waiter in this provider, so one configuration change
	// moves all of them.
	Wait waitConfig

	// regionList is the region list this run read, for the project region
	// checks. See regions.go.
	regionList memo[struct{}, []k0rdent.Region]

	// projectRegions is each project's region as this run read it. See
	// scope.go.
	projectRegions memo[string, projectRegionAnswer]

	// addressPools is each address pool as this run read it, for the plan-time
	// subnet check. See subnet_pool_check.go.
	addressPools memo[string, k0rdent.AddressPool]

	// caches is the per-run state each resource family keeps. See
	// familyCaches.
	caches familyCaches

	// DeleteNonemptyProjects is the provider block's delete_nonempty_projects.
	// See project_holdings.go.
	DeleteNonemptyProjects bool
}

// RequireRegion returns the configured region, or an error diagnostic.
//
// Region is optional at configure time on purpose. Requiring it would give one
// failure instead of one per resource, but it would also make the provider
// unconfigurable by anyone who does not already know a region id, and the only way
// to learn one is the region-discovery call, which needs a configured provider.
func (m *Meta) RequireRegion() (string, diag.Diagnostics) {
	var diags diag.Diagnostics
	if m.Region != "" {
		return m.Region, diags
	}
	diags.AddError(
		"No region configured",
		fmt.Sprintf(
			"This resource is regional and the provider has no region.\n\n"+
				"Set the `region` attribute in the provider block or the %s environment variable. "+
				"Valid ids come from `%s`; they are deployment-specific, so there is "+
				"no default worth guessing.",
			EnvVar(envRegion), regionsOperation,
		),
	)
	return "", diags
}

// RequireProject returns the configured project slug, or an error diagnostic.
// Optional for the same reason as Region: the region-wide catalogs are not
// project-scoped.
func (m *Meta) RequireProject() (string, diag.Diagnostics) {
	var diags diag.Diagnostics
	if m.Project != "" {
		return m.Project, diags
	}
	diags.AddError(
		"No project configured",
		fmt.Sprintf(
			"This resource is project-scoped and the provider has no project.\n\n"+
				"Set the `project` attribute in the provider block or the %s environment variable. "+
				"The value is the project's `id`.",
			EnvVar(envProject),
		),
	)
	return "", diags
}

// familyCaches is the per-run state each resource family keeps. One run
// serves one plan or one apply. The webhook list's types sit below it so this
// file doesn't depend on the file holding their methods, webhook_list_memo.go.
type familyCaches struct {
	// vpcTeardown is each VPC an owner stopped reporting during teardown. See
	// teardown_read.go.
	vpcTeardown vpcTeardownMemo

	// vpcBindings is what each VPC binding written in this run of the provider
	// holds, so a destroy tells a binding a newer instance wrote moments ago
	// from the one it's destroying. See resource_vpc_security_groups.go.
	vpcBindings bindingLedger

	// webhookList is the subscription list this run read last, shared by every
	// lookup of one subscription. See webhook_list_memo.go.
	webhookList webhookListMemo

	// relays lets the kubeconfig ephemeral's Close find its relay.
	relays relayRegistry
}

// webhookListMemo is the last subscription list this process read, shared by
// every lookup of one subscription.
//
// No lock is held across the network. The first lookup that finds nothing
// fresh sends the list request, and lookups that arrive while it's in flight
// wait for that one request and take its answer, an error included. So a
// platform answering 503 through a minute of retries costs a refresh one
// minute, however many subscriptions it reads, rather than a minute each.
//
// Every write this provider makes to a subscription forgets the list
// afterwards. forget also detaches the request in flight, so a lookup after
// the write sends its own, and a list that was in flight while the write
// landed is never stored. A create's own read therefore always sees the
// create. A failed list answers only the lookups that shared it, and the next
// one asks again.
type webhookListMemo struct {
	mu     sync.Mutex
	rows   []k0rdent.WebhookSubscription
	at     time.Time
	held   bool
	flight *webhookListFlight
	// writes counts forget calls, so a request that was in flight across
	// one isn't stored.
	writes uint64

	// now is the clock, for tests. Nil is time.Now.
	now func() time.Time
}

// webhookListFlight is one list request and everyone waiting on it.
type webhookListFlight struct {
	done  chan struct{}
	rows  []k0rdent.WebhookSubscription
	diags diag.Diagnostics
}

// defaultTags is the provider's default_tags as one plan, apply or read sees
// the provider block. The zero value is known and empty.
type defaultTags struct {
	// unknown is true when default_tags, or a value in it, waits on
	// something not applied yet.
	unknown bool
	tags    map[string]string
}

// waitConfig bounds one lifecycle wait.
type waitConfig struct {
	Timeout time.Duration
	// Long is the default for a cluster's and an instance group's create and
	// delete, which take hours on hardware. Zero means Timeout.
	Long     time.Duration
	Interval time.Duration
	// ProvisionalFailureWindow is how long a provisionalFailure is tolerated.
	// Zero means terminal on sight.
	ProvisionalFailureWindow time.Duration
	// LeftoverWindow is how long a project's destroy waits for the platform
	// to remove its own objects whose owner is gone before it warns about
	// them. Zero means warn on sight. See awaitLeftovers.
	LeftoverWindow time.Duration
	// Raise names the settings that lengthen this wait, for the timeout message.
	// Empty means the resource's `timeouts` block and `operation_timeout`.
	Raise string
}

type projectRegionAnswer struct {
	region string
	known  bool
}

// vpcTeardownMemo records the VPC a released owner stopped reporting in this
// provider run. A data source whose id comes from the owner's vpc, or that
// depends_on the owner, reads after the owner records the held id.
type vpcTeardownMemo struct {
	mu  sync.Mutex
	ids map[string]struct{}
}

// bindingLedger records, per VPC, the binding a Create or Update last wrote in
// this run of the provider.
//
// Terraform runs one provider process for a whole apply, and every instance
// of the VPC security groups resource in it shares one Meta, so this is the
// one place the replacement's write and the old instance's destroy can meet.
// The platform gives a binding no id or generation to compare instead.
// `updatedAt` also moves on the platform's own state transitions, so it can't
// say who wrote.
type bindingLedger struct {
	mu    sync.Mutex
	byVPC map[string]bindingWrite
	held  map[string]*sync.Mutex
	// left is, per group, the VPCs with no default group that a destroy in
	// this run left the group bound to. See leftOnVPC.
	left map[string][]string
}

// bindingWrite is one recorded write: the groups the platform reported, and
// the token the writing instance keeps in its private state.
type bindingWrite struct {
	groups []string
	token  string
}
