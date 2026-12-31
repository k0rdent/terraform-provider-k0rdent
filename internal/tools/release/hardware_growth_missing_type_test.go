package main

import "testing"

func TestAdmissionRequiresCapacityForTheGrowthMachineType(t *testing.T) {
	test := pooledCase{hardwareCase: hardwareCase{
		nodes: 1, peak: 2, machines: machineCounts{"cpu": 1}, growth: machineCounts{"gpu": 1},
	}}
	pool := hardwarePool{limit: 2, available: machineCounts{"cpu": 2}}
	if pool.canFinish(test) {
		t.Error("admitted a case whose growth machine type is missing")
	}
	pool.available["gpu"] = 1
	if !pool.canFinish(test) {
		t.Error("refused a case whose growth machine type was available")
	}
}
