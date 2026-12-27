package provider

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// Guidance follows the platform's own text and precedes its request ID.
// Reasons the contract documents only for operations this provider never
// calls, an invitation's DOMAIN_NOT_OWNED or an identity provider's
// INVALID_DISCOVERY_URL, aren't listed: guidance for an answer it can't get
// would be untested text.

var reasonGuidance = map[string]string{
	"INVALID_ARGUMENT": "Check the field named in the platform's message. Correct it in the Terraform " +
		"configuration, then run a new plan. If the message names no setting you control, report it to the " +
		"platform team with " + reportDetails,
	"CONFLICT_SHARE_TYPE_MISMATCH": "Check the `share_type` of the project's existing file stores in this region. " +
		"Set `share_type` to match them, or choose another project or region. If a conflicting store is being " +
		"removed, wait for its removal before applying again.",
	"NON_INTERACTIVE_PRINCIPAL": "The platform lets only a person create credentials or change access " +
		"policies, and the provider signs in as a service account. Make this change as a person in the " +
		"console, or take it out of this configuration.",
	"INSUFFICIENT_CAPACITY": "The platform has no room for what was asked. For a subnet, the pool has no " +
		"free block that size: ask for a smaller one with a larger `prefix_length`, or choose another " +
		"`address_pool`. A routable pool also holds cluster VIPs, so a non-routable pool is the usual fix. " +
		"For compute, choose another size or region, or apply again later.",
	"CONFLICT_BACKEND_CAPACITY_EXCEEDED": "The storage behind this share type has no capacity left. " +
		"Choose another `share_type` or a smaller `capacity_gib`, or report it with " + reportDetails,
	"CONFLICT_CAPACITY_BELOW_USAGE": "The new `capacity_gib` is below what the store already holds. " +
		"Set it at or above the store's usage, or free space first.",
	"CONFLICT_IMMUTABLE": "The platform won't change this field in place. Put it back to the value in " +
		"state, or replace the resource with `terraform apply -replace=ADDRESS`.",
	"QUOTA_EXCEEDED": quotaReturnsLate + " Otherwise ask for less, free usage elsewhere, or have the binding limit raised.",
	"QUOTA_UNASSIGNED": "The organization has no quota profile, and the platform requires one. An " +
		"operator has to assign it. Applying again won't help until then.",
}

// quotaReturnsLate covers a create or a scale sent right after a delete or a
// shrink, which can reach the platform before the quota is released.
const quotaReturnsLate = "Quota from a delete or a shrink can take a short while to come back, so if something " +
	"was just deleted or shrunk, apply again."

// invalidArgumentGuidance adds the contract's ClusterType checks to the
// generic field correction for the two creates that take node pools.
var invalidArgumentGuidance = map[string]string{
	operationCreateCluster: "Check each `node_pool` id and `node_count` against " +
		"`data.k0rdent_cluster_type.node_pools`. Keep each count within `node_count_min` and `node_count_max`, " +
		"and check `node_count_default` for an omitted pool. Check that `status` is `available`, since the " +
		"platform refuses a deprecated cluster type. Correct the configuration, then run a new plan.",
	operationCreateInstanceGroup: "Check each `node_pool` id and `size` against " +
		"`data.k0rdent_cluster_type.node_pools`. Keep each size within `node_count_min` and `node_count_max`. " +
		"Check that `status` is `available`, since the platform refuses a deprecated cluster type. Correct the " +
		"configuration, then run a new plan.",
}

// A store that can't grow keeps its data only in the same share type, so this
// leaves out the general advice to choose another.
const storeCantGrowGuidance = "The storage behind this store has no capacity left for that size. Set a smaller `capacity_gib`, " +
	"or report it with " + reportDetails

