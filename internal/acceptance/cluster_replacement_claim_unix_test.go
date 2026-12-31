//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestAccCluster_ReplacementKeepsClaimedCluster(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	for _, tainted := range []bool{true, false} {
		name := "acc-claimed-forced"
		if tainted {
			name = "acc-claimed-tainted"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newCLIRun(t)
			a.write(retagged(earlierToken).config(name))
			a.must("apply", "-auto-approve")
			a.destroyOnCleanup()
			path := clusterAPIPath(name)
			uid := fakeUID(t, path)
			b := importedElsewhere(t, name, laterToken)
			t.Cleanup(func() { b.must("destroy", "-auto-approve") })
			oldDigest := rowTokenDigest(t, a, clusterAddr)
			a.must("apply", "-refresh-only", "-auto-approve")
			if got := rowTokenDigest(t, a, clusterAddr); got == "" || got == oldDigest || got != rowTokenDigest(t, b, clusterAddr) {
				t.Fatalf("refreshed digest = %q, want the other deployment's digest", got)
			}
			args := []string{"plan", "-out=replace.tfplan"}
			if tainted {
				a.must("taint", clusterAddr)
			} else {
				args = append(args, "-replace="+clusterAddr)
			}
			mustSay(t, "the saved replacement plan", a.must(args...), "1 to add, 0 to change, 1 to destroy")
			a.leaves(path, 1, "another create token", "apply", "replace.tfplan")
			rows := a.rowsAt(clusterAddr)
			if len(rows) != 1 || rows[0].uid != uid || rows[0].tainted != tainted || rows[0].deposed {
				t.Fatalf("refused replacement saved %v, want the original row with taint %t", rows, tainted)
			}
			mustNotHoldToken(t, a, earlierToken)
			a.write(withoutTheCluster(name))
			a.must("state", "rm", clusterAddr)
			a.leaves(path, 0, "", "apply", "-auto-approve")
			requireToken(t, name, laterToken)
		})
	}
}

func TestAccCluster_ReplacementKeepsWorkingAfterRunnerLoss(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it kills a run")
	const name = "acc-killed-then-tainted"
	c := killedAtToken(t, name, retagged(laterToken))
	c.destroyOnCleanup()
	c.must("taint", clusterAddr)
	c.step("plan the replacement after the killed run", 0, "1 to add, 0 to change, 1 to destroy", "plan", "-refresh=false", "-out=replace.tfplan")
	c.replacesOnce(clusterAddr, clusterAPIPath(name), "apply", "replace.tfplan")
}

func TestAccCluster_CreateBeforeDestroyAfterRunnerLoss(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it kills a run at the token write")
	for _, tc := range []struct {
		name, settings, refresh string
		taint                   bool
	}{
		{"refreshed-taint", "", "-refresh=true", true},
		{"taint-without-refresh", "", "-refresh=false", true},
		{"allowed-without-refresh", "  allow_replace = true\n", "-refresh=false", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := "acc-killed-before-replace-" + tc.name
			c := killedAtToken(t, name, retagged(laterToken))
			c.destroyOnCleanup()
			if tc.taint {
				c.must("taint", clusterAddr)
			}
			replaceClusterBeforeDestroy(t, c, name, laterToken, tc.settings, tc.refresh)
		})
	}
}

func TestAccCluster_CreateBeforeDestroyAllowsClaimedReplacement(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	const name = "acc-deposed-claim-allowed"
	a := newCLIRun(t)
	a.write(inLast(retagged(earlierToken).config(name), replacesLast))
	a.must("apply", "-auto-approve")
	a.destroyOnCleanup()
	b := importedElsewhere(t, name, laterToken)
	b.destroyOnCleanup()
	replaceClusterBeforeDestroy(t, a, name, earlierToken, "  allow_replace = true\n", "-refresh=true")
}

func replaceClusterBeforeDestroy(t *testing.T, c *cliRun, name, token, settings, refresh string) {
	t.Helper()
	next := name + "-new"
	path := clusterAPIPath(name)
	deletes := countRequests(t, http.MethodDelete, path)
	config := strings.Replace(retagged(token).config(name), fmt.Sprintf("= %q", name), fmt.Sprintf("= %q", next), 1)
	c.write(inLast(config, replacesLast+settings))
	c.step("replace and delete the old cluster", 0, "1 added, 0 changed, 1 destroyed", "apply", "-auto-approve", refresh)
	deletes(1)
	awaitFakeGone(t, path)
	rows := c.rowsAt(clusterAddr)
	if len(rows) != 1 || rows[0].deposed || rows[0].uid != fakeUID(t, clusterAPIPath(next)) {
		t.Fatalf("replacement saved %v, want only the new cluster", rows)
	}
	c.destroysCleanly(next)
}
