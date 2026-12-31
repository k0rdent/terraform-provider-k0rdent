//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestAccCluster_CreateBeforeDestroyKeepsClaimedCluster(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	const name = "acc-deposed-claimed"
	next := name + "-new"
	a := newCLIRun(t)
	config := inLast(retagged("").config(name), replacesLast)
	a.write(config)
	a.must("apply", "-auto-approve")
	a.destroyOnCleanup()
	path := clusterAPIPath(name)
	uid := fakeUID(t, path)
	a.write(strings.Replace(config, fmt.Sprintf("= %q", name), fmt.Sprintf("= %q", next), 1))
	mustSay(t, "the saved plan", saveTokenReplacement(t, a, ""), "create replacement and then destroy")
	b := importedElsewhere(t, name, laterToken)
	b.destroyOnCleanup()
	unsent := a.sendsOnly([]string{http.MethodPost + " " + strings.TrimSuffix(path, "/"+name)}, path)
	out, code := a.runCode("apply", "replace.tfplan")
	unsent("the refused deposed delete")
	if code != 1 {
		t.Fatalf("saved apply exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "the refusal", out, "Cannot replace the cluster", "another create token",
		"terraform state rm '<address>'", "terraform import '<address>'")
	requireToken(t, name, laterToken)
	rows := a.rowsAt(clusterAddr)
	if len(rows) != 2 || !rows[1].deposed || rows[1].uid != uid || rows[0].deposed || rows[0].uid != fakeUID(t, clusterAPIPath(next)) {
		t.Fatalf("refused replacement saved %v, want the replacement and the original deposed row", rows)
	}
	a.must("state", "rm", clusterAddr)
	a.must("import", clusterAddr, next)
	a.leaves(path, 0, "", "apply", "-auto-approve")
}
