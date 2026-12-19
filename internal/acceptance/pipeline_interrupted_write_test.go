package acceptance

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// Pin the checked snapshot so a newly published catalog version cannot change
// the hardware footprint between validation and create.
func (p *pipelineRun) pinPipelineWorkerCounts(start, target int) map[string]map[string]int {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(p.t.Context(), 45*time.Second)
	defer cancel()
	_, body := p.api(ctx, http.MethodGet, clusterTypeRef, nil, http.StatusOK)
	var template k0rdent.ClusterType
	if err := json.Unmarshal(body, &template); err != nil {
		p.t.Fatalf("reading the pipeline cluster type: %v", err)
	}
	if template.VersionId == nil || template.Status != k0rdent.ClusterTypeVersionStatusAvailable {
		p.t.Fatalf("pipeline cluster type %s needs an available pinned version", clusterTypeRef)
	}
	pools, err := interruptedWritePools(template, accWorkerPool, start, target, !noReservations())
	if err != nil {
		p.t.Fatalf("pipeline cluster type %s: %v", clusterTypeRef, err)
	}
	p.addEnv("TF_VAR_cluster_type", clusterTypeRef+"/versions/"+template.VersionId.String())
	p.setInterruptedWritePools(pools)
	return pools
}

func interruptedWritePools(template k0rdent.ClusterType, worker string, start, target int, hardware bool) (map[string]map[string]int, error) {
	if err := validateInterruptedWriteTopology(template.K8s, hardware); err != nil {
		return nil, err
	}
	if start < 0 || target < start || target > 2 {
		return nil, fmt.Errorf("expected a worker count between zero and two")
	}
	pools := map[string]map[string]int{}
	controlPools := 0
	for _, pool := range template.NodePools {
		switch {
		case pool.Id == worker && pool.Role == k0rdent.NodePoolRoleWorker:
			if !interruptedPoolAllows(pool, start, target) {
				return nil, fmt.Errorf("worker pool %q must allow counts %d through %d", worker, start, target)
			}
			pools[worker] = map[string]int{"node_count": start}
		case pool.Role == k0rdent.NodePoolRoleControlPlane:
			controlPools++
			if !interruptedPoolAllows(pool, 1, 1) {
				return nil, fmt.Errorf("control-plane pool %q must allow one node", pool.Id)
			}
			pools[pool.Id] = map[string]int{"node_count": 1}
		default:
			return nil, fmt.Errorf("unexpected pool %q with role %q", pool.Id, pool.Role)
		}
	}
	if pools[worker] == nil || controlPools > 1 || (hardware && controlPools != 1) {
		return nil, fmt.Errorf("expected worker pool %q and at most one control-plane pool, with one required on hardware", worker)
	}
	return pools, nil
}

func validateInterruptedWriteTopology(k8s *k0rdent.ClusterTypeK8s, hardware bool) error {
	if k8s == nil {
		return fmt.Errorf("expected a Kubernetes cluster type")
	}
	control := k8s.ControlPlane
	if hardware && (control.Type != k0rdent.ControlPlaneTypeStandalone || control.Replicas != 1) {
		return fmt.Errorf("hardware needs a standalone control plane with one replica for the three-host cap")
	}
	return nil
}

func interruptedPoolAllows(pool k0rdent.ClusterTypeNodePool, start, target int) bool {
	return (pool.NodeCountMin == nil || start >= int(*pool.NodeCountMin)) &&
		(pool.NodeCountMax == nil || target <= int(*pool.NodeCountMax))
}

func interruptedWriteWorkers(pools map[string]map[string]int, workers int) map[string]map[string]int {
	if pools == nil {
		pools = map[string]map[string]int{}
	}
	pools[accWorkerPool] = map[string]int{"node_count": workers}
	return pools
}

func (p *pipelineRun) setInterruptedWritePools(pools map[string]map[string]int) {
	p.t.Helper()
	p.addEnv("TF_VAR_node_pool", string(mustJSON(p.t, pools)))
}

