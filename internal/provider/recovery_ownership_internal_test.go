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
	p.setField("displayName", "before the takeover")
	r.config = withValues(t, r.config, map[string]tftypes.Value{nameDisplayName: str("wanted")})
	p.setAnswer(func(req *http.Request, b map[string]any) {
		if req.Method == "PATCH" {
			b["uid"] = otherDeleteUID
		}
	})
	g := r.apply(t.Context(), null, r.plan(null, nil))
	if !g.state.IsNull() || len(diagnosticErrors(g.diags)) == 0 || p.sent("PATCH", "") != 1 {
		t.Errorf("recorded a PATCH echo after %d changes", p.sent("PATCH", ""))
	}
	checkNothingDeleted(t, p)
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
	if mode == "echo" {
		p.setField("displayName", "before the takeover")
		r.config = withValues(t, r.config, map[string]tftypes.Value{nameDisplayName: str("wanted")})
	}
	p.setAnswer(func(req *http.Request, b map[string]any) {
		if mode == "echo" && req.Method == "PATCH" {
			b["uid"] = otherDeleteUID
		}
	})
	pl := r.plan(null, nil)
	timeout.enabled = true
	g := r.apply(t.Context(), null, pl)
	timeout.enabled = false
	if mode == "named504" {
		if g.state.IsNull() || len(diagnosticErrors(g.diags)) != 0 || p.sent("PATCH", "") != 0 {
			t.Errorf("want the group in state and no change sent: %s", protoDiagText(g.diags))
		}
	} else if !g.state.IsNull() || len(diagnosticErrors(g.diags)) == 0 {
		t.Error("recorded an unverified claim")
	}
	checkNothingDeleted(t, p)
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

func checkNothingDeleted(t *testing.T, p *slowPlatform) {
	t.Helper()
	if n := p.sent("DELETE", ""); n != 0 {
		t.Errorf("sent %d deletes, want none", n)
	}
}
