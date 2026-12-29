package provider

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

// TestATakeoverPlanAsksForAMovedBlock covers a rename without `moved`. Under
// two provider aliases, only the plan text can stop the delete.
func TestATakeoverPlanAsksForAMovedBlock(t *testing.T) {
	live := createLookup{found: true, uid: "u1", token: "t", state: "ready"}
	for name, warn := range map[string]func(*diag.Diagnostics){
		"token":      foundObject{kind: nameNetwork, key: createKey{id: "one", token: "t", durableToken: true, hasTags: true}, live: live}.warn,
		"adopt_uid":  foundObject{kind: nameNetwork, key: createKey{id: "one", adoptUID: "u1", hasTags: true}, live: live}.warn,
		"derived ID": foundObject{kind: nameNetwork, key: createKey{id: "one", derived: true, durableToken: true}, live: createLookup{found: true, uid: "u1", state: "ready"}}.warn,
		"cluster":    existing{kind: nameCluster, id: "one", state: "ready"}.warnTokenMatch,
	} {
		var ds diag.Diagnostics
		warn(&ds)
		if ds.HasError() {
			t.Errorf("%s: a refusal would block a destroy: %s", name, diagText(ds))
		}
		containsAll(t, name, diagText(ds), "at another address, don't apply it", "Add a `moved` block", "Between two provider aliases")
	}
}