func (p *pipelineRun) createInterruptedWriteFixture(workers int) string {
	p.t.Helper()
	p.plan("create", 0)
	p.apply("create")
	row := p.observe()
	if row.Tags[createTokenKey] != p.token || row.nodesIn(accWorkerPool) != workers {
		p.t.Fatalf("interrupted-write fixture UID = %s, original token matches = %t, workers = %d (want %d)",
			row.UID, row.Tags[createTokenKey] == p.token, row.nodesIn(accWorkerPool), workers)
	}
	p.checkState(row.UID, "active", true)
	p.owned[row.UID] = true
	p.cleanupOnlyUID = row.UID
	return row.UID
}

func TestInterruptedWriteCatalogGuardCoverage(t *testing.T) {
	t.Parallel()
	source, err := os.ReadFile("pipeline_interrupted_write_test.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"{\"hardware hosted control plane\"", "{\"worker minimum above start\"", "{\"worker maximum below target\""} {
		if !strings.Contains(string(source), want) {
			t.Errorf("interrupted-write catalog coverage lacks %q", want)
		}
	}
}

func TestInterruptedWritePoolsRespectHostCap(t *testing.T) {
	t.Parallel()
	worker := k0rdent.ClusterTypeNodePool{Id: "workers", Role: k0rdent.NodePoolRoleWorker}
	control := k0rdent.ClusterTypeNodePool{Id: "api", Role: k0rdent.NodePoolRoleControlPlane}
	for _, tc := range []struct {
		name          string
		hardware      bool
		replicas      int32
		pools         []k0rdent.ClusterTypeNodePool
		start, target int
		wantError     bool
		edit          func(*k0rdent.ClusterType)
	}{
		{"kind grows from zero", false, 3, []k0rdent.ClusterTypeNodePool{worker}, 0, 2, false, nil},
		{"hardware duplicate ID needs one host per attempt", true, 1, []k0rdent.ClusterTypeNodePool{worker, control}, 0, 0, false, nil},
		{"hardware one control and two workers", true, 1, []k0rdent.ClusterTypeNodePool{worker, control}, 1, 2, false, nil},
		{"hardware replica count exceeds cap", true, 3, []k0rdent.ClusterTypeNodePool{worker, control}, 1, 2, true, nil},
		{"hardware worker count exceeds cap", true, 1, []k0rdent.ClusterTypeNodePool{worker, control}, 1, 3, true, nil},
		{"hardware catalog without explicit control pool", true, 1, []k0rdent.ClusterTypeNodePool{worker}, 1, 2, true, nil},
		{"hardware hosted control plane", true, 1, []k0rdent.ClusterTypeNodePool{worker, control}, 1, 2, true,
			func(template *k0rdent.ClusterType) { template.K8s.ControlPlane.Type = k0rdent.ControlPlaneTypeHcp }},
		{"worker minimum above start", false, 3, []k0rdent.ClusterTypeNodePool{worker}, 0, 2, true,
			func(template *k0rdent.ClusterType) {
				minimum := int32(1)
				template.NodePools[0].NodeCountMin = &minimum
			}},
		{"worker maximum below target", false, 3, []k0rdent.ClusterTypeNodePool{worker}, 0, 2, true,
			func(template *k0rdent.ClusterType) {
				maximum := int32(1)
				template.NodePools[0].NodeCountMax = &maximum
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			template := k0rdent.ClusterType{K8s: &k0rdent.ClusterTypeK8s{}, NodePools: tc.pools}
			template.K8s.ControlPlane.Type = k0rdent.ControlPlaneTypeStandalone
			template.K8s.ControlPlane.Replicas = tc.replicas
			if tc.edit != nil {
				tc.edit(&template)
			}
			pools, err := interruptedWritePools(template, worker.Id, tc.start, tc.target, tc.hardware)
			if (err != nil) != tc.wantError {
				t.Fatalf("pool validation error = %v, want error %t", err, tc.wantError)
			}
			if tc.wantError {
				return
			}
			if workers, ok := pools[worker.Id]["node_count"]; !ok || workers != tc.start {
				t.Fatalf("initial workers = %v, want %d", pools[worker.Id], tc.start)
			}
			if tc.hardware && pools[control.Id]["node_count"] != 1 {
				t.Fatalf("control-plane nodes = %v, want one", pools[control.Id])
			}
		})
	}
}
