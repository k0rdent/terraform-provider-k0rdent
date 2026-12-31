//go:build unix

package acceptance

import (
	"net/http"
	"strings"
	"testing"
)

func TestAccCluster_LegacyReplacementKeepsClaimAfterRefresh(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	for _, tc := range []struct {
		name, flag string
		noRefresh  bool
	}{
		{"acc-legacy-claimed-taint", "", false},
		{"acc-legacy-claimed-force", "-replace=" + clusterAddr, false},
		{"acc-legacy-claimed-norefresh", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newCLIRun(t)
			a.write(retagged("").config(tc.name))
			a.must("apply", "-auto-approve")
			a.destroyOnCleanup()
			path := clusterAPIPath(tc.name)
			uid := fakeUID(t, path)
			firstReleaseToken(t, path)
			firstReleaseRow(t, a, clusterAddr)
			if tc.noRefresh {
				config := retagged("")
				config.display = "upgraded"
				a.write(config.config(tc.name))
				a.must("apply", "-refresh=false", "-auto-approve")
			} else {
				a.must("apply", "-refresh-only", "-auto-approve")
			}
			first := rowTokenDigest(t, a, clusterAddr)
			token := strings.Repeat("ab", 16)
			b := importedElsewhere(t, tc.name, token)
			b.destroyOnCleanup()
			a.must("apply", "-refresh-only", "-auto-approve")
			if got := rowTokenDigest(t, a, clusterAddr); (!tc.noRefresh && first == "") || got == first || got != rowTokenDigest(t, b, clusterAddr) {
				t.Fatalf("observed digest went from %q to %q, want the other deployment's digest", first, got)
			}
			saveTokenReplacement(t, a, tc.flag)
			a.leaves(path, 1, "another create token", "apply", "replace.tfplan")
			requireToken(t, tc.name, token)
			rows := a.rowsAt(clusterAddr)
			if len(rows) != 1 || rows[0].uid != uid || rows[0].tainted != (tc.flag == "") || rows[0].deposed {
				t.Fatalf("refusal saved %v, want the original row", rows)
			}
			a.write(withoutTheCluster(tc.name))
			a.must("state", "rm", clusterAddr)
			a.leaves(path, 0, "", "apply", "-auto-approve")
			deletes := countRequests(t, http.MethodDelete, path)
			b.must("destroy", "-auto-approve")
			deletes(1)
		})
	}
}

func TestAccCluster_TaintedReplacementWithRemovedTokenHasNoUnconfirmedTokenWarning(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	const name = "acc-replace-removed-token"
	a := newCLIRun(t)
	a.write(retagged(earlierToken).config(name))
	a.must("apply", "-auto-approve")
	a.destroyOnCleanup()
	a.write(retagged("").config(name))
	plan := saveTokenReplacement(t, a, "")
	a.replacesOnce(clusterAddr, clusterAPIPath(name), "apply", "replace.tfplan")
	mustNotSay(t, "the successful replacement plan", plan, "The cluster carries a create token this plan cannot confirm")
}
