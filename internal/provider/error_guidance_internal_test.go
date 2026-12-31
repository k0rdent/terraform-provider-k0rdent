package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// refusal is the platform's error envelope for status, with reason at the
// top level or, when inDetail is set, in a detail.
func refusal(t *testing.T, status int, reason, message string, inDetail bool) (*http.Response, []byte) {
	t.Helper()
	e := map[string]any{"code": status, "message": message, "requestId": "req-guide"}
	if inDetail {
		e["details"] = []any{map[string]any{"reason": reason}}
	} else if reason != "" {
		e["reason"] = reason
	}
	body, err := json.Marshal(map[string]any{"error": e})
	if err != nil {
		t.Fatal(err)
	}
	resp := &http.Response{StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header: http.Header{"Content-Type": []string{"application/json"}}}
	return resp, body
}

// Every known reason gets its next step, after the platform's message and
// before the request id, wherever the reason rides.
func TestEveryKnownReasonSaysWhatToDo(t *testing.T) {
	tests := []knownReasonCase{
		// The four seen on a deployed platform, with their text as the platform sent it.
		{"NON_INTERACTIVE_PRINCIPAL", "non-interactive principals cannot create credentials or modify access policies",
			403, false, "as a person in the console"},
		{"INSUFFICIENT_CAPACITY", "no free block of size /24 in pool external", 409, true, "larger `prefix_length`"},
		{"INSUFFICIENT_CAPACITY", "no free block of size /24 in pool external", 422, false, "non-routable pool"},
		{"", "VPCPrefix.spec.prefixLength: prefixLength must be at most 31", 400, false,
			"VPCPrefix is an object the platform builds for itself"},

		{"CONFLICT_BACKEND_CAPACITY_EXCEEDED", "no sellable capacity", 409, false, "another `share_type`"},
		{"CONFLICT_CAPACITY_BELOW_USAGE", "capacity below usage", 409, true, "at or above the store's usage"},
		{"CONFLICT_IMMUTABLE", "field is immutable", 409, true, "terraform apply -replace"},
		{"INVALID_ARGUMENT", "node pool count is outside its bounds", 422, true, "Check the field named"},
		{"CONFLICT_SHARE_TYPE_MISMATCH", "another share type is present", 409, true, "Set `share_type` to match them"},
		{"QUOTA_EXCEEDED", "quota exceeded", 409, true, "have the binding limit raised"},
		{"QUOTA_UNASSIGNED", "no quota profile", 409, false, "An operator has to assign it"},
		{"PROJECT_REGION_MISMATCH", "project is in another region", 409, false, "Set `region` to the project's region"},
		{"", "upstream unavailable", 503, false, "The platform returned a server error"},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s %d", tt.reason, tt.status), func(t *testing.T) {
			checkKnownReasonGuidance(t, tt)
		})
	}
}

type knownReasonCase struct {
	reason, message string
	status          int
	inDetail        bool
	want            string
}

func checkKnownReasonGuidance(t *testing.T, tt knownReasonCase) {
	t.Helper()
	resp, body := refusal(t, tt.status, tt.reason, tt.message, tt.inDetail)
	var diags diag.Diagnostics
	addAPIError(&diags, "create the subnet", resp, body, nil)
	detail := diags.Errors()[0].Detail()
	at := strings.Index(detail, tt.want)
	if at < 0 {
		t.Fatalf("detail does not say %q:\n%s", tt.want, detail)
	}
	if m := strings.Index(detail, tt.message); m < 0 || m > at {
		t.Errorf("the platform's message isn't kept ahead of the next step:\n%s", detail)
	}
	if id := strings.Index(detail, "Request id: req-guide"); id < at {
		t.Errorf("the request id isn't kept after the next step:\n%s", detail)
	}
	next := guidanceFor(k0rdent.NewAPIError(resp, body))
	for _, banned := range []string{"\u2014", ";", "->", "\u2192", "customer"} {
		if strings.Contains(next, banned) {
			t.Errorf("the next step contains %q: %s", banned, next)
		}
	}
}

// Each guidance entry is tested above, so none is dead text.
func TestEveryGuidanceEntryIsTested(t *testing.T) {
	tested := map[string]bool{"NON_INTERACTIVE_PRINCIPAL": true, "INSUFFICIENT_CAPACITY": true,
		"CONFLICT_BACKEND_CAPACITY_EXCEEDED": true, "CONFLICT_CAPACITY_BELOW_USAGE": true,
		"CONFLICT_IMMUTABLE": true, "INVALID_ARGUMENT": true, "CONFLICT_SHARE_TYPE_MISMATCH": true,
		"QUOTA_EXCEEDED": true, "QUOTA_UNASSIGNED": true}
	for reason := range reasonGuidance {
		if !tested[reason] {
			t.Errorf("reason %s has guidance and no case in TestEveryKnownReasonSaysWhatToDo", reason)
		}
	}
}

