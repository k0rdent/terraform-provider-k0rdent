package provider

import (
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestRecoveryNetworkEcho(t *testing.T) {
	p, r := resumableRunWithTimeouts(t, "network", nil)
	p.createState = "active"
	r.config = withValues(t, r.config, map[string]tftypes.Value{createTokenAttribute: str("token")})
	null := tftypes.NewValue(r.obj, nil)
	f := r.apply(t.Context(), null, r.plan(null, nil))
	if f.state.IsNull() || len(diagnosticErrors(f.diags)) != 0 {
		t.Fatal(f.diags)
	}
	old := p.body["tags"]
	p.answer = func(req *http.Request, b map[string]any) {
		if req.Method == "DELETE" {
			p.reap()
		}
		if req.Method == "PATCH" {
			p.body["tags"] = old
			b["uid"] = otherDeleteUID
		}
	}
	g := r.apply(t.Context(), null, r.plan(null, nil))
	if !g.state.IsNull() || len(diagnosticErrors(g.diags)) == 0 {
		t.Error("recorded a PATCH echo")
	}
	checkReplacementCleanup(t, p, r, f, g)
}

func TestRecoverySG(t *testing.T) {
	for _, mode := range []string{"echo", "named504", "late504"} {
		t.Run(mode, func(t *testing.T) { checkRecoverySG(t, mode) })
	}
}

func checkRecoverySG(t *testing.T, mode string) {
	p, _ := resumableRun(t, "security group")
	p.createState = "active"
	k := pendingKinds()["security group"]
	cfg := k.plan(t, k.build(&Meta{}))
	cfg[createTokenAttribute] = str("token")
	timeout := &groupTimeout{mode: mode, platform: p}
	handler := http.HandlerFunc(timeout.serve)
	r := newProtocolRunWithProvider(t, "http://127.0.0.1", securityGroupResourceSuffix, cfg, nil, &protocolHandlerProvider{aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}, handler: handler, t: t})
	null := tftypes.NewValue(r.obj, nil)
	f := r.apply(t.Context(), null, r.plan(null, nil))
	if f.state.IsNull() || len(diagnosticErrors(f.diags)) != 0 {
		t.Fatal(f.diags)
	}
	old := p.body["tags"]
	p.answer = func(req *http.Request, b map[string]any) {
		if req.Method == "DELETE" {
			p.reap()
		}
		if mode == "echo" && req.Method == "PATCH" {
			p.body["tags"] = old
			b["uid"] = otherDeleteUID
		}
	}
	pl := r.plan(null, nil)
	timeout.enabled = true
	g := r.apply(t.Context(), null, pl)
	timeout.enabled = false
	if mode == "named504" {
		if g.state.IsNull() || len(diagnosticErrors(g.diags)) != 0 || p.sent("PATCH", "") != 1 {
			t.Errorf("expected one transfer: %s", protoDiagText(g.diags))
		}
	} else if !g.state.IsNull() || len(diagnosticErrors(g.diags)) == 0 {
		t.Error("recorded an unverified claim")
	}
	checkReplacementCleanup(t, p, r, f, g)
}

type groupTimeout struct {
	enabled, sent bool
	mode          string
	reads         int
	platform      *slowPlatform
}

func (g *groupTimeout) serve(w http.ResponseWriter, req *http.Request) {
	if !g.enabled || g.mode == "echo" {
		g.platform.handler().ServeHTTP(w, req)
		return
	}
	if req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/g1") {
		g.reads++
		if !g.sent || g.mode == "late504" && g.reads <= 3 {
			writeTestError(g.platform.t, w, 404, "not found")
			return
		}
	}
	if req.Method == "POST" {
		g.sent = true
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(504)
		if _, writeErr := w.Write([]byte(`{"error":{"code":504,"message":"timed out","details":[{"metadata":{"securityGroupId":"g1"}}]}}`)); writeErr != nil {
			g.platform.t.Errorf("write response: %v", writeErr)
		}
		return
	}
	g.platform.handler().ServeHTTP(w, req)
}

func checkReplacementCleanup(t *testing.T, p *slowPlatform, r *protocolRun, f, g applied) {
	t.Helper()
	if !g.state.IsNull() && len(diagnosticErrors(g.diags)) == 0 {
		r.destroy(f.state, f.private)
	}
	if p.sent("DELETE", "") != 0 {
		t.Error("cleanup deleted the replacement")
	}
}
