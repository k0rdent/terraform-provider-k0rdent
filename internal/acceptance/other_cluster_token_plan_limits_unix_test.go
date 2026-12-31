//go:build unix

package acceptance

import "testing"

func TestAccCreateToken_OtherStatesTokenPlanLimits(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it changes the live token and counts reads")
	const name = "other-token-plan-limits"
	path := clusterAPIPath(name)
	c := newCLIRun(t)
	t.Cleanup(func() { removeFromFake(t, name) })
	c.write(importedFailed(name, "Token plan fixture", tokenLine(earlierToken)+"  allow_replace = true\n"))
	c.must("apply", "-auto-approve")
	setToken(t, path, laterToken)

	before, err := fakeServed("GET", path)
	if err != nil {
		t.Fatal(err)
	}
	if warnsOfAnotherToken(t, c, name, "-destroy", "-refresh=false") {
		t.Fatal("the plan reported a token change it didn't read")
	}
	after, err := fakeServed("GET", path)
	if err != nil || after != before {
		t.Fatalf("destroy plan without refresh read the cluster: %d -> %d, %v", before, after, err)
	}
	if !warnsOfAnotherToken(t, c, name, "-destroy") {
		t.Fatal("the refreshed destroy plan missed the other token")
	}
	checkForcedTokenReplacement(t, c)
}

func checkForcedTokenReplacement(t *testing.T, c *cliRun) {
	t.Helper()
	c.must("apply", "-refresh-only", "-auto-approve")
	forced := c.must("plan", "-replace="+clusterAddr)
	mustSay(t, "forced replacement", forced, clusterAddr+" will be replaced")
	mustNotSay(t, "forced replacement", forced, carriesAnotherToken)
	c.must("taint", clusterAddr)
	tainted := c.must("plan")
	mustSay(t, "tainted replacement", tainted, taintedReplaced(t))
	mustNotSay(t, "tainted replacement", tainted, carriesAnotherToken)
	c.must("untaint", clusterAddr)
	t.Log("Refreshed destroy plan warns. The plan without refresh sends zero cluster GETs. The replacement plans after -replace and taint show deletion with no other-token warning.")
}