func TestReasonGuidanceExactWording(t *testing.T) {
	want := map[string]string{
		"INVALID_ARGUMENT":                   "Check the field named in the platform's message. Correct it in the Terraform configuration, then run a new plan. If the message names no setting you control, report it to the platform team with the time of the failure and any operation or request IDs shown below.",
		"CONFLICT_SHARE_TYPE_MISMATCH":       "Check the `share_type` of the project's existing file stores in this region. Set `share_type` to match them, or choose another project or region. If a conflicting store is being removed, wait for its removal before applying again.",
		"NON_INTERACTIVE_PRINCIPAL":          "The platform lets only a person create credentials or change access policies, and the provider signs in as a service account. Make this change as a person in the console, or take it out of this configuration.",
		"INSUFFICIENT_CAPACITY":              "The platform has no room for what was asked. For a subnet, the pool has no free block that size: ask for a smaller one with a larger `prefix_length`, or choose another `address_pool`. A routable pool also holds cluster VIPs, so a non-routable pool is the usual fix. For compute, choose another size or region, or apply again later.",
		"CONFLICT_BACKEND_CAPACITY_EXCEEDED": "The storage behind this share type has no capacity left. Choose another `share_type` or a smaller `capacity_gib`, or report it with the time of the failure and any operation or request IDs shown below.",
		"CONFLICT_CAPACITY_BELOW_USAGE":      "The new `capacity_gib` is below what the store already holds. Set it at or above the store's usage, or free space first.",
		"CONFLICT_IMMUTABLE": "The platform won't change this field in place. Put it back to the value in state, or replace the resource with `terraform apply -replace='ADDRESS'` " +
			"(in Windows cmd.exe, use `terraform apply -replace=\"ADDRESS\"`, keep the outer double quotes, double any backslashes immediately before a quote or at the end of the address, and add one backslash before each quote inside the address).",
		"QUOTA_EXCEEDED":   "Quota from a delete or a shrink can take a short while to come back, so if something was just deleted or shrunk, apply again. Otherwise ask for less, free usage elsewhere, or have the binding limit raised.",
		"QUOTA_UNASSIGNED": "The organization has no quota profile, and the platform requires one. An operator has to assign it. Applying again won't help until then.",
	}
	for reason, expected := range want {
		t.Run(reason, func(t *testing.T) {
			if got := reasonGuidance[reason]; got != expected {
				t.Errorf("guidance:\n%s\nwant:\n%s", got, expected)
			}
		})
	}
	if len(reasonGuidance) != len(want) {
		t.Errorf("reasonGuidance has %d entries, exact wording test has %d", len(reasonGuidance), len(want))
	}
}

func TestInvalidArgumentGuidanceByOperation(t *testing.T) {
	tests := map[string]string{
		operationCreateCluster: "Check each `node_pool` id and `node_count` against `data.k0rdent_cluster_type.node_pools`. Keep each count within `node_count_min` and `node_count_max`, and check `node_count_default` for an omitted pool. Check that `status` is `available`, since the platform refuses a deprecated cluster type. Correct the configuration, then run a new plan.",
		"createInstanceGroup":  "Check each `node_pool` id and `size` against `data.k0rdent_cluster_type.node_pools`. Keep each size within `node_count_min` and `node_count_max`. Check that `status` is `available`, since the platform refuses a deprecated cluster type. Correct the configuration, then run a new plan.",
	}
	for operation, want := range tests {
		t.Run(operation, func(t *testing.T) {
			resp, body := refusal(t, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "invalid node pool", true)
			apiErr := k0rdent.NewAPIErrorForOperation(resp, body, operation)
			if got := guidanceFor(apiErr); got != want {
				t.Errorf("guidance:\n%s\nwant:\n%s", got, want)
			}
			if detail := apiErrorDetail(apiErr); !strings.Contains(detail, want) {
				t.Errorf("diagnostic lost the operation-specific guidance:\n%s", detail)
			}
		})
	}
}

