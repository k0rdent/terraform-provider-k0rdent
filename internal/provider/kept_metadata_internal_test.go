package provider

import (
	"net/http"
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
	succeeded := len(diagnosticErrors(g.diags)) == 0
	if succeeded != (want == 1) || p.sent("PATCH", "") != want || p.sent("DELETE", "") != 0 {
		t.Fatalf("requests %v, diagnostics %s", p.requests, protoDiagText(g.diags))
	}
}
