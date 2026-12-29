package provider

import (
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestRecoveryNullAdvice(t *testing.T) {
	for _, scenario := range []string{"claimInterrupted", "claimFailed", "sparse403", "sparseWrongUID", "sparseReadback404"} {
		t.Run(scenario, func(t *testing.T) { checkRecoveryNullAdvice(t, scenario) })
	}
}

func checkRecoveryNullAdvice(t *testing.T, scenario string) {
	p := hardwarePlatform(t, "cluster")
	srv := (claimAccessCase{}).server(t, p.handler())
	k := pendingKinds()["cluster"]
	cfg := k.plan(t, k.build(&Meta{}))
	cfg[createTokenAttribute] = str("token")
	if !strings.HasPrefix(scenario, "claim") {
		cfg[onCreateTimeoutAttribute] = str("keep")
	} else {
		p.set("creating")
		p.body["tags"] = map[string]string{createTokenTag(): "token"}
	}
	fake := &claimResponse{p: p, scenario: scenario, next: srv.Config.Handler}
	handler := http.HandlerFunc(fake.serve)
	r := newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, cfg, nil, &protocolHandlerProvider{aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}, handler: handler, t: t})
	null := tftypes.NewValue(r.obj, nil)
	pl := r.plan(null, nil)
	fake.reads = 0
	var got applied
	if scenario == "claimInterrupted" {
		got = interruptApplyAfterReads(r, p, null, pl, 2)
	} else {
		got = r.apply(t.Context(), null, pl)
	}
	text := protoDiagText(got.diags)
	switch scenario {
	case "claimFailed":
		if len(diagnosticErrors(got.diags)) == 0 || !got.state.IsNull() || !strings.Contains(text, "The cluster this apply found has failed") {
			t.Errorf("expected an error over the failed cluster and no row: %s", text)
		}
	case "claimInterrupted":
		if !got.state.IsNull() || !strings.Contains(text, "No state was recorded") || strings.Contains(text, "untaint") || strings.Contains(text, "terraform destroy") || strings.Contains(text, "taints") {
			t.Errorf("unsafe refusal: %s", text)
		}
	case "sparse403":
		if got.state.IsNull() || !r3Marker(t, got.private) || stateOf(t, got.state) == "active" || len(diagnosticErrors(got.diags)) != 0 {
			t.Errorf("lost recovery: %s", text)
		}
	case "sparseWrongUID", "sparseReadback404":
		if !got.state.IsNull() || len(diagnosticErrors(got.diags)) == 0 {
			t.Errorf("retained a conflicting or missing cluster: %s", text)
		}
	}
}

type claimResponse struct {
	p        *slowPlatform
	scenario string
	next     http.Handler
	sent     bool
	reads    int
}

func (c *claimResponse) serve(w http.ResponseWriter, req *http.Request) {
	p := c.p
	if req.Method == "POST" {
		c.sent = true
		p.body["tags"] = postedTags(p.t, req)
		p.set("active")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(201)
		writeJSON(w, map[string]any{"id": "c1"})
		return
	}
	if req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/c1") {
		c.reads++
		if c.sent && c.reads >= 4 && c.sparseReadback(w) {
			return
		}
		if c.scenario == "claimFailed" && c.reads > 2 {
			p.set("failed")
			p.body["stateReason"] = "CANCELLED"
		}
	}
	c.next.ServeHTTP(w, req)
}

func (c *claimResponse) sparseReadback(w http.ResponseWriter) bool {
	switch c.scenario {
	case "sparse403":
		writeTestError(c.p.t, w, 403, "failed")
		return true
	case "sparseWrongUID":
		c.p.body["uid"] = otherDeleteUID
	case "sparseReadback404":
		writeTestError(c.p.t, w, 404, "not found")
		return true
	}
	return false
}
