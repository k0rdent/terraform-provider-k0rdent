//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

// TestAccPipeline_EarlyDeletes deletes a cluster of its own in each check, while
// the platform still creates it. That can cost the pool the cluster's server, so
// the checks run one after the other and stop at the first server that doesn't
// come back. A hardware run starts this test after all other cluster work.
func TestAccPipeline_EarlyDeletes(t *testing.T) { //nolint:paralleltest // real cases take turns holding capacity
	if !realAPI {
		t.Parallel()
	}
	runEarlyDeletes(t, poolServers(), nil)
}

type earlyDeletes struct{ *serverReturn }

// runEarlyDeletes runs every check. broken fails one on purpose, after it ran.
func runEarlyDeletes(t *testing.T, servers *serverReturn, broken map[string]func(*pipelineRun)) {
	t.Helper()
	e := &earlyDeletes{servers}
	var ran []string
	check := func(name string, run func(*testing.T)) {
		ran = append(ran, name)
		t.Run(name, func(t *testing.T) {
			servers.follow(t)
			run(t)
			if fail := broken[name]; fail != nil {
				fail(e.cluster)
			}
		})
	}
	check(testmatrix.EarlyDeleteOwn, e.destroyCreating)
	check(testmatrix.EarlyDeleteLostCreate, e.loseTheCreate)
	for _, cli := range otherCLIs(t) {
		check(testmatrix.EarlyDeleteCLICheck(testmatrix.CLILabel(cli)), func(t *testing.T) { e.createAndDestroyOn(t, cli) })
	}
	if want := subtestNames(testmatrix.PipelineEarlyDeleteTest, testmatrix.EarlyDeleteChecks(otherCLILabels(t))); !slices.Equal(ran, want) {
		t.Errorf("ran %v, want every named check in this order: %v", ran, want)
	}
}

// destroyCreating destroys a cluster while it's creating, from the state whose
// create timed out. The create has no tags of its own and a pinned version.
func (e *earlyDeletes) destroyCreating(t *testing.T) {
	p := newPipelineRun(t, "own")
	p.deleteWhileCreating = true
	e.cluster = p
	defer p.verifyBackend()
	p.stopWhileCreating()
	p.askForNoWorker()
	writeFile(t, filepath.Join(p.dir, "tags_override.tf"), fmt.Sprintf("resource %q %q { tags = {} }\n", clusterType, "test"))
	p.adoptAndDestroyCreating(p.createStillCreating())
}

// loseTheCreate kills the runner that sent the create, then adopts the cluster
// into an empty state while it's still creating, and destroys it from there.
func (e *earlyDeletes) loseTheCreate(t *testing.T) {
	p := newPipelineRun(t, "lost")
	p.deleteWhileCreating = true
	e.cluster = p
	defer p.verifyBackend()
	p.stopWhileCreating()
	p.askForNoWorker()
	_, plan := p.plan("killed", 0)
	p.requireActions("create", plan, "create")
	heldUID := p.applyKilled("killed", http.MethodPost, clusterCollection)
	uid := p.requireHeldCreate(heldUID)
	p.requireNoManagedState()
	p.reclaimBackendLock()

	fresh := p.freshWorkingDirectory()
	fresh.addEnv("TF_VAR_adopt_only", "true")
	fresh.adoptStateIntoEmptyState(uid, "creating")
	// The test infers from the current creating status that the cluster was still
	// being created during adoption.
	if got := fresh.observe(); got.UID != uid || got.State != "creating" {
		t.Fatalf("the cluster is %s %s after the adoption, want %s creating, or this shows nothing", got.UID, got.State, uid)
	}
	start := fresh.recorder.mark()
	fresh.destroy(uid)
	// The platform may require cancellation before deletion, so assert only the
	// final state.
	sent := fresh.recorder.writesSince(start)
	t.Logf("destroy write sequence: %v", sent)
	if accepted := (pipelineRequest{method: http.MethodDelete, path: p.path, status: http.StatusNoContent}); len(sent) == 0 || sent[len(sent)-1] != accepted {
		t.Fatalf("the destroy sent %v, want an accepted delete last", sent)
	}
	fresh.requireCreates(1)
}

// askForNoWorker configures the smallest cluster, on a pinned version.
func (p *pipelineRun) askForNoWorker() {
	p.t.Helper()
	if realAPI {
		p.pinPipelineWorkerCounts(0, 0)
		return
	}
	p.pinClusterTypeVersion(clusterTypeRef)
	p.setInterruptedWritePools(map[string]map[string]int{accControlPlanePool: {"node_count": 1}, accWorkerPool: {"node_count": 0}})
}

func (p *pipelineRun) stopWhileCreating() {
	if !realAPI {
		p.addEnv("TF_VAR_display_name", neverSettles)
	}
	p.addEnv("TF_VAR_create_timeout", realOr("ACC_REAL_PIPELINE_SHORT_TIMEOUT", "1s"))
}

func (p *pipelineRun) createStillCreating() string {
	p.t.Helper()
	_, plan := p.plan("timeout", 0)
	p.requireActions("create", plan, "create")
	pipelineRequireWaitFailure(p.t, "timed-out create", p.applyExpect("timeout", 1))
	row := p.observe()
	p.ownCreated(row.UID)
	if row.State != "creating" || row.Tags[createTokenKey] != p.token {
		p.t.Fatalf("the timed-out create left the cluster %s, with its token = %t", row.State, row.Tags[createTokenKey] == p.token)
	}
	if !strings.HasSuffix(row.ClusterType, p.pinnedVersion) {
		p.t.Fatalf("the platform bound cluster type %q, want the pinned version %q", row.ClusterType, p.pinnedVersion)
	}
	p.checkState(row.UID, "creating")
	p.requireCreates(1)
	return row.UID
}

func (p *pipelineRun) adoptAndDestroyCreating(uid string) {
	p.t.Helper()
	start := p.recorder.mark()
	p.adopt()
	p.checkState(uid, "creating")
	if got := p.observe().State; got != "creating" {
		p.t.Fatalf("cluster state = %q before the destroy plan, want creating", got)
	}
	for _, request := range p.recorder.snapshot()[start:] {
		if request.path == p.path+"/runtime/events" {
			p.t.Fatalf("adoption polled the create operation: %+v", request)
		}
	}
	p.destroy(uid)
	p.requireCreates(1)
}

// createAndDestroyOn creates a cluster with another CLI and destroys it while
// it's creating.
func (e *earlyDeletes) createAndDestroyOn(t *testing.T, cli string) {
	t.Helper()
	p := preparePipelineRun(t, "cli", pipelineEngineMirrors[filepath.Base(cli)])
	p.deleteWhileCreating = true
	e.cluster = p
	defer p.verifyBackend()
	p.writeModule()
	p.useCLI(cli)
	p.init()
	p.stopWhileCreating()
	p.askForNoWorker()
	p.adoptAndDestroyCreating(p.createStillCreating())
}
