package main

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// A mistyped machine type used to pass every check at the start. The first step
// then waited three hours for servers that it could never get.
func TestARunRefusesTheWrongMachineTypeAtTheStart(t *testing.T) {
	const mixed, spare = "mixed", "with-spare"
	for _, tc := range []struct{ name, pools, clusterType, restType, refusal string }{
		{"the right type", "nico/gpu=3", platformClusterType, platformClusterType, ""},
		{"an unused type", "nico/gpu=3", platformClusterType, spare, ""},
		{"a mistyped one", "nico/gup=3", platformClusterType, platformClusterType, "creates gpu nodes from cluster type " + platformClusterType + ", and REAL_API_CAPACITY_POOLS only has gup"},
		{"another type for the pipeline tests", "nico/gpu=3", mixed, platformClusterType, "creates cpu nodes from cluster type " + mixed},
		{"no type for the upgrade", "nico/cpu=3", mixed, platformClusterType, "creates gpu nodes from cluster type " + platformClusterType},
	} {
		t.Run(tc.name, func(t *testing.T) {
			quota := hardwareQuotaHTTP(t, "3")
			var writes []string
			d := hardwarePlatformDriverWithCatalogs(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch types := "/v1/regions/region-a/compute/cluster-types/"; {
				case strings.HasPrefix(r.URL.Path, types) && strings.HasSuffix(r.URL.Path, "/versions"):
					_, _ = fmt.Fprint(w, `{"versions":[{"version":1,"status":"available"},{"version":2,"status":"available"}]}`)
				case r.URL.Path == types+mixed:
					_, _ = fmt.Fprint(w, `{"id":"mixed","status":"available","nodePools":[
						{"id":"control-plane","role":"control-plane","nodeCountMin":1,"nodeCountMax":1,"nodeCountDefault":1,"machineType":"/machine-types/cpu"},
						{"id":"workers","role":"worker","nodeCountMin":0,"nodeCountMax":2,"nodeCountDefault":0,"machineType":"/machine-types/gpu"}]}`)
				case r.URL.Path == types+spare:
					_, _ = fmt.Fprint(w, `{"id":"with-spare","status":"available","nodePools":[
						{"id":"control-plane","role":"control-plane","nodeCountMin":1,"nodeCountMax":1,"nodeCountDefault":1,"machineType":"/machine-types/gpu"},
						{"id":"workers","role":"worker","nodeCountMin":0,"nodeCountMax":2,"nodeCountDefault":1,"machineType":"/machine-types/gpu"},
						{"id":"xgpu","role":"worker","nodeCountMin":0,"nodeCountMax":2,"nodeCountDefault":0,"machineType":"/machine-types/gpu"},
						{"id":"zspare","role":"worker","nodeCountMin":0,"nodeCountMax":2,"nodeCountDefault":0,"machineType":"/machine-types/fpga"}]}`)
				default:
					if r.Method != http.MethodGet && !strings.HasSuffix(r.URL.Path, "/auth/token") {
						writes = append(writes, r.Method+" "+r.URL.Path)
					}
					quota.ServeHTTP(w, r)
				}
			}), 0, platformEmptyShareTypePage)
			reserved := reservationEnv(t, machineList(reservedMachine("a", "org-a", "Ready", ""), reservedMachine("b", "org-a", "Ready", ""), reservedMachine("c", "org-a", "Ready", "")))
			for _, name := range []string{"PATH", "REAL_API_KUBE_CONTEXT", "REAL_API_CAPACITY_SOURCE", hardwareNodeBudget} {
				d.do[name] = reserved[name]
			}
			d.do["REAL_API_CAPACITY_POOLS"], d.do["ACC_REAL_CLUSTER_TYPE"], d.do[pipelineScopeProject] = tc.pools, tc.clusterType, "other"
			d.do["REAL_API_CLUSTER_TYPE"] = tc.restType
			d.steps = fixtureHardwareSteps()
			t.Setenv("REAL_API_KUBE_CONTEXT", "")
			t.Setenv("REAL_API_VERSION", strings.TrimSpace(string(readFile(t, "../../../ci/real-api/api-version"))))
			t.Chdir("../../..")

			err := d.prepare(t.Context(), nil)
			if (err == nil) != (tc.refusal == "") || err != nil && !strings.Contains(err.Error(), tc.refusal) {
				t.Errorf("prepare returned %v, want %q", err, tc.refusal)
			}
			if _, statErr := os.Stat(d.do["CALLS"]); !errors.Is(statErr, os.ErrNotExist) || len(writes) != 0 {
				t.Errorf("before the refusal, make ran = %t and the platform got %v", statErr == nil, writes)
			}
		})
	}
}

// Only rest and its preflight fill a second worker pool. For the other steps its
// machine type may be missing.
func TestTheMachineTypeOfAnUnusedPoolMayBeMissing(t *testing.T) {
	d := hardwarePlatformDriver(t, 3, 0)
	pool := func(id string, role k0rdent.NodePoolRole, usual int32, machine string) k0rdent.ClusterTypeNodePool {
		return k0rdent.ClusterTypeNodePool{Id: id, Role: role, NodeCountMin: new(int32), NodeCountMax: new(int32(3)), NodeCountDefault: &usual, MachineType: "types/" + machine}
	}
	base := []k0rdent.ClusterTypeNodePool{
		pool("control-plane", k0rdent.NodePoolRoleControlPlane, 1, "gpu"), pool("workers", k0rdent.NodePoolRoleWorker, 1, "gpu"), pool("zspare", k0rdent.NodePoolRoleWorker, 0, "fpga")}
	for _, gpuSecond := range []bool{false, true} {
		d.catalog = map[string][]k0rdent.ClusterTypeNodePool{platformClusterType: base}
		if gpuSecond {
			d.catalog[platformClusterType] = append(base, pool("xgpu", k0rdent.NodePoolRoleWorker, 0, "gpu"))
		}
		for _, step := range fixtureHardwareSteps() {
			if step.Step == stepNetworks || step.Step == stepSweep {
				continue
			}
			wantFPGA := !gpuSecond && (step.Step == stepRest || step.Step == stepPreflight)
			needs, err := d.machineNeeds(t.Context(), step.Step)
			fpga, hasFPGA := needs["fpga"]
			if err != nil || needs["gpu"] == 0 || hasFPGA != wantFPGA || hasFPGA && fpga != 1 {
				t.Errorf("%s needs %v, %v, want gpu, and fpga present = %t", step.Step, needs, err, wantFPGA)
			}
		}
	}
}