// contractReasonGuidanceWaivers says why a contract reason needs no generic
// entry in reasonGuidance. Reachable operations with their own advice name it.
var contractReasonGuidanceWaivers = map[string]string{
	"ADMISSION_LIMIT_REACHED":                    "Operator Control Platform scaling and break-fix catalog writes use this reason. The provider calls neither.",
	"CONFIRMATION_REQUIRED":                      "Only credential revoke and rotate return this reason, and the provider never calls those operations.",
	"CONFLICT_DUPLICATE":                         "Create paths already add import or adoption guidance for the configured ID and create token.",
	"CONFLICT_IN_USE":                            "Busy conflict handling retries settling dependencies and keeps operation-specific advice when a retry ends.",
	"CONFLICT_STATE":                             "The shared detail describes cancelBreakFixReport. Supported operations report the live state and the specific API refusal.",
	"CONFLICT_VERSION":                           "Create and scale paths retry this lost write race and keep their own recovery advice.",
	"DISALLOWED_TEMPLATE_ACTION":                 "Only invitation email template operations return this reason, and the provider never calls them.",
	"DOMAIN_NOT_OWNED":                           "Only organization invitation operations return this reason, and the provider never calls them.",
	"HCPCONFIG_NOT_ACCEPTED":                     "Only operator Control Platform operations return this reason, and the provider never calls them.",
	"HOST_CLUSTER_TYPE_UNSUITABLE":               "Only operator Control Platform create returns this reason, and the provider never calls it.",
	"HOST_NOT_CONNECTED":                         "Only operator ClusterType updates return this reason, and the provider never calls them.",
	"IDENTITY_MISMATCH":                          "Only the interactive sign-in callback returns this reason, and the provider never calls it.",
	"INSTANCES_NOT_DEPROVISIONED":                "The platform message already gives a separate next step for each named instance state.",
	"INVALID_DISCOVERY_URL":                      "Only identity provider create and update return this reason, and the provider never calls them.",
	"INVALID_EMAIL_TEMPLATE":                     "Only invitation email template operations return this reason, and the provider never calls them.",
	"INVALID_ENCODING":                           "Only invitation email template operations return this reason, and the provider never calls them.",
	"MISSING_REQUIRED_VARIABLE":                  "Only invitation email template operations return this reason, and the provider never calls them.",
	"NODES_HOLD_ETCD_VOLUMES":                    "Only operator backing Cluster scaling returns this reason, and the provider never calls it.",
	"NOT_FOUND":                                  "The shared detail describes createMaintenanceEvent. Supported lookups report the resource context and the platform response.",
	"NOT_IMPLEMENTED":                            "The contract says the deployment can't verify scale-down hosts, so no configuration change can add that platform capability.",
	"OPERATOR_PROJECT_NOT_CONFIGURED":            "Only operator Control Platform operations return this reason, and the provider never calls them.",
	"POOL_COUNT_MISMATCH":                        "The platform message already names the exact size that confirms the reservation count.",
	"POOL_EMPTY":                                 "The contract gives no request that grows an empty pool. A size zero confirmation is the only accepted correction.",
	"POOL_HOSTS_NOT_PROVISIONED":                 "The contract says growth waits for provisioning. Only an unrecoverable host needs the existing scale-down path.",
	"POWER_ACTION_IN_FLIGHT":                     "instancePowerAction gives the guard interval and says when to invoke again.",
	"POWER_ACTION_UNSUPPORTED":                   "instancePowerAction already explains that this machine has no power control.",
	"POWER_TARGET_UNIDENTIFIED":                  "instancePowerAction already says to invoke again after the platform learns the hardware identity.",
	"POWER_TARGET_UNREACHABLE":                   "instancePowerAction already says which instance state fields to read.",
	"PRINCIPAL_TYPE_COLLISION":                   "Only organization invitation operations return this reason, and the provider never calls them.",
	"QUOTA_DIMENSION_NOT_CHARGED":                "Only quota enforcement updates return this reason, and the provider never calls them.",
	"QUOTA_ENFORCEMENT_ACKNOWLEDGEMENT_REQUIRED": "Only quota enforcement updates return this reason, and the provider never calls them.",
	"RENDER_ERROR":                               "Only invitation email template operations return this reason, and the provider never calls them.",
	"RESERVATION_DRIFTED":                        "instancePowerAction has specific advice. For scale, the contract requires service reconciliation or an administrator, with no configuration edit that guarantees either.",
	"RESERVATION_ID_CONFLICT":                    "Only infrastructure reservation operations return this reason, and the provider never calls them.",
	"RESERVATION_ID_COUNT_MISMATCH":              "Only infrastructure reservation operations return this reason, and the provider never calls them.",
	"RESERVATION_NOT_READY":                      "Only infrastructure reservation operations use this reason. The provider never calls them.",
	"RESERVATION_RELEASED":                       "The next step depends on quota accounting and the intended pool size, so generic advice can't choose between re-reserving and creating another group.",
	"RESERVATION_REQUEST_EXPIRED":                "Only infrastructure reservation operations return this reason, and the provider never calls them.",
	"STORAGE_BACKEND_MISSING":                    "The class names no live storage backend. The contract doesn't establish that another class has one, so generic advice can't safely prescribe a change.",
	"STORAGE_BACKEND_OUT_OF_SERVICE":             "The backend is out of service. The contract doesn't establish that another class is healthy, so generic advice can't safely prescribe a change.",
	"STORAGE_PLACEMENT_NOT_APPLIED":              "The class is inactive or its placement wasn't applied. The contract doesn't establish another valid class, so generic advice can't safely prescribe a change.",
	"TEMPLATE_PARSE_ERROR":                       "Only invitation email template operations return this reason, and the provider never calls them.",
	"TEMPLATE_TOO_LARGE":                         "Only invitation email template operations return this reason, and the provider never calls them.",
	"TOO_FEW_NODES":                              "Only operator Control Platform scaling returns this reason, and the provider never calls it.",
	"TOO_MANY_VIOLATIONS":                        "Only invitation email template operations return this reason, and the provider never calls them.",
	"UNKNOWN_VARIABLE":                           "Only invitation email template operations return this reason, and the provider never calls them.",
}

var contractReasonPattern = regexp.MustCompile("`([A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+)`")

