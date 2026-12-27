package provider

import (
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestRecoveryMixedRefused(t *testing.T) {
	for _, kind := range []string{"network", "file store", "instance group", "security group"} {
		t.Run(kind, func(t *testing.T) {
			p, _ := resumableRunWithTimeouts(t, kind, nil)
			k := pendingKinds()[kind]
			cfg := k.plan(t, k.build(&Meta{}))
			calls := 0
			handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.Method == "PATCH" {
					calls++
					writeTestError(t, w, 403, "failed")
					return
				}
				p.handler().ServeHTTP(w, req)
			})
			r := newProtocolRunWithProvider(t, "http://127.0.0.1", resumableKinds[kind], cfg, nil, &protocolHandlerProvider{aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}, handler: handler, t: t})
			f := interruptedCreate(r, p)
			s, pr := r.read(f.state, f.private)
			r.config = withValues(t, r.config, map[string]tftypes.Value{"description": str("wanted")})
			pl := r.plan(s, pr)
			p.settle()
			got := r.apply(t.Context(), s, pl)
			if calls != 1 || len(diagnosticErrors(got.diags)) == 0 || got.state.IsNull() || !recoveryValue(t, got.state, "description").Equal(recoveryValue(t, s, "description")) || r.plan(got.state, got.private).state.Equal(got.state) {
				t.Errorf("refused edit saved, writes=%d: %s", calls, protoDiagText(got.diags))
			}
		})
	}
}

func TestRecoveryMixedUID(t *testing.T) {
	for _, change := range []string{"uid", "deleting"} {
		for _, kind := range []string{"network", "file store", "instance group", "security group"} {
			t.Run(kind+"/"+change, func(t *testing.T) { checkRecoveryMixedUID(t, kind, change) })
		}
	}
}

func checkRecoveryMixedUID(t *testing.T, kind, change string) {
	p, r := resumableRunWithTimeouts(t, kind, nil)
	f := interruptedCreate(r, p)
	s, pr := r.read(f.state, f.private)
	r.config = withValues(t, r.config, map[string]tftypes.Value{"description": str("wanted")})
	pl := r.plan(s, pr)
	p.settle()
	n := 0
	p.setAnswer(func(req *http.Request, b map[string]any) {
		if req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/"+p.id) {
			n++
			if n >= 3 {
				if change == "uid" {
					b["uid"] = otherDeleteUID
				} else {
					b["state"] = "deleting"
				}
			}
		}
	})
	got := r.apply(t.Context(), s, pl)
	if p.sent("PATCH", "") != 0 || len(diagnosticErrors(got.diags)) == 0 || got.state.IsNull() || !recoveryValue(t, got.state, "description").Equal(recoveryValue(t, s, "description")) || r.plan(got.state, got.private).state.Equal(got.state) {
		t.Errorf("unsafe update after %d reads, patches=%d: %s", n, p.sent("PATCH", ""), protoDiagText(got.diags))
	}
}
