//go:build unix

package acceptance

import (
	"fmt"
	"strings"
	"testing"
)

func TestAccCluster_TokenlessReplacementKeepsClaimedCluster(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	for _, tc := range []struct{ name, flag, token string }{
		{"acc-tokenless-taint", "", laterToken},
		{"acc-tokenless-force", "-replace=" + clusterAddr, strings.Repeat("ca", 16)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := newCLIRun(t)
			a.write(retagged("").config(tc.name))
			a.must("apply", "-auto-approve")
			a.destroyOnCleanup()
			path := clusterAPIPath(tc.name)
			uid := fakeUID(t, path)
			b := importedElsewhere(t, tc.name, tc.token)
			b.destroyOnCleanup()
			old := rowTokenDigest(t, a, clusterAddr)
			a.must("apply", "-refresh-only", "-auto-approve")
			if got := rowTokenDigest(t, a, clusterAddr); got == old || got != rowTokenDigest(t, b, clusterAddr) {
				t.Fatalf("the refresh did not record the other deployment's tag digest: %q", got)
			}
			mustSay(t, "the refreshed row", a.must("state", "show", clusterAddr), fmt.Sprintf("owned_create_token_digest = %q", old))
			plan := saveTokenReplacement(t, a, tc.flag, "-refresh=false")
			if tc.flag == "" {
				mustNotSay(t, "the tainted plan", plan, "The cluster carries a create token this plan cannot confirm")
			}
			a.leaves(path, 1, "another create token", "apply", "replace.tfplan")
			rows := a.rowsAt(clusterAddr)
			if len(rows) != 1 || rows[0].uid != uid || rows[0].tainted != (tc.flag == "") {
				t.Fatalf("refusal saved %v, want the original row", rows)
			}
			a.write(withoutTheCluster(tc.name))
			a.must("state", "rm", clusterAddr)
			a.leaves(path, 0, "", "apply", "-auto-approve")
		})
	}
}

func TestAccCluster_ReplacementCanChangeItsOwnToken(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	for _, tc := range []struct {
		name, flag string
		legacy     bool
	}{
		{"acc-replace-legacy-taint", "", true},
		{"acc-replace-legacy-force", "-replace=" + clusterAddr, true},
		{"acc-replace-rotate-token", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			c.write(retagged(earlierToken).config(tc.name))
			c.must("apply", "-auto-approve")
			c.destroyOnCleanup()
			path := clusterAPIPath(tc.name)
			if tc.legacy {
				firstReleaseToken(t, path)
				firstReleaseRow(t, c, clusterAddr)
			}
			c.write(retagged(laterToken).config(tc.name))
			if tc.legacy {
				saveTokenReplacement(t, c, tc.flag)
			} else {
				saveTokenReplacement(t, c, tc.flag, "-refresh=false")
			}
			c.replacesOnce(clusterAddr, path, "apply", "replace.tfplan")
			requireToken(t, tc.name, laterToken)
		})
	}
}

func TestAccCluster_LegacyReplacementRechecksTheTagSeenAtPlan(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	const name = "acc-replace-legacy-claimed"
	a := newCLIRun(t)
	a.write(retagged("").config(name))
	a.must("apply", "-auto-approve")
	a.destroyOnCleanup()
	path := clusterAPIPath(name)
	firstReleaseToken(t, path)
	firstReleaseRow(t, a, clusterAddr)
	a.must("apply", "-refresh-only", "-auto-approve")
	first := rowTokenDigest(t, a, clusterAddr)
	if first == "" {
		t.Fatal("the refreshed legacy row has no observed tag digest")
	}
	mustSay(t, "the refreshed legacy row", a.must("state", "show", clusterAddr), fmt.Sprintf("owned_create_token_digest = %q", first))
	saveTokenReplacement(t, a, "")
	b := importedElsewhere(t, name, strings.Repeat("ab", 16))
	b.destroyOnCleanup()
	a.leaves(path, 1, "another create token", "apply", "replace.tfplan")
	a.deletesOnce(path)
}

func TestAccCluster_ReplacementTokenRefusalNamesTheWayOut(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	const name = "acc-replace-token-confirm"
	c := newCLIRun(t)
	config := retagged(earlierToken).config(name)
	c.write(config)
	c.must("apply", "-auto-approve")
	c.destroyOnCleanup()
	path := clusterAPIPath(name)
	setToken(t, path, laterToken)
	saveTokenReplacement(t, c, "")
	unsent := c.sendsNothingTo(path)
	out, code := c.runCode("apply", "replace.tfplan")
	unsent("the refused replacement")
	if code != 1 {
		t.Fatalf("apply exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "the token refusal", out, "Cannot replace the cluster", "another create token", "allow_replace = true", "terraform apply", "terraform state rm '<address>'")
	mustNotSay(t, "the token refusal", out, "Could not read the cluster before deleting it")
	c.write(inLast(config, "  allow_replace = true\n"))
	c.replacesOnce(clusterAddr, path, "apply", "-auto-approve")
}

func saveTokenReplacement(t *testing.T, c *cliRun, flag string, options ...string) string {
	t.Helper()
	args := append([]string{"plan", "-out=replace.tfplan"}, options...)
	if flag == "" {
		c.must("taint", clusterAddr)
	} else {
		args = append(args, flag)
	}
	plan := c.must(args...)
	mustSay(t, "the replacement plan", plan, "1 to add, 0 to change, 1 to destroy")
	return plan
}
