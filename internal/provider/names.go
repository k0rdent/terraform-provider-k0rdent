// Package provider implements the k0rdent AI Terraform provider.
package provider

import "strings"

const (
	// ProviderTypeName is the name Terraform users write in a
	// `required_providers` block and the prefix on every resource and data
	// source this provider exposes.
	ProviderTypeName = "k0rdent"

	// resourceNameSeparator sits between the type name and a resource's own
	// suffix. Terraform requires that resource names begin with the provider
	// type name followed by an underscore.
	resourceNameSeparator = "_"

	// RegistryNamespace is the owner half of the registry source address:
	// registry.terraform.io/k0rdent/k0rdent.
	RegistryNamespace = "k0rdent"

	// registryHost is the public Terraform registry. It is not name-dependent
	// and is here only so RegistryAddress reads as one string.
	registryHost = "registry.terraform.io"
)

// RegistryAddress is the source address Terraform resolves this provider by,
// e.g. "registry.terraform.io/k0rdent/k0rdent". Both halves are derived.
//
// This address is what `dev_overrides` keys on during local development, and
// it is the one string that becomes permanent at first publish — the registry
// source cannot be renamed afterwards.
func RegistryAddress() string {
	return registryHost + "/" + RegistryNamespace + "/" + ProviderTypeName
}

// ResourcePrefix is the string every resource and data source name starts
// with, e.g. "k0rdent_". Derived, never written out.
func ResourcePrefix() string {
	return ProviderTypeName + resourceNameSeparator
}

// ResourceName builds a fully qualified resource or data source name from its
// suffix: ResourceName("kubernetes_cluster") -> "k0rdent_kubernetes_cluster".
//
// Every resource must build its name this way. A
// resource that spells the prefix out defeats the single-constant rule and
// turns the rename into a sweep.
func ResourceName(suffix string) string {
	return ResourcePrefix() + suffix
}

// EnvPrefix is the prefix on every environment variable this provider reads,
// e.g. "K0RDENT_". Derived from the same constant.
//
// Hyphens become underscores: `k0rdent-ai` is a legal Terraform provider type
// name but `K0RDENT-AI_ENDPOINT` is not a legal shell identifier, so a rename
// to a hyphenated name would otherwise produce variables nobody can export.
func EnvPrefix() string {
	return strings.ToUpper(strings.ReplaceAll(ProviderTypeName, "-", "_")) + "_"
}

// EnvVar builds a fully qualified environment variable name from its suffix:
// EnvVar("CLIENT_SECRET") -> "K0RDENT_CLIENT_SECRET".
func EnvVar(suffix string) string {
	return EnvPrefix() + suffix
}

// Env var suffixes. The prefix is derived (EnvPrefix), so a rename moves these too.
const (
	envEndpoint         = "ENDPOINT"
	envRegion           = "REGION"
	envProject          = "PROJECT"
	envOperationTimeout = "OPERATION_TIMEOUT"
	envPollInterval     = "POLL_INTERVAL"
	envDeleteNonempty   = "DELETE_NONEMPTY_PROJECTS"
	envClientID         = "CLIENT_ID"
	envClientSecret     = "CLIENT_SECRET"
	envAPIKey           = "API_KEY"
)

// Attribute, field, and operation names shared across provider files.
const (
	nameAddressPool           = "address_pool"
	nameAdminOnly             = "admin_only"
	nameAPIEndpoint           = "api_endpoint"
	nameAttempt               = "attempt"
	nameCapacityGiB           = "capacity_gib"
	nameCluster               = "cluster"
	nameClusterID             = "cluster_id"
	nameClusterType           = "cluster_type"
	nameCreate                = "create"
	nameCreatedAt             = "created_at"
	nameCreatedBy             = "created_by"
	nameDelete                = "delete"
	nameDescription           = "description"
	nameDisabledAt            = "disabled_at"
	nameDisplayName           = "display_name"
	nameDisplayNameRegex      = "display_name_regex"
	nameEgress                = "egress"
	nameError                 = "error"
	nameExcludeRanges         = "exclude_ranges"
	nameExecution             = "execution"
	nameExecutionID           = "execution_id"
	nameGateway               = "gateway"
	nameHeadroom              = "headroom"
	nameIncludePlatformOwned  = "include_platform_owned"
	nameIngress               = "ingress"
	nameInstanceGroup         = "instance_group"
	nameIPVersion             = "ip_version"
	nameIsActive              = "is_active"
	nameKubernetesVersion     = "kubernetes_version"
	nameLimit                 = "limit"
	nameMACAddress            = "mac_address"
	nameMethod                = "method"
	nameNetwork               = "network"
	nameNodeCount             = "node_count"
	nameNodePool              = "node_pool"
	nameNodePools             = "node_pools"
	nameOperation             = "operation"
	nameOptions               = "options"
	nameOrganizationID        = "organization_id"
	nameOverLimit             = "over_limit"
	nameOwnerKind             = "owner_kind"
	namePartition             = "partition"
	namePreferred             = "preferred"
	namePrefixLength          = "prefix_length"
	nameProject               = "project"
	nameProtocol              = "protocol"
	nameReason                = "reason"
	nameRegion                = "region"
	nameRemoteVPC             = "remote_vpc"
	nameResolvedAddresses     = "resolved_addresses"
	nameResource              = "resource"
	nameRoles                 = "roles"
	nameRuleCount             = "rule_count"
	nameScope                 = "scope"
	nameScopeID               = "scope_id"
	nameScopes                = "scopes"
	nameSecurityGroups        = "security_groups"
	nameSelfLink              = "self_link"
	nameServer                = "server"
	nameSSHAccess             = "ssh_access"
	nameSSHPublicKeyRefs      = "ssh_public_key_refs"
	nameSSHPublicKeys         = "ssh_public_keys"
	nameSSHPublicKeysWO       = "ssh_public_keys_wo"
	nameState                 = "state"
	nameStateMessage          = "state_message"
	nameStateReason           = "state_reason"
	nameStatus                = "status"
	nameStorageCeilingGiB     = "storage_ceiling_gib"
	nameStore                 = "store"
	nameSubnet                = "subnet"
	nameTimeouts              = "timeouts"
	nameUsername              = "username"
	nameVersion               = "version"
	nameAction                = "action"
	operationCreateCluster    = "createCluster"
	operationCreateVPCPeering = "createVPCPeering"
	schemeHTTPS               = "https"
	stateDeleting             = "deleting"
	stateTypeString           = `"string"`
)

