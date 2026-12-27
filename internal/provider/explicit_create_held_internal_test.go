package provider

import (
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/createrun"
)

// Terraform plans a replacement twice and doesn't say so. The private data it
// passes the second time is all that tells it from a second address. A row
// without a recorded UID passes none that helps, so it isn't counted.
func TestExplicitIDPlansTellAReplacementFromASecondAddress(t *testing.T) {
	t.Parallel()
	token := map[string]tftypes.Value{createTokenAttribute: str("one-object")}
	platform := hardwarePlatform(t, "cluster")
	platform.createState = settledState
	start := func() *protocolRun {
		k := pendingKinds()["cluster"]
		set := k.plan(t, k.build(&Meta{}))
		maps.Copy(set, token)
		p := &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}
		p.derivedIDs.run = func() (*createrun.Run, error) { return nil, errors.New("cannot open") }
		return newProtocolRunWithProvider(t, platform.serve().URL, clusterResourceSuffix, set, map[string]string{"create": "1s"}, p)
	}
	first := start()
	null := tftypes.NewValue(first.obj, nil)
	made := first.apply(t.Context(), null, first.plan(null, nil))
	if errs := diagnosticErrors(made.diags); len(errs) != 0 {
		t.Fatal(errs)
	}
	for _, tc := range []struct {
		name    string
		private []byte
		refused bool // a create planned without private data
	}{
		{"recorded UID", made.private, true},
		{"no recorded UID", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := start()
			kept, errs := run.tryPlan(made.state, tc.private)
			if len(errs) != 0 {
				t.Fatalf("the kept row was refused: %v", errs)
			}
			if tc.refused {
				if _, errs = run.tryPlan(null, kept.private); len(errs) != 0 {
					t.Errorf("the row's own replacement was refused: %v", errs)
				}
			}
			_, errs = run.tryPlan(null, nil)
			if got := strings.Contains(strings.Join(errs, "\n"), "Two addresses use the same ID"); got != tc.refused {
				t.Errorf("a create beside the row was refused: %t, want %t: %v", got, tc.refused, errs)
			}
		})
	}
}

// A machine that can't open the shared store can still create a cluster. Its
// provider then refuses only its own second create of an ID.
func TestExplicitCreateNeedsNoSharedStore(t *testing.T) {
	t.Parallel()
	meta := aliasMeta(t, func() (*createrun.Run, error) { return nil, errors.New("cannot open") })
	scope := scopedCreateTarget{meta: meta, target: clusterTarget{region: "test", project: "test"}, resourceType: clusterResourceSuffix}
	key := createKey{id: "c1", token: "token", durableToken: true}
	create := func() (func(), bool, diag.Diagnostics) {
		resp := &resource.CreateResponse{}
		settle, ok := reserveExplicitCreate(t.Context(), scope, key, resp)
		return settle, ok, resp.Diagnostics
	}
	settle, ok, ds := create()
	if !ok || len(ds) != 0 {
		t.Fatalf("the first create was refused: %v", ds)
	}
	if _, again, ds := create(); again || !strings.Contains(diagText(ds), "No create request was sent") {
		t.Errorf("a second create of the ID went ahead: %v", ds)
	}
	settle() // Without a state row the ID is free again.
	if _, ok, ds := create(); !ok {
		t.Errorf("the ID stayed reserved after a create that left no row: %v", ds)
	}
}
