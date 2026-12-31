package provider

import (
	"strings"

	sdk "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
)

const (
	ProviderTypeName = "k0rdent"

	resourceNameSeparator = "_"

	RegistryNamespace = "k0rdent"

	registryHost = "registry.terraform.io"
)

func RegistryAddress() string {
	return registryHost + "/" + RegistryNamespace + "/" + ProviderTypeName
}

func ResourcePrefix() string {
	return ProviderTypeName + resourceNameSeparator
}

func ResourceName(suffix string) string {
	return ResourcePrefix() + suffix
}

func addressHint(resourceName string) string {
	return "replacing <address> with this resource's address, such as " + resourceName + ".example"
}

func EnvPrefix() string {
	return strings.ToUpper(strings.ReplaceAll(ProviderTypeName, "-", "_")) + "_"
}

func EnvVar(suffix string) string {
	return EnvPrefix() + suffix
}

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

const (
	nameAddressPool           = "address_pool"
	nameAdminOnly             = "admin_only"
	nameAPIEndpoint           = "api_endpoint"
	nameAttempt               = "attempt"
	nameCapacityDecrease      = "planned_capacity_decrease"
	nameCapacityGiB           = "capacity_gib"
	nameCluster               = "cluster"
	nameClusterCACertificate  = "cluster_ca_certificate"
	nameClusterID             = "cluster_id"
	nameClusterType           = "cluster_type"
	nameGroupReleaseInstances = "release_instances"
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
	nameEVPNFabric            = "evpn"
	nameExcludeRanges         = "exclude_ranges"
	nameExecution             = "execution"
	nameExecutionID           = "execution_id"
	nameGateway               = "gateway"
	subnetGatewayInput        = "allocate_gateway"
	nameHeadroom              = "headroom"
	nameIncludePlatformOwned  = "include_platform_owned"
	nameInfiniBandFabric      = "infiniband"
	nameIngress               = "ingress"
	nameInstanceGroup         = "instance_group"
	nameIPVersion             = "ip_version"
	nameIsActive              = "is_active"
	nameKubernetesVersion     = "kubernetes_version"
	nameCount                 = "count"
	nameLimit                 = "limit"
	nameLocalVPC              = "local_vpc"
	nameMACAddress            = "mac_address"
	nameMethod                = "method"
	nameNetwork               = "network"
	nameNodeCount             = "node_count"
	nameNodePool              = "node_pool"
	nameNodePools             = "node_pools"
	nameNVLinkFabric          = "nvlink"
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
	takeoverShrinkAttribute   = "takeover_shrink"
	doubtfulCreateAttribute   = "doubtful_create"
	nameSSHAccess             = "ssh_access"
	nameSSHPublicKeyRefs      = "ssh_public_key_refs"
	nameSSHPublicKeys         = "ssh_public_keys"
	nameSSHPublicKeysWO       = "ssh_public_keys_wo"
	nameStorageCeiling        = "storage_ceiling_gib"
	nameState                 = "state"
	nameStateMessage          = "state_message"
	nameStateReason           = "state_reason"
	nameStatus                = "status"
	nameStore                 = "store"
	nameSubnet                = "subnet"
	nameTimeouts              = "timeouts"
	nameUsername              = "username"
	nameVersion               = "version"
	nameAction                = "action"

	operationCreateCluster       = "createCluster"
	operationCreateInstanceGroup = "createInstanceGroup"
	operationCreateNetwork       = "createNetwork"
	operationCreateSubnet        = "createSubnet"
	operationCreateVPCPeering    = "createVPCPeering"

	schemeHTTPS        = "https"
	stateDeleting      = "deleting"
	deletedState       = "deleted"
	createTeardownSays = "the platform reports %s as %s, so it is being torn down and will not become active"
	stateTypeString    = `"string"`
)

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

const appendUserAgentEnv = "TF_APPEND_USER_AGENT"

const (
	addressPoolsDataSourceSuffix         = "address_pools"
	clusterCancelOperationActionSuffix   = "cluster_cancel_operation"
	clusterDataSourceSuffix              = "kubernetes_cluster"
	clusterResourceSuffix                = "kubernetes_cluster"
	clusterTypeDataSourceSuffix          = "cluster_type"
	clusterTypeVersionDataSourceSuffix   = "cluster_type_version"
	clusterTypeVersionsDataSourceSuffix  = "cluster_type_versions"
	fileStoreResourceSuffix              = sdk.KindFileStore
	instanceDataSourceSuffix             = "instance"
	instanceGroupDataSourceSuffix        = "instance_group"
	instanceGroupKind                    = "instance group"
	instanceGroupResourceSuffix          = "instance_group"
	instancePowerActionSuffix            = "instance_power"
	instancesDataSourceSuffix            = "instances"
	kubeconfigDataSourceSuffix           = "cluster_kubeconfig"
	networkResourceSuffix                = sdk.KindNetwork
	organizationsDataSourceSuffix        = "organizations"
	projectDataSourceSuffix              = "project"
	projectResourceSuffix                = sdk.KindProject
	projectsDataSourceSuffix             = "projects"
	regionsDataSourceSuffix              = "regions"
	securityGroupKind                    = "security group"
	securityGroupResourceSuffix          = sdk.KindSecurityGroup
	serviceAccountDataSourceSuffix       = "service_account"
	serviceAccountsDataSourceSuffix      = "service_accounts"
	shareTypesDataSourceSuffix           = "share_types"
	subnetResourceSuffix                 = sdk.KindSubnet
	vpcDataSourceSuffix                  = "vpc"
	vpcPeeringResourceSuffix             = sdk.KindVPCPeering
	vpcSecurityGroupsResourceSuffix      = "vpc_security_groups"
	webhookSubscriptionKind              = "webhook subscription"
	vpcsDataSourceSuffix                 = "vpcs"
	webhookDeliveriesDataSourceSuffix    = "webhook_deliveries"
	webhookSubscriptionResourceSuffix    = "webhook_subscription"
	webhookSubscriptionsDataSourceSuffix = "webhook_subscriptions"
)

const deleteNonemptyAttribute = "delete_nonempty_projects"

// OpenTofu has no actions, so advice that names one says what it needs.
const actionsNeedTerraform = "which needs Terraform 1.14 or later"

const previousSecretExpiresAtAttribute = "previous_secret_expires_at"

const webhookDisabledAtDescription = "When the platform turned the subscription off because deliveries to its `url` kept failing, as " +
	"RFC 3339. `is_active` then reads `false`. Null while it hasn't been. You can't reenable a " +
	"subscription once the platform turns it off. Fix the endpoint, then delete and recreate the " +
	"subscription to resume delivery."
