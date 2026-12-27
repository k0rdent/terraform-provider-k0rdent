package provider

import (
	"strings"
	"testing"
)

func TestInstanceGroupPlanRejectsMissingPoolEvenWhenReplacementIsAllowed(t *testing.T) {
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
	_, errs := run.tryPlan(prior, private)
	const want = `has no pool "missing-gpu-workers"`
	if len(errs) != 1 || !strings.Contains(errs[0], want) {
		t.Fatalf("plan returned %v, want one error containing %q", errs, want)
	}
}
