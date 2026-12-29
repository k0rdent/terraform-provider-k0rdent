package provider

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestClusterLookupFirstClaimRefusesAChangedUID(t *testing.T) {
	t.Parallel()
	p := hardwarePlatform(t, "cluster")
	p.body["tags"] = map[string]any{createTokenTag(): "token"}
	p.settle()
	run := flipRun(t, "cluster", p)
	null := tftypes.NewValue(run.obj, nil)
	plan := run.plan(null, nil)

	// Lookup, claim validation and the active poll agree. Only the final
	// readback names a different UID, with the same token.
	var reads atomic.Int32
	p.setAnswer(func(req *http.Request, body map[string]any) {
		if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/"+p.id) && reads.Add(1) == 4 {
			body["uid"] = identityOther
		}
	})
	got := run.apply(t.Context(), null, plan)
	if n := reads.Load(); n != 4 {
		t.Errorf("got %d cluster reads during apply, want four through final readback", n)
	}
	if !got.state.IsNull() {
		t.Error("the refused claim recorded a state row")
	}
	errs := strings.Join(diagnosticErrors(got.diags), "\n")
	containsAll(t, "claim refusal", errs, "Could not confirm the cluster's identity")
	checkNullAdvice(t, protoDiagText(got.diags))

	p.mu.Lock()
	defer p.mu.Unlock()
	for _, request := range p.requests {
		if !strings.HasPrefix(request, http.MethodGet+" ") {
			t.Errorf("expected a read-only claim, got %s", request)
		}
	}
}