// Descriptions shared by schemas that expose the same fields.
const (
	descClusterRegion     = "Region the cluster is in. Defaults to the provider's `region`."
	descClusterProject    = "Project the cluster is in. Defaults to the provider's `project`."
	descClusterTypeID     = "The ClusterType's id, its slug in the region's catalog."
	descCreatedAt         = "When it was created, as RFC 3339."
	descCreatedBy         = "The user id of the administrator who created it."
	descDisplayName       = "Human-readable name, for display only."
	descExportPath        = "Export path on the server."
	descExportProtocol    = "Protocol the export is served over."
	descFreeForm          = "Free-form text describing it, for people to read."
	descLifecycleState    = "Lifecycle state as last read from the platform."
	descMountOptions      = "Mount options the platform recommends."
	descOptionalFreeForm  = "Free-form text describing it, for people to read, when one was set."
	descRegionRead        = "Region to read. Defaults to the provider's `region`."
	descSequentialVersion = "Sequential version number, for display."
	descStorageServer     = "Address of the storage server."
)

// UserAgent is what the provider identifies itself as to the API, e.g.
// "Terraform/1.9.5 (+https://www.terraform.io) terraform-provider-k0rdent/0.1.0".
// The binary name and the type name are the same string by registry rule, so
// this derives too.
//
// The Terraform product comes first, in the form HashiCorp's own SDK writes
// it, so a gateway log reads the same as one for any other provider. It's left
// out when Terraform didn't say which version it is, as a test harness
// driving Configure directly doesn't.
//
// appended is the value of appendUserAgentEnv. It goes last, trimmed, the way
// the SDK adds it, so a pipeline that names itself there is named on this
// provider's requests as on every other's.
func UserAgent(version, terraformVersion, appended string) string {
	if version == "" {
		version = "dev"
	}
	ua := "terraform-provider-" + ProviderTypeName + "/" + version
	if terraformVersion != "" {
		ua = "Terraform/" + terraformVersion + " (+https://www.terraform.io) " + ua
	}
	if appended = strings.TrimSpace(appended); appended != "" {
		ua += " " + appended
	}
	return ua
}

// appendUserAgentEnv is the variable Terraform's tooling reads for product
// tokens to add to every provider's User-Agent.
const appendUserAgentEnv = "TF_APPEND_USER_AGENT"

// Each resource, data source and action's half of its Terraform name. The
// prefix comes from ProviderTypeName, so a rename does not reach these.
const (
	addressPoolsDataSourceSuffix         = "address_pools"
	clusterCancelOperationActionSuffix   = "cluster_cancel_operation"
	clusterDataSourceSuffix              = "kubernetes_cluster"
	clusterResourceSuffix                = "kubernetes_cluster"
	clusterTypeDataSourceSuffix          = "cluster_type"
	clusterTypeVersionsDataSourceSuffix  = "cluster_type_versions"
	fileStoreResourceSuffix              = "file_store"
	instanceDataSourceSuffix             = "instance"
	instanceGroupDataSourceSuffix        = "instance_group"
	instanceGroupResourceSuffix          = "instance_group"
	instancePowerActionSuffix            = "instance_power"
	instancesDataSourceSuffix            = "instances"
	kubeconfigDataSourceSuffix           = "cluster_kubeconfig"
	networkResourceSuffix                = "network"
	organizationsDataSourceSuffix        = "organizations"
	projectDataSourceSuffix              = "project"
	projectResourceSuffix                = "project"
	projectsDataSourceSuffix             = "projects"
	regionsDataSourceSuffix              = "regions"
	securityGroupResourceSuffix          = "security_group"
	serviceAccountDataSourceSuffix       = "service_account"
	serviceAccountsDataSourceSuffix      = "service_accounts"
	shareTypesDataSourceSuffix           = "share_types"
	subnetResourceSuffix                 = "subnet"
	vpcDataSourceSuffix                  = "vpc"
	vpcPeeringResourceSuffix             = "vpc_peering"
	vpcSecurityGroupsResourceSuffix      = "vpc_security_groups"
	vpcsDataSourceSuffix                 = "vpcs"
	webhookDeliveriesDataSourceSuffix    = "webhook_deliveries"
	webhookSubscriptionDataSourceSuffix  = "webhook_subscription"
	webhookSubscriptionResourceSuffix    = "webhook_subscription"
	webhookSubscriptionsDataSourceSuffix = "webhook_subscriptions"
)

// deleteNonemptyAttribute is the provider block's setting that lets a destroy
// delete a project still holding objects. See project_holdings.go.
const deleteNonemptyAttribute = "delete_nonempty_projects"

// tagsAllAttribute is every tagged resource's computed merge.
const tagsAllAttribute = "tags_all"
