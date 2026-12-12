package provider

import (
	"net/http"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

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
			guide:     "Check the network list for the configured region and project before applying again.",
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
