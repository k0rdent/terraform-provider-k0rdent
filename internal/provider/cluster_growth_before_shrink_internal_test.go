package provider

import (
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestClusterShortGrowthKeepsTheOtherPool(t *testing.T) {
	run, fixture := newSavedClusterRun(t)
	fixture.defaultGPU = true
	fixture.setGPU(0)
	prior, private := createSavedCluster(t, run)
	run.config = withValues(t, run.config, map[string]tftypes.Value{nameNodePool: savedClusterPools(0, 1)})
	fixture.scaleExecution = "scale"
	fixture.afterScale = func() { fixture.setGPU(0) }

	got := run.apply(t.Context(), prior, run.plan(prior, private))
	if sent := fixture.scalesSent(); !slices.Equal(sent, []string{"gpu=1"}) || fixture.workers != 2 || fixture.gpu != 0 {
		t.Fatalf("sent %v and settled at workers=%d gpu=%d, want only growth sent and both pools unchanged", sent, fixture.workers, fixture.gpu)
	}
	errs := strings.Join(diagnosticErrors(got.diags), " ")
	containsAll(t, "the failed growth", errs, `pool "gpu" has 0 nodes after scaling to 1`, "The provider stopped the shrink", "terraform plan", "terraform apply")
	warnings := strings.Join(warningsOf(got.diags), " ")
	containsAll(t, "the request sent before the error", warnings, "The scale request was sent.")
	if count := recoveryValue(t, got.state, nameNodeCount); !count.Equal(tftypes.NewValue(tftypes.Number, 2)) {
		t.Errorf("state records %v total nodes, want 2", count)
	}

	// The platform now honors growth. The next plan can still do both resizes.
	refreshed, private := run.read(got.state, got.private)
	retried := run.apply(t.Context(), refreshed, run.plan(refreshed, private))
	if errs := diagnosticErrors(retried.diags); len(errs) != 0 {
		t.Fatalf("retry failed: %v", errs)
	}
	if sent := fixture.scalesSent(); !slices.Equal(sent, []string{"gpu=1", "gpu=1", "workers=0"}) || fixture.workers != 0 || fixture.gpu != 1 {
		t.Fatalf("sent %v and settled at workers=%d gpu=%d, want confirmed growth followed by shrink", sent, fixture.workers, fixture.gpu)
	}
}
