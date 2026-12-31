package provider

import (
	"strings"
	"testing"
)

func TestInstanceGroupPlanWarnsAboutMissingPoolEvenWhenReplacementIsAllowed(t *testing.T) {
	const family = "group-missing-pool"
	var initial scalePoint
	initial.Scenario.Kind = "group"
	initial.Scenario.CPU = 1
	initial.Scenario.Exists = false
	replay := newScaleReplay(t, startLifecycleFake(t), scaleCase{
		Name: family, Family: family, Trace: []scalePoint{initial},
	})
	replay.seed(t)

	run := replay.groupRun(t, 1, 1)
	prior, private := run.read(replay.current.state, replay.current.private)
	plan, errs := run.tryPlan(prior, private)
	const want = `has no pool "missing-gpu-workers"`
	if len(errs) != 0 || len(plan.replace) != 0 || !strings.Contains(strings.Join(plan.warnings, "\n"), want) {
		t.Fatalf("plan errors %q, warnings %q, replaces %v, want only a warning containing %q", errs, plan.warnings, plan.replace, want)
	}
}