// conflictStateGuidance is the next step for a create the platform refused
// with CONFLICT_STATE (API v1.4): something the create needs isn't in a state
// that allows it, which sending the create again doesn't change.
var conflictStateGuidance = map[string]string{
	operationCreateCluster: "Nothing was created. The message above names what the platform found: a project " +
		"being deleted, an address pool the cluster type's network uses that isn't `active`, or a security " +
		"group in `security_groups` that started deleting. A project being deleted won't come back, so " +
		"create the cluster in another project. An address pool is for whoever runs the platform: `" +
		ResourceName(addressPoolsDataSourceSuffix) + "` shows its state, so apply again once it's `active`. " +
		"A security group being deleted has to come out of `security_groups` before applying again.",
	operationCreateInstanceGroup: "Nothing was created. An address pool the cluster type's network uses isn't " +
		"`active`, and the platform creates an instance group only while it is. An address pool is for " +
		"whoever runs the platform: `" + ResourceName(addressPoolsDataSourceSuffix) + "` shows its state, " +
		"so apply again once it's `active`.",
}

const operationCreateNetwork = "createNetwork"

const getClusterKubeconfigOperation = "getClusterKubeconfig"

// forbiddenGuidance names the roles to check when the gateway only says "forbidden".
// A role on a project can't authorize calls the gateway checks against its organization.
var forbiddenGuidance = func() map[string]string {
	// The gateway answers the same bare 403 for an organization that doesn't
	// exist, so each message names that too.
	const (
		noSuchOrg               = "and the platform gives this same 403 for an organization id that doesn't exist."
		organizationScopeClause = "organization, "
		organization            = "Reading an organization needs organizations-viewer, or a higher organizations role, " +
			"on it, " + noSuchOrg + " A credential scoped to a project can't have that role, but `%s` " +
			"lists the organizations it can see, with their status."
		project = "Reading a project through its organization needs organizations-viewer or compute-viewer, " +
			"or higher, on the " + organizationScopeClause + noSuchOrg + " A role on the project doesn't count, so the " +
			"`%s` data source reads a project-scoped credential's own project from the project list instead."
		quota = "Reading quota needs organizations-viewer, or a higher organizations role, on the " +
			organizationScopeClause + noSuchOrg + " A credential scoped to a project can't have that role, so use " +
			"one scoped to the organization or leave this read out."
		roles = "Listing roles needs iam-viewer or iam-admin on the " + organizationScopeClause + noSuchOrg +
			" A credential scoped to a project can't have either, so use one scoped to the organization " +
			"or leave this read out."
		accounts = "Reading service accounts needs iam-admin on the organization, not iam-viewer, " +
			noSuchOrg + " A credential scoped to a project can't have it, so use one scoped to the " +
			"organization or leave this read out."
		createProject = "Creating a project needs organizations-member or organizations-admin on the " +
			organizationScopeClause + noSuchOrg + " A credential scoped to a project can't have either. Ask for " +
			"organizations-admin: organizations-member can create a project but can't delete it, so a " +
			"destroy fails."
		updateProject = "Changing a project needs organizations-member or organizations-admin on the " +
			organizationScopeClause + noSuchOrg + " A credential scoped to a project can't have either, so use " +
			"one scoped to the organization."
		deleteProject = "Deleting a project needs organizations-admin on the organization, not " +
			"organizations-member, " + noSuchOrg + " A credential scoped to a project can't have it, so " +
			"delete the project with one scoped to the organization."
		createComputeResource = "Ask a project administrator to check the credential's compute role on the project or its organization. " +
			"The `compute-admin` role covers both create and destroy."
	)
	return map[string]string{
		operationCreateCluster:          createComputeResource,
		operationCreateNetwork:          createComputeResource,
		"getOrganization":               fmt.Sprintf(organization, ResourceName(organizationsDataSourceSuffix)),
		"getProjectInOrg":               fmt.Sprintf(project, ResourceName(projectDataSourceSuffix)),
		"getProjectQuota":               quota,
		"getTenantQuota":                quota,
		"listRoles":                     roles,
		"getServiceAccount":             accounts,
		"listServiceAccounts":           accounts,
		"listServiceAccountCredentials": accounts,
		operationCreateProjectInOrg:     createProject,
		"updateProjectInOrg":            updateProject,
		"deleteProjectInOrg":            deleteProject,
		getClusterKubeconfigOperation: "The provider's credential may no longer read the kubeconfig. " +
			"Ask a project administrator to check the credential's compute role on the project or its organization.",
	}
}()

