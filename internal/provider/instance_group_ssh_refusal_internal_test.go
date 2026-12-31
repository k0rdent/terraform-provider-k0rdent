package provider

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestInstanceGroupNICoRefusalNamesSSHAccess(t *testing.T) {
	fake := startLifecycleFakeWithVPCWaitTypes(t)
	run := ownedVPCInstanceGroupRun(t, fake, "group-ssh-advice", "bare-metal-nico", 30*time.Millisecond)
	null := tftypes.NewValue(run.obj, nil)
	refused := run.apply(t.Context(), null, run.plan(null, nil))

	detail := protoDiagText(refused.diags)
	if !strings.Contains(detail, "sshAccess: required") || !strings.Contains(detail, "Set `ssh_access`") ||
		strings.Contains(detail, "Check each `node_pool`") {
		t.Fatalf("wrong advice for the NICo refusal:\n%s", detail)
	}
	if !refused.state.IsNull() {
		t.Fatal("the refused create left an instance group in state")
	}
}

func TestInstanceGroup422GuidanceUsesTheRejectedField(t *testing.T) {
	t.Parallel()
	response := &http.Response{StatusCode: http.StatusUnprocessableEntity}
	for _, tc := range []struct{ body, want string }{
		{`{"error":{"code":422,"message":"invalid instance group","details":[{"reason":"INVALID_ARGUMENT","metadata":{"field":"sshAccess"}}]}}`, "Set `ssh_access`"},
		{`{"error":{"code":422,"message":"nodePools: no pool named sshAccess","details":[{"reason":"INVALID_ARGUMENT","metadata":{"field":"nodePools"}}]}}`, "Check each `node_pool`"},
		{`{"error":{"code":422,"message":"invalid instance group","details":[{"reason":"INVALID_ARGUMENT","message":"sshAccess: required for this machine type"},{"reason":"INVALID_ARGUMENT","metadata":{"field":"nodePools"}}]}}`, "Set `ssh_access`"},
		{`{"error":{"code":422,"message":"Validation: sshAccess is required","details":[{"reason":"INVALID_ARGUMENT","field":"nodePools"}]}}`, "Set `ssh_access`"},
		{`{"error":{"code":422,"message":"invalid instance group","details":[{"reason":"INVALID_ARGUMENT","field":"nodePools.sshAccess"}]}}`, "Check each `node_pool`"},
		{`{"error":{"code":422,"message":"sshAccess is required for this cluster type","details":[{"reason":"INVALID_ARGUMENT","field":"nodePools[0].machineType"}]}}`, "Set `ssh_access`"},
	} {
		apiErr := k0rdent.NewAPIErrorForOperation(response, []byte(tc.body), operationCreateInstanceGroup)
		if advice := guidanceFor(apiErr); !strings.Contains(advice, tc.want) {
			t.Errorf("%s: advice %q does not include %q", tc.body, advice, tc.want)
		}
	}
}
