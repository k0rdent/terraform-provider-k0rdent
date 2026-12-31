//go:build unix

package acceptance

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestAccLostReplacement_AdviceKeepsTheObject puts the state back to what a
// killed run leaves if it dies after the platform took the replacement's create:
// the row still names the deleted object. Without a create token the next plan
// can't tell whose object has the ID, so it names the line that takes it over.
func TestAccLostReplacement_AdviceKeepsTheObject(t *testing.T) {
	fakeOnly(t, "it puts an older state back against the fake")
	t.Parallel()
	scope := generatedProjectPath + accProject
	pools := fmt.Sprintf("  cluster_type = %q\n  allow_replace = true\n", clusterTypeRef)
	for _, k := range []struct{ name, resource, collection, fields string }{
		{"network", networkType, scope + "/networking/networks", generatedNetworkFabric + "  allow_replace = true\n"},
		{"cluster", clusterType, clusterCollection, pools + fmt.Sprintf(
			"  node_pool = {\n    \"control-plane\" = { node_count = 1 }\n    %q = { node_count = 2 }\n  }\n", accWorkerPool)},
		{"instance-group", instanceGroupType, scope + "/compute/instance-groups",
			pools + fmt.Sprintf("  node_pool = {\n    %q = { size = 1 }\n  }\n", accWorkerPool)},
		{"file-store", fileStoreType, scope + "/storage/file-stores", "  share_type = \"general\"\n  capacity_gib = 512\n  allow_replace = true\n"},
	} {
		for _, destroy := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/destroy=%t", k.name, destroy), func(t *testing.T) {
				t.Parallel()
				c := newCLIRun(t)
				id := fmt.Sprintf("acc-lost-%s-%t", k.name, destroy)
				object, address := k.collection+"/"+id, k.resource+".it"
				block := func(label, id, extra string) string {
					return fmt.Sprintf("resource %q %q {\n  id = %q\n%s%s}\n", k.resource, label, id, extra, k.fields)
				}
				beside := block("beside", id+"-beside", "")
				writeAliased(c, block("it", id, ""), beside)
				c.must("apply", "-auto-approve")
				state := filepath.Join(c.dir, "terraform.tfstate")
				before, err := os.ReadFile(state)
				if err != nil {
					t.Fatal(err)
				}
				old := fakeUID(t, object)
				c.must("apply", "-auto-approve", "-replace="+address)
				uid := fakeUID(t, object)
				if uid == old {
					t.Fatalf("the replacement kept the UID %s", uid)
				}
				writeFile(t, state, string(before))
				untouched := c.sendsNothingTo(object + "-beside")

				if destroy {
					// The CLI doesn't print the refresh warnings of a destroy.
					mustSay(t, "destroy", c.must("destroy", "-auto-approve", "-target="+address), "No objects need to be destroyed")
					if live := fakeUID(t, object); live != uid {
						t.Errorf("the destroy left UID %s, want %s", live, uid)
					}
					writeFile(t, state, string(before))
				} else {
					c.must("apply", "-refresh-only", "-auto-approve", "-target="+address)
				}
				if plan := c.must("plan"); destroy {
					mustSay(t, "plan", plan, "is another", adoptLine(uid))
				} else {
					mustSay(t, "plan", plan, "1 to add, 0 to change, 0 to destroy", "put this line in the resource, and apply again", adoptLine(uid))
				}
				writeAliased(c, block("it", id, "  "+adoptLine(uid)+"\n"), beside)
				c.must("apply", "-auto-approve")
				c.must("plan", "-detailed-exitcode")
				writeAliased(c, block("it", id, ""), beside)
				c.must("apply", "-auto-approve")
				c.must("plan", "-detailed-exitcode")
				if live, held := fakeUID(t, object), c.heldUID(address); live != uid || held != uid {
					t.Errorf("the platform has UID %s and state %s, want %s", live, held, uid)
				}
				untouched("the takeover")
				c.must("destroy", "-auto-approve")
				requireNoManagedState(t, c)
			})
		}
	}
}