// platformBuiltKinds are objects the platform builds for itself while it
// serves a request. The tenant API has no such object, so a refusal naming one
// is about something no configuration sets. A cluster create once answered
// 400 "prefixLength must be at most 31" about a VPCPrefix it made.
var platformBuiltKinds = []string{"VPCPrefix"}

const reportDetails = "the time of the failure and any operation or request IDs shown below."

// guidanceFor is the next step for a refusal, or "" when nothing more can be
// said than the platform's message. A top-level reason wins over a detail's,
// and a reason over the status.
func guidanceFor(apiErr *k0rdent.APIError) string {
	if guidance, found := guidanceForReason(apiErr); found {
		return guidance
	}
	if guidance := unauthorizedGuidance(apiErr); guidance != "" {
		return guidance
	}
	switch operation := apiErr.Operation; {
	case apiErr.StatusCode == http.StatusConflict && apiErr.HasReason(conflictState) && conflictStateGuidance[operation] != "":
		return conflictStateGuidance[operation]
	case lacksRole(apiErr) && forbiddenGuidance[operation] != "":
		return forbiddenGuidance[operation]
	case apiErr.HasReason(regionMismatch):
		// The transport's lookup, when it ran, already named the region.
		if regionMismatchAdvice(apiErr) != "" {
			return ""
		}
		return fmt.Sprintf("Set `region` to the project's region. The `%s` data source reports it.",
			ResourceName(projectDataSourceSuffix))
	case operation == operationCreateSubnet && apiErr.IsServiceNotFound() && strings.HasPrefix(apiErr.Message, `not found: network "`):
		return "Check that `network` names a tenant network in the configured `region` and `project`. Use the `" +
			ResourceName(networkResourceSuffix) + "` data source for an existing network, or reference the network resource's `id` if Terraform creates it."
	}
	return refusalFallbackAdvice(apiErr)
}

// lacksRole reports a 403 without a reason. One with a reason is a refusal of
// its own kind.
func lacksRole(apiErr *k0rdent.APIError) bool {
	return apiErr.StatusCode == http.StatusForbidden && apiErr.Reason == "" && len(apiErr.DetailReasons()) == 0
}

func guidanceForReason(apiErr *k0rdent.APIError) (string, bool) {
	reasons := append([]string{apiErr.Reason}, apiErr.DetailReasons()...)
	for _, r := range reasons {
		if r == "INVALID_ARGUMENT" && invalidArgumentGuidance[apiErr.Operation] != "" {
			return invalidArgumentGuidance[apiErr.Operation], true
		}
		if r == "CONFLICT_BACKEND_CAPACITY_EXCEEDED" && apiErr.Operation == operationUpdateFileStore {
			return storeCantGrowGuidance, true
		}
		if g, ok := reasonGuidance[r]; ok {
			return g, true
		}
	}
	return "", false
}

func unauthorizedGuidance(apiErr *k0rdent.APIError) string {
	switch {
	case apiErr.StatusCode == http.StatusUnauthorized && apiErr.Envelope == k0rdent.EnvelopeGateway:
		return "The gateway refused the token before the request reached the service, so this request changed nothing. Run the apply again."
	case apiErr.StatusCode == http.StatusUnauthorized && apiErr.Envelope == k0rdent.EnvelopeContract:
		return "The service returned an authentication error. Check whether the operation took effect and verify the configured credentials. Make a new plan before retrying."
	case apiErr.StatusCode == http.StatusUnauthorized:
		return "Check the configured credentials and whether the operation took effect. Make a new plan before retrying."
	}
	return ""
}

