package provider

import (
	"context"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func createClusterWithAncillaryRefusal(t *testing.T, stop bool) (finalReadOutcome, int32, bool) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &ancillaryRefusalProvider{aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))},
		platform: hardwarePlatform(t, "cluster"), cancel: cancel, stop: stop}
	run := newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, finalReadKinds["cluster"].config(t, false), map[string]string{"create": "5s"}, p)
	null := tftypes.NewValue(run.obj, nil)
	got := run.apply(ctx, null, run.plan(null, nil))
	return finalReadOutcomeOf(t, got), p.refused.Load(), ctx.Err() != nil
}

// A complete 403 on the cluster's VPC lookup, after the cluster's own final
// read answered active, with the run stopped at the end of that body.
func TestClusterFinalAncillaryRefusalAtStopIsConclusive(t *testing.T) {
	live, n1, c1 := createClusterWithAncillaryRefusal(t, false)
	stopped, n2, c2 := createClusterWithAncillaryRefusal(t, true)
	if n1 != 1 || c1 || n2 != 1 || !c2 {
		t.Fatalf("expected one refusal in each run, with only the second canceled: live=%d/%t stopped=%d/%t", n1, c1, n2, c2)
	}
	if !strings.Contains(live.diags, "ERROR: Could not list the VPCs: The platform answered 403 Forbidden.") {
		t.Fatalf("expected the uninterrupted readback to report the VPC refusal: %+v", live)
	}
	if stopped != live {
		t.Errorf("the canceled readback differed from the uninterrupted one:\nlive: %+v\nstopped: %+v", live, stopped)
	}
}
