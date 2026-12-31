//go:build unix

package acceptance

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestAccCluster_DeposedDeleteRetryKeepsClaimedCluster(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	const name = "acc-deposed-claim-retry"
	next := name + "-new"
	a := newCLIRun(t)
	config := inLast(retagged("").config(name), replacesLast)
	a.write(config)
	a.must("apply", "-auto-approve")
	a.destroyOnCleanup()
	a.write(strings.Replace(config, fmt.Sprintf("= %q", name), fmt.Sprintf("= %q", next), 1))
	mustSay(t, "the saved replacement plan", saveTokenReplacement(t, a, ""), "create replacement and then destroy")
	b := importedElsewhere(t, name, laterToken)
	b.destroyOnCleanup()
	a.step("apply the replacement plan", 1, "another create token", "apply", "replace.tfplan")

	path := clusterAPIPath(name)
	rows := a.rowsAt(clusterAddr)
	if len(rows) != 2 || !rows[1].deposed || rows[1].uid != fakeUID(t, path) {
		t.Fatalf("refused replacement saved %v, want the original cluster deposed", rows)
	}
	destroy := a.must("plan", "-destroy", "-refresh=false")
	mustSay(t, "the destroy plan", destroy, clusterAddr+" will be destroyed", "deposed object", "will be destroyed")
	a.leaves(path, 1, "another create token", "apply", "-auto-approve")
	plan := a.must("plan", "-refresh=false", "-out=retry.tfplan")
	for _, args := range [][]string{{"apply", "retry.tfplan"}, {"apply", "-auto-approve", "-refresh=false"}} {
		a.leaves(path, 1, "another create token", args...)
		if got := a.rowsAt(clusterAddr); !slices.Equal(got, rows) {
			t.Fatalf("%v saved %v, want both rows %v", args, got, rows)
		}
	}
	mustSay(t, "the retry plan", plan, "deposed object", "The cluster carries a create token this state didn't write", "terraform import '<address>'")
	a.write(inLast(strings.Replace(config, fmt.Sprintf("= %q", name), fmt.Sprintf("= %q", next), 1), "  allow_replace = true\n"))
	a.leaves(path, 1, "another create token", "apply", "-auto-approve")
	requireToken(t, name, laterToken)
	a.must("state", "rm", clusterAddr)
	a.must("import", clusterAddr, next)
	a.leaves(path, 0, "", "destroy", "-auto-approve")
}
