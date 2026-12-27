package provider

import (
	"errors"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/createrun"
)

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
