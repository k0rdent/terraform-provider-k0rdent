package acceptance

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// pinClusterTypeVersion configures the version the cluster type has now, so a
// newly published one can't change what the run creates. The create has to bind
// the pinned version.
func (p *pipelineRun) pinClusterTypeVersion(ref string) k0rdent.ClusterType {
	p.t.Helper()
	ctx, cancel := p.readContext()
	defer cancel()
	_, body := p.api(ctx, http.MethodGet, ref, nil, http.StatusOK)
	var template k0rdent.ClusterType
	if err := json.Unmarshal(body, &template); err != nil {
		p.t.Fatalf("reading the pipeline cluster type: %v", err)
	}
	if template.VersionId == nil || template.Status != k0rdent.ClusterTypeVersionStatusAvailable {
		p.t.Fatalf("pipeline cluster type %s needs an available pinned version", ref)
	}
	p.pinnedVersion = ref + "/versions/" + template.VersionId.String()
	p.addEnv("TF_VAR_cluster_type", p.pinnedVersion)
	return template
}

// pinPipelineWorkerCounts pins the checked catalog version so a new release
// can't change the server requirements between validation and creation.
func (p *pipelineRun) pinPipelineWorkerCounts(start, target int, companions ...string) map[string]map[string]int {
	p.t.Helper()
	return p.configureWorkerCounts(p.pinClusterTypeVersion(clusterTypeRef), start, target, companions...)
}

func (p *pipelineRun) configureWorkerCounts(template k0rdent.ClusterType, start, target int, companions ...string) map[string]map[string]int {
	p.t.Helper()
	pools, err := interruptedWritePools(template, accWorkerPool, start, target, !noReservations(), companions...)
	if err != nil {
		p.t.Fatalf("pipeline cluster type %s: %v", clusterTypeRef, err)
	}
	p.setInterruptedWritePools(pools)
	return pools
}

// interruptedWritePools uses the starting size of worker, one control plane
// node, and one node per companion pool. Reject other pools because their
// defaults would add unreserved servers.
func interruptedWritePools(template k0rdent.ClusterType, worker string, start, target int, hardware bool, companions ...string) (map[string]map[string]int, error) {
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
		case slices.Contains(companions, pool.Id) && pool.Role == k0rdent.NodePoolRoleWorker && interruptedPoolAllows(pool, 1, 1):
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
	if p.defaultControl != "" {
		pools = maps.Clone(pools)
		delete(pools, p.defaultControl)
	}
	p.addEnv("TF_VAR_node_pool", string(mustJSON(p.t, pools)))
}

func (p *pipelineRun) createInterruptedWriteFixture(workers int) string {
	p.t.Helper()
	_, plan := p.plan("create", 0)
	p.requireActions("create", plan, "create")
	p.apply("create")
	row := p.observe()
	if row.Tags[createTokenKey] != p.token || row.nodesIn(accWorkerPool) != workers {
		p.t.Fatalf("interrupted-write fixture UID = %s, original token matches = %t, workers = %d (want %d)",
			row.UID, row.Tags[createTokenKey] == p.token, row.nodesIn(accWorkerPool), workers)
	}
	if !strings.HasSuffix(row.ClusterType, p.pinnedVersion) {
		p.t.Fatalf("the platform bound cluster type %q, want the pinned version %q", row.ClusterType, p.pinnedVersion)
	}
	p.checkState(row.UID, "active")
	p.ownCreated(row.UID)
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
	companion := k0rdent.ClusterTypeNodePool{Id: "system", Role: k0rdent.NodePoolRoleWorker}
	for _, tc := range []struct {
		name          string
		hardware      bool
		replicas      int32
		pools         []k0rdent.ClusterTypeNodePool
		start, target int
		wantError     bool
		edit          func(*k0rdent.ClusterType)
		companions    []string
	}{
		{"kind grows from zero", false, 3, []k0rdent.ClusterTypeNodePool{worker}, 0, 2, false, nil, nil},
		{"hardware duplicate ID needs one host per attempt", true, 1, []k0rdent.ClusterTypeNodePool{worker, control}, 0, 0, false, nil, nil},
		{"hardware one control and two workers", true, 1, []k0rdent.ClusterTypeNodePool{worker, control}, 1, 2, false, nil, nil},
		{"hardware companion that was named", true, 1, []k0rdent.ClusterTypeNodePool{worker, control, companion}, 0, 1, false, nil, []string{"system"}},
		{"hardware worker pool nobody counted", true, 1, []k0rdent.ClusterTypeNodePool{worker, control, companion}, 0, 1, true, nil, nil},
		{"hardware replica count exceeds cap", true, 3, []k0rdent.ClusterTypeNodePool{worker, control}, 1, 2, true, nil, nil},
		{"hardware worker count exceeds cap", true, 1, []k0rdent.ClusterTypeNodePool{worker, control}, 1, 3, true, nil, nil},
		{"hardware catalog without explicit control pool", true, 1, []k0rdent.ClusterTypeNodePool{worker}, 1, 2, true, nil, nil},
		{"hardware hosted control plane", true, 1, []k0rdent.ClusterTypeNodePool{worker, control}, 1, 2, true,
			func(template *k0rdent.ClusterType) { template.K8s.ControlPlane.Type = k0rdent.ControlPlaneTypeHcp }, nil},
		{"worker minimum above start", false, 3, []k0rdent.ClusterTypeNodePool{worker}, 0, 2, true,
			func(template *k0rdent.ClusterType) {
				minimum := int32(1)
				template.NodePools[0].NodeCountMin = &minimum
			}, nil},
		{"worker maximum below target", false, 3, []k0rdent.ClusterTypeNodePool{worker}, 0, 2, true,
			func(template *k0rdent.ClusterType) {
				maximum := int32(1)
				template.NodePools[0].NodeCountMax = &maximum
			}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			template := k0rdent.ClusterType{K8s: &k0rdent.ClusterTypeK8s{}, NodePools: tc.pools}
			template.K8s.ControlPlane.Type = k0rdent.ControlPlaneTypeStandalone
			template.K8s.ControlPlane.Replicas = tc.replicas
			if tc.edit != nil {
				tc.edit(&template)
			}
			pools, err := interruptedWritePools(template, worker.Id, tc.start, tc.target, tc.hardware, tc.companions...)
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
			for _, id := range tc.companions {
				if pools[id]["node_count"] != 1 {
					t.Fatalf("companion %s has %v, want one node", id, pools[id])
				}
			}
		})
	}
}
