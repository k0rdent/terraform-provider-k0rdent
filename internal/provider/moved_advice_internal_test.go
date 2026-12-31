package provider

import (
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
)

// TestATakeoverPlanAsksForAMovedBlock covers a rename without `moved`. Under
// two provider aliases, only the plan text can stop the delete. The text gives
// the command that edits the state only if this address has a row for another
// object. Otherwise it names the guide.
func TestATakeoverPlanAsksForAMovedBlock(t *testing.T) {
	const stateRM = "terraform state rm"
	live := createLookup{found: true, uid: "u1", token: "t", state: "ready"}
	for from, occupied := range map[string]bool{"": false, "u1": false, "u2": true} {
		row := createdFrom{uid: from}
		for name, warn := range map[string]func(*diag.Diagnostics){
			"token":      foundObject{kind: nameNetwork, key: createKey{id: "one", token: "t", durableToken: true, hasTags: true, from: row}, live: live}.warn,
			"adopt_uid":  foundObject{kind: nameNetwork, key: createKey{id: "one", adoptUID: "u1", hasTags: true, from: row}, live: live}.warn,
			"undecided":  foundObject{kind: nameNetwork, key: createKey{id: "one", hasTags: true, from: row}, live: live}.warnUndecided,
			"derived ID": foundObject{kind: nameNetwork, key: createKey{id: "one", derived: true, durableToken: true, from: row}, live: createLookup{found: true, uid: "u1", state: "ready"}}.warn,
			"cluster":    existing{kind: nameCluster, id: "one", state: "ready", key: createKey{from: row}, live: live}.warnTokenMatch,
		} {
			t.Run(name+"/from="+from, func(t *testing.T) {
				var ds diag.Diagnostics
				warn(&ds)
				text := diagText(ds)
				if ds.HasError() {
					t.Errorf("a refusal would block a destroy: %s", text)
				}
				containsAll(t, name, text, "at another address, also under another provider alias, don't apply it", "The apply can delete the ",
					"If another address keeps the", "can delete it without another warning")
				if strings.Contains(text, stateRM) != occupied {
					t.Errorf("gives %q = %t, want %t:\n%s", stateRM, !occupied, occupied, text)
				}
				if !occupied {
					containsAll(t, name, text, "Add a `moved` block", "if the next plan still destroys or replaces it", `The section "Two addresses for one object" of the guide "Known limitations"`)
				}
			})
		}
	}
}
