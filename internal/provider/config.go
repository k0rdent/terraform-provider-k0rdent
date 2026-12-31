package provider

import (
	"cmp"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster/template"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/webhook"
)

const DefaultEndpoint = "https://api.k0rdent.ai"

var globalRegion = string(k0rdent.RegionTypeGlobal)

const regionsOperation = "GET /v1/regions"

const exampleClusterTypeRef = "/v1/regions/us-texas-1/compute/cluster-types/gpu-training"

const clusterTypeRefFormText = "/v1/regions/{region}/compute/cluster-types/{id}, " +
	"with an optional /versions/{version_id} to pin a version"

const addressPoolRefFormText = "A new subnet takes `/v1/regions/{region}/networking/address-pools/{id}` or `/v1/regions/{region}/compute/address-pools/{id}`. "

// This prefix validates configured references. Requests use generated operation paths.
const clusterTypeRefRegionsPrefix = "/v1/regions/"

const (
	DefaultOperationTimeout     = 2 * time.Hour
	DefaultLongOperationTimeout = 3 * time.Hour
	// The platform stops watching a cluster upgrade or scale after 6h. Waiting a
	// little longer reports its verdict instead of a timeout.
	DefaultClusterUpdateTimeout = 6*time.Hour + 30*time.Minute
	DefaultPollInterval         = 10 * time.Second

	MinPollInterval = time.Second

	DefaultProvisionalFailureWindow = behavior.ProvisionalFailureWindow

	DefaultLeftoverWindow      = 3 * time.Minute
	DefaultOwnedVPCWindow      = 2 * time.Minute
	DefaultOwnedVPCInterval    = time.Second
	DefaultOwnedVPCMaxInterval = 10 * time.Second
)

// Loopback can host the real platform, so acceptance tests override this explicitly.
var ProvisionalFailureWindow = linkedWindow(linkedProvisionalFailureWindow)

// Acceptance binaries set this with -ldflags -X.
var linkedProvisionalFailureWindow string

func linkedWindow(s string) time.Duration {
	if d, err := time.ParseDuration(s); err == nil {
		return d
	}
	return DefaultProvisionalFailureWindow
}

type Settings struct {
	Endpoint string

	Region string

	Project string

	OperationTimeout     time.Duration
	PollInterval         time.Duration
	LongOperationTimeout time.Duration
	ClusterUpdateTimeout time.Duration

	DeleteNonemptyProjects bool

	Credential CredentialSource
}

type CredentialKind string

const (
	ServiceAccountCredential CredentialKind = "service account"

	APIKeyCredential CredentialKind = "API key"
)

type CredentialSource struct {
	Kind         CredentialKind
	ClientID     string
	ClientSecret string
	APIKey       string
}

func (c CredentialSource) build() k0rdent.Credential {
	switch c.Kind {
	case APIKeyCredential:
		return k0rdent.NewAPIKeyCredential(c.APIKey, nil)
	case ServiceAccountCredential:
		return k0rdent.NewServiceAccountCredential(c.ClientID, c.ClientSecret, nil)
	default:
		return nil
	}
}

type blockValues struct {
	Endpoint               string
	Region                 string
	Project                string
	OperationTimeout       string
	PollInterval           string
	DeleteNonemptyProjects *bool
}

func resolveSettings(block blockValues, getenv func(string) string) (Settings, diag.Diagnostics) {
	var diags diag.Diagnostics

	env := func(suffix string) string {
		value := getenv(EnvVar(suffix))
		if suffix == envClientSecret || suffix == envAPIKey {
			k0rdent.RegisterDiagnosticSecret(value)
		}
		return strings.TrimSpace(value)
	}

	s := Settings{
		Endpoint: cmp.Or(strings.TrimSpace(block.Endpoint), env(envEndpoint), DefaultEndpoint),
		Region:   cmp.Or(strings.TrimSpace(block.Region), env(envRegion)),
		Project:  cmp.Or(strings.TrimSpace(block.Project), env(envProject)),
	}

	diags.Append(validateEndpoint(s.Endpoint)...)
	diags.Append(validateRegion(s.Region)...)
	diags.Append(validateProject(s.Project)...)

	operationTimeout := cmp.Or(strings.TrimSpace(block.OperationTimeout), env(envOperationTimeout))
	s.OperationTimeout = resolveDuration(
		"operation_timeout", envOperationTimeout, operationTimeout, DefaultOperationTimeout, &diags,
	)
	s.LongOperationTimeout = DefaultLongOperationTimeout
	s.ClusterUpdateTimeout = DefaultClusterUpdateTimeout
	if operationTimeout != "" {
		s.LongOperationTimeout = s.OperationTimeout
		s.ClusterUpdateTimeout = s.OperationTimeout
	}
	s.PollInterval = resolveDuration(
		"poll_interval", envPollInterval,
		cmp.Or(strings.TrimSpace(block.PollInterval), env(envPollInterval)),
		DefaultPollInterval, &diags,
	)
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

func validateEndpoint(endpoint string) diag.Diagnostics {
	var diags diag.Diagnostics

	// No message here quotes the endpoint. Any part of a refused one can hold a
	// secret, such as a token in the query.
	invalid := func(problem string) {
		diags.AddError(
			"Invalid API endpoint",
			fmt.Sprintf(
				"%s The value isn't shown here, because it can hold a secret.\n\n"+
					"The endpoint is the API's base URL — scheme and host, for example %q. "+
					"Set it with the `endpoint` attribute in the provider block or the %s "+
					"environment variable.",
				problem, DefaultEndpoint, EnvVar(envEndpoint),
			),
		)
	}

	// Reject any @ before parsing the endpoint. A malformed URL can contain a
	// password that url.Parse misses.
	if strings.Contains(endpoint, "@") {
		diags.AddError(
			"The API endpoint has a user name or password in it",
			fmt.Sprintf(
				"The endpoint contains an `@`, which separates a user name or password from the host. The value "+
					"isn't shown here, because it can hold a password.\n\n"+
					"Give the scheme and host only, for example %q, with the `endpoint` attribute in the "+
					"provider block or the %s environment variable. The provider signs in with %s and %s. If the `@` "+
					"belongs to a base path, write it as `%%40`.",
				DefaultEndpoint, EnvVar(envEndpoint), EnvVar(envClientID), EnvVar(envClientSecret),
			),
		)
		return diags
	}

	u, err := url.Parse(endpoint)
	if hasControlCharacter(endpoint) || err == nil && hasControlCharacter(u.Path) {
		invalid("The endpoint contains a literal or percent-encoded control character.")
		return diags
	}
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
	if u.Scheme == "http" && !k0rdent.IsLoopbackHost(u.Hostname()) {
		diags.AddError(
			"The API endpoint is not encrypted",
			"The endpoint is http, and the credential is sent in the body of the token request, so it "+
				"would go over the wire in cleartext.\n\n"+
				"Use https. http is accepted only for a loopback address, which is what the "+
				"local fake runs on.",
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
				"The endpoint's path has a segment that looks like an API version. The value isn't shown here, because it can hold a secret.\n\n"+
					"Give the base URL only, for example %q. Operation paths — including the "+
					"version — come from the generated client, so a version here is sent twice and "+
					"every request 404s.\n\n"+
					"A base path that is not a version is fine, for a landscape served under one.",
				DefaultEndpoint,
			),
		)
		return diags
	}

	return diags
}