func lookupScope(apiErr *k0rdent.APIError) string {
	// A nonempty body that isn't a recognizable refusal may be an object
	// returned with the wrong status. Don't infer a permission or ID problem.
	if apiErr.Envelope == k0rdent.EnvelopeNone && len(apiErr.Body) != 0 {
		return ""
	}
	switch apiErr.Operation {
	case "getCluster", "getInstanceGroup", "getFileStore", "getNetwork", "getSubnet",
		"getSecurityGroup", "getVPCPeering", "getVPC":
		return "the configured region and project"
	case "getProjectInOrg":
		return "the configured organization"
	case "listWebhookSubscriptions":
		// The webhook API lists the account's subscriptions instead of getting one by ID.
		return "the account that owns the subscription"
	default:
		return ""
	}
}

// applyAgainLater is general advice for a server error. A create that kept a
// tainted row drops it, because that apply would replace the object.
const applyAgainLater = "Apply again later. "

// repeatLater is that advice for the calls a destroy sends. Applying an
// unchanged configuration wouldn't delete anything, and a destroy, a
// replacement or a removed block each has its own command to repeat.
const repeatLater = "Run the same command again later. "

func sentByDestroy(operation string) bool {
	return strings.HasPrefix(operation, "delete") || operation == "cancelCluster"
}

func refusalFallbackAdvice(apiErr *k0rdent.APIError) string {
	for _, kind := range platformBuiltKinds {
		if strings.Contains(apiErr.Message, kind) {
			return fmt.Sprintf("%s is an object the platform builds for itself, and nothing in this "+
				"configuration sets it, so the platform has to fix it. Report it to the platform team with %s", kind, reportDetails)
		}
	}
	if advice := lookupRefusalAdvice(apiErr); advice != "" {
		return advice
	}
	switch {
	case apiErr.Operation == operationCreateNetwork && apiErr.StatusCode == http.StatusBadRequest && apiErr.Envelope == k0rdent.EnvelopeContract:
		return "Check the network settings named in the platform's message. " +
			"Correct them in the Terraform configuration, then run a new plan. " +
			"If the message names no setting you control, report it to the platform team with " + reportDetails
	case apiErr.Operation == operationCreateNetwork && apiErr.StatusCode >= http.StatusInternalServerError:
		return "Wait for the network service to recover, then check the network list for the configured region and project before applying again. " +
			"Take an existing network over with `adopt_uid` only if you can confirm it belongs to this configuration. " +
			"If the create outcome is unclear, report it to the platform team with " + reportDetails
	case apiErr.StatusCode >= http.StatusInternalServerError:
		retry := applyAgainLater
		if sentByDestroy(apiErr.Operation) {
			retry = repeatLater
		}
		return "The platform returned a server error. " + retry + "If it keeps failing, " +
			"report it to the platform team with " + reportDetails
	default:
		return ""
	}
}

// lookupRefusalAdvice is the next step after a read or a list that the platform
// refused without a reason, or "" for any other error.
func lookupRefusalAdvice(apiErr *k0rdent.APIError) string {
	scope := lookupScope(apiErr)
	if scope == "" || apiErr.Reason != "" || len(apiErr.DetailReasons()) != 0 {
		return ""
	}
	switch apiErr.StatusCode {
	case http.StatusForbidden:
		return "Check that the provider's credential has read permission in " + scope + "."
	case http.StatusBadRequest:
		if apiErr.Operation == "listWebhookSubscriptions" {
			return "Check that the provider's credential is for the intended account. If it is, report the request ID to the platform team."
		}
		return "Verify the resource ID in " + scope + ". If the ID is correct, report the request ID to the platform team."
	}
	return ""
}

// conflictInUse is the refusal a dependency mid-change answers with on every
// operation but one.
const conflictInUse = "CONFLICT_IN_USE"

// API v1.4 names the cause of every compute 409, where v1.3 answered some with
// no reason or with CONFLICT_IN_USE. Each of these clears by itself or on a
// fresh read: a state still settling, and a write that lost a race.
const (
	conflictState   = "CONFLICT_STATE"
	conflictVersion = "CONFLICT_VERSION"
)
