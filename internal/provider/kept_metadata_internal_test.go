package provider

import (
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestKeptFailureMetadata(t *testing.T) {
	for _, kind := range []string{"network", "instance group"} {
		for _, change := range []string{"same", "replacement", "new failure"} {
			t.Run(kind+"/"+change, func(t *testing.T) {
				checkFailedEdit(t, kind, change)
			})
		}
	}
}

func checkFailedEdit(t *testing.T, kind, change string) {
	p, r, state, private := legacyFixture(t, kind, "match")
	if change != "new failure" {
		p.set(failedState)
	}
	state, private = r.read(state, private)
	r.config = withValues(t, r.config, map[string]tftypes.Value{"display_name": str("edited")})
	plan := r.plan(state, private)
	p.set(failedState)
	reads := 0
	p.answer = func(req *http.Request, b map[string]any) {
		if req.Method == http.MethodGet {
			reads++
		}
		if change == "replacement" && reads >= 2 {
			b["uid"] = identityOther
		}
		if req.Method == http.MethodPatch {
			p.body["displayName"] = "edited"
		}
	}
	g := r.apply(t.Context(), state, plan)
	want := 0
	if change == "same" {
		want = 1
	}
	// The platform takes the edit and leaves the object failed, so the row holds
	// the edit and the apply still fails.
	stillFailed := strings.Contains(protoDiagText(g.diags), stillFailedSummary(kind))
	if len(diagnosticErrors(g.diags)) == 0 || stillFailed != (want == 1) || p.sent("PATCH", "") != want || p.sent("DELETE", "") != 0 {
		t.Fatalf("requests %v, diagnostics %s", p.requests, protoDiagText(g.diags))
	}
	if held := recoveryValue(t, g.state, "display_name"); want == 1 && !held.Equal(str("edited")) {
		t.Errorf("the row holds the display name %s", held)
	}
}