func TestEveryContractReasonHasGuidanceOrAWaiver(t *testing.T) {
	reasons := contractErrorReasons(t)
	for reason := range reasons {
		resp, body := refusal(t, http.StatusConflict, reason, "contract refusal", false)
		if got := guidanceFor(k0rdent.NewAPIError(resp, body)); got != "" {
			continue
		}
		if contractReasonGuidanceWaivers[reason] == "" {
			t.Errorf("%s has no guidance or written waiver", reason)
		}
	}
	for reason := range contractReasonGuidanceWaivers {
		if !reasons[reason] {
			t.Errorf("%s has a stale waiver because the contract no longer defines it", reason)
		}
	}
}

// contractErrorReasons reads reason tokens from every error response and from
// the Error and ErrorDetail catalogs. The contract uses backticks for these
// machine-readable classes.
func contractErrorReasons(t *testing.T) map[string]bool {
	t.Helper()
	reasons := map[string]bool{}
	for _, description := range contractErrorDescriptions(t, specDocument(t)) {
		for _, match := range contractReasonPattern.FindAllStringSubmatch(description, -1) {
			reasons[match[1]] = true
		}
	}
	if len(reasons) == 0 {
		t.Fatal("the contract yielded no error reasons")
	}
	return reasons
}

// contractErrorDescriptions collects every description that can name an
// error reason: 4xx and 5xx responses, shared responses, and the Error schemas.
func contractErrorDescriptions(t *testing.T, doc map[string]any) []string {
	t.Helper()
	components := asMap(doc["components"])
	shared := asMap(components["responses"])
	var descriptions []string
	for pathName, path := range asMap(doc["paths"]) {
		for method, operation := range asMap(path) {
			for status, response := range asMap(asMap(operation)["responses"]) {
				if len(status) == 3 && (status[0] == '4' || status[0] == '5') {
					location := fmt.Sprintf("%s %s response %s", method, pathName, status)
					descriptions = append(descriptions, operationErrorDescription(t, location, response, shared))
				}
			}
		}
	}
	for name, response := range shared {
		descriptions = append(descriptions, contractErrorDescription(t, "shared response "+name, response))
	}
	schemas := asMap(components["schemas"])
	for _, name := range []string{"Error", "ErrorDetail"} {
		descriptions = append(descriptions, contractErrorDescription(t, "schema "+name, schemas[name]))
	}
	errorObject := asMap(asMap(schemas["Error"])["properties"])["error"]
	reason := asMap(asMap(errorObject)["properties"])["reason"]
	return append(descriptions, contractErrorDescription(t, "Error.error.reason", reason))
}

func operationErrorDescription(t *testing.T, location string, node any, shared map[string]any) string {
	t.Helper()
	response := asMap(node)
	if value, exists := response["$ref"]; exists {
		ref, ok := value.(string)
		name, local := strings.CutPrefix(ref, "#/components/responses/")
		if !ok || !local || shared[name] == nil {
			t.Fatalf("%s references an unknown shared response: %v", location, value)
		}
		if _, described := response["description"]; !described {
			return "" // Shared response descriptions are collected once below the paths.
		}
	}
	return contractErrorDescription(t, location, node)
}

func contractErrorDescription(t *testing.T, location string, node any) string {
	t.Helper()
	text, ok := asMap(node)["description"].(string)
	if !ok {
		t.Fatalf("%s has no string description in the API contract", location)
	}
	return text
}

