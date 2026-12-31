package provider

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestRecoveryInitial(t *testing.T) {
	for _, kind := range []string{"network", "instance group", "file store", "subnet", "security group", "VPC peering"} {
		states := []string{"failed", "deleting", "updating"}
		if kind == "file store" {
			states = append(states, "reconciling")
		}
		for _, state := range states {
			t.Run(kind+"/"+state, func(t *testing.T) { checkRecoveryInitial(t, kind, state) })
		}
	}
}

func checkRecoveryInitial(t *testing.T, kind, state string) {
	p, r := resumableRunWithTimeouts(t, kind, nil)
	p.createState = "active"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	n := 0
	p.answer = func(req *http.Request, b map[string]any) {
		if req.Method != "GET" || !strings.HasSuffix(req.URL.Path, "/"+p.id) || b["state"] != "active" {
			return
		}
		n++
		if n >= 2 {
			setInitialRecoveryState(b, state)
		}
		if n == 3 && initialRecoveryCanRetry(state) {
			cancel()
		}
	}
	null := tftypes.NewValue(r.obj, nil)
	f := r.apply(ctx, null, r.plan(null, nil))
	if kind == "instance group" && state == updatingState {
		// This run made the group and saw it active, so it's kept, untainted, and
		// the next plan waits for it.
		if n < 2 || len(diagnosticErrors(f.diags)) != 0 || !r3Marker(t, f.private) || stateOf(t, f.state) != updatingState ||
			!strings.Contains(protoDiagText(f.diags), "updating after create") {
			t.Errorf("reads=%d state=%s: %s", n, stateOf(t, f.state), protoDiagText(f.diags))
		}
		return
	}
	if n < 2 || len(diagnosticErrors(f.diags)) == 0 || r3Marker(t, f.private) != initialRecoveryCanRetry(state) {
		t.Errorf("reads=%d state=%s retry=%t: %s", n, stateOf(t, f.state), r3Marker(t, f.private), protoDiagText(f.diags))
	}
}

func setInitialRecoveryState(body map[string]any, state string) {
	if state == "reconciling" {
		body["reconciling"] = true
	} else {
		body["state"] = state
	}
}

func initialRecoveryCanRetry(state string) bool {
	return state == "updating" || state == "reconciling"
}

func TestRecoveryScopedDeleting(t *testing.T) {
	for _, kind := range []string{"network", "file store", "subnet", "instance group", "security group", "VPC peering"} {
		t.Run(kind, func(t *testing.T) {
			p, r := resumableRunWithTimeouts(t, kind, nil)
			f := interruptedCreate(r, p)
			s, pr := r.read(f.state, f.private)
			pl := r.plan(s, pr)
			p.set("deleting")
			g := r.apply(t.Context(), s, pl)
			if text := protoDiagText(g.diags); !strings.Contains(text, "404") || strings.Contains(text, "-replace") || len(diagnosticErrors(g.diags)) == 0 {
				t.Error(text)
			}
		})
	}
}
