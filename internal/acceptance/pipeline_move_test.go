package acceptance

import (
	"fmt"
	"strings"
	"testing"
)

func TestAccPipeline_MoveToTheKeyedAddress(t *testing.T) {
	t.Parallel()
	p := newPipelineRun(t, "move", true)
	defer p.verifyBackend()
	uid := p.create(false)
	p.writeModule(false, pipelineMovedBlock(p.name))
	p.addEnv("TF_VAR_adopt_only", "true")
	start := p.recorder.mark()
	out, plan := p.plan("adopt", 0)
	managed := pipelineManagedChanges(plan)
	address := fmt.Sprintf("%s.test[%q]", clusterType, p.name)
	if len(managed) != 1 || managed[0].Change.Importing != nil || managed[0].PreviousAddress != clusterType+".test" || managed[0].Address != address ||
		!managed[0].Change.Actions.NoOp() && !managed[0].Change.Actions.Update() {
		t.Fatalf("the address move has the wrong managed change: %+v", managed)
	}
	if !strings.Contains(out, "(moved from "+clusterType+".test)") && !strings.Contains(out, "has moved to") {
		t.Fatalf("the plan doesn't show the address move:\n%s", out)
	}
	p.apply("adopt")
	p.requireNoWrites(start, "address move")
	p.checkState(uid, "active", true)
	if got := p.observe().UID; got != uid {
		t.Fatalf("the address move changed UID from %s to %s", uid, got)
	}
	p.requireCreates(1)
	p.destroy(1, uid)
}
