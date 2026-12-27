package provider

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestBusySettingOnCreatingImport(t *testing.T) {
	const ref = "/v1/regions/test/compute/cluster-types/test"
	const pin = ref + "/versions/33333333-3333-3333-3333-333333333333"
	for _, typ := range []string{ref, pin} {
		t.Run(typ, func(t *testing.T) {
			p := importingCluster(pin)
			cfg := map[string]tftypes.Value{"id": str("c1"), "cluster_type": str(typ), "display_name": str("old"), onDestroyBusyAttribute: str("cancel")}
			if typ == ref {
				cfg["node_pool"] = workersValue(1)
			}
			r := newProtocolRun(t, p.server(t).URL, clusterResourceSuffix, cfg, nil)
			state, priv := importBusyCluster(t, r)
			plan := r.plan(state, priv)
			got := r.apply(t.Context(), state, plan)
			if len(diagnosticErrors(got.diags)) != 0 || stateOf(t, got.state) != "creating" || len(p.sent()) != 0 || !recoveryValue(t, got.state, onDestroyBusyAttribute).Equal(str("cancel")) {
				t.Fatal(protoDiagText(got.diags))
			}
			p.reads = []func(map[string]any){func(body map[string]any) { body["clusterType"] = pin }}
			next := r.plan(got.state, got.private)
			done := r.apply(t.Context(), got.state, next)
			if len(diagnosticErrors(done.diags)) != 0 || stateOf(t, done.state) != "active" || len(p.sent()) != 0 {
				t.Fatalf("did not resume: %s", protoDiagText(done.diags))
			}
		})
	}
}

func importingCluster(pin string) *keptPlatform {
	return &keptPlatform{reads: []func(map[string]any){func(body map[string]any) {
		body["state"] = "creating"
		body["clusterType"] = pin
		body["nodePools"] = []any{map[string]any{"id": "workers", "nodeCount": 1}, map[string]any{"id": "control", "nodeCount": 1}}
	}}}
}

func importBusyCluster(t *testing.T, r *protocolRun) (tftypes.Value, []byte) {
	t.Helper()
	return importProtocolCluster(t, r, "test/test/c1")
}
func importProtocolCluster(t *testing.T, r *protocolRun, id string) (tftypes.Value, []byte) {
	t.Helper()
	imp, err := r.ps.ImportResourceState(t.Context(), &tfprotov6.ImportResourceStateRequest{TypeName: r.typeName, ID: id})
	if err != nil || len(imp.ImportedResources) != 1 {
		t.Fatalf("import: %v %v", err, imp)
	}
	i := imp.ImportedResources[0]
	return r.read(r.value(i.State), i.Private)
}