// A bare 403 names the role and its scope for operations with guidance.
func TestAForbiddenCallSaysWhichRoleItNeeds(t *testing.T) {
	forbidden := func(operation, reason string) *k0rdent.APIError {
		resp, body := refusal(t, http.StatusForbidden, reason, "forbidden", false)
		apiErr := k0rdent.NewAPIError(resp, body)
		apiErr.Operation = operation
		return apiErr
	}
	tests := []struct {
		operation string
		want      []string
	}{
		{"getOrganization", []string{"organizations-viewer", "scoped to a project",
			"`" + ResourceName(organizationsDataSourceSuffix) + "`"}},
		{"getProjectInOrg", []string{"organizations-viewer or compute-viewer", "A role on the project doesn't count",
			"`" + ResourceName(projectDataSourceSuffix) + "` data source"}},
		{"getProjectQuota", []string{"Reading quota", "organizations-viewer", "scoped to a project"}},
		{"getTenantQuota", []string{"Reading quota", "organizations-viewer", "scoped to a project"}},
		{"listRoles", []string{"iam-viewer or iam-admin", "scoped to a project"}},
		{"getServiceAccount", []string{"iam-admin", "not iam-viewer", "scoped to a project"}},
		{"listServiceAccounts", []string{"iam-admin", "not iam-viewer", "scoped to a project"}},
		{"listServiceAccountCredentials", []string{"iam-admin", "not iam-viewer", "scoped to a project"}},
		// A destroy has to delete the project too, so a create names the
		// role a delete needs.
		{"createProjectInOrg", []string{"Creating a project needs organizations-member or organizations-admin",
			"scoped to a project can't have either", "Ask for organizations-admin",
			"can create a project but can't delete it, so a destroy fails"}},
		{"updateProjectInOrg", []string{"Changing a project needs organizations-member or organizations-admin",
			"scoped to a project can't have either"}},
		{"deleteProjectInOrg", []string{"Deleting a project needs organizations-admin", "not organizations-member",
			"scoped to a project"}},
		{"getClusterKubeconfig", []string{"may no longer read the kubeconfig", "compute role"}},
	}
	// Each next step is one or two sentences, except these.
	sentences := map[string]int{"createProjectInOrg": 3}
	tested := make(map[string]bool)
	for _, operation := range []string{"createCluster", "createNetwork"} {
		tested[operation] = true
		t.Run(operation, func(t *testing.T) {
			checkForbiddenRoleGuidance(t, forbidden, operation, []string{
				"Ask a project administrator", "credential's compute role on the project or its organization",
				"`compute-admin` role covers both create and destroy",
			}, 2)
		})
		t.Run(operation+"/detail-only unknown reason", func(t *testing.T) {
			resp, body := refusal(t, http.StatusForbidden, "SOMETHING_NEW", "forbidden", true)
			apiErr := k0rdent.NewAPIError(resp, body)
			apiErr.Operation = operation
			if got := guidanceFor(apiErr); got != "" {
				t.Errorf("a specific detail-only refusal got generic role advice: %s", got)
			}
		})
	}
	for _, tt := range tests {
		tested[tt.operation] = true
		t.Run(tt.operation, func(t *testing.T) {
			wants := tt.want
			if tt.operation != getClusterKubeconfigOperation {
				wants = append(wants, "same 403 for an organization id that doesn't exist")
			}
			checkForbiddenRoleGuidance(t, forbidden, tt.operation, wants, sentences[tt.operation])
		})
	}
	for op := range forbiddenGuidance {
		if !tested[op] {
			t.Errorf("operation %s has 403 guidance and no case here", op)
		}
	}
	for _, other := range []string{"listClusters", ""} {
		if got := guidanceFor(forbidden(other, "")); got != "" {
			t.Errorf("a 403 on %q got guidance: %s", other, got)
		}
	}
}

func TestLookupAdviceFollowsTheScopeAndKeepsSpecificReasons(t *testing.T) {
	for _, tc := range []struct {
		operation, scope string
	}{
		{"getCluster", "region and project"},
		{"getProjectInOrg", "organization"},
		{"listWebhookSubscriptions", "account"},
	} {
		t.Run(tc.operation, func(t *testing.T) {
			checkLookupAdvice(t, tc.operation, tc.scope)
		})
	}
}

func checkLookupAdvice(t *testing.T, operation, scope string) {
	t.Helper()
	resp, body := refusal(t, http.StatusBadRequest, "", "lookup refused", false)
	next := guidanceFor(k0rdent.NewAPIErrorForOperation(resp, body, operation))
	if operation == "listWebhookSubscriptions" {
		checkRoleNextStep(t, next, []string{"account", "report the request ID"}, 2)
		if strings.Contains(strings.ToLower(next), "resource id") {
			t.Errorf("a list request takes no resource ID: %s", next)
		}
	} else {
		checkRoleNextStep(t, next, []string{"Verify the resource ID", scope, "If the ID is correct, report the request ID"}, 2)
	}

	resp, body = refusal(t, http.StatusForbidden, "", "forbidden", false)
	next = guidanceFor(k0rdent.NewAPIErrorForOperation(resp, body, operation))
	permission := "read permission"
	if operation == "getProjectInOrg" {
		permission = "organizations-viewer or compute-viewer"
	}
	checkRoleNextStep(t, next, []string{permission, scope}, 2)

	for _, status := range []int{http.StatusBadRequest, http.StatusForbidden} {
		resp, body = refusal(t, status, "QUOTA_EXCEEDED", "quota exceeded", true)
		if got := guidanceFor(k0rdent.NewAPIErrorForOperation(resp, body, operation)); got != reasonGuidance["QUOTA_EXCEEDED"] {
			t.Errorf("%d lost the specific detail reason: %s", status, got)
		}
	}
}

func TestAMissingSubnetNetworkGetsScopedAdvice(t *testing.T) {
	for _, scenario := range []struct {
		name, operation, message string
		status                   int
		gateway, advice          bool
	}{
		{"missing network", "createSubnet", `not found: network "tenant"`, 404, false, true},
		{"gateway", "createSubnet", `not found: network "tenant"`, 404, true, false},
		{"missing pool", "createSubnet", `not found: address pool "tenant"`, 404, false, false},
		{"another operation", "getSubnet", `not found: network "tenant"`, 404, false, false},
		{"another status", "createSubnet", `not found: network "tenant"`, 400, false, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			resp, body := refusal(t, scenario.status, "", scenario.message, false)
			apiErr := k0rdent.NewAPIError(resp, body)
			apiErr.Operation = scenario.operation
			if scenario.gateway {
				apiErr.Envelope = k0rdent.EnvelopeGateway
			}
			detail := apiErrorDetail(apiErr)
			advice := strings.Contains(detail, "data source for an existing network")
			if advice != scenario.advice {
				t.Errorf("advice present = %v, want %v:\n%s", advice, scenario.advice, detail)
			}
			if !strings.Contains(detail, "Request id: req-guide") || !strings.Contains(detail, scenario.message) {
				t.Errorf("the original request id or platform explanation was lost:\n%s", detail)
			}
		})
	}
}

