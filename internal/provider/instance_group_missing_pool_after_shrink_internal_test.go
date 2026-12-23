package provider

import (
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestInstanceGroupPlanRejectsMissingPoolAfterAddedPoolShrinks(t *testing.T) {
	// Leave one GPU worker on the platform and drop its pool from management.
	var initial scalePoint
	initial.Scenario.Kind = "group"
	initial.Scenario.CPU, initial.Scenario.GPU = 1, 1
	initial.Scenario.Exists, initial.Scenario.Managed = true, false
	replay := newScaleReplay(t, startLifecycleFake(t), scaleCase{
		Name: "shrink-before-missing", Family: "group-add-replacement", Trace: []scalePoint{initial},
	})
	replay.seed(t)

	// With replacement allowed, adding the live pool back at zero should replace the group.
	run := replay.groupRun(t, 1, 0)
	prior, private := run.read(replay.current.state, replay.current.private)
	var managed map[string]tftypes.Value
	if err := recoveryValue(t, prior, nameNodePool).As(&managed); err != nil {
		t.Fatal(err)
	}
	if _, ok := managed["gpu-workers"]; ok {
		t.Fatal("refresh put gpu-workers back under management")
	}
	control := run.plan(prior, private)
	if len(control.replace) != 1 || control.replace[0].String() != `AttributeName("node_pool")` {
		t.Fatalf("the smaller pool alone should require replacement, got %v", control.replace)
	}

	// The missing ID sorts after gpu-workers. Planning must still check it.
	pools, err := poolMap(t, map[string]attr.Value{
		"cpu-workers":         types.Int64Value(1),
		"gpu-workers":         types.Int64Value(0),
		"missing-gpu-workers": types.Int64Value(1),
	}).ToTerraformValue(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	run.config = withValues(t, run.config, map[string]tftypes.Value{nameNodePool: pools})
	_, errs := run.tryPlan(prior, private)
	const want = `has no pool "missing-gpu-workers"`
	if len(errs) != 1 || !strings.Contains(errs[0], want) {
		t.Fatalf("plan returned %v, want one error containing %q", errs, want)
	}
}
