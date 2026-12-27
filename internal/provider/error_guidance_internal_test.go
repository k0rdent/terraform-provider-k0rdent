package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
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
		{"QUOTA_EXCEEDED", "quota exceeded", 409, true, "have the binding limit raised"},
		{"QUOTA_UNASSIGNED", "no quota profile", 409, false, "An operator has to assign it"},
		{"PROJECT_REGION_MISMATCH", "project is in another region", 409, false, "Set `region` to the project's region"},
		{"", "upstream unavailable", 503, false, "The platform failed, not the configuration"},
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
		"CONFLICT_IMMUTABLE": true, "QUOTA_EXCEEDED": true, "QUOTA_UNASSIGNED": true}
	for reason := range reasonGuidance {
		if !tested[reason] {
			t.Errorf("reason %s has guidance and no case in TestEveryKnownReasonSaysWhatToDo", reason)
		}
	}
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
			safe:      "Import an existing network only if you can confirm it belongs to this configuration.",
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
	if detail := apiErrorDetail(apiErr); !strings.Contains(detail, reportIt) || strings.Contains(detail, "Check the network settings") {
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
