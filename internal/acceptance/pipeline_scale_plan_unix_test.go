//go:build unix

package acceptance

import (
	"testing"

	tfjson "github.com/hashicorp/terraform-json"
)

func (p *pipelineRun) requireDefaultControlOmitted(plan *tfjson.Plan) {
	p.t.Helper()
	if p.defaultControl == "" {
		return
	}
	poolInput := plan.Variables["node_pool"]
	if poolInput == nil {
		p.t.Fatal("the saved scale plan has no node_pool input")
	}
	if !scalePlanOmitsPool(poolInput.Value, p.defaultControl) {
		p.t.Fatalf("the saved scale plan names the default control-plane pool %q", p.defaultControl)
	}
}

func scalePlanOmitsPool(input any, pool string) bool {
	pools, ok := input.(map[string]any)
	if !ok {
		return false
	}
	_, named := pools[pool]
	return !named
}

func TestScalePlanOmitsTheDefaultControlPlane(t *testing.T) {
	t.Parallel()
	worker := map[string]any{"node_count": 1}
	if !scalePlanOmitsPool(map[string]any{"workers": worker}, "api") {
		t.Error("a worker-only scale input was refused")
	}
	if scalePlanOmitsPool(map[string]any{"workers": worker, "api": worker}, "api") {
		t.Error("accepted a scale input that named the default control-plane pool")
	}
}
