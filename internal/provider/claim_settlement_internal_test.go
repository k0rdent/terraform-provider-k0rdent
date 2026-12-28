package provider

import (
	"net/http"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestSecurityGroupWaitsForTransferredReceipt(t *testing.T) {
	for _, changed := range []bool{false, true} {
		t.Run(map[bool]string{true: "replacement", false: "same"}[changed], func(t *testing.T) {
			checkTransferredGroup(t, changed)
		})
	}
}

func checkTransferredGroup(t *testing.T, changed bool) {
	p, _ := resumableRun(t, "security group")
	p.createState = "active"
	r := flipRun(t, "security group", p)
	null := tftypes.NewValue(r.obj, nil)
	f := r.apply(t.Context(), null, r.plan(null, nil))
	if f.state.IsNull() {
		t.Fatal(f.diags)
	}
	old, _ := platformReceipt(p)
	reads := 0
	p.answer = func(req *http.Request, b map[string]any) {
		if req.Method == http.MethodGet && p.sent("PATCH", "") > 0 {
			reads++
			if reads <= 2 {
				b["state"] = "updating"
			} else if changed {
				b["uid"] = otherDeleteUID
			}
		}
	}
	g := r.apply(t.Context(), null, r.plan(null, nil))
	next, _ := platformReceipt(p)
	if reads < 3 || next == old || p.sent("PATCH", "") != 1 || p.sent("DELETE", "") != 0 || g.state.IsNull() || (len(diagnosticErrors(g.diags)) > 0) != changed {
		t.Fatalf("reads=%d writes=%v state=%v diagnostics=%v", reads, p.requests, g.state, g.diags)
	}
}
