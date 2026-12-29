package acceptance

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"
)

const changedPlanFixture = "K0RDENT_TEST_CHANGED_PLAN"

// TestPipelineThrottledApplyMakesItsPlanAgain checks that the test reruns the
// original plan command after a throttled apply and compares the new plan with
// the saved one. Only tests that need a stale plan should reuse it.
func TestPipelineThrottledApplyMakesItsPlanAgain(t *testing.T) {
	p, calls := savedPlanRetryStub(t)
	t.Setenv("PIPELINE_RETRY_CALLS", calls)
	sent := func(run func()) []string {
		t.Helper()
		if err := os.WriteFile(calls, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		run()
		raw, err := os.ReadFile(calls)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Fields(string(raw))
	}
	got := sent(func() { p.plan("saved", 0, "-destroy"); p.apply("saved") })
	if want := []string{"plan", "show", "apply", "show", "plan", "show", "apply"}; !slices.Equal(got, want) {
		t.Errorf("a throttled apply ran %v, want %v", got, want)
	}
	if made := p.savedPlans[p.dir+"/saved.tfplan"].args; !slices.Contains(made, "-destroy") {
		t.Errorf("the plan is made again with %v, want -destroy kept", made)
	}
	got = sent(func() { p.plan("old", 0); p.applyOld("old") })
	if want := []string{"plan", "show", "apply", "apply"}; !slices.Equal(got, want) {
		t.Errorf("a throttled apply of an old plan ran %v, want %v", got, want)
	}
	if os.Getenv(changedPlanFixture) == "" {
		out := failedChild(t, t.Name(), changedPlanFixture+"=1", "PIPELINE_RETRY_CHANGED=1")
		mustSay(t, "a changed plan", out, "isn't the one that was checked", "want [no-op]")
		return
	}
}

func TestPipelineSamePlan(t *testing.T) {
	t.Parallel()
	const first = `{"address":"k0rdent_kubernetes_cluster.test","mode":"managed","type":"k0rdent_kubernetes_cluster","change":{"actions":["update"],
		"before":{"uid":"one","state":"creating","cluster_type":"a"},"after":{"uid":"one","state":"creating","cluster_type":"b"},"after_unknown":{"version":true}}}`
	plan := func(rows ...string) *tfjson.Plan {
		var made tfjson.Plan
		raw := `{"format_version":"1.2","terraform_version":"1.5.0","resource_changes":[` + strings.Join(rows, ",") + `]}`
		if err := json.Unmarshal([]byte(raw), &made); err != nil {
			t.Fatal(err)
		}
		return &made
	}
	for name, tc := range map[string]struct {
		change map[string]string
		want   string
	}{
		"the same":                       {},
		"the platform moved on":          {map[string]string{`"state":"creating"`: `"state":"active"`}, ""},
		"another action":                 {map[string]string{`["update"]`: `["delete"]`}, "want [update]"},
		"another address":                {map[string]string{`cluster.test`: `cluster.other`}, "cluster.other"},
		"another cluster":                {map[string]string{`"uid":"one"`: `"uid":"two"`}, "has UID two, want one"},
		"another configured value":       {map[string]string{`"cluster_type":"b"`: `"cluster_type":"c"`}, "plans another cluster_type"},
		"a value that's unknown now":     {map[string]string{`{"version":true}`: `{"version":true,"name":true}`}, "plans another name"},
		"a value that's no more unknown": {map[string]string{`{"version":true}`: `{}`}, "plans another version"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			second := first
			for _, old := range slices.Sorted(maps.Keys(tc.change)) {
				second = strings.ReplaceAll(second, old, tc.change[old])
			}
			err := samePlan(plan(first), plan(second))
			if (err != nil) != (tc.want != "") || err != nil && !strings.Contains(err.Error(), tc.want) {
				t.Errorf("comparing returned %v, want %q", err, tc.want)
			}
		})
	}
	if err := samePlan(plan(first), plan()); err == nil {
		t.Error("a plan without the change passed as the same")
	}
}
