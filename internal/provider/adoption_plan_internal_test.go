package provider

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func adoptionPlanServer(t *testing.T, adopt bool, handler http.HandlerFunc) (tfprotov6.ProviderServer, *tfprotov6.GetProviderSchemaResponse) {
	t.Helper()
	server := providerserver.NewProtocol6(&protocolHandlerProvider{
		aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}, t: t,
		handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if handler == nil || r.Method != http.MethodGet {
				t.Errorf("plan sent %s %s", r.Method, r.URL.Path)
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			handler(w, r)
		}),
	})()
	schemas, err := server.GetProviderSchema(t.Context(), &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !schemas.ServerCapabilities.PlanDestroy {
		t.Fatal("Core would skip delete planning")
	}
	config := listConfigValue(t, schemas.Provider, map[string]any{
		"endpoint": "http://127.0.0.1", "region": "test", "project": "test", "adopt_only": adopt,
	})
	configured, err := server.ConfigureProvider(t.Context(), &tfprotov6.ConfigureProviderRequest{Config: config})
	if err != nil || len(diagnosticErrors(configured.Diagnostics)) != 0 {
		t.Fatalf("configure: %v %v", err, diagnosticErrors(configured.Diagnostics))
	}
	return server, schemas
}

func checkAdoptionChange(t *testing.T, server tfprotov6.ProviderServer, name string, prior, proposed *tfprotov6.DynamicValue, want string) {
	t.Helper()
	result, err := server.PlanResourceChange(t.Context(), &tfprotov6.PlanResourceChangeRequest{
		TypeName: name, PriorState: prior, Config: proposed, ProposedNewState: proposed,
	})
	if err != nil {
		t.Fatal(err)
	}
	errors := strings.Join(diagnosticErrors(result.Diagnostics), "\n")
	if want == "" && errors != "" || !strings.Contains(errors, want) {
		t.Errorf("%s plan errors = %q, want %q", name, errors, want)
	}
}

// Core passes null config and proposed state for both an orphan and a
// deliberate destroy. The prior row can predate the adoption run.
func TestProviderAdoptionDeletePlans(t *testing.T) {
	t.Parallel()
	null := &tfprotov6.DynamicValue{JSON: []byte("null")}
	for _, adopt := range []bool{true, false} {
		server, schemas := adoptionPlanServer(t, adopt, nil)
		want := ""
		if adopt {
			want = "Adopt-only cannot delete"
		}
		for name, schema := range schemas.ResourceSchemas {
			var values map[string]any
			if name == ResourceName(clusterResourceSuffix) {
				values = map[string]any{"id": "held", "adopt_only": !adopt}
			}
			checkAdoptionChange(t, server, name, listConfigValue(t, schema, values), null, want)
		}
	}
}

func TestProviderAdoptionMixedPlan(t *testing.T) {
	t.Parallel()
	api := newClusterAPI(t)
	api.tags["c1"] = map[string]string{createTokenTag(): "wanted"}
	server, schemas := adoptionPlanServer(t, true, api.handle)
	cfg, _ := testValue(t, &clusterResource{}, map[string]tftypes.Value{
		"id": str("c1"), "cluster_type": str("/v1/regions/test/compute/cluster-types/test"),
		adoptOnlyAttribute: tftypes.NewValue(tftypes.Bool, true), createTokenAttribute: str("wanted"),
		onCreateTimeoutAttribute: str(createTimeoutKeeps),
	})
	obj, ok := cfg.Type().(tftypes.Object)
	if !ok {
		t.Fatal("expected an object configuration")
	}
	run := &protocolRun{t: t, ps: server, typeName: ResourceName(clusterResourceSuffix), obj: obj, config: cfg}
	held, imported := importProtocolCluster(t, run, "test/test/c1")
	plan := run.plan(held, imported)
	if len(plan.replace) != 0 {
		t.Fatalf("the import would replace the cluster: %v", plan.replace)
	}
	// Terraform plans a tainted row once, as a create, in a plan of its own.
	run.ps, _ = adoptionPlanServer(t, true, api.handle)
	tainted, errs := run.replanTainted()
	if len(errs) != 0 {
		t.Fatalf("tainted replacement: %v", errs)
	}
	// Its delete goes by the mark that the plan left, and sends nothing.
	var private map[string][]byte
	if err := json.Unmarshal(tainted.private, &private); err != nil || string(private[adoptOnlyPlanKey.name]) != `"test/test/c1"` {
		t.Fatalf("the plan's private data is %s: %v", tainted.private, err)
	}
	null := &tfprotov6.DynamicValue{JSON: []byte("null")}
	checkAdoptionChange(t, server, run.typeName, run.dynamic(held), null, "Adopt-only cannot delete")

	// A different resource has no cluster-specific adoption setting.
	name := ResourceName(projectResourceSuffix)
	project := func(org string) *tfprotov6.DynamicValue {
		return listConfigValue(t, schemas.ResourceSchemas[name], map[string]any{
			"region": "test", nameOrganizationID: org, allowReplaceAttribute: true,
		})
	}
	checkAdoptionChange(t, server, name, project("original"), null, "Adopt-only cannot delete")
	checkAdoptionChange(t, server, name, null, project("new"), "Adopt-only cannot create or replace")
	checkAdoptionChange(t, server, name, project("original"), project("new"), "Adopt-only cannot create or replace")
}

func TestProviderAdoptionClusterCreateAndReplacement(t *testing.T) {
	t.Parallel()
	api := newClusterAPI(t)
	api.tags["c1"] = map[string]string{}
	server, schemas := adoptionPlanServer(t, true, api.handle)
	name := ResourceName(clusterResourceSuffix)
	cluster := func(id string) *tfprotov6.DynamicValue {
		return listConfigValue(t, schemas.ResourceSchemas[name], map[string]any{
			"id": id, "region": "test", "project": "test",
			"cluster_type":     "/v1/regions/test/compute/cluster-types/test",
			adoptOnlyAttribute: false, allowReplaceAttribute: true,
		})
	}
	const want = "Adopt-only cannot create or replace a resource"
	t.Run("create", func(t *testing.T) {
		checkAdoptionChange(t, server, name, &tfprotov6.DynamicValue{JSON: []byte("null")}, cluster("c2"), want)
	})
	t.Run("replacement", func(t *testing.T) {
		checkAdoptionChange(t, server, name, cluster("c1"), cluster("c2"), want)
	})
}
