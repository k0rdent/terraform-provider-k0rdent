package acceptance

import (
	"fmt"
	"net/http"
)

func traceBusyCancel(tr *lifecycleTrace) {
	name := "lc-" + tr.name
	tr.t.Cleanup(func() { cancelAndRemoveFromFake(tr.t, name) })
	// Leave enough of the create timeout for the kept row's VPC read.
	tr.config("keep a creating cluster, then cancel by execution on destroy",
		importedFailed(name, neverSettles, keepCreate+"  timeouts { create = \"5s\" }\n"))
	tr.setEdit(delayKeptClusterVPC)
	tr.expect(0, "apply", "-auto-approve")
	tr.setEdit(nil)
	tr.expect(0, "destroy", "-auto-approve")
}

func traceStoppedDestroy(tr *lifecycleTrace) {
	name := "lc-" + tr.name
	path := clusterAPIPath(name)
	tr.t.Cleanup(func() { cancelAndRemoveFromFake(tr.t, name) })
	tr.config("delete budget expires while the cluster is deleting",
		slowObject(clusterType, name, deletesSlowly, `delete = "1s"`))
	tr.expect(0, "apply", "-auto-approve")
	tr.expect(1, "destroy", "-auto-approve")
	tr.config("store a longer delete budget", slowObject(clusterType, name, deletesSlowly, `delete = "2m"`))
	tr.expect(0, "apply", "-auto-approve")
	tr.expect(0, "destroy", "-auto-approve")
	if status, _, err := readFakeStore(path); err != nil || status != http.StatusNotFound {
		tr.t.Errorf("the cluster remained after the retry: status %d, %v", status, err)
	}
}

func traceReleasedVPC(tr *lifecycleTrace) {
	name := "lc-" + tr.name
	tr.t.Cleanup(func() { cancelAndRemoveFromFake(tr.t, name) })
	owner := func(budget string) string { return slowObject(clusterType, name, deletesSlowly, "delete = "+budget) }
	ownedRead := fmt.Sprintf(`
data %q "owned" {
  id = %s.test.vpc
}
`, vpcType, clusterType)
	tr.config("owner with a dependent VPC read", owner(`"1s"`)+ownedRead)
	tr.expect(0, "apply", "-auto-approve", "-parallelism=1")
	tr.expect(1, "destroy", "-auto-approve", "-parallelism=1")
	dropFakeVPC(tr.t, name)
	tr.note("remove the released VPC while the owner still reads deleting")

	tr.config("plan against the released VPC, then attempt a new binding", owner(`"1s"`)+fmt.Sprintf(`
resource %q "binding" {
  vpc             = %s.test.vpc
  security_groups = []
}
`, vpcBindingType, clusterType))
	tr.expect(0, "plan", "-parallelism=1", "-out=missing.tfplan")
	tr.expect(1, "apply", "-parallelism=1", "missing.tfplan")

	tr.config("look for the same VPC ID in a different project", owner(`"1s"`)+ownedRead+fmt.Sprintf(`
data %q "other_scope" {
  id         = %q
  project    = "example"
  depends_on = [data.%s.owned]
}
`, vpcType, "vpc-"+name, vpcType))
	tr.expect(1, "plan", "-parallelism=1")

	tr.config("store a longer delete budget on the owner", owner(`"2m"`))
	tr.expect(0, "apply", "-auto-approve", "-parallelism=1")
	tr.config("retry destroy with the dependent read", owner(`"2m"`)+ownedRead)
	tr.expect(0, "destroy", "-auto-approve", "-parallelism=1")
}

func traceMissingVPC(tr *lifecycleTrace) {
	tr.config("ordinary lookup for a missing VPC", fmt.Sprintf(`
data %q "missing" {
  id = "lc-ordinary-missing"
}
`, vpcType))
	tr.expect(1, "plan", "-out=missing.tfplan")
}
