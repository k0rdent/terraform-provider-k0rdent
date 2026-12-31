package acceptance

import (
	"fmt"
	"slices"
	"testing"
)

func TestAccInstanceGroup_ReleaseWithLateClusterType(t *testing.T) {
	t.Parallel()
	for _, same := range []bool{false, true} {
		t.Run(fmt.Sprintf("same binding %t", same), func(t *testing.T) {
			t.Parallel()
			r, workers := newReleaseRun(t, fmt.Sprintf("acc-release-late-type-%t", same))
			r.deprovision(workers[1])
			uid := r.heldUID(instanceGroupAddr)
			ref := clusterTypeRef
			if !same {
				ref += "/versions/22222222-2222-2222-2222-222222222222"
			}
			r.write(fmt.Sprintf(`
resource "terraform_data" "binding" { input = %q }

resource %q "test" {
  id                = %q
  cluster_type      = terraform_data.binding.output
  allow_replace     = true
  node_pool         = { %q = { size = 2 } }
  release_instances = { %q = [%q] }
}
`, ref, instanceGroupType, r.name, accWorkerPool, accWorkerPool, workers[1]))
			r.must("plan", "-destroy")
			plan := r.must("plan", "-out=release.tfplan")
			mustSay(t, "release plan", plan, "will be updated in-place", "Instance group will release named hosts")
			if same {
				r.must("apply", "release.tfplan")
				r.settled(1, workers[0], workers[2])
				return
			}
			nothing := r.sendsNothingTo(r.path)
			out, code := r.runCode("apply", "release.tfplan")
			if code != 1 {
				t.Errorf("saved apply exited %d, want 1:\n%s", code, out)
			}
			// The CLI rejects the change of action during its final plan. The
			// provider never receives the apply for the instance group.
			mustSay(t, "apply", out, "Error: Provider produced inconsistent final plan",
				"changed the planned action from Update to DeleteThenCreate")
			nothing("the refused release")
			r.requireRow(instanceGroupAddr, uid, "after the refused release")
			if got := r.workers(); !slices.Equal(got, workers) {
				t.Fatalf("workers after refusal: %v, want %v", got, workers)
			}
			r.replacesOnce(instanceGroupAddr, r.path, "apply", "-auto-approve")
			r.must("destroy", "-auto-approve")
			t.Log("the fresh apply replaced the group once, and destroy finished")
		})
	}
}