// A reason the provider doesn't know still shows the status, the message,
// the reason and the request id, and adds no next step it can't back.
func TestAnUnknownReasonStillShowsWhatThePlatformSaid(t *testing.T) {
	resp, body := refusal(t, 409, "SOMETHING_NEW", "a refusal nobody has seen", false)
	var diags diag.Diagnostics
	addAPIError(&diags, "create the subnet", resp, body, nil)
	detail := diags.Errors()[0].Detail()
	want := "The platform answered 409 Conflict.\n\na refusal nobody has seen\n\nReason: SOMETHING_NEW\n\nRequest id: req-guide"
	if detail != want {
		t.Errorf("detail:\n%s\nwant:\n%s", detail, want)
	}
}

// A caller with advice of its own for the operation gives one next step,
// its own.
func TestAdviceOfTheCallersOwnReplacesTheGuidance(t *testing.T) {
	resp, body := refusal(t, 409, "QUOTA_EXCEEDED", "quota exceeded", true)
	apiErr := k0rdent.NewAPIError(resp, body)
	err := fmt.Errorf("scale: %w", error(apiErr))
	var diags diag.Diagnostics
	addAdvisedError(&diags, "Could not scale", "Grow the pools by less.", err)
	detail := diags.Errors()[0].Detail()
	if strings.Contains(detail, reasonGuidance["QUOTA_EXCEEDED"]) || !strings.Contains(detail, "Grow the pools by less.") {
		t.Errorf("detail:\n%s", detail)
	}

	diags = nil
	addAdvisedError(&diags, "Could not scale", "", err)
	if !strings.Contains(diags.Errors()[0].Detail(), reasonGuidance["QUOTA_EXCEEDED"]) {
		t.Errorf("no advice of its own, and no guidance:\n%s", diags.Errors()[0].Detail())
	}
}

func checkForbiddenRoleGuidance(t *testing.T, forbidden func(string, string) *k0rdent.APIError, operation string, wants []string, most int) {
	t.Helper()
	apiErr := forbidden(operation, "")
	next := guidanceFor(apiErr)
	checkRoleNextStep(t, next, wants, most)
	detail := apiErrorDetail(apiErr)
	if at, id := strings.Index(detail, next), strings.Index(detail, "Request id: req-guide"); at < 0 || id < at {
		t.Errorf("the next step isn't between the platform's answer and the request id:\n%s", detail)
	}
	if got := guidanceFor(forbidden(operation, "NON_INTERACTIVE_PRINCIPAL")); got != reasonGuidance["NON_INTERACTIVE_PRINCIPAL"] {
		t.Errorf("a 403 with a known reason got %q", got)
	}
	// A reason nobody has seen is some other refusal, not the role.
	if got := guidanceFor(forbidden(operation, "SOMETHING_NEW")); got != "" {
		t.Errorf("a 403 with an unknown reason got %q", got)
	}
}

func checkRoleNextStep(t *testing.T, next string, wants []string, most int) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(next, want) {
			t.Errorf("the next step doesn't say %q: %s", want, next)
		}
	}
	for _, banned := range []string{"—", ";", "->", "→", "customer"} {
		if strings.Contains(next, banned) {
			t.Errorf("the next step contains %q: %s", banned, next)
		}
	}
	if most == 0 {
		most = 2
	}
	if n := strings.Count(next, ". ") + 1; n > most {
		t.Errorf("the next step is %d sentences, want at most %d: %s", n, most, next)
	}
}

func TestNetworkCreateRefusalSaysWhatToCheck(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		status    int
		message   string
		guide     string
		safe      string
		forbidden string
	}{
		{
			name: "invalid network input", status: http.StatusBadRequest,
			message: "displayName must be at most 255 characters",
			guide:   "Check the network settings named in the platform's message.",
			safe:    "Correct them in the Terraform configuration, then run a new plan.",
		},
		{
			name: "invalid network description", status: http.StatusBadRequest,
			message: "description must be at most 2000 characters",
			guide:   "Check the network settings named in the platform's message.",
			safe:    "Correct them in the Terraform configuration, then run a new plan.",
		},
		{
			name: "unavailable network create", status: http.StatusServiceUnavailable,
			message:   "network service temporarily unavailable",
			guide:     "Wait for the network service to recover, then check the network list for the configured region and project before applying again.",
			safe:      "Take an existing network over with `adopt_uid` only if you can confirm it belongs to this configuration.",
			forbidden: "Apply again later",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response, body := refusal(t, tt.status, "", tt.message, false)
			apiErr := k0rdent.NewAPIError(response, body)
			apiErr.Operation = "createNetwork"
			detail := apiErrorDetail(apiErr)
			reason, advice, requestID := strings.Index(detail, tt.message), strings.Index(detail, tt.guide), strings.Index(detail, "Request id: req-guide")
			if reason < 0 || advice <= reason || requestID <= advice || !strings.Contains(detail, tt.safe) {
				t.Errorf("expected the reason, recovery advice, and request id in order, got:\n%s", detail)
			}
			if tt.forbidden != "" && strings.Contains(detail, tt.forbidden) {
				t.Errorf("unsafe unconditional retry advice in:\n%s", detail)
			}
		})
	}
}

