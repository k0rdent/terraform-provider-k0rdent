package provider

import (
	"net/http"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestRecoveryBindingInitial(t *testing.T) {
	k := pendingKinds()["VPC security group binding"]
	p := &slowPlatform{t: t, id: "v1", body: k.body, createState: "active"}
	r := newProtocolRun(t, p.serve().URL, vpcSecurityGroupsResourceSuffix, k.plan(t, k.build(&Meta{})), nil)
	p.answer = func(req *http.Request, b map[string]any) {
		if req.Method == "GET" {
			b["securityGroups"] = []any{"g2"}
		}
	}
	null := tftypes.NewValue(r.obj, nil)
	f := interruptApplyAfterReads(r, p, null, r.plan(null, nil), 1)
	if len(diagnosticErrors(f.diags)) == 0 || !r3BindingMarker(t, f.private) || !recoveryValue(t, f.state, "security_groups").Equal(recoveryValue(t, r.config, "security_groups")) {
		t.Fatalf("lost accepted target: %s", protoDiagText(f.diags))
	}
}

func TestBindingWithoutAnyUIDStaysUnconfirmed(t *testing.T) {
	server := &bindingServer{t: t, groups: []string{"default"}, posted: make(chan []string, 1)}
	ps, obj := bindingProvider(t, server)
	resp := bindingChange(t, ps, obj, nil, nil, []string{"g"})
	unbound, err := resp.NewState.IsNull()
	if err != nil {
		t.Fatal(err)
	}
	if len(diagnosticErrors(resp.Diagnostics)) == 0 || len(server.posted) != 0 || !unbound {
		t.Fatalf("sent %d bindings to an unidentified VPC: %s", len(server.posted), protoDiagText(resp.Diagnostics))
	}
}
