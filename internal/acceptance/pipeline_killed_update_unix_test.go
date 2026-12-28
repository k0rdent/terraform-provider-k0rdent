//go:build unix

package acceptance

import (
	"maps"
	"net/http"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

func TestAccPipeline_KilledUpdate(t *testing.T) { //nolint:paralleltest // real cases take turns holding capacity
	if !realAPI {
		t.Parallel()
	}
	p := newPipelineRun(t, "killed-update")
	defer p.verifyBackend()
	startWorkers, targetWorkers := 2, 3
	var pools map[string]map[string]int
	if realAPI {
		startWorkers, targetWorkers = 1, 2
		if noReservations() {
			startWorkers = 0
		}
		pools = p.pinPipelineWorkerCounts(startWorkers, targetWorkers)
	} else {
		p.pinClusterTypeVersion(clusterTypeRef)
	}
	uid := p.createInterruptedWriteFixture(startWorkers)
	p.finishKilledUpdate(uid, pools, startWorkers, targetWorkers).destroyRecovered(uid)
}

// TestAccPipeline_KilledScaleFromZero is KilledUpdate and
// ScalesAnEmptyPoolUpAndBackToZero on one cluster. The update that's killed
// grows the empty pool, so the run waits for one new server instead of two.
func TestAccPipeline_KilledScaleFromZero(t *testing.T) { //nolint:paralleltest // real cases take turns holding capacity
	if !realAPI {
		t.Parallel()
	}
	runKilledScale(t, "killed-scale", realOr(provider.EnvVar("API_VERSION"), "v1.3.2-rc.2"))
}

func runKilledScale(t *testing.T, id, api string) {
	t.Helper()
	p := newPipelineRun(t, id)
	defer p.verifyBackend()
	p.addEnv(provider.EnvVar("API_VERSION"), api)
	guarded := provider.EmptyPoolScaleAffected(api)
	start, target := 0, 1
	if guarded {
		start, target = 1, 2
	}
	pools := p.poolsBesideACompanion(start, target)
	uid := p.createInterruptedWriteFixture(start)
	p.requireSettledPools("create", uid, pools)

	recovery := p.finishKilledUpdate(uid, pools, start, target)
	recovery.requireSettledPools("recovery", uid, pools)
	if noReservations() {
		t.Log(noReservationsScaleDown)
	} else {
		recovery.emptyPool(uid, pools)
		if guarded {
			recovery.refuseToGrowEmptyPool(uid, pools)
		}
	}
	recovery.destroyRecovered(uid)
}

// poolsBesideACompanion configures the pool that scales and, where the cluster
// type has one, a companion that has to keep its size.
func (p *pipelineRun) poolsBesideACompanion(start, target int) map[string]map[string]int {
	p.t.Helper()
	if realAPI {
		var companions []string
		if base := realOr("ACC_REAL_PIPELINE_SCALE_BASE_POOL", ""); base != "" {
			companions = append(companions, base)
		}
		return p.configureScalePools(p.pinClusterTypeVersion(clusterTypeRef), start, target, companions...)
	}
	p.pinClusterTypeVersion("/v1/regions/" + accRegion + "/compute/cluster-types/mixed-cpu-gpu")
	pools := interruptedWriteWorkers(map[string]map[string]int{"cpu-workers": {"node_count": 1}}, start)
	p.setInterruptedWritePools(pools)
	return pools
}

func (p *pipelineRun) configureScalePools(template k0rdent.ClusterType, start, target int, companions ...string) map[string]map[string]int {
	p.t.Helper()
	// An unnamed pool needs a catalog default. Only one node fits the
	// validated topology and matches the runner's reservation.
	for _, pool := range template.NodePools {
		if pool.Role == k0rdent.NodePoolRoleControlPlane && pool.NodeCountDefault != nil && *pool.NodeCountDefault == 1 {
			p.defaultControl = pool.Id
		}
	}
	return p.configureWorkerCounts(template, start, target, companions...)
}

// finishKilledUpdate kills an update once the platform accepted its rename, and
// finishes it from a fresh working directory, which it returns.
func (p *pipelineRun) finishKilledUpdate(uid string, pools map[string]map[string]int, startWorkers, targetWorkers int) *pipelineRun {
	p.t.Helper()
	return p.finishKilledRename(uid, p.name, p.name+"-renamed", pools, startWorkers, targetWorkers)
}

// finishKilledRename is finishKilledUpdate on a cluster that has the display
// name old.
func (p *pipelineRun) finishKilledRename(uid, old, display string, pools map[string]map[string]int, startWorkers, targetWorkers int) *pipelineRun {
	t := p.t
	t.Helper()
	before := p.savedBackendState()

	// Metadata is sent before scaling. Kill after the platform accepts the rename
	// and before the provider receives the answer or can send the scale.
	p.addEnv("TF_VAR_display_name", display)
	pools = interruptedWriteWorkers(pools, targetWorkers)
	p.setInterruptedWritePools(pools)
	out, plan := p.plan("interrupted-update", 0)
	p.requireActions("interrupted update", plan, "update")
	requireNoEmptyPoolWarning(t, out)
	start := p.recorder.mark()
	p.applyKilled("interrupted-update", http.MethodPatch, p.path)
	p.requireWrites(start, "interrupted update write sequence",
		pipelineRequest{method: http.MethodPatch, path: p.path, status: http.StatusOK})
	row := p.observe()
	if workers := row.nodesIn(accWorkerPool); row.UID != uid || row.DisplayName != display || workers != startWorkers || row.State != "active" {
		t.Fatalf("interrupted update platform UID, display, workers and state = %s %q %d %s, want %s %q %d active",
			row.UID, row.DisplayName, workers, row.State, uid, display, startWorkers)
	}
	if p.savedBackendState() != before {
		t.Fatal("the killed update changed the last saved HTTP state")
	}
	p.reclaimBackendLock()

	recovery := p.freshCopy()
	if recovered := recovery.checkState(uid, "active").attributes.DisplayName; recovered != old {
		t.Fatalf("fresh CLI pulled display name %q before refresh, want %q from the last saved state", recovered, old)
	}
	start = p.recorder.mark()
	out, plan = recovery.plan("finish-update", 0)
	recovery.requireActions("update recovery", plan, "update")
	requireNoEmptyPoolWarning(t, out)
	recovery.apply("finish-update")
	recovery.requireWrites(start, "recovery write sequence",
		pipelineRequest{method: http.MethodPost, path: p.path + "/scale", status: http.StatusOK})
	row = recovery.checkDisplay(uid, display)
	if workers := row.nodesIn(accWorkerPool); workers != targetWorkers || row.Tags[createTokenKey] != p.token {
		t.Fatalf("recovery platform workers = %d, want %d, and original token matches = %t, want true",
			workers, targetWorkers, row.Tags[createTokenKey] == p.token)
	}
	recovery.requireEmptyPlan("settled-update")
	return recovery
}

// freshCopy is freshWorkingDirectory with whatever an earlier check added to the
// configuration.
func (p *pipelineRun) freshCopy() *pipelineRun {
	p.t.Helper()
	fresh := p.newDirectory()
	p.copyConfig(fresh)
	fresh.init()
	return fresh
}

func (p *pipelineRun) destroyRecovered(uid string) {
	p.t.Helper()
	p.adopt()
	start := p.recorder.mark()
	p.destroy(uid)
	p.requireWrites(start, "recovered destroy write sequence",
		pipelineRequest{method: http.MethodDelete, path: p.path, status: http.StatusNoContent})
	p.requireCreates(1)
}

// requireSettledPools fails unless the same cluster is active, the platform has
// exactly these pools, and the next plan is empty.
func (p *pipelineRun) requireSettledPools(step, uid string, pools map[string]map[string]int) {
	p.t.Helper()
	p.checkState(uid, "active")
	want := map[string]int{}
	for id, pool := range pools {
		want[id] = pool["node_count"]
	}
	platformPoolsAre(p.t, p.path, want)
	p.requireEmptyPlan("after-" + step)
}

// emptyPool shrinks the pool back to zero through a saved plan.
func (p *pipelineRun) emptyPool(uid string, pools map[string]map[string]int) {
	p.t.Helper()
	pools = interruptedWriteWorkers(pools, 0)
	p.setInterruptedWritePools(pools)
	start := p.recorder.mark()
	out, plan := p.plan("empty-the-pool", 0)
	p.requireActions("scale to zero", plan, "update")
	requireNoEmptyPoolWarning(p.t, out)
	p.apply("empty-the-pool")
	p.requireWrites(start, "scale to zero write sequence",
		pipelineRequest{method: http.MethodPost, path: p.path + "/scale", status: http.StatusOK})
	p.requireSettledPools("scale-to-zero", uid, pools)
}

// refuseToGrowEmptyPool plans growth the platform can't do, and leaves the
// configuration as it was.
func (p *pipelineRun) refuseToGrowEmptyPool(uid string, pools map[string]map[string]int) {
	p.t.Helper()
	old := p.observe().DisplayName
	p.addEnv("TF_VAR_display_name", "change while growing")
	p.setInterruptedWritePools(interruptedWriteWorkers(maps.Clone(pools), 2))
	assertEmptyPoolRefusal(p.t, p.cliRun, p.path, accWorkerPool)
	p.checkDisplay(uid, old)
	p.addEnv("TF_VAR_display_name", old)
	p.setInterruptedWritePools(pools)
	p.requireSettledPools("refused-growth", uid, pools)
}