func TestNetworkCreateRefusalKeepsSpecificAdvice(t *testing.T) {
	t.Parallel()
	response, body := refusal(t, http.StatusBadRequest, "", "The VPCPrefix was refused", false)
	apiErr := k0rdent.NewAPIError(response, body)
	apiErr.Operation = "createNetwork"
	if detail := apiErrorDetail(apiErr); !strings.Contains(detail, "Report it to the platform team with the time of the failure and any operation or request IDs shown below.") || strings.Contains(detail, "Check the network settings") {
		t.Errorf("platform-managed dependency advice changed:\n%s", detail)
	}

	gatewayBody := []byte(`{"message":"invalid path"}`)
	gateway := k0rdent.NewAPIError(response, gatewayBody)
	gateway.Operation = "createNetwork"
	if detail := apiErrorDetail(gateway); !strings.Contains(detail, "The API gateway answered this") || strings.Contains(detail, "Check the network settings") {
		t.Errorf("gateway refusal advice changed:\n%s", detail)
	}

	unavailable, body := refusal(t, http.StatusServiceUnavailable, "", "network service temporarily unavailable", false)
	other := k0rdent.NewAPIError(unavailable, body)
	other.Operation = "listNetworks"
	if detail := apiErrorDetail(other); !strings.Contains(detail, "Apply again later") || strings.Contains(detail, "Check the network list") {
		t.Errorf("list operation advice changed:\n%s", detail)
	}
}

// TestAServerFailureNamesTheCommandToRepeat checks that a failed delete
// prompts the user to repeat the original command. Applying an unchanged
// configuration won't repeat a destroy.
func TestAServerFailureNamesTheCommandToRepeat(t *testing.T) {
	t.Parallel()
	const apply, repeat = "Apply again later.", "Run the same command again later."
	for operation, want := range map[string]string{
		"deleteCluster": repeat, "deleteInstanceGroup": repeat, "deleteProjectInOrg": repeat, "cancelCluster": repeat,
		"createCluster": apply, "scaleCluster": apply,
	} {
		for _, status := range []int{http.StatusInternalServerError, http.StatusServiceUnavailable} {
			response, body := refusal(t, status, "", "temporarily unavailable", false)
			apiErr := k0rdent.NewAPIErrorForOperation(response, body, operation)
			detail := apiErrorDetail(apiErr)
			if !strings.Contains(detail, want) || strings.Contains(detail, apply) != (want == apply) {
				t.Errorf("%s answered %d, want %q in:\n%s", operation, status, want, detail)
			}
		}
	}
}

func TestServerFailureAdviceUsesAvailableIDs(t *testing.T) {
	for _, tc := range []struct{ request, operation, want string }{
		{"req-1", "op-1", "Operation id: op-1 (attempt 1)\n\nRequest id: req-1"},
		{"req-1", "", "Request id: req-1"},
		{"", "op-1", "Operation id: op-1 (attempt 1)\n\nRequest id: unavailable"},
		{"", "", ""},
	} {
		e := &k0rdent.APIError{StatusCode: http.StatusInternalServerError, Status: "500 Internal Server Error", RequestID: tc.request}
		e.Attempt.ID, e.Attempt.Number = tc.operation, 1
		detail := apiErrorDetail(e)
		_, ids, found := strings.Cut(detail, "the time of the failure and any operation or request IDs shown below.")
		if !found || strings.TrimSpace(ids) != tc.want {
			t.Errorf("request %q, operation %q yielded %q, want recovery advice followed by %q", tc.request, tc.operation, detail, tc.want)
		}
	}
}

func TestUnauthorizedGuidanceUsesResponseEnvelope(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"gateway", `{"message":"bearer rejected"}`, "this request changed nothing. Run the apply again"},
		{"service", `{"error":{"code":401,"message":"access refused"}}`, "Check whether the operation took effect"},
		{"unknown", "Unauthorized", "Check the configured credentials"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := k0rdent.NewAPIError(&http.Response{StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized"}, []byte(tc.body))
			advice := guidanceFor(err)
			if !strings.Contains(advice, tc.want) || tc.name != "gateway" && strings.Contains(advice, "changed nothing") {
				t.Errorf("401 guidance = %q, want %q for %s", advice, tc.want, tc.name)
			}
		})
	}
}

// TestAStoreThatCantGrowIsNotToldToChangeItsShareType checks that a capacity
// error doesn't suggest changing the share type. That would replace the store
// and delete its data.
func TestAStoreThatCantGrowIsNotToldToChangeItsShareType(t *testing.T) {
	resp, body := refusal(t, http.StatusConflict, "CONFLICT_BACKEND_CAPACITY_EXCEEDED", "no sellable capacity", true)
	refused := k0rdent.NewAPIError(resp, body)
	refused.Operation = operationUpdateFileStore
	if got := guidanceFor(refused); strings.Contains(got, "share_type") || !strings.Contains(got, "Set a smaller `capacity_gib`") {
		t.Errorf("the advice reads %q", got)
	}
}

