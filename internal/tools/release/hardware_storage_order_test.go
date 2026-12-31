package main

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

func TestTheLiveStorageCaseRunsLast(t *testing.T) {
	d := hardwarePlatformDriver(t, 3, 0)
	cases, err := d.cases(t.Context(), fixtureStep(stepStorage))
	if err != nil || len(cases) != 1 || !cases[0].runsLast {
		t.Fatalf("storage case should run last, got %+v, %v", cases, err)
	}
}

func TestStorageWaitsItsTurnEvenWithAFreeServer(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		core := pipelineTestPrefix + "AdoptBeforeDestroy"
		scale := testmatrix.PipelineScaleFromZeroTest
		l := &landscape{budget: 3, nodes: map[string]int64{stepStorage: 1, core: 2, scale: 2}}
		var report bytes.Buffer
		run := hardwareRun{runner: l, report: &report, journal: func(releaseProofRow, error) error { return nil }}
		steps := []releaseStep{upgradeStep, fixtureStep(stepStorage), coreStep, fixtureStep(stepPipelineScale), sweepStep}
		if err := run.schedule(t.Context(), steps, ""); err != nil {
			t.Fatal(err)
		}
		want := []string{stepUpgrade, core, scale, stepStorage, stepSweep}
		if got := l.startOrder(); !slices.Equal(got, want) {
			t.Errorf("started %v, want %v", got, want)
		}
		storage, lastPipeline := l.find(t, stepStorage), l.find(t, scale)
		if storage.start.Before(lastPipeline.start) || !storage.overlaps(lastPipeline) {
			t.Error("storage should share a free server once every other case has started")
		}
		for line := range strings.Lines(report.String()) {
			if strings.HasPrefix(line, "Planned order on 3 servers: ") {
				t.Log(strings.TrimSpace(line))
				if !strings.Contains(line, scale+" (2), storage (1).") {
					t.Error("storage should be last in the printed order")
				}
				return
			}
		}
		t.Error("the runner didn't print the order")
	})
}
