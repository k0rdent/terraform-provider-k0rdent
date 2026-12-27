package provider

import (
	"fmt"
	"net/http"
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
		t: t,
		aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(map[string]string{
			EnvVar(envAPIVersion): "v1.3.1",
		}))},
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
	if len(plan.replace) != 0 || !strings.Contains(strings.Join(plan.warnings, "\n"), emptyPoolScaleSummary) {
		t.Fatalf("want a scale warning and an in-place plan, got warnings %v and replacements %v", plan.warnings, plan.replace)
	}
	refused := run.apply(t.Context(), prior, plan)
	if errors := diagnosticErrors(refused.diags); len(errors) != 1 || !strings.Contains(errors[0], emptyPoolScaleSummary) {
		t.Fatalf("want the zero-pool scale refusal, got %s", protoDiagText(refused.diags))
	}
	if len(writes) != 0 {
		t.Fatalf("the refused update sent %v, want zero writes", writes)
	}
	assertLegacyPoolState(t, refused.state, refused.private, verRef(1), 0, "", true)
	refreshed, private := run.read(refused.state, refused.private)
	assertLegacyPoolState(t, refreshed, private, verRef(1), 0, "version-1", false)
}
