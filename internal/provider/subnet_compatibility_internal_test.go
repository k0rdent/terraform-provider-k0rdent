package provider

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestSubnetPoolCompatibility(t *testing.T) {
	alias := strings.Replace(poolPath, "/networking/", "/compute/", 1)
	for _, tc := range []struct {
		name, old, configured string
		replace               bool
	}{
		{"canonical", poolPath, poolPath, false},
		{"old path", alias, poolPath, false},
		{"old id", "pool-a", poolPath, false},
		{"old config", "pool-a", "pool-a", false},
		{"different pool", poolPath, poolPath + "-other", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkSubnetPoolCompatibilityPlan(t, tc.old, tc.configured, tc.replace)
		})
	}
}

func checkSubnetPoolCompatibilityPlan(t *testing.T, oldPool, configuredPool string, replace bool) {
	t.Helper()
	run := subnetPlanFixture(t, configuredPool, false)
	raw := fmt.Sprintf(`{"region":"test","project":"test","network":"n1","id":"s1","state":"active","address_pool":%q,"prefix_length":24,"allocate_gateway":false}`, oldPool)
	prior, ds := upgradeThroughProtocol(t, run.ps, run.typeName, 0, []byte(raw))
	if errs := diagnosticErrors(ds); len(errs) > 0 {
		t.Fatal(errs)
	}
	prior, private := run.read(prior, nil)
	p, errs := run.tryPlan(prior, private)
	if replace {
		if !strings.Contains(strings.Join(errs, " "), "address_pool") && len(p.replace) == 0 {
			t.Errorf("pool change did not require replacement: %v", errs)
		}
	} else if len(errs) > 0 || len(p.replace) > 0 {
		t.Errorf("same pool caused replacement or error: %v %v", p.replace, errs)
	}
	null := run.dynamic(tftypes.NewValue(run.obj, nil))
	destroy, err := run.ps.PlanResourceChange(t.Context(), &tfprotov6.PlanResourceChangeRequest{
		TypeName: run.typeName, PriorState: run.dynamic(prior), ProposedNewState: null, Config: null, PriorPrivate: private,
	})
	if err != nil || len(diagnosticErrors(destroy.Diagnostics)) > 0 {
		t.Fatalf("destroy: %v %v", err, destroy)
	}
}

func subnetPlanFixture(t *testing.T, ref string, owned bool) *protocolRun {
	t.Helper()
	f := newBusyFake(t)
	f.reads[subnets+"/s1"] = []string{"active"}
	body := map[string]any{"network": "n1", "prefixLength": 24, "uid": identityHeld, "addressPool": poolPath}
	if owned {
		delete(body, "addressPool")
		body["clusterId"] = "cluster"
	}
	f.extra[subnets+"/s1"] = body
	f.reads[poolPath] = []string{"active"}
	f.extra[poolPath] = map[string]any{"minPrefixLength": 28, "maxPrefixLength": 30, "routable": false}
	p := &protocolHandlerProvider{aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}, t: t, handler: http.HandlerFunc(f.handle)}
	return newProtocolRunWithProvider(t, "http://127.0.0.1", subnetResourceSuffix, map[string]tftypes.Value{
		"id": str("s1"), "network": str("n1"), "region": str("test"), "project": str("test"), "address_pool": str(ref), "prefix_length": num(24),
	}, nil, p)
}

func TestSubnetOwnedImportDoesNotReallocate(t *testing.T) {
	run := subnetPlanFixture(t, poolPath, true)
	imported, err := run.ps.ImportResourceState(t.Context(), &tfprotov6.ImportResourceStateRequest{TypeName: run.typeName, ID: "test/test/n1/s1"})
	if err != nil || len(diagnosticErrors(imported.Diagnostics)) > 0 {
		t.Fatalf("import: %v %v", err, imported)
	}
	obj := imported.ImportedResources[0]
	prior, private := run.read(run.value(obj.State), obj.Private)
	p := run.plan(prior, private)
	if len(p.replace) > 0 {
		t.Errorf("owned import replaces subnet: %v", p.replace)
	}
}
