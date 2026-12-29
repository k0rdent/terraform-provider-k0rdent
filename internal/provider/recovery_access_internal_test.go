package provider

import (
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestRecoveryClaimFinal(t *testing.T) {
	for _, mode := range []string{"groups", "ssh", "storage", "pollToken", "pollID"} {
		t.Run(mode, func(t *testing.T) { checkRecoveryClaimFinal(t, mode) })
	}
}

func checkRecoveryClaimFinal(t *testing.T, mode string) {
	p := hardwarePlatform(t, "cluster")
	p.settle()
	p.body["tags"] = map[string]string{createTokenTag(): "token"}
	p.body["displayName"] = "before the takeover"
	patched := false
	n := 0
	p.answer = func(req *http.Request, b map[string]any) {
		if req.Method == "PATCH" {
			patched = true
		}
		if req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/c1") {
			n++
			changeClaimAnswer(mode, n, patched, b)
		}
	}
	srv := (claimAccessCase{}).server(t, p.handler())
	k := pendingKinds()["cluster"]
	cfg := k.plan(t, k.build(&Meta{}))
	cfg[createTokenAttribute], cfg[nameDisplayName] = str("token"), str("wanted")
	cfg[onCreateTimeoutAttribute] = str("keep")
	handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if mode == "ssh" && patched && strings.HasSuffix(req.URL.Path, "/ssh-access") {
			w.Header().Set("Content-Type", "application/json")
			if _, writeErr := w.Write([]byte(`[{"username":"unexpected"}]`)); writeErr != nil {
				t.Errorf("write response: %v", writeErr)
			}
			return
		}
		srv.Config.Handler.ServeHTTP(w, req)
	})
	r := newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, cfg, nil, &protocolHandlerProvider{aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}, handler: handler, t: t})
	null := tftypes.NewValue(r.obj, nil)
	pl := r.plan(null, nil)
	n = 0
	got := r.apply(t.Context(), null, pl)
	wantTransfer := !strings.HasPrefix(mode, "poll")
	if patched != wantTransfer || !got.state.IsNull() || len(diagnosticErrors(got.diags)) == 0 {
		t.Errorf("accepted a changed claim after %d reads, patch=%v: %s", n, patched, protoDiagText(got.diags))
	}
}

func changeClaimAnswer(mode string, n int, patched bool, b map[string]any) {
	if n == 3 {
		switch mode {
		case "pollToken":
			b["tags"] = map[string]string{createTokenTag(): "changed"}
		case "pollID":
			b["id"] = "wrong"
		}
	}
	if patched {
		switch mode {
		case "groups":
			b["securityGroups"] = []any{"unexpected"}
		case "storage":
			b["storage"] = map[string]any{"ceilingGiB": 500}
		}
	}
}
