package main

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestPipelineRechecksTheCaseReservationBeforeMake(t *testing.T) {
	step := fixtureStep(stepPipelineCore)
	test := hardwareStepTests(step.Step)[0]
	for _, tc := range []struct {
		name, machine, refusal string
		controlCount           int32
	}{
		{name: "unchanged", machine: "gpu", controlCount: 1},
		{name: "more servers", machine: "gpu", refusal: "needs 2 nodes", controlCount: 0},
		{name: "another machine type", machine: "cpu", refusal: "gpu", controlCount: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSetsFixture(t)
			d := f.base
			d.do["ACC_REAL_PIPELINE_NODE_POOL"] = `{"workers":{"node_count":1}}`
			d.catalog = map[string][]k0rdent.ClusterTypeNodePool{platformClusterType: {
				{Id: "control-plane", Role: k0rdent.NodePoolRoleControlPlane, NodeCountDefault: &tc.controlCount, MachineType: "types/" + tc.machine},
				{Id: "workers", Role: k0rdent.NodePoolRoleWorker, MachineType: "types/gpu"},
			}}
			cases, err := d.cases(t.Context(), step)
			if err != nil || len(cases) != 1 {
				t.Fatalf("sized cases %v with error %v", len(cases), err)
			}
			_, err = cases[0].run(t.Context())
			ran := slices.ContainsFunc(f.calls(), func(s releaseStep) bool { return s.Step == test })
			if tc.refusal == "" {
				if err != nil || !ran {
					t.Errorf("the unchanged case returned %v and ran = %t", err, ran)
				}
			} else if !errors.Is(err, errHardwareCapacityInsufficient) || !strings.Contains(err.Error(), tc.refusal) || ran {
				t.Errorf("the changed case returned %v and ran = %t, want a refusal mentioning %q before make", err, ran, tc.refusal)
			}
		})
	}
}
