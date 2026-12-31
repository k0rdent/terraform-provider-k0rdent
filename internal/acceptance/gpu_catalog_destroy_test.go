package acceptance

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAccGPUCluster_DestroyWithUnavailableCatalog(t *testing.T) {
	fakeOnly(t, "it refuses a ClusterType catalog read in front of the fake")
	t.Parallel()
	c := newCLIRunWithConfig(t, func() string { return pipelineFastMirror.rc(t) })
	if err := os.CopyFS(c.dir, os.DirFS("../../examples/gpu-cluster-pipeline")); err != nil {
		t.Fatal(err)
	}
	const id = "acc-gpu-catalog-destroy"
	writeFile(t, filepath.Join(c.dir, "terraform.tfvars"), `
region                  = "`+accRegion+`"
project                 = "`+accProject+`"
cluster_id              = "`+id+`"
cluster_type_id         = "mixed-cpu-gpu"
cluster_type_version_id = "abababab-0000-4000-8000-000000000001"
system_pool_id          = "cpu-workers"
worker_pools = {
  cpu-workers = { node_count = 2 }
  gpu-workers = { node_count = 0 }
}
`)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, id) })
	var deny atomic.Bool
	var reads, deletes atomic.Int32
	proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodDelete && r.URL.Path == clusterAPIPath(id) {
			deletes.Add(1)
		}
		if !deny.Load() || r.Method != http.MethodGet || !strings.Contains(r.URL.Path, "/compute/cluster-types/mixed-cpu-gpu/versions") {
			return false
		}
		reads.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, err := w.Write([]byte(`{"code":"FORBIDDEN","message":"catalog access denied by test"}`))
		if err != nil {
			t.Error(err)
		}
		return true
	})
	c.must("init", "-input=false")
	c.must("apply", "-input=false", "-auto-approve")
	deny.Store(true)
	out, code := c.runCode("plan", "-input=false")
	if code != 1 || !strings.Contains(out, "catalog access denied by test") || !strings.Contains(out, "Resource precondition failed") {
		t.Errorf("normal plan exited %d without reporting lost catalog access:\n%s", code, out)
	}
	out, code = c.runCode("destroy", "-input=false", "-auto-approve")
	if code != 0 || reads.Load() == 0 || deletes.Load() != 1 {
		t.Errorf("destroy exited %d, catalog reads %d, cluster deletes %d:\n%s", code, reads.Load(), deletes.Load(), out)
	}
	requireNoManagedState(t, c)
	requireGoneFromFake(t, clusterAPIPath(id))
}