var pathSegment = regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)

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

func validateRegion(region string) diag.Diagnostics {
	return validatePathSegment(nameRegion, region)
}

func validateProject(project string) diag.Diagnostics {
	return validatePathSegment(nameProject, project)
}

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

type Meta struct {
	Client *k0rdent.ClientWithResponses

	Endpoint string

	Region  string
	Project string

	DefaultTags defaultTags

	Wait waitConfig

	regionList memo[struct{}, k0rdent.RegionPage]

	projectRegions memo[string, projectRegionAnswer]

	addressPools memo[string, k0rdent.AddressPool]

	poolCatalogs memo[string, template.ClusterType]

	listedLeftovers memo[string, []leftover]

	// command names the Terraform command of this walk, or is empty.
	command string

	caches     familyCaches
	plannedIDs plannedIDs
	takeovers  *takeovers
	// failedCreates belongs to takeovers, but lasts for this walk only.
	failedCreates failedCreates
	adoptions     adoptions

	plannedShrinks plannedShrinks

	freed freedLedger

	DeleteNonemptyProjects bool

	// Only the synthetic upgrade tests enable this policy.
	syntheticUpgradePoolGrowth bool
}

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

type familyCaches struct {
	vpcTeardown       vpcTeardownMemo
	pendingVPCOwners  sync.Map // clusterTarget scopes with a planned owner create
	missingRemoteVPCs sync.Map // remote VPC URIs missing at plan time
	heldSizes         sync.Map // pools and sizes of the subnets in state, as subnetNeeds gives them
	adoptedWebhooks   sync.Map // the IDs of the subscriptions a create took over
	deletedWebhooks   sync.Map // the IDs of the subscriptions a delete removed
	droppedWebhooks   sync.Map // the IDs of the rows a refresh dropped
	webhookCreates    sync.Map // a queue of one per endpoint and event set

	vpcBindings bindingLedger

	webhookList webhookListMemo

	relays relayRegistry
}

// Writes detach the active lookup and prevent it from refreshing the memo.
type webhookListMemo struct {
	mu     sync.Mutex
	rows   webhook.Subscriptions
	at     time.Time
	held   bool
	flight *webhookListFlight
	// The generation invalidates a reply when a write landed during its request.
	writes uint64

	now func() time.Time
}

type webhookListFlight struct {
	done  chan struct{}
	rows  webhook.Subscriptions
	diags diag.Diagnostics
	// private marks an error from the lister's own cancellation or deadline.
	private bool
	// noToken says that the lister got no access token.
	noToken bool
}

type defaultTags struct {
	unknown bool
	tags    map[string]string
}

type waitConfig struct {
	Timeout                  time.Duration
	Long                     time.Duration
	ClusterUpdate            time.Duration
	Interval                 time.Duration
	ProvisionalFailureWindow time.Duration
	LeftoverWindow           time.Duration
	OwnedVPCWindow           time.Duration
	OwnedVPCInterval         time.Duration
	Raise                    string
}

func (s Settings) wait() waitConfig {
	return waitConfig{
		Timeout:                  s.OperationTimeout,
		Long:                     s.LongOperationTimeout,
		ClusterUpdate:            s.ClusterUpdateTimeout,
		Interval:                 s.PollInterval,
		ProvisionalFailureWindow: ProvisionalFailureWindow,
		LeftoverWindow:           DefaultLeftoverWindow,
		OwnedVPCWindow:           DefaultOwnedVPCWindow,
		OwnedVPCInterval:         DefaultOwnedVPCInterval,
	}
}

type projectRegionAnswer struct {
	region string
	known  bool
}

type vpcTeardownMemo struct {
	mu  sync.Mutex
	ids map[string]struct{}
}

// Terraform instances share this ledger because the API gives a binding no generation.
type bindingLedger struct {
	mu    sync.Mutex
	byVPC map[string]bindingWrite
	held  map[string]*sync.Mutex
	left  map[string][]string
}

type bindingWrite struct {
	groups []string
	token  string
}