func TestClusterDeleteGatewayRefusalRepeatsTheOriginalCommand(t *testing.T) {
	t.Parallel()
	resp := &http.Response{StatusCode: http.StatusUnauthorized, Status: "401 Unauthorized"}
	err := k0rdent.NewAPIErrorForOperation(resp, []byte(`{"message":"Unauthorized"}`), "deleteCluster")
	detail := apiErrorDetail(err)
	if !strings.Contains(detail, "this request changed nothing") ||
		!strings.Contains(detail, "Repeat the command that requested the delete") ||
		strings.Contains(detail, "Run the apply again") {
		t.Fatalf("the destroy received the wrong advice: %s", detail)
	}
}

func TestClusterCreatePoolRefusalWithoutAReasonNamesNodePool(t *testing.T) {
	resp := &http.Response{StatusCode: http.StatusUnprocessableEntity, Status: "422 Unprocessable Content"}
	body := []byte(`{"error":{"code":422,"message":"nodePools: count is out of range","requestId":"req-test"}}`)
	err := k0rdent.NewAPIErrorForOperation(resp, body, operationCreateCluster)
	containsAll(t, "the create refusal", apiErrorDetail(err), "nodePools: count is out of range", "Check each `node_pool`")
}

func TestInstanceGroupCreateSSHRefusalNamesSSHAccess(t *testing.T) {
	resp, body := refusal(t, http.StatusUnprocessableEntity, "INVALID_ARGUMENT", "sshAccess is required for this cluster type", true)
	err := k0rdent.NewAPIErrorForOperation(resp, body, operationCreateInstanceGroup)
	detail := apiErrorDetail(err)
	if !strings.Contains(detail, "Set `ssh_access`") || strings.Contains(detail, "`node_pool`") {
		t.Fatalf("the SSH refusal received the wrong advice: %s", detail)
	}
}

func TestInstanceGroupSSHRefusalNamesFieldAnywhere(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, envelope string
		wantSSH        bool
	}{
		{"middle of message", `"message":"node pool workers needs sshAccess for this machine type","reason":"INVALID_ARGUMENT"`, true},
		{"detail message", `"message":"invalid input","details":[{"reason":"INVALID_ARGUMENT","message":"node pool workers needs sshAccess"}]`, true},
		{"nested field", `"message":"invalid input","details":[{"reason":"INVALID_ARGUMENT","field":"sshAccess[0].username"}]`, true},
		{"exact field", `"message":"invalid input","details":[{"reason":"INVALID_ARGUMENT","field":"sshAccess"}]`, true},
		{"similar field", `"message":"node pool workers needs sshAccessPolicy","reason":"INVALID_ARGUMENT"`, false},
		{"indexed pool requires SSH", `"message":"nodePools[0]: machine type for workers requires sshAccess","reason":"INVALID_ARGUMENT"`, true},
		{"pool needs SSH", `"message":"nodePools: pool workers needs sshAccess for this machine type","reason":"INVALID_ARGUMENT","details":[{"metadata":{"field":"nodePools"}}]`, true},
		{"pool missing", `"message":"no pool named sshAccess","reason":"INVALID_ARGUMENT","details":[{"metadata":{"field":"nodePools"}}]`, false},
		{"SSH field metadata", `"message":"invalid instance group","reason":"INVALID_ARGUMENT","details":[{"metadata":{"field":"sshAccess"}}]`, true},
		{"SSH colon", `"message":"sshAccess: required","reason":"INVALID_ARGUMENT"`, true},
		{"SSH is required", `"message":"sshAccess is required for this cluster type","reason":"INVALID_ARGUMENT"`, true},
		{"SSH required", `"message":"sshAccess required for node pool workers","reason":"INVALID_ARGUMENT"`, true},
		{"SSH must be set", `"message":"sshAccess must be set for node pool workers","reason":"INVALID_ARGUMENT"`, true},
		{"SSH empty", `"message":"sshAccess cannot be empty","reason":"INVALID_ARGUMENT"`, true},
		{"SSH detail", `"message":"invalid instance group","reason":"INVALID_ARGUMENT","details":[{"message":"sshAccess must be set for node pool workers"}]`, true},
		{"another field", `"message":"displayName: machine type for workers requires sshAccess","reason":"INVALID_ARGUMENT"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{StatusCode: http.StatusUnprocessableEntity, Status: "422 Unprocessable Content"}
			body := []byte(`{"error":{"code":422,"requestId":"req-guide",` + tc.envelope + `}}`)
			detail := apiErrorDetail(k0rdent.NewAPIErrorForOperation(resp, body, operationCreateInstanceGroup))
			if strings.Contains(detail, "Set `ssh_access`") != tc.wantSSH || strings.Contains(detail, "`node_pool`") == tc.wantSSH {
				t.Fatalf("the refusal received the wrong advice: %s", detail)
			}
		})
	}
}
