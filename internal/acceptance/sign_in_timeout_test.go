package acceptance

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestAccSignInTimeout_SavedPoolPlanSurvivesOutage(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds back the answers of the token address")
	c := newCLIRun(t)
	s := newSignIn(t, c)
	c.destroyOnCleanup()
	t.Cleanup(func() { s.silent.Store(0) })
	config := poolMetadataConfig("acc-sign-in-outage", "acceptance", map[string]string{"gpu-workers": "node_count = 1"})
	c.write(strings.Replace(config, mixedTypeRef, clusterTypeV2, 1))
	saved := filepath.Join(c.dir, "saved.tfplan")
	c.must("plan", "-out="+saved)
	checkSavedPoolLabel(t, c, saved)

	// Let the first mint exhaust seven attempts and the second succeed on its last.
	before := s.asked.Load()
	s.silent.Store(13)
	start := time.Now()
	c.must("apply", saved)
	t.Logf("saved plan applied in %s after 13 unanswered token requests", time.Since(start))
	if got := s.asked.Load() - before; got != 14 {
		t.Errorf("apply made %d token requests, want 14", got)
	}
	c.must("plan", "-detailed-exitcode")
}

func checkSavedPoolLabel(t *testing.T, c *cliRun, saved string) {
	t.Helper()
	plan := parsePlan(t, c.must("show", "-json", saved))
	if len(plan.ResourceChanges) != 1 || plan.ResourceChanges[0].Address != clusterAddr {
		t.Fatalf("the plan must create one cluster, got %v", plan.ResourceChanges)
	}
	after := resumePlanObject(t, plan.ResourceChanges[0].Change.After)
	pools := resumePlanObject(t, after["node_pool"])
	workers := resumePlanObject(t, pools["gpu-workers"])
	labels := resumePlanObject(t, workers["labels"])
	if got := labels["accelerator"]; got != "gpu" {
		t.Fatalf("the saved plan has accelerator label %v, want gpu from the catalog", got)
	}
}

func TestAccSignInTimeout_StandalonePlanBoundsSilentEndpoint(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it holds back the answers of the token address")
	if runtime.GOOS != "linux" {
		skipTest(t, "the provider identifies a standalone plan on Linux")
	}
	c := newCLIRun(t)
	s := newSignIn(t, c)
	c.write(silentSignInConfig("acc-bounded-sign-in", true))
	s.silent.Store(1 << 20)
	start := time.Now()
	out := c.must("plan")
	elapsed := time.Since(start)
	t.Logf("silent standalone plan took %s and sent %d token requests", elapsed, s.asked.Load())
	if elapsed > 7*time.Minute {
		t.Errorf("silent plan took %s, want at most six minutes plus CLI startup time", elapsed)
	}
	mustSay(t, "the silent plan", out, uncheckedPlan, "2 to add, 0 to change, 0 to destroy")
	requireNoManagedState(t, c)
}
