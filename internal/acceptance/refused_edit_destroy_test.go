package acceptance

import (
	"fmt"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

// refusedEdit is an in-place change that the apply has to refuse, next to one
// that it could send by itself.
type refusedEdit struct {
	name, kind, before, after, summary string
	// replaceable is set for an edit that a new cluster can start with.
	replaceable bool
}

func editedObject(kind, name, ref, pools, more string) string {
	return fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = %q
  node_pool    = { %s }
  %s
}
`, kind, name, ref, pools, more)
}

func refusedEdits() []refusedEdit {
	const renamed = `display_name = "renamed"`
	one, two := boundsVersion("gpu-poolgrow", "eeeeeeee", 1), boundsVersion("gpu-poolgrow", "eeeeeeee", 2)
	var edits []refusedEdit
	for _, kind := range []struct{ resource, short, count, absent string }{
		{clusterType, "cluster", "node_count", "Node pool is absent from the ClusterType"},
		{instanceGroupType, "group", "size", `Instance group "acc-refused-group-absent" has no pool "gpu2"`},
	} {
		workers := func(n int) string { return fmt.Sprintf("workers = { %s = %d }", kind.count, n) }
		name := "acc-refused-" + kind.short
		edits = append(edits,
			refusedEdit{name + "-count", kind.resource,
				editedObject(kind.resource, name+"-count", one, workers(2), ""),
				editedObject(kind.resource, name+"-count", one, workers(20), renamed), poolBoundsSummary, false},
			refusedEdit{name + "-absent", kind.resource,
				editedObject(kind.resource, name+"-absent", one, workers(2), ""),
				editedObject(kind.resource, name+"-absent", one, workers(3)+", gpu2 = { "+kind.count+" = 1 }", renamed), kind.absent, false},
		)
	}
	cluster := func(name, ref, pools, more string) string {
		return editedObject(clusterType, name, ref, pools, more)
	}
	const workers = "workers = { node_count = 2 }"
	return append(edits,
		// A smaller instance group is a replacement, so only a cluster has this one.
		refusedEdit{"acc-refused-under", clusterType,
			cluster("acc-refused-under", one, workers, ""),
			cluster("acc-refused-under", one, "workers = { node_count = 0 }", renamed), poolBoundsSummary, false},
		refusedEdit{"acc-refused-ceiling", clusterType,
			cluster("acc-refused-ceiling", one, workers, "storage_ceiling_gib = 500"),
			cluster("acc-refused-ceiling", one, "workers = { node_count = 3 }", renamed+"\n  storage_ceiling_gib = 400"),
			"The storage ceiling can't be lowered", true},
		refusedEdit{"acc-refused-upgrade", clusterType,
			cluster("acc-refused-upgrade", one, workers, ""),
			cluster("acc-refused-upgrade", two, "workers = { node_count = 20 }", renamed), poolBoundsSummary, false},
		refusedEdit{"acc-refused-new-pool", clusterType,
			cluster("acc-refused-new-pool", one, workers, ""),
			cluster("acc-refused-new-pool", two, workers+`, system = { node_count = 1, labels = { role = "system" } }`, renamed),
			"Labels and taints can't be set on a pool the upgrade adds", true},
		refusedEdit{"acc-refused-role", clusterType,
			cluster("acc-refused-role", clusterTypeRef, `"`+accWorkerPool+`" = { node_count = 1 }`, ""),
			cluster("acc-refused-role", clusterTypeRef, `"`+accWorkerPool+`" = { node_count = 2 }, "control-plane" = { node_count = 1, labels = { role = "system" } }`, renamed),
			"Labels and taints need a worker pool", false},
		refusedEdit{"acc-refused-label", clusterType,
			cluster("acc-refused-label", one, workers, ""),
			cluster("acc-refused-label", one, `workers = { node_count = 3, labels = { "kubernetes.io/role" = "x" } }`, renamed), "Invalid node label key", false},
		refusedEdit{"acc-refused-taint", clusterType,
			cluster("acc-refused-taint", one, workers, ""),
			cluster("acc-refused-taint", one, `workers = { node_count = 3, taints = [{ key = "node.kubernetes.io/not-ready", effect = "NoSchedule" }] }`, renamed), "Invalid node taint key", false},
	)
}

func (e refusedEdit) object() string {
	collection := "clusters"
	if e.kind == instanceGroupType {
		collection = "instance-groups"
	}
	return poolComputeCollection(collection) + "/" + e.name
}

// `terraform destroy` plans the configuration first. An edit that the apply
// refuses must not stop it, and the apply must send no part of that edit.
func TestAccCompute_RefusedEditLeavesDestroyWorking(t *testing.T) {
	fakeOnly(t, countsServed)
	t.Parallel()
	for _, e := range refusedEdits() {
		t.Run(e.name, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			c.addEnv(testmatrix.RecordEnv, "")
			c.write(e.before)
			c.must("apply", "-auto-approve")
			destroyed := false
			t.Cleanup(func() {
				if !destroyed {
					c.write(e.before)
					c.must("destroy", "-auto-approve")
				}
			})

			c.write(e.after)
			out, code := c.runCode("plan", "-detailed-exitcode", "-out=edit.tfplan")
			if code != 2 {
				t.Fatalf("the plan exited %d, want 2:\n%s", code, out)
			}
			mustSay(t, "plan", out, "Warning: "+e.summary, "`terraform destroy` isn't affected")

			sentNothing := c.sendsNothingTo(e.object())
			for _, args := range [][]string{{"apply", "edit.tfplan"}, {"apply", "-auto-approve"}} {
				out, code = c.runCode(args...)
				if code != 1 {
					t.Errorf("%v exited %d, want 1:\n%s", args, code, out)
				}
				mustSay(t, strings.Join(args, " "), out, "Error: "+e.summary, "This apply sent nothing")
			}
			// A forced replacement would delete the object before the create fails.
			if e.replaceable {
				requirePoolPlanExit(t, c, 2, "-replace="+e.kind+".test")
			} else if out, code = c.runCode("apply", "-auto-approve", "-replace="+e.kind+".test"); code != 1 {
				t.Errorf("a forced replacement exited %d, want 1:\n%s", code, out)
			}
			sentNothing("the refused edit")

			requirePoolPlanExit(t, c, 2, "-destroy")
			c.must("destroy", "-auto-approve")
			destroyed = true
			requireNoManagedState(t, c)
		})
	}
}
