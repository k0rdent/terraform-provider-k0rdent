package provider

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestLegacyPoolMetadataSurvivesRefusedSavedPlanWithoutRefresh(t *testing.T) {
	api := &upgradeAPI{
		bound: 1, state: "active", workers: 0,
		bounds: map[int][2]int{1: {0, 2}, 2: {0, 2}},
		decorateRead: func(bound int, body map[string]any) {
			body["displayName"] = "old"
			body["selfLink"] = identityPath
			legacyPoolReply(verRef(bound), 0, fmt.Sprintf("version-%d", bound))(body)
		},
	}
	var writes []string
	handler := api.handler(t)
	p := &ownedVPCWaitProvider{
		t:          t,
		aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))},
		handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Method != http.MethodGet {
				writes = append(writes, req.Method+" "+req.URL.Path)
			}
			handler.ServeHTTP(w, req)
		}),
	}
	run := newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, map[string]tftypes.Value{
		"id": str("c1"), nameClusterType: str(verRef(1)), nameDisplayName: str("old"), nameNodePool: workersValue(1),
	}, map[string]string{"update": "5s"}, p)
	prior := legacyPoolRow(t, run, verRef(1), 0)
	plan := run.plan(prior, legacyUID(t, identityHeld))
	if len(plan.replace) != 0 {
		t.Fatalf("want an in-place plan, got replacements %v", plan.replace)
	}
	// The platform refuses the scale the plan allowed.
	api.bounds[1] = [2]int{0, 0}
	refused := run.apply(t.Context(), prior, plan)
	if errors := diagnosticErrors(refused.diags); len(errors) != 1 || !strings.Contains(errors[0], "Could not scale the cluster") {
		t.Fatalf("want the platform's scale refusal, got %s", protoDiagText(refused.diags))
	}
	if !slices.Equal(writes, []string{scaleWrite}) {
		t.Fatalf("the refused update sent %v, want one scale request", writes)
	}
	assertLegacyPoolState(t, refused.state, refused.private, verRef(1), 0, "", true)
	refreshed, private := run.read(refused.state, refused.private)
	assertLegacyPoolState(t, refreshed, private, verRef(1), 0, "version-1", false)
}
