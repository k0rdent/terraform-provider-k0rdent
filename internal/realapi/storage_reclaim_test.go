package realapi

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestStorageDestroyRequiresReclaimedVolume(t *testing.T) {
	for _, release := range []bool{false, true} {
		name := "storage driver keeps the volume"
		if release {
			name = "storage driver reclaims the volume"
		}
		t.Run(name, func(t *testing.T) {
			s := storageReclaimFixture(t, release)
			destroyed, err := s.destroyStorage(t.Context(), "fixture")
			if !destroyed {
				t.Errorf("cluster cleanup did not finish: %v", err)
			}
			if release {
				if err != nil {
					t.Errorf("the reclaimed volume failed cleanup: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "pv-probe") {
				t.Errorf("cleanup passed without proving that pv-probe was reclaimed: %v", err)
			}
			if got := readText(filepath.Join(s.dir, "calls")); got != "claim\ncluster\n" {
				t.Errorf("destroy trace = %q, want claim cleanup before cluster cleanup", got)
			}
		})
	}
}

func storageReclaimFixture(t *testing.T, release bool) *storage {
	t.Helper()
	dir := t.TempDir()
	setReclaimFixture(t, dir, release)
	bin := testTerraformCLI(t, stub(t, t.TempDir(), "tf", `
case "$1:$*" in
  output:*) printf '{"namespace":"default","name":"probe","volume":"pv-probe","storage_class":"standard"}' ;;
  destroy:*'-target=kubernetes_persistent_volume_claim_v1.probe'*) echo claim >> calls ;;
  destroy:*) echo cluster >> calls ;;
esac
`))
	var reads atomic.Int32
	nodes := workloadTestNodes(t, dir, &reads)
	var out bytes.Buffer
	return &storage{o: newOutput(&out, &out), bin: bin, dir: dir, run: dir, vars: tfVariables{clusterName: "cluster"},
		creates: &createGuard{api: func() (*k0rdent.ClientWithResponses, error) { return walkthroughClient(nodes.runner.env) },
			region: nodes.pick.Region, project: nodes.pick.Project}}
}

func setReclaimFixture(t *testing.T, dir string, release bool) {
	t.Helper()
	t.Setenv("STORAGE_RECLAIM_FIXTURE", dir)
	t.Setenv("REAL_API_STORAGE_RECLAIM_WAIT", "1")
	if release {
		t.Setenv("STORAGE_RECLAIM_RELEASE", "1")
	} else {
		t.Setenv("STORAGE_RECLAIM_RELEASE", "0")
	}
	kubectlScript(t, `
test ! -f "$STORAGE_RECLAIM_FIXTURE/calls" || ! grep -q cluster "$STORAGE_RECLAIM_FIXTURE/calls" || exit 1
if [ "$STORAGE_RECLAIM_RELEASE" = 1 ] && [ -f "$STORAGE_RECLAIM_FIXTURE/calls" ]; then
  echo 'Error from server (NotFound): persistentvolumes "pv-probe" not found' >&2
  exit 1
else
  printf '{"kind":"PersistentVolume","metadata":{"name":"pv-probe","uid":"pv-uid","finalizers":["external-provisioner.volume.kubernetes.io/finalizer"]},"spec":{"persistentVolumeReclaimPolicy":"Delete","csi":{"volumeHandle":"disk-123"},"claimRef":{"name":"probe","namespace":"default"}}}'
fi
`)
}

func TestWorkerClaimProofRequiresReclaimedVolume(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		release      bool
	}{
		{"retained volume", "FAIL ", false},
		{"reclaimed volume", "PASS ", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, results := workerReclaimFixture(t, tc.release)
			c.destroy(t.Context())
			wantResults(t, results(), tc.status+claimDestroyed, "PASS "+workerDestroy)
			if !tc.release && !strings.Contains(results(), "pv-probe") {
				t.Errorf("the result did not name the volume:\n%s", results())
			}
		})
	}
}

func workerReclaimFixture(t *testing.T, release bool) (*workerCluster, func() string) {
	t.Helper()
	clusterType := resourceName("kubernetes_cluster")
	cluster := clusterType + ".this[0]"
	state := fmt.Sprintf(`{"format_version":"1.0","values":{"root_module":{"resources":[
		{"address":%q,"mode":"managed","type":%q,"values":{"id":"cluster"}},
		{"address":%q,"values":{"metadata":[{"name":"probe","namespace":"default"}],"spec":[{"volume_name":"pv-probe"}]}},
		{"address":%q}]}}}`, cluster, clusterType, claimAddress, podAddress)
	c, results := workerWithStub(t, fmt.Sprintf(`case "$1:$*" in
show:*) printf '%%s\n' '%s' ;;
destroy:*'-target=%s'*) echo claim >> calls; printf '%%s\n' '%s: Destruction complete' '%s: Destruction complete' ;;
destroy:*) if [ ! -f calls ]; then printf '%%s\n' '%s: Destruction complete' '%s: Destruction complete'; fi
  echo cluster >> calls
  printf '%%s\n' '%s: Destroying...' ;;
esac`, state, claimAddress, podAddress, claimAddress, podAddress, claimAddress, cluster))
	setReclaimFixture(t, c.dir, release)
	t.Setenv("REAL_API_LEFTOVER_WAIT", "0")
	nodes := workloadTestNodesWith(t, c.dir, func(w http.ResponseWriter) {
		fmt.Fprint(w, `{"clusters":[],"instanceGroups":[],"instances":[],"networks":[],"vpcs":[],"securityGroups":[],"fileStores":[]}`)
	})
	c.nodes = &nodes
	api, err := walkthroughClient(nodes.runner.env)
	if err != nil {
		t.Fatal(err)
	}
	c.hw.reads = api
	c.hw.region, c.hw.project = nodes.pick.Region, nodes.pick.Project
	c.passed[claimMade] = true
	t.Cleanup(func() {
		raw, err := os.ReadFile(filepath.Join(c.dir, "calls"))
		if err != nil || string(raw) != "claim\ncluster\n" {
			t.Errorf("destroy trace = %q (%v), want claim cleanup before cluster cleanup", raw, err)
		}
	})
	return c, results
}
